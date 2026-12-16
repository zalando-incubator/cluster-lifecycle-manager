package controller

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/channel"
	"github.com/zalando-incubator/cluster-lifecycle-manager/config"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/updatestrategy"
	"github.com/zalando-incubator/cluster-lifecycle-manager/provisioner"
	"github.com/zalando-incubator/cluster-lifecycle-manager/registry"
)

const (
	nextVersion                      = "version"
	mockProvider      api.ProviderID = "<mock>"
	otherMockProvider api.ProviderID = "<othermock>"
)

var defaultLogger = log.WithFields(map[string]interface{}{})

type mockProvisioner struct{}

func (p *mockProvisioner) Supports(cluster *api.Cluster) bool {
	return cluster.Provider == mockProvider
}

func (p *mockProvisioner) Provision(
	_ context.Context,
	_ *log.Entry,
	_ *api.Cluster,
	_ channel.Config,
) error {
	return nil
}

func (p *mockProvisioner) Decommission(_ context.Context, _ *log.Entry, _ *api.Cluster) error {
	return nil
}

type mockErrProvisioner mockProvisioner

func (p *mockErrProvisioner) Supports(_ *api.Cluster) bool {
	return true
}

func (p *mockErrProvisioner) Provision(
	_ context.Context,
	_ *log.Entry,
	_ *api.Cluster,
	_ channel.Config,
) error {
	return fmt.Errorf("failed to provision")
}

func (p *mockErrProvisioner) Decommission(_ context.Context, _ *log.Entry, _ *api.Cluster) error {
	return fmt.Errorf("failed to decommission")
}

type mockErrCreateProvisioner struct{ *mockProvisioner }

func (p *mockErrCreateProvisioner) Supports(_ *api.Cluster) bool {
	return true
}

func (p *mockErrCreateProvisioner) Provision(
	_ context.Context,
	_ *log.Entry,
	_ *api.Cluster,
	_ channel.Config,
) error {
	return fmt.Errorf("failed to provision")
}

type mockRestartProvisioner struct{ *mockProvisioner }

func (p *mockRestartProvisioner) Supports(_ *api.Cluster) bool {
	return true
}

func (p *mockRestartProvisioner) Provision(
	_ context.Context,
	_ *log.Entry,
	_ *api.Cluster,
	_ channel.Config,
) error {
	return fmt.Errorf("provisioning stopped: %w", updatestrategy.ErrUpdateRestarted)
}

type mockCountingErrProvisioner struct {
	*mockProvisioner
	attempt int
}

func (p *mockCountingErrProvisioner) Supports(_ *api.Cluster) bool {
	return true
}

func (p *mockCountingErrProvisioner) Provision(
	_ context.Context,
	_ *log.Entry,
	_ *api.Cluster,
	_ channel.Config,
) error {
	p.attempt++
	return fmt.Errorf("attempt %d failed to provision", p.attempt)
}

func (p *mockCountingErrProvisioner) Decommission(_ context.Context, _ *log.Entry, _ *api.Cluster) error {
	return fmt.Errorf("failed to decommission")
}

type mockRegistry struct {
	theCluster *api.Cluster
	lastUpdate *api.Cluster
}

func createMockRegistry(lifecycleStatus string, status *api.ClusterStatus) *mockRegistry {
	if status == nil {
		status = &api.ClusterStatus{}
	}
	cluster := &api.Cluster{
		ID:                    "aws:123456789012:eu-central-1:kube-1",
		InfrastructureAccount: "aws:123456789012",
		Channel:               "alpha",
		LifecycleStatus:       lifecycleStatus,
		Status:                status,
		Provider:              mockProvider,
	}
	return &mockRegistry{theCluster: cluster}
}

func (r *mockRegistry) ListClusters(_ registry.Filter) ([]*api.Cluster, error) {
	return []*api.Cluster{r.theCluster}, nil
}
func (r *mockRegistry) UpdateLifecycleStatus(cluster *api.Cluster) error {
	r.lastUpdate = cluster
	return nil
}
func (r *mockRegistry) UpdateConfigItems(
	_ *api.Cluster,
	_ map[string]string,
) error {
	return nil
}

type mockChannelSource struct {
	failVersion bool
	failGet     bool
}

func MockChannelSource(failVersion, failGet bool) channel.ConfigSource {
	return &mockChannelSource{
		failVersion: failVersion,
		failGet:     failGet,
	}
}

func (r *mockChannelSource) Name() string {
	return "mock"
}

func (r *mockChannelSource) Version(channel string, overrides map[string]string) (channel.ConfigVersion, error) {
	if r.failVersion {
		return nil, fmt.Errorf("failed to get version %s (%s)", channel, overrides)
	}
	return &mockVersion{failGet: r.failGet}, nil
}

func (r *mockChannelSource) Update(_ context.Context, _ *log.Entry) error {
	return nil
}

func (r *mockChannelSource) Delete(_ *log.Entry, _ channel.Config) error {
	return nil
}

type mockVersion struct {
	failGet bool
}

func (r *mockVersion) ID() string {
	return "<some-sha>"
}

func (r *mockVersion) Get(_ context.Context, _ *log.Entry) (channel.Config, error) {
	if r.failGet {
		return nil, fmt.Errorf("failed to checkout version %s", r.ID())
	}
	return &mockConfig{}, nil
}

type mockConfig struct {
	mockManifest channel.Manifest
}

func (c *mockConfig) StackManifest(_ string) (channel.Manifest, error) {
	return c.mockManifest, nil
}

func (c *mockConfig) EtcdManifest(_ string) (channel.Manifest, error) {
	return c.mockManifest, nil
}

func (c *mockConfig) CFManifests() ([]channel.Manifest, error) {
	return []channel.Manifest{c.mockManifest}, nil
}

func (c *mockConfig) NodePoolManifest(_ string, _ string) (channel.Manifest, error) {
	return c.mockManifest, nil
}

func (c *mockConfig) DefaultsManifests() ([]channel.Manifest, error) {
	return []channel.Manifest{c.mockManifest}, nil
}

func (c *mockConfig) DeletionsManifests() ([]channel.Manifest, error) {
	return []channel.Manifest{c.mockManifest}, nil
}

func (c *mockConfig) CFDeletionsManifests() ([]channel.Manifest, error) {
	return []channel.Manifest{c.mockManifest}, nil
}

func (c *mockConfig) TofuModule() ([]channel.ModuleFile, error) { return nil, nil }

func (c *mockConfig) Components() ([]channel.Component, error) {
	return nil, nil
}

func (c *mockConfig) Delete() error {
	return nil
}

var defaultOptions = &Options{
	AccountFilter: config.DefaultFilter,
}

func TestControllerUsesClusterAliasFilter(t *testing.T) {
	options := &Options{AccountFilter: config.DefaultFilter, ClusterAliasFilter: regexp.MustCompile(`^nebius-poc-2$`)}
	controller := New(defaultLogger, nil, nil, MockChannelSource(false, false), options)
	clusters := []*api.Cluster{
		{ID: "one", Alias: "nebius-poc-1", InfrastructureAccount: "aws:416911024584", LifecycleStatus: statusReady, Channel: "dev", Status: mockStatus},
		{ID: "two", Alias: "nebius-poc-2", InfrastructureAccount: "aws:416911024584", LifecycleStatus: statusReady, Channel: "dev", Status: mockStatus},
	}
	controller.clusterList.UpdateAvailable(MockChannelSource(false, false), clusters)
	require.Equal(t, []string{"two"}, allClusterIDs(controller.clusterList))
}

func TestControllerUsesAliasFilterAndRestartAfter(t *testing.T) {
	options := &Options{
		AccountFilter:         config.DefaultFilter,
		ClusterAliasFilter:    regexp.MustCompile(`^matching$`),
		RestartOnChangesAfter: 10 * time.Minute,
	}
	controller := New(defaultLogger, nil, nil, MockChannelSource(false, false), options)
	now := time.Now()
	controller.clusterList.now = func() time.Time { return now }
	cluster := &api.Cluster{ID: "one", Alias: "matching", InfrastructureAccount: "aws:416911024584", LifecycleStatus: statusReady, Channel: "dev", Status: mockStatus}
	ignored := &api.Cluster{ID: "two", Alias: "other", InfrastructureAccount: "aws:416911024584", LifecycleStatus: statusReady, Channel: "dev", Status: mockStatus}
	controller.clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster, ignored})

	restart := updatestrategy.NewRestartSignal()
	next := controller.clusterList.SelectNext(dummyCancelFunc, restart)
	require.NotNil(t, next)
	require.Equal(t, "one", next.Cluster.ID)
	require.Nil(t, controller.clusterList.SelectNext(dummyCancelFunc, nil))

	updated := *cluster
	updated.ConfigItems = map[string]string{"foo": "bar"}
	now = now.Add(10 * time.Minute)
	controller.clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{&updated, ignored})
	ctx := updatestrategy.WithRestartSignal(context.Background(), restart)
	require.ErrorIs(t, updatestrategy.CheckRestart(ctx), updatestrategy.ErrUpdateRestarted)
}

func TestProcessCluster(t *testing.T) {
	for _, ti := range []struct {
		testcase      string
		registry      registry.Registry
		provisioners  map[api.ProviderID]provisioner.Provisioner
		channelSource channel.ConfigSource
		options       *Options
		success       bool
	}{
		{
			testcase: "lifecycle status requested",
			registry: createMockRegistry(statusRequested, nil),
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockProvisioner{},
			},

			channelSource: MockChannelSource(false, false),
			options:       defaultOptions,
			success:       true,
		},
		{
			testcase: "lifecycle status requested, invalid provider",
			registry: createMockRegistry(statusRequested, nil),
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				otherMockProvider: &mockProvisioner{},
			},

			channelSource: MockChannelSource(false, false),
			options:       defaultOptions,
			success:       false,
		},
		{
			testcase: "lifecycle status ready",
			registry: createMockRegistry(statusReady, nil),
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockProvisioner{},
			},
			channelSource: MockChannelSource(false, false),
			options:       defaultOptions,
			success:       true,
		},
		{
			testcase: "lifecycle status decommission-requested",
			registry: createMockRegistry(statusDecommissionRequested, nil),
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockProvisioner{},
			},
			channelSource: MockChannelSource(false, false),
			options:       defaultOptions,
			success:       true,
		},
		{
			testcase: "lifecycle status requested, provisioner.Create fails",
			registry: createMockRegistry(statusRequested, &api.ClusterStatus{CurrentVersion: nextVersion}),
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockErrCreateProvisioner{},
			},
			channelSource: MockChannelSource(false, false),
			options:       defaultOptions,
			success:       false,
		},
		{
			testcase: "lifecycle status ready, version up to date fails",
			registry: createMockRegistry(statusReady, &api.ClusterStatus{CurrentVersion: nextVersion}),
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockProvisioner{},
			},
			channelSource: MockChannelSource(false, false),
			options:       defaultOptions,
			success:       true,
		},
		{
			testcase: "lifecycle status ready, provisioner.Version failing",
			registry: createMockRegistry(statusReady, nil),
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockErrProvisioner{},
			},
			channelSource: MockChannelSource(false, false),
			options:       defaultOptions,
			success:       false,
		},
		{
			testcase: "lifecycle status ready, channelSource.Version() fails",
			registry: createMockRegistry(statusReady, nil),
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockErrProvisioner{},
			},
			channelSource: MockChannelSource(true, false),
			options:       defaultOptions,
			success:       false,
		}, {
			testcase: "lifecycle status ready, channelVersion.Get() fails",
			registry: createMockRegistry(statusReady, nil),
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockErrProvisioner{},
			},
			channelSource: MockChannelSource(false, true),
			options:       defaultOptions,
			success:       false,
		},
	} {
		controller := New(
			defaultLogger,
			ti.registry,
			ti.provisioners,
			ti.channelSource,
			ti.options,
		)
		err := controller.refresh()
		assert.NoError(t, err)

		ctx, cancelFunc := context.WithCancel(context.Background())

		next := controller.clusterList.SelectNext(cancelFunc, nil)
		if !assert.NotNil(t, next, ti.testcase) {
			continue
		}

		err = controller.doProcessCluster(ctx, defaultLogger, next)
		if ti.success {
			assert.NoError(t, err, ti.testcase)
		} else {
			assert.Error(t, err, ti.testcase)
		}
	}
}

func TestIgnoreUnsupportedProvider(t *testing.T) {
	registry := createMockRegistry("ready", nil)
	registry.theCluster.Provider = "<unsupported>"
	controller := New(
		defaultLogger,
		registry,
		map[api.ProviderID]provisioner.Provisioner{
			mockProvider: &mockProvisioner{},
		},
		MockChannelSource(false, false),
		defaultOptions,
	)

	err := controller.refresh()
	require.NoError(t, err)

	next := controller.clusterList.SelectNext(func() {}, nil)
	require.Nil(t, next)
}

func TestDropUnsupportedClusters(t *testing.T) {
	for _, tc := range []struct {
		testcase     string
		clusters     []*api.Cluster
		result       []*api.Cluster
		provisioners map[api.ProviderID]provisioner.Provisioner
	}{
		{
			testcase:     "empty result on empty input",
			clusters:     []*api.Cluster{},
			result:       []*api.Cluster{},
			provisioners: map[api.ProviderID]provisioner.Provisioner{},
		},
		{
			testcase:     "empty result on nil input",
			clusters:     nil,
			result:       []*api.Cluster{},
			provisioners: map[api.ProviderID]provisioner.Provisioner{},
		},
		{
			testcase: "same result when all clusters supported",
			clusters: []*api.Cluster{{Provider: mockProvider}},
			result:   []*api.Cluster{{Provider: mockProvider}},
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockProvisioner{},
			},
		},
		{
			testcase: "filters unsupported clusters",
			clusters: []*api.Cluster{
				{Provider: mockProvider},
				{Provider: otherMockProvider},
			},
			result: []*api.Cluster{{Provider: mockProvider}},
			provisioners: map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockProvisioner{},
			},
		},
	} {

		controller := New(
			defaultLogger,
			nil,
			tc.provisioners,
			nil,
			defaultOptions,
		)
		res := controller.dropUnsupported(tc.clusters)
		assert.Equal(t, tc.result, res, tc.testcase)
	}
}

func TestCoalesceFailures(t *testing.T) {
	t.Run("limits various problems", func(t *testing.T) {
		registry := createMockRegistry("ready", nil)
		controller := New(
			defaultLogger,
			registry,
			map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockCountingErrProvisioner{},
			},
			MockChannelSource(false, false),
			defaultOptions,
		)

		for i := 0; i < 100; i++ {
			err := controller.refresh()
			require.NoError(t, err)

			ctx, cancelFunc := context.WithCancel(context.Background())

			next := controller.clusterList.SelectNext(cancelFunc, nil)
			require.NotNil(t, next)
			controller.processCluster(ctx, 0, next)

			registry.theCluster.Status = registry.lastUpdate.Status
			require.EqualValues(t, math.Min(errorLimit, float64(i+1)), len(registry.theCluster.Status.Problems))
		}
	})

	t.Run("compacts repeating problems", func(t *testing.T) {
		registry := createMockRegistry("ready", nil)
		controller := New(
			defaultLogger,
			registry,
			map[api.ProviderID]provisioner.Provisioner{
				mockProvider: &mockErrProvisioner{},
			},
			MockChannelSource(false, false),
			defaultOptions,
		)

		for i := 0; i < 100; i++ {
			err := controller.refresh()
			require.NoError(t, err)

			ctx, cancelFunc := context.WithCancel(context.Background())

			next := controller.clusterList.SelectNext(cancelFunc, nil)
			require.NotNil(t, next)
			controller.processCluster(ctx, 0, next)

			registry.theCluster.Status = registry.lastUpdate.Status
			require.Len(t, registry.theCluster.Status.Problems, 1)
		}
	})
}

func TestRestartIsNotRecordedAsProblem(t *testing.T) {
	registry := createMockRegistry("ready", nil)
	controller := New(
		defaultLogger,
		registry,
		map[api.ProviderID]provisioner.Provisioner{
			mockProvider: &mockRestartProvisioner{},
		},
		MockChannelSource(false, false),
		defaultOptions,
	)
	require.NoError(t, controller.refresh())

	ctx, cancelFunc := context.WithCancel(context.Background())
	defer cancelFunc()

	next := controller.clusterList.SelectNext(cancelFunc, nil)
	require.NotNil(t, next)
	controller.processCluster(ctx, 0, next)

	require.Empty(t, registry.theCluster.Status.Problems)
	if registry.lastUpdate != nil {
		require.Empty(t, registry.lastUpdate.Status.Problems)
	}
	require.Empty(t, registry.theCluster.Status.CurrentVersion)
}
