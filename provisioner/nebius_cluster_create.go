package provisioner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	tofuPollInterval = 15 * time.Second
	tofuMaxWait      = 45 * time.Minute
)

// ErrClusterCreationFailed is returned when the Terraform resource of the cluster failed.
var ErrClusterCreationFailed = errors.New("cluster creation failed")

// tofuClusterOutputs are the outputs of the cluster module. They become the API endpoint, the CA and the OIDC
// issuer of the cluster, so the rest of CLM works on a cluster that nobody created by hand.
type tofuClusterOutputs struct {
	ClusterID  string
	Endpoint   string
	CA         string
	OIDCIssuer string
}

// tofuClusterCreator creates a cluster with the Terraform resource of tofu-controller on the host cluster.
type tofuClusterCreator struct {
	client hostClient
	config tofuRenderConfig
	// pollInterval and maxWait are fields so tests do not have to wait.
	pollInterval time.Duration
	maxWait      time.Duration
	now          func() time.Time
}

func newTofuClusterCreator(client hostClient, config tofuRenderConfig) *tofuClusterCreator {
	return &tofuClusterCreator{client: client, config: config, pollInterval: tofuPollInterval, maxWait: tofuMaxWait, now: time.Now}
}

// Create applies the module source and the Terraform resource, waits until the cluster exists and returns the
// outputs of the module. A failure of the Terraform resource is returned with its reason and message.
func (c *tofuClusterCreator) Create(ctx context.Context, logger *log.Entry, cluster *api.Cluster) (*tofuClusterOutputs, error) {
	spec, err := parseTofuClusterSpec(cluster)
	if err != nil {
		return nil, err
	}
	if err := c.config.validateNames(spec); err != nil {
		return nil, err
	}

	n := tofuResourceNames(spec)
	if err := c.apply(ctx, c.config.source(spec), c.config.terraform(spec)); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, c.maxWait)
	defer cancel()
	var last string
	for {
		outputs, status, err := c.observe(ctx, spec, n)
		if err != nil {
			return nil, err
		}
		if s := status.String(); s != last {
			logger.Infof("Cluster %s: Terraform resource %s is %s: %s", spec.Alias, n.terraform, s, status.Message)
			last = s
		}
		switch status.Phase {
		case tofuPhaseReady:
			return outputs, nil
		case tofuPhaseFailed:
			return nil, fmt.Errorf("%w: %s: %s", ErrClusterCreationFailed, status.String(), status.Message)
		case tofuPhaseAwaitingApproval:
			return nil, fmt.Errorf("%w: plan of %s awaits approval (provision_approve is %q): %s",
				ErrClusterCreationFailed, n.terraform, tofuApproveManual, status.Message)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for cluster %s (%s: %s): %w", spec.Alias, status.String(), status.Message, ctx.Err())
		case <-time.After(c.pollInterval):
		}
	}
}

func (c *tofuClusterCreator) apply(ctx context.Context, objs ...*unstructured.Unstructured) error {
	for _, obj := range objs {
		if err := c.client.Apply(ctx, obj); err != nil {
			return err
		}
	}
	return nil
}

// observe reads the Terraform resource, its source and the outputs Secret and derives the status.
func (c *tofuClusterCreator) observe(ctx context.Context, spec *tofuClusterSpec, n tofuNames) (*tofuClusterOutputs, tofuStatus, error) {
	ns := c.config.Namespace
	tf, err := c.client.Get(ctx, gvrTerraform, ns, n.terraform)
	if err != nil {
		return nil, tofuStatus{}, fmt.Errorf("get Terraform %s: %w", n.terraform, err)
	}
	src, err := c.client.Get(ctx, gvrOCIRepository, ns, n.source)
	if err != nil {
		return nil, tofuStatus{}, fmt.Errorf("get OCIRepository %s: %w", n.source, err)
	}
	secret, err := c.client.Get(ctx, gvrSecret, ns, n.outputs)
	if err != nil {
		return nil, tofuStatus{}, fmt.Errorf("get outputs Secret %s: %w", n.outputs, err)
	}

	var outputs *tofuClusterOutputs
	if secret != nil {
		outputs = readTofuOutputs(secret)
	}
	status := deriveTofuStatus(tofuStatusInput{
		Terraform:    tf,
		Source:       src,
		OutputsReady: outputs != nil && outputs.Endpoint != "" && outputs.CA != "",
		Approve:      spec.Approve,
		Now:          c.now(),
	})
	return outputs, status, nil
}

// readTofuOutputs reads the outputs of the module from the Secret written by tofu-controller.
func readTofuOutputs(secret *unstructured.Unstructured) *tofuClusterOutputs {
	value := func(key string) string {
		v, _ := secretValue(secret, key)
		return v
	}
	return &tofuClusterOutputs{
		ClusterID:  value(tofuOutputClusterID),
		Endpoint:   value(tofuOutputEndpoint),
		CA:         value(tofuOutputCACertificate),
		OIDCIssuer: value(tofuOutputOIDCIssuer),
	}
}

// secretValue returns the decoded value of a key of a Secret object.
func secretValue(secret *unstructured.Unstructured, key string) (string, bool) {
	if data, ok := secret.Object["data"].(map[string]interface{}); ok {
		if v, ok := data[key].(string); ok {
			decoded, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return "", false
			}
			return strings.TrimSpace(string(decoded)), true
		}
	}
	if data, ok := secret.Object["stringData"].(map[string]interface{}); ok {
		if v, ok := data[key].(string); ok {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

// applyTo fills the cluster from the outputs of the module, so the rest of CLM works on it.
func (o *tofuClusterOutputs) applyTo(cluster *api.Cluster) {
	if o.ClusterID != "" {
		cluster.ID = o.ClusterID
	}
	if o.Endpoint != "" {
		cluster.APIServerURL = o.Endpoint
	}
	if o.OIDCIssuer != "" {
		cluster.OIDCProvider = strings.TrimPrefix(o.OIDCIssuer, "https://")
	}
}
