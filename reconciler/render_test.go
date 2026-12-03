package reconciler

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestOptionalRenderSettings(t *testing.T) {
	spec := testSpec(t, nil)

	// without the settings nothing is rendered for them
	c := testRenderConfig
	c.RunnerPodApplication, c.RunnerPodComponent, c.OCIProvider = "", "", ""
	src, _, _ := unstructured.NestedMap(c.ProvisionSource(spec).Object, "spec")
	require.NotContains(t, src, "provider")
	labels, _, _ := unstructured.NestedMap(c.Terraform(spec).Object, "spec", "runnerPodTemplate", "metadata", "labels")
	require.Empty(t, labels)

	// with them, the module source authenticates with the provider and the
	// runner pods carry the labels kube-janitor needs
	c.OCIProvider, c.RunnerPodApplication, c.RunnerPodComponent = "aws", "kubernetes", "reconciler"
	src, _, _ = unstructured.NestedMap(c.ProvisionSource(spec).Object, "spec")
	require.Equal(t, "aws", src["provider"])
	labels, _, _ = unstructured.NestedMap(c.Terraform(spec).Object, "spec", "runnerPodTemplate", "metadata", "labels")
	require.Equal(t, map[string]interface{}{"application": "kubernetes", "component": "reconciler"}, labels)
}

func TestCredentialsSetSelectsTheTokens(t *testing.T) {
	c := testRenderConfig
	c.CredentialsSetSecret = "tokens-%s"
	c.CredentialsSetRunnerEnv = "PROVIDER_TOKEN"
	c.CredentialsSetRunnerKey = "runner"
	c.CredentialsSetClusterKey = "cluster"

	// without the config item the credentials file is mounted, as before
	plain := testSpec(t, nil)
	podSpec, _, _ := unstructured.NestedMap(c.Terraform(plain).Object, "spec", "runnerPodTemplate", "spec")
	require.Contains(t, podSpec, "volumes")
	require.Equal(t, testRenderConfig.ClusterToken, c.ClusterTokenFor(plain))

	// with it the runner gets the token of the set from a Secret and nothing is mounted
	spec := testSpec(t, map[string]string{ConfigItemProvisionCredentials: "tenant-a"})
	podSpec, _, _ = unstructured.NestedMap(c.Terraform(spec).Object, "spec", "runnerPodTemplate", "spec")
	require.NotContains(t, podSpec, "volumes")
	require.NotContains(t, podSpec, "volumeMounts")
	env, _, _ := unstructured.NestedSlice(podSpec, "env")
	require.Len(t, env, 1)
	require.Equal(t, map[string]interface{}{
		"name": "PROVIDER_TOKEN",
		"valueFrom": map[string]interface{}{
			"secretKeyRef": map[string]interface{}{"name": "tokens-tenant-a", "key": "runner"},
		},
	}, env[0])
	require.Equal(t, SecretRef{Namespace: "flux-system", Name: "tokens-tenant-a", Key: "cluster"}, c.ClusterTokenFor(spec))
}

func TestCredentialsSetNameIsValidated(t *testing.T) {
	for _, bad := range []string{"Tenant", "a_b", "-a", "a-", "a/b", "tenant a", "a-very-long-name-that-goes-on-and-on-and-on-and-on"} {
		c := cluster(map[string]string{ConfigItemProvisionVars: testItems, ConfigItemProvisionCredentials: bad})
		_, err := ParseSpec(c)
		require.Error(t, err, bad)
		require.Contains(t, err.Error(), ConfigItemProvisionCredentials, bad)
	}
	c := cluster(map[string]string{ConfigItemProvisionVars: testItems, ConfigItemProvisionCredentials: "g3b-euw1"})
	spec, err := ParseSpec(c)
	require.NoError(t, err)
	require.Equal(t, "g3b-euw1", spec.ProvisionCredentials)
}
