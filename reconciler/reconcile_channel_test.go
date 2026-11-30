package reconciler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type fakeChannels struct {
	content *ChannelContent
	reads   int
}

func (f *fakeChannels) Read(_ context.Context, _ string) (*ChannelContent, error) {
	f.reads++
	return f.content, nil
}

const channelFile = "cluster-base: {}\nextra:\n  dependsOn: [cluster-base]\nother:\n  dependsOn: [extra]\n"

func channelSpec(t *testing.T) *ClusterSpec {
	t.Helper()
	c := cluster(map[string]string{ConfigItemProvisionVars: testItems, ConfigItemProvisionModulePath: "modules/cluster"})
	for _, k := range []string{ConfigItemProvisionModuleRepo, ConfigItemProvisionModuleRef, ConfigItemDeliveryRepoURL,
		ConfigItemDeliveryChart, ConfigItemDeliveryChartVersion, ConfigItemDeliveryTargetNamespace} {
		delete(c.ConfigItems, k)
	}
	c.Alias = "poc3"
	c.Channel = "dev"
	spec, err := ParseSpec(c)
	require.NoError(t, err)
	return spec
}

func channelConfig() RenderConfig {
	cfg := testRenderConfig
	cfg.ChannelRepoURL = "ssh://git@example.org/infra.git"
	cfg.ChannelBootstrap = "cluster-base"
	cfg.HelmRecordsNamespace = "helm-releases"
	return cfg
}

func (m *memClient) withChannelArtifact() {
	src := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]interface{}{"name": "channel-dev", "namespace": "flux-system"},
		"status":   map[string]interface{}{"artifact": map[string]interface{}{"url": "http://source/x.tar.gz"}},
	}}
	m.objs[key(gvrGitRepository, "flux-system", "channel-dev")] = src
}

func TestChannelReleasesWaitForTheSource(t *testing.T) {
	m := newMemClient()
	m.withOutputs()
	m.withToken("t")
	ch := &fakeChannels{content: &ChannelContent{File: []byte(channelFile), Dirs: map[string]bool{"cluster-base": true, "extra": true, "other": true}}}
	r := &Reconciler{Client: m, Config: channelConfig(), Channels: ch}

	res, err := r.Reconcile(context.Background(), channelSpec(t))
	require.NoError(t, err)
	require.NotEmpty(t, res.Waiting, "no artifact yet: nothing is delivered")
	require.Zero(t, ch.reads)
	require.Equal(t, ActionCreated, actions(res)["GitRepository/channel-dev"])
	require.False(t, m.has(gvrHelmRelease, "flux-system", "cluster-base-poc3"))
}

func TestChannelReleasesAreCreatedInOrder(t *testing.T) {
	m := newMemClient()
	m.withOutputs()
	m.withToken("t")
	m.withChannelArtifact()
	ch := &fakeChannels{content: &ChannelContent{File: []byte(channelFile), Dirs: map[string]bool{"cluster-base": true, "extra": true, "other": true}}}
	r := &Reconciler{Client: m, Config: channelConfig(), Channels: ch}

	res, err := r.Reconcile(context.Background(), channelSpec(t))
	require.NoError(t, err)
	require.Empty(t, res.Waiting)
	require.Equal(t, StageDelivering, res.Stage)
	for _, n := range []string{"cluster-base-poc3", "extra-poc3", "other-poc3"} {
		require.True(t, m.has(gvrHelmRelease, "flux-system", n), n)
	}
	boot := m.objs[key(gvrHelmRelease, "flux-system", "cluster-base-poc3")]
	ns, _, _ := unstructured.NestedString(boot.Object, "spec", "storageNamespace")
	require.Equal(t, "helm-releases", ns)
	deps, _, _ := unstructured.NestedSlice(m.objs[key(gvrHelmRelease, "flux-system", "other-poc3")].Object, "spec", "dependsOn")
	require.NotEmpty(t, deps)
}

func TestChannelWithAnInvalidFileFails(t *testing.T) {
	m := newMemClient()
	m.withOutputs()
	m.withToken("t")
	m.withChannelArtifact()
	ch := &fakeChannels{content: &ChannelContent{File: []byte("extra: {}\n"), Dirs: map[string]bool{"extra": true}}}
	r := &Reconciler{Client: m, Config: channelConfig(), Channels: ch}

	_, err := r.Reconcile(context.Background(), channelSpec(t))
	require.ErrorContains(t, err, "channel")
	require.False(t, m.has(gvrHelmRelease, "flux-system", "extra-poc3"))
}
