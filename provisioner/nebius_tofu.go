package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	log "github.com/sirupsen/logrus"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/channel"
)

// provisionTofu materializes the channel module in an isolated directory. State
// uses a pre-existing S3 bucket and S3-native locking.
func (p *NebiusProvisioner) provisionTofu(ctx context.Context, logger *log.Entry, adapter *awsAdapter, cluster *api.Cluster, config channel.Config, values map[string]any) (string, error) {
	bucket, overridden := cluster.ConfigItems["nebius_tofu_state_bucket"]
	if !overridden {
		bucket = p.tofuStateBucket
	}
	region := cluster.ConfigItems["nebius_tofu_state_region"]
	if bucket == "" {
		if overridden {
			return "", fmt.Errorf("nebius_tofu_state_bucket config item must not be empty")
		}
		return "", fmt.Errorf("OpenTofu state bucket is required: set --tofu-state-bucket or nebius_tofu_state_bucket")
	}
	if region == "" {
		return "", fmt.Errorf("nebius_tofu_state_region is required")
	}
	if p.credentialsFile == "" {
		return "", fmt.Errorf("--nebius-credentials-file is required for OpenTofu-managed clusters")
	}
	if err := validateNebiusCredentialsFile(p.credentialsFile); err != nil {
		return "", err
	}
	credentialsFile, err := filepath.Abs(p.credentialsFile)
	if err != nil {
		return "", err
	}
	vars, err := nebiusTofuVariables(cluster)
	if err != nil {
		return "", err
	}
	files, err := config.TofuModule()
	if err != nil {
		return "", fmt.Errorf("read OpenTofu module: %w", err)
	}
	if len(files) == 0 {
		return "", fmt.Errorf("no OpenTofu module in cluster/nebius/tofu")
	}
	dir, err := os.MkdirTemp("", "clm-nebius-tofu-*")
	if err != nil {
		return "", err
	}
	keepForRecovery := false
	defer func() {
		if !keepForRecovery {
			_ = os.RemoveAll(dir)
		}
	}()
	for _, file := range files {
		clean := filepath.Clean(file.Path)
		if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("invalid OpenTofu module path %q", file.Path)
		}
		if clean == "clm-backend.tf" || clean == "clm-node-pools-contract.tf" || clean == "clm.auto.tfvars.json" {
			return "", fmt.Errorf("reserved OpenTofu module path %q", file.Path)
		}
		contents := file.Contents
		if strings.HasSuffix(clean, ".tf") || strings.HasSuffix(clean, ".tf.json") {
			rendered, err := renderSingleTemplate(channel.Manifest{Path: file.Path, Contents: contents}, cluster, nil, values, adapter, nil)
			if err != nil {
				return "", fmt.Errorf("render OpenTofu file %s: %w", file.Path, err)
			}
			contents = []byte(rendered)
		}
		name := filepath.Join(dir, clean)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return "", err
		}
		if err := os.WriteFile(name, contents, 0600); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(vars)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "clm.auto.tfvars.json"), data, 0600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "clm-backend.tf"), []byte("terraform {\n  backend \"s3\" {}\n}\n"), 0600); err != nil {
		return "", err
	}
	// A stale channel without this input would otherwise ignore the generated
	// tfvars and silently keep using its fixed pools. Make it fail validation.
	if err := os.WriteFile(filepath.Join(dir, "clm-node-pools-contract.tf"), []byte("locals {\n  clm_registry_node_pools = var.node_pools\n}\n"), 0600); err != nil {
		return "", err
	}
	if p.apply.dryRun {
		logger.Info("Dry run: skipping OpenTofu init and apply")
		return "", nil
	}
	if p.tofuStateCredentials == nil {
		return "", fmt.Errorf("initial AWS credentials are required for OpenTofu state")
	}
	key := fmt.Sprintf("clm/nebius/%x/terraform.tfstate", sha256.Sum256([]byte(cluster.ID)))
	run := func(args ...string) ([]byte, error) {
		creds, err := p.tofuStateCredentials.Retrieve(ctx)
		if err != nil {
			return nil, fmt.Errorf("retrieve OpenTofu state credentials: %w", err)
		}
		cmd := exec.CommandContext(ctx, "tofu", args...)
		cmd.Dir = dir
		for _, env := range os.Environ() {
			name, _, _ := strings.Cut(env, "=")
			if strings.HasPrefix(name, "TF_") || strings.HasPrefix(name, "AWS_") || name == "CLM_NEBIUS_CREDENTIALS_FILE" || name == "NEBIUS_IAM_TOKEN" {
				continue
			}
			cmd.Env = append(cmd.Env, env)
		}
		cmd.Env = append(cmd.Env, "TF_IN_AUTOMATION=1", "TF_INPUT=0", "AWS_ACCESS_KEY_ID="+creds.AccessKeyID, "AWS_SECRET_ACCESS_KEY="+creds.SecretAccessKey, "AWS_SESSION_TOKEN="+creds.SessionToken, "CLM_NEBIUS_CREDENTIALS_FILE="+credentialsFile)
		var output []byte
		if args[0] == "apply" {
			output, err = runTofuApply(cmd, logger)
		} else {
			output, err = cmd.CombinedOutput()
		}
		if err != nil {
			// Failed init/apply output is needed in controller logs. It can contain
			// secrets, so log it only on failure and call out the risk explicitly.
			if args[0] == "init" || args[0] == "apply" {
				logger.WithField("tofu_command", args[0]).Errorf("OpenTofu command failed; output may contain sensitive data:\n%s", output)
			}
			if writeErr := os.WriteFile(filepath.Join(dir, "clm-tofu-"+args[0]+".log"), output, 0600); writeErr != nil {
				return nil, fmt.Errorf("tofu %s failed: %w (could not save sensitive diagnostics: %v)", args[0], err, writeErr)
			}
			return nil, fmt.Errorf("tofu %s failed: %w (sensitive diagnostics saved in working directory)", args[0], err)
		}
		return output, nil
	}
	if _, err := run("init", "-input=false", "-no-color", "-lockfile=readonly", "-backend-config=bucket="+bucket, "-backend-config=region="+region, "-backend-config=key="+key, "-backend-config=encrypt=true", "-backend-config=use_lockfile=true"); err != nil {
		keepForRecovery = true
		return "", fmt.Errorf("%w; sensitive OpenTofu working directory retained at %s", err, dir)
	}
	logger.Info("Applying Nebius OpenTofu module")
	// If writing remote state fails, OpenTofu may write its only recovery copy
	// locally. Never delete that directory after a failed apply or output read.
	keepForRecovery = true
	if _, err := run("apply", "-input=false", "-auto-approve", "-no-color", "-lock-timeout=5m"); err != nil {
		return "", fmt.Errorf("%w; sensitive OpenTofu working directory retained for recovery at %s", err, dir)
	}
	output, err := run("output", "-json", "cluster_id")
	if err != nil {
		return "", fmt.Errorf("%w; sensitive OpenTofu working directory retained for recovery at %s", err, dir)
	}
	var id string
	if err := json.Unmarshal(output, &id); err != nil || id == "" {
		return "", fmt.Errorf("OpenTofu cluster_id output must be a non-empty string; sensitive working directory retained for recovery at %s", dir)
	}
	keepForRecovery = false
	return id, nil
}
