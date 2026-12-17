package provisioner

import (
	"context"
	"encoding/base64"
	"fmt"
	"sync"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/config"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type fakeHost struct {
	mu      sync.Mutex
	objects map[string]*unstructured.Unstructured
	applied []string
	// onApply runs after an object was stored, to simulate the controllers.
	onApply  func(h *fakeHost, obj *unstructured.Unstructured)
	applyErr error
}

func newFakeHost() *fakeHost { return &fakeHost{objects: map[string]*unstructured.Unstructured{}} }

func key(gvr schema.GroupVersionResource, ns, name string) string {
	return gvr.Resource + "/" + ns + "/" + name
}

func (h *fakeHost) Get(_ context.Context, gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.objects[key(gvr, ns, name)], nil
}

func (h *fakeHost) Apply(_ context.Context, gvr schema.GroupVersionResource, obj *unstructured.Unstructured) error {
	if h.applyErr != nil {
		return h.applyErr
	}
	h.mu.Lock()
	k := key(gvr, obj.GetNamespace(), obj.GetName())
	// Server-side apply keeps the status the controllers wrote.
	if live, ok := h.objects[k]; ok {
		if st, found := live.Object["status"]; found {
			obj = obj.DeepCopy()
			obj.Object["status"] = st
		}
	}
	h.objects[k] = obj
	h.applied = append(h.applied, obj.GetKind()+"/"+obj.GetName())
	cb := h.onApply
	h.mu.Unlock()
	if cb != nil {
		cb(h, obj)
	}
	return nil
}

func (h *fakeHost) set(gvr schema.GroupVersionResource, obj *unstructured.Unstructured) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.objects[key(gvr, obj.GetNamespace(), obj.GetName())] = obj
}

func conditions(conds ...[4]string) map[string]interface{} {
	items := make([]interface{}, 0, len(conds))
	for _, c := range conds {
		items = append(items, map[string]interface{}{"type": c[0], "status": c[1], "reason": c[2], "message": c[3]})
	}
	return map[string]interface{}{"conditions": items}
}

func outputsSecret(ns, name string, kv map[string]string) *unstructured.Unstructured {
	data := map[string]interface{}{}
	for k, v := range kv {
		data[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": name, "namespace": ns},
		"data":     data,
	}}
}

func testRenderConfig() tofuRenderer {
	return tofuRenderer{config.NebiusClusterCreation{
		Namespace:            "flux-system",
		Name:                 "clm",
		RunnerServiceAccount: "tofu-runner",
		CredentialsSecret:    "nebius-service-account",
		CredentialsEnv:       "NEBIUS_CREDENTIALS_FILE",
		CredentialsMountPath: "/var/run/secrets/nebius",
		CredentialsFile:      "credentials.json",
		RunnerPodApplication: "kubernetes",
	}}
}

func testCluster() *api.Cluster {
	return &api.Cluster{
		Alias:    "nebius-test",
		Provider: api.ZalandoNebiusProvider,
		ConfigItems: map[string]string{
			ConfigItemClusterCreation:     ClusterCreationTofuController,
			ConfigItemProvisionModuleRepo: "oci://registry.example/mk8s-cluster",
			ConfigItemProvisionModuleRef:  "1.2.3",
			ConfigItemProvisionVars:       "name: nebius-test\nkubernetes_version: \"1.34\"\nnode_count: 2\n",
		},
	}
}

func newTestCreator(h hostClient) *tofuClusterCreator {
	c := newTofuClusterCreator(h, testRenderConfig())
	c.pollInterval = time.Millisecond
	c.maxWait = 2 * time.Second
	return c
}

func TestTofuClusterCreationEnabled(t *testing.T) {
	cluster := testCluster()
	require.True(t, tofuClusterCreationEnabled(cluster))
	delete(cluster.ConfigItems, ConfigItemClusterCreation)
	require.False(t, tofuClusterCreationEnabled(cluster))
}

func TestParseTofuClusterSpec(t *testing.T) {
	t.Run("defaults and typed variables", func(t *testing.T) {
		spec, err := parseTofuClusterSpec(testCluster())
		require.NoError(t, err)
		require.Equal(t, ".", spec.ModulePath)
		require.Equal(t, tofuApproveAuto, spec.Approve)
		vars := spec.terraformVars()
		require.Len(t, vars, 3)
		// sorted by name, and the numeric value keeps its type
		require.Equal(t, "kubernetes_version", vars[0].(map[string]interface{})["name"])
		require.Equal(t, "name", vars[1].(map[string]interface{})["name"])
		require.EqualValues(t, 2, vars[2].(map[string]interface{})["value"])
	})

	t.Run("all problems in one error", func(t *testing.T) {
		cluster := testCluster()
		delete(cluster.ConfigItems, ConfigItemProvisionModuleRepo)
		delete(cluster.ConfigItems, ConfigItemProvisionModuleRef)
		cluster.ConfigItems[ConfigItemProvisionApprove] = "sometimes"
		cluster.ConfigItems[ConfigItemProvisionVars] = "- not\n- a map\n"
		_, err := parseTofuClusterSpec(cluster)
		require.Error(t, err)
		for _, want := range []string{ConfigItemProvisionModuleRepo, ConfigItemProvisionModuleRef, ConfigItemProvisionApprove, "must be a YAML map"} {
			require.Contains(t, err.Error(), want)
		}
	})

	t.Run("invalid variable name", func(t *testing.T) {
		cluster := testCluster()
		cluster.ConfigItems[ConfigItemProvisionVars] = "\"bad name\": 1\n"
		_, err := parseTofuClusterSpec(cluster)
		require.ErrorContains(t, err, "not a valid variable name")
	})

	t.Run("encrypted module variable is refused", func(t *testing.T) {
		cluster := testCluster()
		cluster.ConfigItems[ConfigItemProvisionVars] = "token: aws:kms:AQICAH...\n"
		_, err := parseTofuClusterSpec(cluster)
		require.ErrorContains(t, err, "encrypted")
	})

	t.Run("other encrypted config items of the cluster are fine", func(t *testing.T) {
		cluster := testCluster()
		cluster.ConfigItems["some_secret"] = "aws:kms:AQICAH..."
		_, err := parseTofuClusterSpec(cluster)
		require.NoError(t, err)
	})

	t.Run("empty and null variables are an empty map", func(t *testing.T) {
		for _, in := range []string{"", "null", "  \n"} {
			cluster := testCluster()
			cluster.ConfigItems[ConfigItemProvisionVars] = in
			spec, err := parseTofuClusterSpec(cluster)
			require.NoError(t, err, in)
			require.Empty(t, spec.terraformVars())
		}
	})
}

func TestRenderTerraform(t *testing.T) {
	spec, err := parseTofuClusterSpec(testCluster())
	require.NoError(t, err)
	cfg := testRenderConfig()

	tf := cfg.terraform(spec)
	s := tf.Object["spec"].(map[string]interface{})
	require.Equal(t, "cluster-nebius-test", tf.GetName())
	require.Equal(t, false, s["destroyResourcesOnDeletion"], "deleting the resource must never destroy the cluster")
	require.Equal(t, "auto", s["approvePlan"])
	require.Equal(t, map[string]interface{}{"kind": "OCIRepository", "name": "provision-nebius-test", "namespace": "flux-system"}, s["sourceRef"])
	require.Equal(t, "tfout-nebius-test", s["writeOutputsToSecret"].(map[string]interface{})["name"])

	spec.Approve = tofuApproveManual
	_, set := cfg.terraform(spec).Object["spec"].(map[string]interface{})["approvePlan"]
	require.False(t, set, "manual approval leaves approvePlan unset")

	src := cfg.source(spec)
	require.Equal(t, "provision-nebius-test", src.GetName())
	require.Equal(t, "oci://registry.example/mk8s-cluster", src.Object["spec"].(map[string]interface{})["url"])
}

func TestValidateNames(t *testing.T) {
	cfg := testRenderConfig()
	spec, err := parseTofuClusterSpec(testCluster())
	require.NoError(t, err)
	require.NoError(t, cfg.validateNames(spec))

	spec.Alias = "Not_Valid"
	require.Error(t, cfg.validateNames(spec))
}

func TestCreateWaitsAndReadsOutputs(t *testing.T) {
	h := newFakeHost()
	h.onApply = func(h *fakeHost, obj *unstructured.Unstructured) {
		if obj.GetKind() != "Terraform" {
			return
		}
		// tofu-controller has planned and applied, and written the outputs.
		tf := obj.DeepCopy()
		tf.Object["status"] = conditions(
			[4]string{"Ready", "True", "TerraformAppliedSucceed", "applied"},
			[4]string{"Plan", "False", "TerraformPlannedNoChanges", ""},
			[4]string{"Apply", "True", "TerraformAppliedSucceed", ""},
			[4]string{"Output", "True", "TerraformOutputsWritten", ""},
		)
		h.set(gvrTerraform, tf)
		h.set(gvrSecret, outputsSecret("flux-system", "tfout-nebius-test", map[string]string{
			tofuOutputClusterID: "mk8scluster-abc", tofuOutputEndpoint: "https://1.2.3.4",
			tofuOutputCACertificate: "CA", tofuOutputOIDCIssuer: "https://oidc.example/abc",
		}))
	}

	cluster := testCluster()
	out, err := newTestCreator(h).Create(context.Background(), log.NewEntry(log.New()), cluster)
	require.NoError(t, err)
	require.Equal(t, []string{"OCIRepository/provision-nebius-test", "Terraform/cluster-nebius-test"}, h.applied)

	out.applyTo(cluster)
	require.Equal(t, "mk8scluster-abc", cluster.ID)
	require.Equal(t, "https://1.2.3.4", cluster.APIServerURL)
	require.Equal(t, "oidc.example/abc", cluster.OIDCProvider)
}

func TestCreateWaitsForOutputs(t *testing.T) {
	h := newFakeHost()
	h.onApply = func(h *fakeHost, obj *unstructured.Unstructured) {
		if obj.GetKind() != "Terraform" {
			return
		}
		tf := obj.DeepCopy()
		tf.Object["status"] = conditions(
			[4]string{"Ready", "Unknown", "Progressing", "applying"},
			[4]string{"Apply", "True", "TerraformAppliedSucceed", ""},
			[4]string{"Output", "True", "TerraformOutputsWritten", ""},
		)
		h.set(gvrTerraform, tf)
		// The Secret has no endpoint yet: the cluster is not usable.
		h.set(gvrSecret, outputsSecret("flux-system", "tfout-nebius-test", map[string]string{tofuOutputClusterID: "x"}))
	}
	c := newTestCreator(h)
	c.maxWait = 50 * time.Millisecond
	_, err := c.Create(context.Background(), log.NewEntry(log.New()), testCluster())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, ErrClusterCreationFailed)
	require.ErrorContains(t, err, "Planning")
}

func TestCreateReportsFailure(t *testing.T) {
	h := newFakeHost()
	h.onApply = func(h *fakeHost, obj *unstructured.Unstructured) {
		if obj.GetKind() != "Terraform" {
			return
		}
		tf := obj.DeepCopy()
		tf.Object["status"] = conditions(
			[4]string{"Ready", "False", "TerraformPlanFailed", "Error: Unauthenticated"},
			[4]string{"Plan", "False", "TerraformPlanFailed", "Error: Unauthenticated"},
		)
		h.set(gvrTerraform, tf)
	}
	_, err := newTestCreator(h).Create(context.Background(), log.NewEntry(log.New()), testCluster())
	require.ErrorIs(t, err, ErrClusterCreationFailed)
	require.ErrorContains(t, err, "Failed(TerraformPlanFailed)")
	require.ErrorContains(t, err, "Unauthenticated")
}

func TestCreateWaitsForSourceInsteadOfFailing(t *testing.T) {
	h := newFakeHost()
	h.onApply = func(h *fakeHost, obj *unstructured.Unstructured) {
		switch obj.GetKind() {
		case "Terraform":
			tf := obj.DeepCopy()
			tf.Object["status"] = conditions([4]string{"Ready", "False", "ArtifactFailed", "artifact not found"})
			h.set(gvrTerraform, tf)
		case "OCIRepository":
			src := obj.DeepCopy()
			src.Object["status"] = conditions([4]string{"Ready", "Unknown", "Progressing", "fetching"})
			h.set(gvrOCIRepository, src)
		}
	}
	c := newTestCreator(h)
	c.maxWait = 50 * time.Millisecond
	_, err := c.Create(context.Background(), log.NewEntry(log.New()), testCluster())
	require.NotErrorIs(t, err, ErrClusterCreationFailed)
	require.ErrorContains(t, err, "module source is not ready yet")
}

func TestCreateFailsOnBrokenSource(t *testing.T) {
	h := newFakeHost()
	h.onApply = func(h *fakeHost, obj *unstructured.Unstructured) {
		switch obj.GetKind() {
		case "Terraform":
			tf := obj.DeepCopy()
			tf.Object["status"] = conditions([4]string{"Ready", "False", "ArtifactFailed", "artifact not found"})
			h.set(gvrTerraform, tf)
		case "OCIRepository":
			src := obj.DeepCopy()
			src.Object["status"] = conditions([4]string{"Ready", "False", "OCIOperationFailed", "manifest unknown"})
			h.set(gvrOCIRepository, src)
		}
	}
	_, err := newTestCreator(h).Create(context.Background(), log.NewEntry(log.New()), testCluster())
	require.ErrorIs(t, err, ErrClusterCreationFailed)
	require.ErrorContains(t, err, "module source: manifest unknown")
}

func TestCreateStopsAtManualApproval(t *testing.T) {
	h := newFakeHost()
	h.onApply = func(h *fakeHost, obj *unstructured.Unstructured) {
		if obj.GetKind() != "Terraform" {
			return
		}
		tf := obj.DeepCopy()
		tf.Object["status"] = conditions(
			[4]string{"Ready", "Unknown", "Progressing", "plan ready"},
			[4]string{"Plan", "True", "TerraformPlannedWithChanges", "3 to add"},
		)
		h.set(gvrTerraform, tf)
	}
	cluster := testCluster()
	cluster.ConfigItems[ConfigItemProvisionApprove] = tofuApproveManual
	_, err := newTestCreator(h).Create(context.Background(), log.NewEntry(log.New()), cluster)
	require.ErrorIs(t, err, ErrClusterCreationFailed)
	require.ErrorContains(t, err, "awaits approval")
}

func TestCreateInvalidConfigAppliesNothing(t *testing.T) {
	h := newFakeHost()
	cluster := testCluster()
	cluster.ConfigItems[ConfigItemProvisionVars] = "node_count: [unclosed"
	_, err := newTestCreator(h).Create(context.Background(), log.NewEntry(log.New()), cluster)
	require.ErrorContains(t, err, ConfigItemProvisionVars)
	require.Empty(t, h.applied, "a broken variable must fail before anything is created")
}

func TestCreateApplyError(t *testing.T) {
	h := newFakeHost()
	h.applyErr = fmt.Errorf("forbidden")
	_, err := newTestCreator(h).Create(context.Background(), log.NewEntry(log.New()), testCluster())
	require.ErrorContains(t, err, "forbidden")
}

func TestDeriveTofuStatusNoProgress(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	tf := &unstructured.Unstructured{Object: map[string]interface{}{"status": map[string]interface{}{
		"conditions": []interface{}{
			map[string]interface{}{"type": "Ready", "status": "Unknown", "reason": "Progressing", "message": "applying",
				"lastTransitionTime": now.Add(-30 * time.Minute).Format(time.RFC3339)},
			map[string]interface{}{"type": "Apply", "status": "Unknown", "reason": "Applying", "message": "applying"},
		},
	}}}
	st := deriveTofuStatus(tofuStatusInput{Terraform: tf, Now: now})
	require.Equal(t, tofuPhaseApplying, st.Phase)
	require.Equal(t, tofuReasonNoProgress, st.Reason)
	require.Contains(t, st.Message, "no progress for 30m0s")

	require.Equal(t, tofuPhasePending, deriveTofuStatus(tofuStatusInput{}).Phase)
}

func TestNebiusProvisionerCreationNotEnabled(t *testing.T) {
	p := newTestNebiusProvisioner()
	err := p.Provision(context.Background(), log.NewEntry(log.New()), testCluster(), nil)
	require.ErrorContains(t, err, "not enabled")
}

func TestNebiusProvisionerCreationFailureStopsProvisioning(t *testing.T) {
	h := newFakeHost()
	h.onApply = func(h *fakeHost, obj *unstructured.Unstructured) {
		if obj.GetKind() != "Terraform" {
			return
		}
		tf := obj.DeepCopy()
		tf.Object["status"] = conditions([4]string{"Ready", "False", "TerraformApplyFailed", "quota exceeded"})
		h.set(gvrTerraform, tf)
	}
	p := newTestNebiusProvisioner()
	p.clusterCreator = newTestCreator(h)

	err := p.Provision(context.Background(), log.NewEntry(log.New()), testCluster(), nil)
	require.ErrorIs(t, err, ErrClusterCreationFailed)
	require.ErrorContains(t, err, "quota exceeded")
}

func TestNebiusProvisionerDryRunDoesNotCreate(t *testing.T) {
	h := newFakeHost()
	p := newTestNebiusProvisioner()
	p.apply.dryRun = true
	p.clusterCreator = newTestCreator(h)

	cluster := testCluster()
	cluster.ID, cluster.LocalID = "", ""
	require.NoError(t, p.createCluster(context.Background(), log.NewEntry(log.New()), cluster))
	require.Empty(t, h.applied)

	cluster.ConfigItems[ConfigItemProvisionVars] = "- a list"
	require.ErrorContains(t, p.createCluster(context.Background(), log.NewEntry(log.New()), cluster), ConfigItemProvisionVars)
}

func TestRenderTerraformProviderConfig(t *testing.T) {
	spec, err := parseTofuClusterSpec(testCluster())
	require.NoError(t, err)

	cfg := testRenderConfig()
	_, set := cfg.terraform(spec).Object["spec"].(map[string]interface{})["fileMappings"]
	require.False(t, set, "without a provider config Secret nothing is injected")

	cfg.ProviderConfigSecret = "nebius-provider"
	mappings := cfg.terraform(spec).Object["spec"].(map[string]interface{})["fileMappings"].([]interface{})
	require.Equal(t, []interface{}{map[string]interface{}{
		"secretRef": map[string]interface{}{"name": "nebius-provider", "key": "provider.tf"},
		"location":  "workspace",
		"path":      "platform-provider.tf",
	}}, mappings)
}

func TestRenderTerraformMountsCredentialsFile(t *testing.T) {
	spec, err := parseTofuClusterSpec(testCluster())
	require.NoError(t, err)
	pod := testRenderConfig().terraform(spec).Object["spec"].(map[string]interface{})["runnerPodTemplate"].(map[string]interface{})["spec"].(map[string]interface{})

	require.Equal(t, []interface{}{map[string]interface{}{
		"name": "provider-credentials", "secret": map[string]interface{}{"secretName": "nebius-service-account"},
	}}, pod["volumes"])
	require.Equal(t, []interface{}{map[string]interface{}{
		"name": "NEBIUS_CREDENTIALS_FILE", "value": "/var/run/secrets/nebius/credentials.json",
	}}, pod["env"])
}
