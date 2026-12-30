package controller

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/config"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/updatestrategy"
)

var mockStatus = &api.ClusterStatus{
	NextVersion:    "",
	CurrentVersion: "abc#123",
}

var dummyCancelFunc = func() {}

func TestUpdateIgnoresClusters(t *testing.T) {
	filter := config.IncludeExcludeFilter{
		Exclude: regexp.MustCompile("^aws:123456789222.*"),
		Include: regexp.MustCompile("^aws.*"),
	}

	for _, ti := range []struct {
		cluster *api.Cluster
		ignored bool
	}{
		{
			cluster: &api.Cluster{
				ID:                    "aws:123456789011:eu-central-1:decommissioned",
				InfrastructureAccount: "aws:123456789011",
				LifecycleStatus:       "decommissioned",
				Channel:               "dev",
				Status:                mockStatus,
			},
			ignored: true,
		},
		{
			cluster: &api.Cluster{
				ID:                    "aws:123456789011:eu-central-1:ready",
				InfrastructureAccount: "aws:123456789011",
				LifecycleStatus:       "ready",
				Channel:               "dev",
				Status:                mockStatus,
			},
			ignored: false,
		},
		{
			cluster: &api.Cluster{
				ID:                    "aws:123456789011:eu-central-1:requested",
				InfrastructureAccount: "aws:123456789011",
				LifecycleStatus:       "ready",
				Channel:               "dev",
				Status:                mockStatus,
			},
			ignored: false,
		},
		{
			cluster: &api.Cluster{
				ID:                    "aws:123456789011:eu-central-1:decommission-requested",
				InfrastructureAccount: "aws:123456789011",
				LifecycleStatus:       "decommission-requested",
				Channel:               "dev",
				Status:                mockStatus,
			},
			ignored: false,
		},
		{
			cluster: &api.Cluster{
				ID:                    "aws:123456789222:eu-central-1:excluded",
				InfrastructureAccount: "aws:123456789222",
				LifecycleStatus:       "ready",
				Channel:               "dev",
				Status:                mockStatus,
			},
			ignored: true,
		},
		{
			cluster: &api.Cluster{
				ID:                    "aws:123456789011:eu-central-1:update-blocked",
				InfrastructureAccount: "aws:123456789011",
				LifecycleStatus:       "ready",
				Channel:               "dev",
				Status:                mockStatus,
				ConfigItems:           map[string]string{updateBlockedConfigItem: "please don't"},
			},
			ignored: true,
		},
		{
			cluster: &api.Cluster{
				ID:                    "foobar:123456789011:eu-central-1:not-included",
				InfrastructureAccount: "foobar:123456789011",
				LifecycleStatus:       "ready",
				Channel:               "dev",
				Status:                mockStatus,
			},
			ignored: true,
		},
	} {
		clusterList := NewClusterList(filter, nil)
		clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{ti.cluster})
		nextCluster := clusterList.SelectNext(dummyCancelFunc, nil)
		if ti.ignored {
			assert.Nil(t, nextCluster, "cluster wasn't ignored: %s", ti.cluster.ID)
		} else {
			assert.NotNil(t, nextCluster, "cluster ignored: %s", ti.cluster.ID)
		}
	}
}

func TestUpdateFiltersClusterAliases(t *testing.T) {
	accountFilter := config.IncludeExcludeFilter{
		Include: regexp.MustCompile(`^aws:416911024584$`),
		Exclude: regexp.MustCompile(`^$`),
	}
	clusters := []*api.Cluster{
		{ID: "one", Alias: "nebius-poc-1", InfrastructureAccount: "aws:416911024584", LifecycleStatus: statusReady, Channel: "dev", Status: mockStatus},
		{ID: "two", Alias: "nebius-poc-2", InfrastructureAccount: "aws:416911024584", LifecycleStatus: statusDecommissionRequested, Channel: "dev", Status: mockStatus},
		{ID: "ten", Alias: "nebius-poc-10", InfrastructureAccount: "aws:416911024584", LifecycleStatus: statusReady, Channel: "dev", Status: mockStatus},
		{ID: "no-alias", InfrastructureAccount: "aws:416911024584", LifecycleStatus: statusReady, Channel: "dev", Status: mockStatus},
		{ID: "other-account", Alias: "nebius-poc-1", InfrastructureAccount: "aws:999999999999", LifecycleStatus: statusReady, Channel: "dev", Status: mockStatus},
	}
	for _, tc := range []struct {
		name   string
		filter *regexp.Regexp
		want   []string
	}{
		{"unset", nil, []string{"no-alias", "one", "ten", "two"}},
		{"exact", regexp.MustCompile(`^nebius-poc-1$`), []string{"one"}},
		{"multiple", regexp.MustCompile(`^nebius-poc-[12]$`), []string{"one", "two"}},
		{"substring", regexp.MustCompile(`poc-1`), []string{"one", "ten"}},
		{"no match", regexp.MustCompile(`^missing$`), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := NewClusterList(accountFilter, tc.filter)
			list.UpdateAvailable(MockChannelSource(false, false), clusters)
			require.Equal(t, tc.want, sortedStrings(allClusterIDs(list)))
		})
	}
}

func TestUpdateCancelsClusterWhoseAliasStopsMatching(t *testing.T) {
	list := NewClusterList(config.DefaultFilter, regexp.MustCompile(`^nebius-poc-1$`))
	cluster := &api.Cluster{ID: "id", Alias: "nebius-poc-1", InfrastructureAccount: "aws:416911024584", LifecycleStatus: statusReady, Channel: "dev", Status: mockStatus}
	list.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inFlight := list.SelectNext(cancel, nil)
	require.NotNil(t, inFlight)
	updated := *cluster
	updated.Alias = "nebius-poc-2"
	list.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{&updated})
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Nil(t, list.SelectNext(dummyCancelFunc, nil))
	list.ClusterProcessed(inFlight)
	list.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{&updated})
	require.Empty(t, list.clusters)

	list.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster})
	require.Equal(t, []string{"id"}, allClusterIDs(list))
}

func allClusterIDs(clusterList *ClusterList) []string {
	var clusters []*ClusterInfo
	var result []string
	for {
		clusterInfo := clusterList.SelectNext(dummyCancelFunc, nil)
		if clusterInfo == nil {
			for _, info := range clusters {
				clusterList.ClusterProcessed(info)
			}
			return result
		}
		clusters = append(clusters, clusterInfo)
		result = append(result, clusterInfo.Cluster.ID)
	}
}

func TestUpdateAddsNewClusters(t *testing.T) {
	cluster1 := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:cluster1",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}
	cluster2 := &api.Cluster{
		ID:                    "aws:123456789012:eu-central-1:cluster2",
		InfrastructureAccount: "aws:123456789012",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}

	clusterList := NewClusterList(config.DefaultFilter, nil)

	// No clusters yet
	require.Nil(t, clusterList.SelectNext(dummyCancelFunc, nil))

	// One new cluster
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster1})
	require.Equal(t, []string{cluster1.ID}, allClusterIDs(clusterList))

	// Another new cluster
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster1, cluster2})
	require.Equal(t, []string{cluster2.ID, cluster1.ID}, allClusterIDs(clusterList))
}

func TestUpdateUpdatesExistingClusters(t *testing.T) {
	cluster := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:cluster1",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "requested",
		Channel:               "dev",
		Status:                mockStatus,
	}

	clusterList := NewClusterList(config.DefaultFilter, nil)

	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster})

	next := clusterList.SelectNext(dummyCancelFunc, nil)
	require.NotNil(t, next)
	require.Equal(t, cluster.LifecycleStatus, next.Cluster.LifecycleStatus)
	clusterList.ClusterProcessed(next)

	updated := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:cluster1",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{updated})
	next = clusterList.SelectNext(dummyCancelFunc, nil)
	require.NotNil(t, next)
	require.Equal(t, updated.LifecycleStatus, next.Cluster.LifecycleStatus)

	clusterList.ClusterProcessed(next)
	require.Nil(t, clusterList.SelectNext(dummyCancelFunc, nil))
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{updated})

	assert.Equal(t, []string{cluster.ID}, allClusterIDs(clusterList))
}

func sortedStrings(s []string) []string {
	sort.Strings(s)
	return s
}

func TestUpdateAbortsProcessingIfBlocked(t *testing.T) {
	cluster := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:cluster",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}

	clusterList := NewClusterList(config.DefaultFilter, nil)
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster})

	ctx, cancelFunc := context.WithCancel(context.Background())
	restart := updatestrategy.NewRestartSignal()
	next := clusterList.SelectNext(cancelFunc, restart)
	require.NotNil(t, next)
	require.NoError(t, ctx.Err())

	updated := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:cluster",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
		ConfigItems:           map[string]string{updateBlockedConfigItem: "please don't"},
	}
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{updated})
	require.Equal(t, context.Canceled, ctx.Err())
	require.NoError(t, updatestrategy.CheckRestart(updatestrategy.WithRestartSignal(context.Background(), restart)))
}

func TestUpdateRestartsProcessingOnNewVersion(t *testing.T) {
	newCluster := func(status string, configItems map[string]string) *api.Cluster {
		return &api.Cluster{
			ID:                    "aws:123456789011:eu-central-1:cluster",
			InfrastructureAccount: "aws:123456789011",
			LifecycleStatus:       status,
			Channel:               "dev",
			Status:                mockStatus,
			ConfigItems:           configItems,
		}
	}

	for _, tc := range []struct {
		name         string
		restartAfter time.Duration
		status       string
		elapsed      time.Duration
		updated      map[string]string
		restarted    bool
	}{
		{
			name:         "new version after the minimum run time",
			restartAfter: 10 * time.Minute,
			status:       "ready",
			elapsed:      11 * time.Minute,
			updated:      map[string]string{"foo": "bar"},
			restarted:    true,
		},
		{
			name:         "new version before the minimum run time",
			restartAfter: 10 * time.Minute,
			status:       "ready",
			elapsed:      5 * time.Minute,
			updated:      map[string]string{"foo": "bar"},
			restarted:    false,
		},
		{
			name:         "same version",
			restartAfter: 10 * time.Minute,
			status:       "ready",
			elapsed:      time.Hour,
			updated:      nil,
			restarted:    false,
		},
		{
			name:         "disabled",
			restartAfter: 0,
			status:       "ready",
			elapsed:      time.Hour,
			updated:      map[string]string{"foo": "bar"},
			restarted:    false,
		},
		{
			name:         "cluster being created",
			restartAfter: 10 * time.Minute,
			status:       "requested",
			elapsed:      time.Hour,
			updated:      map[string]string{"foo": "bar"},
			restarted:    false,
		},
		{
			name:         "cluster being decommissioned",
			restartAfter: 10 * time.Minute,
			status:       "decommission-requested",
			elapsed:      time.Hour,
			updated:      map[string]string{"foo": "bar"},
			restarted:    false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			clusterList := NewClusterList(config.DefaultFilter, nil)
			clusterList.SetRestartAfter(tc.restartAfter)
			clusterList.now = func() time.Time { return now }

			clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{newCluster(tc.status, nil)})

			ctx, cancelFunc := context.WithCancel(context.Background())
			restart := updatestrategy.NewRestartSignal()
			restartCtx := updatestrategy.WithRestartSignal(ctx, restart)
			next := clusterList.SelectNext(cancelFunc, restart)
			require.NotNil(t, next)

			now = now.Add(tc.elapsed)
			clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{newCluster(tc.status, tc.updated)})

			// a restart is only a signal, the context is never cancelled
			require.NoError(t, ctx.Err())
			if tc.restarted {
				require.ErrorIs(t, updatestrategy.CheckRestart(restartCtx), updatestrategy.ErrUpdateRestarted)
			} else {
				require.NoError(t, updatestrategy.CheckRestart(restartCtx))
			}
		})
	}
}

func TestUpdateDeletesUnusedClusters(t *testing.T) {
	cluster1 := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:cluster1",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}
	cluster2 := &api.Cluster{
		ID:                    "aws:123456789012:eu-central-1:cluster2",
		InfrastructureAccount: "aws:123456789012",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}

	clusterList := NewClusterList(config.DefaultFilter, nil)

	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster1, cluster2})
	require.Equal(t, []string{cluster1.ID, cluster2.ID}, sortedStrings(allClusterIDs(clusterList)))

	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster2})
	require.Equal(t, []string{cluster2.ID}, allClusterIDs(clusterList))
}

func TestClusterPriority(t *testing.T) {
	normal := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:normal",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}
	decommissionRequested := &api.Cluster{
		ID:                    "aws:123456789012:eu-central-1:decommission-requested",
		InfrastructureAccount: "aws:123456789012",
		LifecycleStatus:       "decommission-requested",
		Channel:               "dev",
		Status:                mockStatus,
	}
	pendingUpdate := &api.Cluster{
		ID:                    "aws:123456789013:eu-central-1:pendingUpdate",
		InfrastructureAccount: "aws:123456789013",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status: &api.ClusterStatus{
			NextVersion:    "abc123",
			CurrentVersion: "def#456",
		},
	}
	normal2 := &api.Cluster{
		ID:                    "aws:123456789014:eu-central-1:normal-2",
		InfrastructureAccount: "aws:123456789014",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}

	for _, clusters := range [][]*api.Cluster{
		{normal, decommissionRequested, pendingUpdate},
		{normal, pendingUpdate, decommissionRequested},
		{decommissionRequested, normal, pendingUpdate},
		{decommissionRequested, pendingUpdate, normal},
		{pendingUpdate, normal, decommissionRequested},
		{pendingUpdate, decommissionRequested, normal},
	} {
		clusterList := NewClusterList(config.DefaultFilter, nil)

		clusterList.UpdateAvailable(MockChannelSource(false, false), clusters)
		assert.Equal(t, []string{pendingUpdate.ID, decommissionRequested.ID, normal.ID}, allClusterIDs(clusterList))

		// add normal2, it should now be updated before normal1
		clusterList.UpdateAvailable(MockChannelSource(false, false), append(clusters, normal2))
		assert.Equal(t, []string{pendingUpdate.ID, decommissionRequested.ID, normal2.ID, normal.ID}, allClusterIDs(clusterList))
	}
}

func TestClusterLastUpdated(t *testing.T) {
	clusterList := NewClusterList(config.DefaultFilter, nil)

	clusters := []*api.Cluster{
		{
			ID:                    "aws:123456789011:eu-central-1:cluster1",
			InfrastructureAccount: "aws:123456789011",
			LifecycleStatus:       "ready",
			Channel:               "dev",
			Status:                mockStatus,
		},
		{
			ID:                    "aws:123456789012:eu-central-1:cluster2",
			InfrastructureAccount: "aws:123456789012",
			LifecycleStatus:       "ready",
			Channel:               "dev",
			Status:                mockStatus,
		},
		{
			ID:                    "aws:123456789013:eu-central-1:cluster3",
			InfrastructureAccount: "aws:123456789013",
			LifecycleStatus:       "ready",
			Channel:               "dev",
			Status:                mockStatus,
		},
	}

	clusterList.UpdateAvailable(MockChannelSource(false, false), clusters)

	// get the next clusters to process
	next1 := clusterList.SelectNext(dummyCancelFunc, nil)
	require.NotNil(t, next1)

	next2 := clusterList.SelectNext(dummyCancelFunc, nil)
	require.NotNil(t, next2)

	next3 := clusterList.SelectNext(dummyCancelFunc, nil)
	require.NotNil(t, next3)

	require.Nil(t, clusterList.SelectNext(dummyCancelFunc, nil))

	// finish processing in a different order (2->1->3)
	clusterList.ClusterProcessed(next2)
	clusterList.ClusterProcessed(next1)
	clusterList.ClusterProcessed(next3)

	require.Nil(t, clusterList.SelectNext(dummyCancelFunc, nil))

	// the same order should be preserved for next update attempts
	clusterList.UpdateAvailable(MockChannelSource(false, false), clusters)
	require.Equal(t, []string{next2.Cluster.ID, next1.Cluster.ID, next3.Cluster.ID}, allClusterIDs(clusterList))
}

func TestProcessingClusterNotDeleted(t *testing.T) {
	cluster := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:cluster1",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}

	clusterList := NewClusterList(config.DefaultFilter, nil)
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster})
	next := clusterList.SelectNext(dummyCancelFunc, nil)
	require.NotNil(t, next)
	require.Equal(t, cluster.ID, next.Cluster.ID)

	newError := errors.New("<updated>")
	next.NextError = newError

	// remove the cluster
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{})

	// add it back, but it still should be processing
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster})
	require.Nil(t, clusterList.SelectNext(dummyCancelFunc, nil))
	require.EqualValues(t, newError, next.NextError)

	// finish processing
	clusterList.ClusterProcessed(next)
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster})

	next = clusterList.SelectNext(dummyCancelFunc, nil)
	require.NotNil(t, next)
	require.Equal(t, cluster.ID, next.Cluster.ID)
	require.EqualValues(t, next.NextError, nil)
}

func TestProcessingClusterNotUpdated(t *testing.T) {
	cluster := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:cluster1",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "ready",
		Channel:               "dev",
		Status:                mockStatus,
	}

	clusterList := NewClusterList(config.DefaultFilter, nil)
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{cluster})
	next := clusterList.SelectNext(dummyCancelFunc, nil)
	require.NotNil(t, next)
	require.Equal(t, cluster.ID, next.Cluster.ID)

	updated := &api.Cluster{
		ID:                    "aws:123456789011:eu-central-1:cluster1",
		InfrastructureAccount: "aws:123456789011",
		LifecycleStatus:       "decommission-pending",
		Channel:               "dev",
		Status:                mockStatus,
	}

	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{updated})
	clusterList.ClusterProcessed(next)

	// cluster should not be overwritten
	require.Equal(t, cluster.LifecycleStatus, next.Cluster.LifecycleStatus)

	// now it should get updated
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{updated})
	next2 := clusterList.SelectNext(dummyCancelFunc, nil)
	require.NotNil(t, next2)
	require.Equal(t, updated.LifecycleStatus, next2.Cluster.LifecycleStatus)
}

func TestRestartIgnoresStatusChangedByWorker(t *testing.T) {
	newCluster := func(configItems map[string]string) *api.Cluster {
		return &api.Cluster{
			ID:                    "aws:123456789011:eu-central-1:cluster",
			InfrastructureAccount: "aws:123456789011",
			LifecycleStatus:       "requested",
			Channel:               "dev",
			Status:                mockStatus,
			ConfigItems:           configItems,
		}
	}

	now := time.Now()
	clusterList := NewClusterList(config.DefaultFilter, nil)
	clusterList.SetRestartAfter(10 * time.Minute)
	clusterList.now = func() time.Time { return now }
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{newCluster(nil)})

	ctx, cancelFunc := context.WithCancel(context.Background())
	defer cancelFunc()
	restart := updatestrategy.NewRestartSignal()
	next := clusterList.SelectNext(cancelFunc, restart)
	require.NotNil(t, next)

	// the worker sets the cluster to ready when it finishes provisioning
	next.Cluster.LifecycleStatus = "ready"

	now = now.Add(time.Hour)
	clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{newCluster(map[string]string{"foo": "bar"})})

	require.NoError(t, updatestrategy.CheckRestart(updatestrategy.WithRestartSignal(ctx, restart)))
}

func TestRestartSkipsRecoveryRun(t *testing.T) {
	newCluster := func(currentVersion string, configItems map[string]string) *api.Cluster {
		return &api.Cluster{
			ID:                    "aws:123456789011:eu-central-1:cluster",
			InfrastructureAccount: "aws:123456789011",
			LifecycleStatus:       "ready",
			Channel:               "dev",
			Status:                &api.ClusterStatus{CurrentVersion: currentVersion, NextVersion: "interrupted"},
			ConfigItems:           configItems,
		}
	}

	// the version the cluster resolves to, so the run below targets the
	// version it is already on
	probe := NewClusterList(config.DefaultFilter, nil)
	probe.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{newCluster("", nil)})
	target := probe.clusters["aws:123456789011:eu-central-1:cluster"].NextVersion.String()

	for _, tc := range []struct {
		name      string
		current   string
		restarted bool
	}{
		{name: "update to a new version", current: "abc#123", restarted: true},
		{name: "recovery of an interrupted update", current: target, restarted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			clusterList := NewClusterList(config.DefaultFilter, nil)
			clusterList.SetRestartAfter(10 * time.Minute)
			clusterList.now = func() time.Time { return now }
			clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{newCluster(tc.current, nil)})

			ctx, cancelFunc := context.WithCancel(context.Background())
			defer cancelFunc()
			restart := updatestrategy.NewRestartSignal()
			next := clusterList.SelectNext(cancelFunc, restart)
			require.NotNil(t, next)

			now = now.Add(time.Hour)
			clusterList.UpdateAvailable(MockChannelSource(false, false), []*api.Cluster{newCluster(tc.current, map[string]string{"foo": "bar"})})

			err := updatestrategy.CheckRestart(updatestrategy.WithRestartSignal(ctx, restart))
			if tc.restarted {
				require.ErrorIs(t, err, updatestrategy.ErrUpdateRestarted)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
