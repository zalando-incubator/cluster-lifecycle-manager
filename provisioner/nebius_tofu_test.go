package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/channel"
)

func newTofuTestProvisioner(credentialsFile string, options ...NebiusProvisionerOption) *NebiusProvisioner {
	options = append(options, WithNebiusTofuStateCredentials(credentials.NewStaticCredentialsProvider("initial-key", "initial-secret", "initial-token")))
	return NewNebiusProvisioner(nil, "", nil, credentialsFile, false, options...).(*NebiusProvisioner)
}

func TestNebiusTofuRunsWithIsolatedStateAndCredentials(t *testing.T) {
	dir := t.TempDir()
	module := filepath.Join(dir, "cluster/nebius/tofu")
	require.NoError(t, os.MkdirAll(module, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(module, "main.tf"), []byte(`name = "{{ .Cluster.Alias }}"`), 0600))
	creds := filepath.Join(dir, "credentials.json")
	require.NoError(t, os.WriteFile(creds, []byte("{}"), 0600))
	logFile := filepath.Join(dir, "commands")
	varsFile := filepath.Join(dir, "generated-vars.json")
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	script := `#!/bin/sh
set -eu
test "$CLM_NEBIUS_CREDENTIALS_FILE" = "$TEST_CREDS"
test "$AWS_ACCESS_KEY_ID" = "initial-key"
test "$AWS_SECRET_ACCESS_KEY" = "initial-secret"
test "$AWS_SESSION_TOKEN" = "initial-token"
test "${AWS_PROFILE-unset}" = unset
test "${TF_CLI_ARGS_apply-unset}" = unset
test -f clm-backend.tf
grep -q 'my-cluster' main.tf
grep -q 'project-1' clm.auto.tfvars.json
cp clm.auto.tfvars.json "$TEST_VARS_FILE"
echo "$*" >> "$TEST_LOG"
if [ "$1" = output ]; then echo '"mk8scluster-created"'; fi
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tofu"), []byte(script), 0700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TEST_LOG", logFile)
	t.Setenv("TEST_VARS_FILE", varsFile)
	t.Setenv("TEST_CREDS", creds)
	t.Setenv("TF_CLI_ARGS_apply", "-lock=false")
	t.Setenv("AWS_PROFILE", "must-not-leak")
	config, err := channel.NewSimpleConfig("main", dir, false)
	require.NoError(t, err)
	p := newTofuTestProvisioner(creds)
	retrievals := 0
	p.tofuStateCredentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		retrievals++
		return aws.Credentials{AccessKeyID: "initial-key", SecretAccessKey: "initial-secret", SessionToken: "initial-token"}, nil
	})
	cluster := &api.Cluster{ID: "registry-id", Alias: "my-cluster", NodePools: []*api.NodePool{testNebiusCPUPool(), testNebiusGPUPool()}, ConfigItems: map[string]string{
		"nebius_tofu_state_bucket": "state-bucket", "nebius_tofu_state_region": "eu-central-1", "nebius_project_id": "project-1", "nebius_public_endpoint_allowed_cidrs": "192.0.2.0/24, 2001:db8::/32",
	}}
	adapter := &awsAdapter{config: aws.Config{Credentials: credentials.NewStaticCredentialsProvider("assumed-key", "assumed-secret", "assumed-token")}}
	id, err := p.provisionTofu(context.Background(), log.NewEntry(log.New()), adapter, cluster, config, nil)
	require.NoError(t, err)
	require.Equal(t, "mk8scluster-created", id)
	require.Equal(t, 3, retrievals)
	varsBytes, err := os.ReadFile(varsFile)
	require.NoError(t, err)
	var vars struct {
		ClusterName  string                        `json:"cluster_name"`
		ProjectID    string                        `json:"project_id"`
		AllowedCIDRs []string                      `json:"public_endpoint_allowed_cidrs"`
		NodePools    map[string]nebiusTofuNodePool `json:"node_pools"`
	}
	require.NoError(t, json.Unmarshal(varsBytes, &vars))
	require.Equal(t, "my-cluster", vars.ClusterName)
	require.Equal(t, "project-1", vars.ProjectID)
	require.Equal(t, []string{"192.0.2.0/24", "2001:db8::/32"}, vars.AllowedCIDRs)
	require.Equal(t, nebiusTofuNodePool{Kind: "cpu", Platform: "cpu-d3", Preset: "4vcpu-16gb", MinSize: 1, MaxSize: 3, DiskSizeGiB: 128}, vars.NodePools["cpu-1"])
	require.Equal(t, nebiusTofuNodePool{Kind: "gpu", Platform: "gpu-h200-sxm", Preset: "1gpu-16vcpu-200gb", MinSize: 0, MaxSize: 2, DiskSizeGiB: 256, GPUDRA: false, GPUDriversPreset: aws.String("cuda13.0")}, vars.NodePools["gpu-1"])
	require.NotContains(t, string(varsBytes), "pool-secret")
	commands, err := os.ReadFile(logFile)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(commands)), "\n")
	require.Len(t, lines, 3)
	require.Contains(t, lines[0], "-backend-config=use_lockfile=true")
	require.Contains(t, lines[0], "-backend-config=bucket=state-bucket")
	require.Contains(t, lines[0], "-lockfile=readonly")
	require.Contains(t, lines[1], "apply -input=false -auto-approve")
	require.Equal(t, "output -json cluster_id", lines[2])
}

func TestNebiusTofuRequiresInitialCredentials(t *testing.T) {
	for _, tc := range []struct {
		name      string
		provider  aws.CredentialsProvider
		wantError string
	}{
		{name: "missing", wantError: "initial AWS credentials are required for OpenTofu state"},
		{name: "retrieval failure", provider: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, errors.New("initial credentials unavailable")
		}), wantError: "retrieve OpenTofu state credentials: initial credentials unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			module := filepath.Join(dir, "cluster/nebius/tofu")
			require.NoError(t, os.MkdirAll(module, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(module, "main.tf"), []byte("# module"), 0600))
			creds := filepath.Join(dir, "credentials.json")
			require.NoError(t, os.WriteFile(creds, []byte("{}"), 0600))
			config, err := channel.NewSimpleConfig("main", dir, false)
			require.NoError(t, err)
			p := NewNebiusProvisioner(nil, "", nil, creds, false, WithNebiusTofuStateCredentials(tc.provider)).(*NebiusProvisioner)
			cluster := &api.Cluster{ID: "registry-id", Alias: "test", ConfigItems: map[string]string{"nebius_tofu_state_bucket": "bucket", "nebius_tofu_state_region": "region", "nebius_allow_empty_node_pools": "true"}}
			adapter := &awsAdapter{config: aws.Config{Credentials: credentials.NewStaticCredentialsProvider("assumed-key", "assumed-secret", "assumed-token")}}
			_, err = p.provisionTofu(context.Background(), log.NewEntry(log.New()), adapter, cluster, config, nil)
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

func TestNebiusTofuStateBucketSelection(t *testing.T) {
	for _, tc := range []struct {
		name, flagBucket, channelBucket, configBucket, region, wantBucket, wantError string
		setConfigBucket                                                              bool
	}{
		{name: "flag only", flagBucket: "flag-bucket", region: "eu-central-1", wantBucket: "flag-bucket"},
		{name: "cluster overrides flag", flagBucket: "flag-bucket", configBucket: "cluster-bucket", setConfigBucket: true, region: "eu-central-1", wantBucket: "cluster-bucket"},
		{name: "cluster only", configBucket: "cluster-bucket", setConfigBucket: true, region: "eu-central-1", wantBucket: "cluster-bucket"},
		{name: "channel default overrides flag", flagBucket: "flag-bucket", channelBucket: "channel-bucket", region: "eu-central-1", wantBucket: "channel-bucket"},
		{name: "cluster overrides channel default", flagBucket: "flag-bucket", channelBucket: "channel-bucket", configBucket: "cluster-bucket", setConfigBucket: true, region: "eu-central-1", wantBucket: "cluster-bucket"},
		{name: "missing bucket", region: "eu-central-1", wantError: "--tofu-state-bucket or nebius_tofu_state_bucket"},
		{name: "empty cluster override does not fall back", flagBucket: "flag-bucket", setConfigBucket: true, region: "eu-central-1", wantError: "nebius_tofu_state_bucket config item must not be empty"},
		{name: "missing region", flagBucket: "flag-bucket", wantError: "nebius_tofu_state_region is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			module := filepath.Join(dir, "cluster/nebius/tofu")
			require.NoError(t, os.MkdirAll(module, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(module, "main.tf"), []byte("# module"), 0600))
			if tc.channelBucket != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "cluster/config-defaults.yaml"), []byte("nebius_tofu_state_bucket: "+tc.channelBucket+"\n"), 0600))
			}
			creds := filepath.Join(dir, "credentials.json")
			require.NoError(t, os.WriteFile(creds, []byte("{}"), 0600))
			bin := filepath.Join(dir, "bin")
			require.NoError(t, os.Mkdir(bin, 0700))
			script := `#!/bin/sh
if [ "$1" = init ]; then printf '%s\n' "$@" > "$TEST_TOFU_ARGS"; fi
if [ "$1" = output ]; then echo '"mk8scluster-created"'; fi
`
			require.NoError(t, os.WriteFile(filepath.Join(bin, "tofu"), []byte(script), 0700))
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			argsFile := filepath.Join(dir, "init-args")
			t.Setenv("TEST_TOFU_ARGS", argsFile)
			config, err := channel.NewSimpleConfig("main", dir, false)
			require.NoError(t, err)
			p := newTofuTestProvisioner(creds, WithNebiusTofuStateBucket(tc.flagBucket))
			items := map[string]string{"nebius_tofu_state_region": tc.region, "nebius_allow_empty_node_pools": "true"}
			if tc.setConfigBucket {
				items["nebius_tofu_state_bucket"] = tc.configBucket
			}
			cluster := &api.Cluster{ID: "registry-id", Alias: "test", ConfigItems: items}
			require.NoError(t, p.apply.prepareConfig(context.Background(), cluster, config, nil, nil))
			before := make(map[string]string, len(cluster.ConfigItems))
			for key, value := range cluster.ConfigItems {
				before[key] = value
			}
			adapter := &awsAdapter{config: aws.Config{Credentials: credentials.NewStaticCredentialsProvider("key", "secret", "token")}}
			id, err := p.provisionTofu(context.Background(), log.NewEntry(log.New()), adapter, cluster, config, nil)
			require.Equal(t, before, cluster.ConfigItems)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				_, statErr := os.Stat(argsFile)
				require.True(t, os.IsNotExist(statErr))
				return
			}
			require.NoError(t, err)
			require.Equal(t, "mk8scluster-created", id)
			args, err := os.ReadFile(argsFile)
			require.NoError(t, err)
			require.Contains(t, strings.Split(string(args), "\n"), "-backend-config=bucket="+tc.wantBucket)
			require.Contains(t, strings.Split(string(args), "\n"), "-backend-config=region=eu-central-1")
		})
	}
}

func TestNebiusTofuGeneratedBackendInitializes(t *testing.T) {
	tofu, err := exec.LookPath("tofu")
	if err != nil {
		t.Skip("OpenTofu is not installed")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	module := filepath.Join(dir, "cluster/nebius/tofu")
	require.NoError(t, os.MkdirAll(module, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(module, "main.tf"), []byte("variable \"cluster_name\" { type = string }\nvariable \"node_pools\" { type = any }\n"), 0600))
	creds := filepath.Join(dir, "credentials.json")
	require.NoError(t, os.WriteFile(creds, []byte("{}"), 0600))
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	// Parse and initialize the actual generated backend without contacting S3
	// or installing providers. No real apply or cloud calls are made.
	script := `#!/bin/sh
if [ "$1" = init ]; then
  "$REAL_TOFU" init -backend=false -get=false -input=false -no-color || exit $?
  exec "$REAL_TOFU" validate -no-color
fi
if [ "$1" = output ]; then echo '"mk8scluster-created"'; fi
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tofu"), []byte(script), 0700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("REAL_TOFU", tofu)
	config, err := channel.NewSimpleConfig("main", dir, false)
	require.NoError(t, err)
	p := newTofuTestProvisioner(creds)
	cluster := &api.Cluster{ID: "registry-id", Alias: "test", ConfigItems: map[string]string{"nebius_tofu_state_bucket": "bucket", "nebius_tofu_state_region": "region", "nebius_allow_empty_node_pools": "true"}}
	adapter := &awsAdapter{config: aws.Config{Credentials: credentials.NewStaticCredentialsProvider("key", "secret", "token")}}
	id, err := p.provisionTofu(context.Background(), log.NewEntry(log.New()), adapter, cluster, config, nil)
	if err != nil {
		logs, _ := filepath.Glob(filepath.Join(dir, "clm-nebius-tofu-*", "clm-tofu-init.log"))
		if len(logs) > 0 {
			contents, _ := os.ReadFile(logs[0])
			t.Log(string(contents))
		}
	}
	require.NoError(t, err)
	require.Equal(t, "mk8scluster-created", id)
}

func TestNebiusTofuInvalidNodePoolStopsBeforeInitialization(t *testing.T) {
	credentialsFile := filepath.Join(t.TempDir(), "credentials.json")
	require.NoError(t, os.WriteFile(credentialsFile, []byte("{}"), 0600))
	p := NewNebiusProvisioner(nil, "", nil, credentialsFile, false).(*NebiusProvisioner)
	pool := testNebiusCPUPool()
	pool.InstanceTypes = nil
	cluster := &api.Cluster{Alias: "test", NodePools: []*api.NodePool{pool}, ConfigItems: map[string]string{
		"nebius_tofu_state_bucket": "bucket", "nebius_tofu_state_region": "region",
	}}
	// A nil config and adapter also ensure validation does not start OpenTofu.
	_, err := p.provisionTofu(context.Background(), log.NewEntry(log.New()), nil, cluster, nil, nil)
	require.ErrorContains(t, err, "exactly one nonempty preset")
}

func TestNebiusTofuInvalidCIDRStopsBeforeInitialization(t *testing.T) {
	credentialsFile := filepath.Join(t.TempDir(), "credentials.json")
	require.NoError(t, os.WriteFile(credentialsFile, []byte("{}"), 0600))
	p := NewNebiusProvisioner(nil, "", nil, credentialsFile, false).(*NebiusProvisioner)
	cluster := &api.Cluster{Alias: "test", NodePools: []*api.NodePool{testNebiusCPUPool()}, ConfigItems: map[string]string{
		"nebius_tofu_state_bucket": "bucket", "nebius_tofu_state_region": "region", "nebius_public_endpoint_allowed_cidrs": "not-a-cidr",
	}}
	_, err := p.provisionTofu(context.Background(), log.NewEntry(log.New()), nil, cluster, nil, nil)
	require.ErrorContains(t, err, "nebius_public_endpoint_allowed_cidrs")
}

func TestNebiusTofuChannelDefaultConfigItems(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "cluster"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cluster/config-defaults.yaml"), []byte("nebius_project_id: channel-project\n"), 0600))
	config, err := channel.NewSimpleConfig("main", dir, false)
	require.NoError(t, err)
	p := NewNebiusProvisioner(nil, "", nil, "", false).(*NebiusProvisioner)
	cluster := &api.Cluster{Alias: "test", NodePools: []*api.NodePool{testNebiusCPUPool()}, ConfigItems: map[string]string{
		"nebius_tofu_variables": "not JSON",
	}}
	require.NoError(t, p.apply.prepareConfig(context.Background(), cluster, config, nil, nil))
	vars, err := nebiusTofuVariables(cluster)
	require.NoError(t, err)
	require.Equal(t, "channel-project", vars["project_id"])
}

func TestNebiusTofuRejectsChannelWithoutNodePoolsInput(t *testing.T) {
	tofu, err := exec.LookPath("tofu")
	if err != nil {
		t.Skip("OpenTofu is not installed")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	module := filepath.Join(dir, "cluster/nebius/tofu")
	require.NoError(t, os.MkdirAll(module, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(module, "main.tf"), []byte("variable \"cluster_name\" { type = string }\n"), 0600))
	creds := filepath.Join(dir, "credentials.json")
	require.NoError(t, os.WriteFile(creds, []byte("{}"), 0600))
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	script := `#!/bin/sh
if [ "$1" = init ]; then
  "$REAL_TOFU" init -backend=false -get=false -input=false -no-color || exit $?
  exec "$REAL_TOFU" validate -no-color
fi
exit 99
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tofu"), []byte(script), 0700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("REAL_TOFU", tofu)
	config, err := channel.NewSimpleConfig("main", dir, false)
	require.NoError(t, err)
	p := newTofuTestProvisioner(creds)
	cluster := &api.Cluster{ID: "registry-id", Alias: "test", ConfigItems: map[string]string{"nebius_tofu_state_bucket": "bucket", "nebius_tofu_state_region": "region", "nebius_allow_empty_node_pools": "true"}}
	adapter := &awsAdapter{config: aws.Config{Credentials: credentials.NewStaticCredentialsProvider("key", "secret", "token")}}
	_, err = p.provisionTofu(context.Background(), log.NewEntry(log.New()), adapter, cluster, config, nil)
	require.ErrorContains(t, err, "tofu init failed")
	logs, err := filepath.Glob(filepath.Join(dir, "clm-nebius-tofu-*", "clm-tofu-init.log"))
	require.NoError(t, err)
	require.Len(t, logs, 1)
	contents, err := os.ReadFile(logs[0])
	require.NoError(t, err)
	require.Contains(t, string(contents), "var.node_pools")
	require.Contains(t, string(contents), "undeclared input variable")
}

func TestNebiusTofuLogsFailedCommands(t *testing.T) {
	for _, tc := range []struct {
		name, failCommand string
		wantOutputLogged  bool
	}{
		{name: "init failure", failCommand: "init", wantOutputLogged: true},
		{name: "apply failure", failCommand: "apply", wantOutputLogged: true},
		{name: "output failure", failCommand: "output"},
		{name: "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			module := filepath.Join(dir, "cluster/nebius/tofu")
			require.NoError(t, os.MkdirAll(module, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(module, "main.tf"), []byte("# module"), 0600))
			creds := filepath.Join(dir, "credentials.json")
			require.NoError(t, os.WriteFile(creds, []byte("{}"), 0600))
			bin := filepath.Join(dir, "bin")
			require.NoError(t, os.Mkdir(bin, 0700))
			script := `#!/bin/sh
if [ "$1" = "$FAIL_TOFU_COMMAND" ]; then
  echo "failure-stdout-$1"
  echo "failure-stderr-$1" >&2
  exit 1
fi
if [ "$1" = output ]; then
  echo '"mk8scluster-created"'
else
  echo "success-output-$1"
fi
`
			require.NoError(t, os.WriteFile(filepath.Join(bin, "tofu"), []byte(script), 0700))
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			t.Setenv("FAIL_TOFU_COMMAND", tc.failCommand)
			config, err := channel.NewSimpleConfig("main", dir, false)
			require.NoError(t, err)
			p := newTofuTestProvisioner(creds)
			cluster := &api.Cluster{ID: "registry-id", Alias: "test", ConfigItems: map[string]string{"nebius_tofu_state_bucket": "bucket", "nebius_tofu_state_region": "region", "nebius_allow_empty_node_pools": "true"}}
			adapter := &awsAdapter{config: aws.Config{Credentials: credentials.NewStaticCredentialsProvider("key", "secret", "token")}}
			var logs bytes.Buffer
			logger := log.New()
			logger.SetOutput(&logs)
			id, err := p.provisionTofu(context.Background(), log.NewEntry(logger).WithField("cluster", "test-cluster"), adapter, cluster, config, nil)
			require.NotContains(t, logs.String(), "success-output-")
			if tc.failCommand == "" {
				require.NoError(t, err)
				require.Equal(t, "mk8scluster-created", id)
				return
			}
			require.ErrorContains(t, err, "tofu "+tc.failCommand+" failed")
			if tc.wantOutputLogged {
				require.Contains(t, logs.String(), "failure-stdout-"+tc.failCommand)
				require.Contains(t, logs.String(), "failure-stderr-"+tc.failCommand)
				require.Contains(t, logs.String(), "sensitive")
				require.Contains(t, logs.String(), "test-cluster")
			} else {
				require.NotContains(t, logs.String(), "failure-stdout-")
				require.NotContains(t, logs.String(), "failure-stderr-")
			}
			files, err := filepath.Glob(filepath.Join(dir, "clm-nebius-tofu-*", "clm-tofu-"+tc.failCommand+".log"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			contents, err := os.ReadFile(files[0])
			require.NoError(t, err)
			require.Contains(t, string(contents), "failure-stdout-"+tc.failCommand)
			require.Contains(t, string(contents), "failure-stderr-"+tc.failCommand)
			info, err := os.Stat(files[0])
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0600), info.Mode().Perm())
		})
	}
}

func TestNebiusTofuFailureStopsCloudFormationAndKubernetes(t *testing.T) {
	var events []string
	cf := &nebiusCFStub{events: &events, stackStatus: "CREATE_COMPLETE"}
	p := newTestNebiusProvisioner()
	p.setupAWSAdapter = func(context.Context, *log.Entry, *api.Cluster) (*awsAdapter, error) {
		return &awsAdapter{cloudformationClient: cf, logger: log.NewEntry(log.New())}, nil
	}
	failure := errors.New("tofu failed")
	p.runTofu = func(context.Context, *log.Entry, *awsAdapter, *api.Cluster, channel.Config, map[string]any) (string, error) {
		return "", failure
	}
	p.apply.newClient = func(context.Context, *api.Cluster) (kubernetesApplyClient, error) {
		t.Fatal("Kubernetes client created after tofu failure")
		return nil, nil
	}
	cluster := &api.Cluster{Provider: api.ZalandoNebiusProvider, ID: "registry-id", LocalID: "local", Region: "eu-central-1", InfrastructureAccount: "aws:123456789012", ConfigItems: map[string]string{"nebius_tofu_enabled": "true"}}
	err := p.Provision(context.Background(), log.NewEntry(log.New()), cluster, applyTestConfig(t))
	require.ErrorIs(t, err, failure)
	require.Empty(t, events)
	require.Zero(t, cf.describeCalls)
	require.Equal(t, "registry-id", cluster.ID)
}

func TestNebiusTofuRetainsRecoveryStateOnApplyFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	module := filepath.Join(dir, "cluster/nebius/tofu")
	require.NoError(t, os.MkdirAll(module, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(module, "main.tf"), []byte("# module"), 0600))
	creds := filepath.Join(dir, "credentials.json")
	require.NoError(t, os.WriteFile(creds, []byte("{}"), 0600))
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	script := "#!/bin/sh\nif [ \"$1\" = apply ]; then echo recovery > errored.tfstate; exit 1; fi\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tofu"), []byte(script), 0700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	config, err := channel.NewSimpleConfig("main", dir, false)
	require.NoError(t, err)
	p := newTofuTestProvisioner(creds)
	cluster := &api.Cluster{ID: "registry-id", Alias: "test", ConfigItems: map[string]string{"nebius_tofu_state_bucket": "bucket", "nebius_tofu_state_region": "region", "nebius_allow_empty_node_pools": "true"}}
	adapter := &awsAdapter{config: aws.Config{Credentials: credentials.NewStaticCredentialsProvider("key", "secret", "token")}}
	_, provisionErr := p.provisionTofu(context.Background(), log.NewEntry(log.New()), adapter, cluster, config, nil)
	require.ErrorContains(t, provisionErr, "retained for recovery")
	files, err := filepath.Glob(filepath.Join(dir, "clm-nebius-tofu-*", "errored.tfstate"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.ErrorContains(t, provisionErr, filepath.Dir(files[0]))
	contents, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.Equal(t, "recovery\n", string(contents))
}

func TestNebiusTofuBeforeCloudFormationAndKubernetes(t *testing.T) {
	var events []string
	cf := &nebiusCFStub{events: &events, stackStatus: "CREATE_COMPLETE", stackOutputs: []cftypes.Output{{OutputKey: aws.String("Name"), OutputValue: aws.String("from-stack")}}}
	p := newTestNebiusProvisioner()
	p.setupAWSAdapter = func(context.Context, *log.Entry, *api.Cluster) (*awsAdapter, error) {
		return &awsAdapter{cloudformationClient: cf, logger: log.NewEntry(log.New())}, nil
	}
	p.runTofu = func(_ context.Context, _ *log.Entry, _ *awsAdapter, got *api.Cluster, _ channel.Config, values map[string]any) (string, error) {
		require.Equal(t, "registry-id", got.ID)
		require.NotContains(t, values, clusterStackOutputKey)
		require.NotContains(t, values, "NebiusClusterID")
		events = append(events, "tofu")
		return "mk8scluster-created", nil
	}
	p.apply.newClient = func(_ context.Context, cluster *api.Cluster) (kubernetesApplyClient, error) {
		require.Equal(t, "mk8scluster-created", cluster.ID)
		events = append(events, "client")
		return &recordingClient{&recordingApplier{events: &events}, &recordingDeleter{events: &events}}, nil
	}
	cluster := &api.Cluster{Provider: api.ZalandoNebiusProvider, ID: "registry-id", LocalID: "local", Region: "eu-central-1", InfrastructureAccount: "aws:123456789012", ConfigItems: map[string]string{"nebius_tofu_enabled": "true"}}
	config := nebiusTofuProvisionConfig(t)
	require.NoError(t, p.Provision(context.Background(), log.NewEntry(log.New()), cluster, config))
	require.Equal(t, "registry-id", cluster.ID)
	require.Equal(t, []string{"tofu", "stack", "client", "apply:mk8scluster-created-from-stack-registry-id"}, events)
	require.Contains(t, aws.ToString(cf.created.TemplateBody), "issuer/mk8scluster-created")
	require.Contains(t, aws.ToString(cf.created.TemplateBody), "registry:registry-id")
}

func nebiusTofuProvisionConfig(t *testing.T) *channel.SimpleConfig {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"cluster/cluster.yaml":               "AWSTemplateFormatVersion: '2010-09-09'\nDescription: 'issuer/{{ .Values.NebiusClusterID }} registry:{{ .Cluster.ID }}'\nResources: {}\n",
		"cluster/manifests/test/config.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: '{{ .Values.NebiusClusterID }}-{{ .Values.ClusterStackOutputs.Name }}-{{ .Cluster.ID }}'\n  namespace: default\n",
	}
	for name, contents := range files {
		file := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
		require.NoError(t, os.WriteFile(file, []byte(contents), 0600))
	}
	config, err := channel.NewSimpleConfig("test", dir, false)
	require.NoError(t, err)
	return config
}

func TestNebiusTofuEmptyIDStopsCloudFormation(t *testing.T) {
	var events []string
	cf := &nebiusCFStub{events: &events, stackStatus: "CREATE_COMPLETE"}
	p := newTestNebiusProvisioner()
	p.setupAWSAdapter = func(context.Context, *log.Entry, *api.Cluster) (*awsAdapter, error) {
		return &awsAdapter{cloudformationClient: cf, logger: log.NewEntry(log.New())}, nil
	}
	p.runTofu = func(context.Context, *log.Entry, *awsAdapter, *api.Cluster, channel.Config, map[string]any) (string, error) {
		return "", nil
	}
	cluster := &api.Cluster{Provider: api.ZalandoNebiusProvider, ID: "registry-id", LocalID: "local", Region: "eu-central-1", InfrastructureAccount: "aws:123456789012", ConfigItems: map[string]string{"nebius_tofu_enabled": "true"}}
	err := p.Provision(context.Background(), log.NewEntry(log.New()), cluster, nebiusTofuProvisionConfig(t))
	require.ErrorContains(t, err, "empty cluster_id")
	require.Empty(t, events)
}

func TestNebiusTofuCloudFormationFailureStopsKubernetes(t *testing.T) {
	var events []string
	failure := errors.New("cloudformation failed")
	cf := &nebiusCFStub{events: &events, createErr: failure}
	p := newTestNebiusProvisioner()
	p.setupAWSAdapter = func(context.Context, *log.Entry, *api.Cluster) (*awsAdapter, error) {
		return &awsAdapter{cloudformationClient: cf, logger: log.NewEntry(log.New())}, nil
	}
	p.runTofu = func(context.Context, *log.Entry, *awsAdapter, *api.Cluster, channel.Config, map[string]any) (string, error) {
		events = append(events, "tofu")
		return "mk8scluster-created", nil
	}
	p.apply.newClient = func(context.Context, *api.Cluster) (kubernetesApplyClient, error) {
		t.Fatal("created Kubernetes client after CloudFormation failure")
		return nil, nil
	}
	cluster := &api.Cluster{Provider: api.ZalandoNebiusProvider, ID: "registry-id", LocalID: "local", Region: "eu-central-1", InfrastructureAccount: "aws:123456789012", ConfigItems: map[string]string{"nebius_tofu_enabled": "true"}}
	err := p.Provision(context.Background(), log.NewEntry(log.New()), cluster, nebiusTofuProvisionConfig(t))
	require.ErrorIs(t, err, failure)
	require.Equal(t, []string{"tofu", "stack"}, events)
	require.Equal(t, "registry-id", cluster.ID)
}

func TestNebiusTofuDryRunUsesPlaceholder(t *testing.T) {
	var events []string
	cf := &nebiusCFStub{events: &events, stackStatus: "CREATE_COMPLETE"}
	p := newTestNebiusProvisioner()
	p.apply.dryRun = true
	p.setupAWSAdapter = func(context.Context, *log.Entry, *api.Cluster) (*awsAdapter, error) {
		return &awsAdapter{cloudformationClient: cf, logger: log.NewEntry(log.New())}, nil
	}
	p.runTofu = func(context.Context, *log.Entry, *awsAdapter, *api.Cluster, channel.Config, map[string]any) (string, error) {
		events = append(events, "tofu-dry-run")
		return "", nil
	}
	p.apply.newClient = func(context.Context, *api.Cluster) (kubernetesApplyClient, error) {
		t.Fatal("created Kubernetes client in dry run")
		return nil, nil
	}
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "cluster/manifests/test"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cluster/cluster.yaml"), []byte("Description: '{{ .Values.NebiusClusterID }}'\nResources: {}\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cluster/manifests/test/config.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: '{{ .Values.NebiusClusterID }}'\n"), 0600))
	config, err := channel.NewSimpleConfig("test", dir, false)
	require.NoError(t, err)
	cluster := &api.Cluster{Provider: api.ZalandoNebiusProvider, ID: "registry-id", LocalID: "local", Region: "eu-central-1", InfrastructureAccount: "aws:123456789012", ConfigItems: map[string]string{"nebius_tofu_enabled": "true"}}
	require.NoError(t, p.Provision(context.Background(), log.NewEntry(log.New()), cluster, config))
	require.Equal(t, []string{"tofu-dry-run"}, events)
	require.Zero(t, cf.describeCalls)
}
