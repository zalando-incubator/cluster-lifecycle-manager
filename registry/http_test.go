package registry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/cluster-registry/models"
	"golang.org/x/oauth2"
)

const (
	testClusterID = "testcluster"
)

func setupRegistry(
	clusterInRegistry *models.Cluster,
	configKeys []string,
) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc(
		"/kubernetes-clusters/"+*clusterInRegistry.ID,
		func(res http.ResponseWriter, req *http.Request) {
			var clusterUpdate models.ClusterUpdate
			if req.Method != http.MethodPatch {
				res.WriteHeader(http.StatusMethodNotAllowed)
				return
			}

			if req.Body == nil {
				res.WriteHeader(http.StatusBadRequest)
				return
			}
			defer req.Body.Close()

			if err := json.NewDecoder(req.Body).Decode(&clusterUpdate); err != nil {
				res.WriteHeader(http.StatusBadRequest)
				return
			}

			clusterInRegistry.LifecycleStatus = &clusterUpdate.LifecycleStatus
			clusterInRegistry.Status = clusterUpdate.Status
		},
	)

	for _, key := range configKeys {
		mux.HandleFunc(
			"/kubernetes-clusters/"+*clusterInRegistry.ID+"/config-items/"+key,
			func(res http.ResponseWriter, req *http.Request) {
				var configValue models.ConfigValue
				if req.Method != http.MethodPut {
					res.WriteHeader(http.StatusMethodNotAllowed)
					return
				}

				if req.Body == nil {
					res.WriteHeader(http.StatusBadRequest)
					return
				}
				defer req.Body.Close()

				if err := json.NewDecoder(req.Body).Decode(
					&configValue,
				); err != nil {

					res.WriteHeader(http.StatusBadRequest)
					return
				}

				clusterInRegistry.ConfigItems[key] = *configValue.Value
			},
		)
	}

	ts := httptest.NewServer(mux)

	return ts
}

func TestUpdateConfigItems(t *testing.T) {
	for _, tc := range []struct {
		configItems map[string]string
	}{
		{
			configItems: map[string]string{
				"foo": "fighters",
			},
		},
		{
			configItems: map[string]string{
				"eks_endpoint": "https://api.eks.eu-central-1.amazonaws.com",
			},
		},
		{
			configItems: map[string]string{
				"eks_endpoint":                   "https://api.eks.eu-central-1.amazonaws.com",
				"eks_certificate_authority_data": "YmxhaA==",
				"eks_oidc_issuer_url":            "https://oidc.eks.eu-central-1.amazonaws.com/id/foo",
			},
		},
	} {
		clusterInRegistry := &models.Cluster{
			ID: aws.String(testClusterID),
			ConfigItems: map[string]string{
				"foo": "bar",
			},
		}

		keys := make([]string, 0, len(tc.configItems))
		for key := range tc.configItems {
			keys = append(keys, key)
		}
		ts := setupRegistry(clusterInRegistry, keys)
		defer ts.Close()

		registry := NewRegistry(
			ts.URL,
			oauth2.StaticTokenSource(&oauth2.Token{}),
			&Options{},
		)
		if registry == nil {
			t.Errorf("failed to create Registry")
			continue
		}

		err := registry.UpdateConfigItems(
			&api.Cluster{ID: testClusterID},
			tc.configItems,
		)

		require.NoError(t, err)
		for key := range tc.configItems {
			require.Contains(t, clusterInRegistry.ConfigItems, key)
			require.Equal(t, tc.configItems[key], clusterInRegistry.ConfigItems[key])
		}
	}
}

func TestUpdateLifeCycleStatus(t *testing.T) {
	for _, tc := range []struct {
		lifecycleStatus string
		status          *api.ClusterStatus
	}{
		{
			lifecycleStatus: "ready",
			status: &api.ClusterStatus{
				CurrentVersion: "bbbb",
				LastVersion:    "xoxo",
				NextVersion:    "cccc",
			},
		},
		{
			lifecycleStatus: "decommissioned",
			status: &api.ClusterStatus{
				CurrentVersion: "aaaa",
				LastVersion:    "xoxo",
				NextVersion:    "bbbb",
			},
		},
	} {
		clusterInRegistry := &models.Cluster{
			ID:              aws.String(testClusterID),
			LifecycleStatus: aws.String("provisioning"),
			Status: &models.ClusterStatus{
				CurrentVersion: "aaaa",
				LastVersion:    "xoxo",
				NextVersion:    "bbbb",
			},
		}

		ts := setupRegistry(clusterInRegistry, []string{})
		defer ts.Close()

		registry := NewRegistry(
			ts.URL,
			oauth2.StaticTokenSource(&oauth2.Token{}),
			&Options{},
		)
		if registry == nil {
			t.Errorf("failed to create Registry")
			continue
		}

		err := registry.UpdateLifecycleStatus(
			&api.Cluster{
				ID:              testClusterID,
				LifecycleStatus: tc.lifecycleStatus,
				Status:          tc.status,
			},
		)

		require.NoError(t, err)
		require.Equal(t, tc.lifecycleStatus, *clusterInRegistry.LifecycleStatus)
		require.Equal(
			t,
			tc.status.CurrentVersion,
			clusterInRegistry.Status.CurrentVersion,
		)
		require.Equal(
			t,
			tc.status.LastVersion,
			clusterInRegistry.Status.LastVersion,
		)
		require.Equal(
			t,
			tc.status.NextVersion,
			clusterInRegistry.Status.NextVersion,
		)
	}
}

// A single provider is sent to the registry, so it does not return the
// clusters of all other providers.
func TestListClustersFiltersByASingleProviderOnTheServer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		providers []string
		want      string
	}{
		{"one provider", []string{"zalando-nebius"}, "zalando-nebius"},
		{"no provider", nil, ""},
		// the registry takes one provider: with two, the filter stays on the client
		{"two providers", []string{"zalando-aws", "zalando-eks"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotProvider string
			var queried bool
			mux := http.NewServeMux()
			mux.HandleFunc("/kubernetes-clusters", func(res http.ResponseWriter, req *http.Request) {
				queried = true
				gotProvider = req.URL.Query().Get("provider")
				res.Header().Set("Content-Type", "application/json")
				_, _ = res.Write([]byte(`{"items":[]}`))
			})
			mux.HandleFunc("/infrastructure-accounts", func(res http.ResponseWriter, _ *http.Request) {
				res.Header().Set("Content-Type", "application/json")
				_, _ = res.Write([]byte(`{"items":[]}`))
			})
			ts := httptest.NewServer(mux)
			defer ts.Close()

			u, err := url.Parse(ts.URL)
			require.NoError(t, err)
			reg := NewHTTPRegistry(u, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"}), nil)

			_, err = reg.ListClusters(Filter{Providers: tc.providers})
			require.NoError(t, err)
			require.True(t, queried)
			require.Equal(t, tc.want, gotProvider)
		})
	}
}
