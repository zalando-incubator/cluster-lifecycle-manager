package reconciler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func identitySpec(t *testing.T) *ClusterSpec {
	t.Helper()
	spec := channelSpec(t)
	spec.LocalID = "poc3"
	spec.Region = "eu-central-1"
	spec.InfrastructureAccountID = "416911024584"
	spec.IdentityModulePath = "modules/aws-cluster-identity"
	spec.IdentityVars = map[string]interface{}{"app_roles": map[string]interface{}{"x": float64(1)}}
	return spec
}

func TestIdentityTerraformIsRenderedFromTheChannel(t *testing.T) {
	spec := identitySpec(t)
	o := channelConfig().IdentityTerraform(spec)

	require.Equal(t, "identity-poc3", o.GetName())
	require.Equal(t, "Terraform", o.GetKind())
	s := o.Object["spec"].(map[string]interface{})
	require.Equal(t, "modules/aws-cluster-identity", s["path"])
	require.Equal(t, false, s["destroyResourcesOnDeletion"])
	require.Equal(t, map[string]interface{}{"kind": "GitRepository", "name": "channel-dev", "namespace": "flux-system"}, s["sourceRef"])
	// it waits for the cluster and takes the issuer from its outputs
	require.Equal(t, []interface{}{map[string]interface{}{"name": "cluster-poc3"}}, s["dependsOn"])
	require.Equal(t, []interface{}{map[string]interface{}{"kind": "Secret", "name": "tfout-poc3"}}, s["varsFrom"])
	require.Equal(t, []interface{}{
		map[string]interface{}{"name": "account_id", "value": "416911024584"},
		map[string]interface{}{"name": "app_roles", "value": map[string]interface{}{"x": float64(1)}},
		map[string]interface{}{"name": "cluster_local_id", "value": "poc3"},
		map[string]interface{}{"name": "region", "value": "eu-central-1"},
	}, s["vars"])
	require.Equal(t, "tfout-identity-poc3", s["writeOutputsToSecret"].(map[string]interface{})["name"])
	// no credentials of a tenant in the runner of the AWS side
	require.NotContains(t, s["runnerPodTemplate"].(map[string]interface{}), "spec")
}

func TestIdentityModuleNeedsAChannelAndTheClusterIdentity(t *testing.T) {
	c := cluster(map[string]string{ConfigItemProvisionVars: testItems, ConfigItemProvisionModulePath: "modules/cluster", ConfigItemProvisionIdentityModulePath: "modules/id"})
	for _, k := range []string{ConfigItemProvisionModuleRepo, ConfigItemProvisionModuleRef, ConfigItemDeliveryRepoURL,
		ConfigItemDeliveryChart, ConfigItemDeliveryChartVersion, ConfigItemDeliveryTargetNamespace} {
		delete(c.ConfigItems, k)
	}
	_, err := ParseSpec(c)
	require.ErrorContains(t, err, ConfigItemProvisionIdentityModulePath)
	require.ErrorContains(t, err, "needs a channel")
	require.ErrorContains(t, err, "local id and the infrastructure account")

	c.Channel = "dev"
	c.LocalID = "poc3"
	c.InfrastructureAccount = "aws:416911024584"
	spec, err := ParseSpec(c)
	require.NoError(t, err)
	require.True(t, spec.IdentityModule())
	require.Equal(t, "416911024584", spec.InfrastructureAccountID)
}

func TestReconcileWaitsForTheAWSIdentityBeforeDelivering(t *testing.T) {
	m := newMemClient()
	m.withOutputs()
	m.withToken("t")
	m.withChannelArtifact()
	ch := &fakeChannels{content: &ChannelContent{File: []byte(channelFile), Dirs: map[string]bool{"cluster-base": true, "extra": true, "other": true}}}
	r := &Reconciler{Client: m, Config: channelConfig(), Channels: ch}
	spec := identitySpec(t)

	res, err := r.Reconcile(context.Background(), spec)
	require.NoError(t, err)
	require.Contains(t, res.Waiting, "AWS identity")
	require.Equal(t, ActionCreated, actions(res)["Terraform/identity-poc3"])
	require.False(t, m.has(gvrHelmRelease, "flux-system", "cluster-base-poc3"), "nothing is delivered before the AWS side exists")
	require.False(t, m.has(gvrSecret, "flux-system", "kubeconfig-poc3"))

	m.put(gvrSecret, "flux-system", "tfout-identity-poc3", map[string]string{OutputRoleARNs: "{}"})
	res, err = r.Reconcile(context.Background(), spec)
	require.NoError(t, err)
	require.Empty(t, res.Waiting)
	require.Equal(t, StageDelivering, res.Stage)
	require.True(t, m.has(gvrHelmRelease, "flux-system", "cluster-base-poc3"))
}

func tfWith(name string, conds ...cond) *unstructured.Unstructured {
	o := tfObj(conds...)
	o.SetName(name)
	return o
}

func TestDeriveTheAWSIdentity(t *testing.T) {
	done := []cond{{"Plan", "False", "TerraformPlannedNoChanges", "", 0}, {"Apply", "True", "TerraformAppliedSucceed", "", 0}, {"Output", "True", "TerraformOutputsWritten", "", 0}}
	base := func(identity *unstructured.Unstructured, outputs bool) StatusInput {
		return StatusInput{
			Terraform: tfObj(smokeTest...), OutputsReady: true, ExpectedReleases: 1,
			IdentityExpected: true, Identity: identity, IdentityOutputsReady: outputs, Now: statusNow, StuckAfter: time.Hour,
		}
	}

	st := Derive(base(nil, false))
	require.Equal(t, PhasePending, st.Phase)
	require.Contains(t, st.Message, "AWS identity")

	st = Derive(base(tfWith("i", cond{"Ready", "False", "DependencyNotReady", "dependency is not ready", 0}), false))
	require.Equal(t, PhasePending, st.Phase, "waiting for the cluster is not a failure")

	st = Derive(base(tfWith("i", cond{"Apply", "False", "TerraformAppliedFail", "AccessDenied: assume role", 0}), false))
	require.Equal(t, PhaseFailed, st.Phase)
	require.Equal(t, "AWS identity: AccessDenied: assume role", st.Message)

	// done: the delivery decides
	st = Derive(base(tfWith("i", done...), true))
	require.Equal(t, PhaseInfraReady, st.Phase)
}

// The platform gives pods without resources 100Mi, which kills the AWS provider.
func TestIdentityRunnerGetsResources(t *testing.T) {
	cfg := channelConfig()
	cfg.IdentityRunnerCPU = "500m"
	cfg.IdentityRunnerMemory = "1Gi"
	o := cfg.IdentityTerraform(identitySpec(t))
	spec := o.Object["spec"].(map[string]interface{})["runnerPodTemplate"].(map[string]interface{})["spec"].(map[string]interface{})
	want := map[string]interface{}{"cpu": "500m", "memory": "1Gi"}
	require.Equal(t, map[string]interface{}{"requests": want, "limits": want}, spec["resources"])
}
