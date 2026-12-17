package provisioner

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
)

func testNebiusCPUPool() *api.NodePool {
	return &api.NodePool{Name: "cpu-1", Profile: "worker-default", DiscountStrategy: "none", MinSize: 1, MaxSize: 3,
		InstanceTypes: []ec2types.InstanceType{"4vcpu-16gb"}, ConfigItems: map[string]string{"nebius_platform": "cpu-d3", "unrelated_secret": "pool-secret"}}
}

func testNebiusGPUPool() *api.NodePool {
	return &api.NodePool{Name: "gpu-1", Profile: "worker-gpu", DiscountStrategy: "none", MinSize: 0, MaxSize: 2,
		InstanceTypes: []ec2types.InstanceType{"1gpu-16vcpu-200gb"}, ConfigItems: map[string]string{
			"nebius_platform": "gpu-h200-sxm", "nebius_disk_size_gib": "256", "nebius_gpu_dra": "false", "nebius_gpu_drivers_preset": "cuda13.0",
		}}
}

func TestNebiusTofuVariablesFromNodePools(t *testing.T) {
	cluster := &api.Cluster{Alias: "cluster", NodePools: []*api.NodePool{testNebiusCPUPool(), testNebiusGPUPool()}, ConfigItems: map[string]string{
		"nebius_cluster_name": "override", "nebius_project_id": "project",
	}}
	vars, err := nebiusTofuVariables(cluster)
	require.NoError(t, err)
	require.Equal(t, "override", vars["cluster_name"])
	require.Equal(t, "project", vars["project_id"])
	require.Equal(t, map[string]nebiusTofuNodePool{
		"cpu-1": {Kind: "cpu", Platform: "cpu-d3", Preset: "4vcpu-16gb", MinSize: 1, MaxSize: 3, DiskSizeGiB: 128},
		"gpu-1": {Kind: "gpu", Platform: "gpu-h200-sxm", Preset: "1gpu-16vcpu-200gb", MinSize: 0, MaxSize: 2, DiskSizeGiB: 256, GPUDRA: false, GPUDriversPreset: aws.String("cuda13.0")},
	}, vars["node_pools"])

	// Omitted optional GPU settings default to DRA enabled and no driver preset.
	delete(cluster.NodePools[1].ConfigItems, "nebius_gpu_dra")
	delete(cluster.NodePools[1].ConfigItems, "nebius_gpu_drivers_preset")
	vars, err = nebiusTofuVariables(cluster)
	require.NoError(t, err)
	gpu := vars["node_pools"].(map[string]nebiusTofuNodePool)["gpu-1"]
	require.True(t, gpu.GPUDRA)
	require.Nil(t, gpu.GPUDriversPreset)
}

func TestNebiusTofuVariablesFromIndividualConfigItems(t *testing.T) {
	cluster := &api.Cluster{Alias: "original", NodePools: []*api.NodePool{testNebiusCPUPool()}, ConfigItems: map[string]string{
		"nebius_project_id":                    "new-project",
		"nebius_cluster_name":                  "new-name",
		"nebius_kubernetes_version":            "1.36",
		"nebius_subnet_id":                     "subnet-example",
		"nebius_public_endpoint_allowed_cidrs": " 192.0.2.0/24, 2001:db8::/32 ",
		"nebius_oidc_providers":                `[{"name":"example","url":"https://issuer.example","audiences":["nebius-k8s"],"username_claim":"sub","username_prefix":"example:"}]`,
		"unrelated_secret":                     "cluster-secret",
	}}
	vars, err := nebiusTofuVariables(cluster)
	require.NoError(t, err)
	require.Equal(t, "new-project", vars["project_id"])
	require.Equal(t, "new-name", vars["cluster_name"])
	require.Equal(t, "1.36", vars["kubernetes_version"])
	require.Equal(t, "subnet-example", vars["subnet_id"])
	require.Equal(t, []string{"192.0.2.0/24", "2001:db8::/32"}, vars["public_endpoint_allowed_cidrs"])
	require.Equal(t, []map[string]any{{"name": "example", "url": "https://issuer.example", "audiences": []any{"nebius-k8s"}, "username_claim": "sub", "username_prefix": "example:"}}, vars["oidc_providers"])
	require.NotContains(t, vars, "unrelated_secret")
}

func TestNebiusTofuIgnoresUnrelatedConfigItems(t *testing.T) {
	cluster := &api.Cluster{Alias: "cluster", NodePools: []*api.NodePool{testNebiusCPUPool()}, ConfigItems: map[string]string{
		"nebius_project_id":     "project",
		"nebius_tofu_variables": `{"project_id":"other","custom_variable":"secret"}`,
	}}
	vars, err := nebiusTofuVariables(cluster)
	require.NoError(t, err)
	require.Equal(t, "project", vars["project_id"])
	require.NotContains(t, vars, "nebius_tofu_variables")
	require.NotContains(t, vars, "custom_variable")
	delete(cluster.ConfigItems, "nebius_project_id")
	vars, err = nebiusTofuVariables(cluster)
	require.NoError(t, err)
	require.NotContains(t, vars, "project_id")
}

func TestNebiusTofuIndividualConfigItemValidation(t *testing.T) {
	for _, tc := range []struct {
		name, key, value, message string
	}{
		{"empty project", "nebius_project_id", "", "nebius_project_id"},
		{"project whitespace", "nebius_project_id", " project", "nebius_project_id"},
		{"empty cluster name", "nebius_cluster_name", "", "nebius_cluster_name"},
		{"empty version", "nebius_kubernetes_version", "", "nebius_kubernetes_version"},
		{"empty subnet", "nebius_subnet_id", "", "nebius_subnet_id"},
		{"empty cidrs", "nebius_public_endpoint_allowed_cidrs", "", "nebius_public_endpoint_allowed_cidrs"},
		{"invalid cidr", "nebius_public_endpoint_allowed_cidrs", "192.0.2.1", "nebius_public_endpoint_allowed_cidrs"},
		{"trailing comma", "nebius_public_endpoint_allowed_cidrs", "192.0.2.0/24,", "nebius_public_endpoint_allowed_cidrs"},
		{"invalid providers", "nebius_oidc_providers", "{}", "nebius_oidc_providers"},
		{"null providers", "nebius_oidc_providers", "null", "nebius_oidc_providers"},
		{"null provider entry", "nebius_oidc_providers", "[null]", "nebius_oidc_providers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &api.Cluster{Alias: "cluster", NodePools: []*api.NodePool{testNebiusCPUPool()}, ConfigItems: map[string]string{tc.key: tc.value}}
			_, err := nebiusTofuVariables(cluster)
			require.ErrorContains(t, err, tc.message)
		})
	}
	cluster := &api.Cluster{Alias: "cluster", NodePools: []*api.NodePool{testNebiusCPUPool()}, ConfigItems: map[string]string{"nebius_oidc_providers": "[]"}}
	vars, err := nebiusTofuVariables(cluster)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{}, vars["oidc_providers"])
}

func TestNebiusTofuPoolNamesAreStableKeys(t *testing.T) {
	cpu, gpu := testNebiusCPUPool(), testNebiusGPUPool()
	cluster := &api.Cluster{Alias: "cluster", NodePools: []*api.NodePool{cpu, gpu}}
	vars, err := nebiusTofuVariables(cluster)
	require.NoError(t, err)
	original := vars["node_pools"].(map[string]nebiusTofuNodePool)

	cluster.NodePools = []*api.NodePool{gpu, cpu}
	vars, err = nebiusTofuVariables(cluster)
	require.NoError(t, err)
	require.Equal(t, original, vars["node_pools"])

	cluster.NodePools = []*api.NodePool{cpu}
	vars, err = nebiusTofuVariables(cluster)
	require.NoError(t, err)
	require.Equal(t, map[string]nebiusTofuNodePool{"cpu-1": original["cpu-1"]}, vars["node_pools"])

	secondGPU := testNebiusGPUPool()
	secondGPU.Name = "gpu-2"
	cluster.NodePools = append(cluster.NodePools, secondGPU)
	vars, err = nebiusTofuVariables(cluster)
	require.NoError(t, err)
	pools := vars["node_pools"].(map[string]nebiusTofuNodePool)
	require.Equal(t, original["cpu-1"], pools["cpu-1"])
	require.Equal(t, original["gpu-1"], pools["gpu-2"])
}

func TestNebiusTofuVariablesValidateNodePools(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		change        func(*api.Cluster)
	}{
		{"invalid cluster name", "cluster_name", func(c *api.Cluster) { c.Alias = "bad/name" }},
		{"empty pools", "at least one", func(c *api.Cluster) { c.NodePools = nil }},
		{"invalid allow empty", "must be true or false", func(c *api.Cluster) { c.ConfigItems["nebius_allow_empty_node_pools"] = "yes" }},
		{"nil pool", "must not be null", func(c *api.Cluster) { c.NodePools = []*api.NodePool{nil} }},
		{"invalid name", "valid name", func(c *api.Cluster) { c.NodePools[0].Name = "bad/name" }},
		{"long resource name", "63 characters", func(c *api.Cluster) { c.NodePools[0].Name = strings.Repeat("x", 60) }},
		{"duplicate name", "duplicate", func(c *api.Cluster) { c.NodePools = append(c.NodePools, testNebiusCPUPool()) }},
		{"profile", "unsupported profile", func(c *api.Cluster) { c.NodePools[0].Profile = "master" }},
		{"discount", "discount_strategy none", func(c *api.Cluster) { c.NodePools[0].DiscountStrategy = "spot" }},
		{"no preset", "exactly one", func(c *api.Cluster) { c.NodePools[0].InstanceTypes = nil }},
		{"multiple presets", "exactly one", func(c *api.Cluster) { c.NodePools[0].InstanceTypes = append(c.NodePools[0].InstanceTypes, "other") }},
		{"blank preset", "exactly one", func(c *api.Cluster) { c.NodePools[0].InstanceTypes[0] = " " }},
		{"missing platform", "nebius_platform", func(c *api.Cluster) { delete(c.NodePools[0].ConfigItems, "nebius_platform") }},
		{"invalid platform", "nebius_platform", func(c *api.Cluster) { c.NodePools[0].ConfigItems["nebius_platform"] = "cpu-d3 " }},
		{"negative min", "min_size", func(c *api.Cluster) { c.NodePools[0].MinSize = -1 }},
		{"inverted sizes", "min_size", func(c *api.Cluster) { c.NodePools[0].MaxSize = 0 }},
		{"invalid disk", "positive integer", func(c *api.Cluster) { c.NodePools[0].ConfigItems["nebius_disk_size_gib"] = "0" }},
		{"noninteger disk", "positive integer", func(c *api.Cluster) { c.NodePools[0].ConfigItems["nebius_disk_size_gib"] = "1.5" }},
		{"gpu option on cpu", "CPU pool", func(c *api.Cluster) { c.NodePools[0].ConfigItems["nebius_gpu_dra"] = "true" }},
		{"invalid gpu dra", "nebius_gpu_dra", func(c *api.Cluster) {
			c.NodePools = []*api.NodePool{testNebiusGPUPool()}
			c.NodePools[0].ConfigItems["nebius_gpu_dra"] = "yes"
		}},
		{"invalid gpu driver", "nebius_gpu_drivers_preset", func(c *api.Cluster) {
			c.NodePools = []*api.NodePool{testNebiusGPUPool()}
			c.NodePools[0].ConfigItems["nebius_gpu_drivers_preset"] = "cuda13.0 "
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &api.Cluster{Alias: "cluster", NodePools: []*api.NodePool{testNebiusCPUPool()}, ConfigItems: map[string]string{}}
			tc.change(cluster)
			_, err := nebiusTofuVariables(cluster)
			require.ErrorContains(t, err, tc.message)
		})
	}
	cluster := &api.Cluster{Alias: "cluster", ConfigItems: map[string]string{"nebius_allow_empty_node_pools": "true"}}
	vars, err := nebiusTofuVariables(cluster)
	require.NoError(t, err)
	require.Empty(t, vars["node_pools"])
}
