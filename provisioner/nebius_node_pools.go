package provisioner

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
)

var nebiusResourceName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_-]*[A-Za-z0-9])?$`)

type nebiusTofuNodePool struct {
	Kind             string  `json:"kind"`
	Platform         string  `json:"platform"`
	Preset           string  `json:"preset"`
	MinSize          int64   `json:"min_size"`
	MaxSize          int64   `json:"max_size"`
	DiskSizeGiB      int64   `json:"disk_size_gib"`
	GPUDRA           bool    `json:"gpu_dra"`
	GPUDriversPreset *string `json:"gpu_drivers_preset"`
}

// applyNebiusTofuConfigItems maps individual cluster settings to the typed
// variables expected by the channel module. Unrelated config items may contain
// secrets and must not be forwarded to OpenTofu.
func applyNebiusTofuConfigItems(items map[string]string, vars map[string]any) error {
	for _, field := range []struct{ configItem, variable string }{
		{"nebius_project_id", "project_id"},
		{"nebius_cluster_name", "cluster_name"},
		{"nebius_kubernetes_version", "kubernetes_version"},
		{"nebius_subnet_id", "subnet_id"},
	} {
		if value, ok := items[field.configItem]; ok {
			if value == "" || strings.TrimSpace(value) != value {
				return fmt.Errorf("%s must be nonempty and have no surrounding whitespace", field.configItem)
			}
			vars[field.variable] = value
		}
	}
	if raw, ok := items["nebius_public_endpoint_allowed_cidrs"]; ok {
		cidrs := strings.Split(raw, ",")
		for i, cidr := range cidrs {
			cidrs[i] = strings.TrimSpace(cidr)
			if _, err := netip.ParsePrefix(cidrs[i]); err != nil {
				return fmt.Errorf("nebius_public_endpoint_allowed_cidrs must be a nonempty comma-separated list of valid CIDRs: %w", err)
			}
		}
		vars["public_endpoint_allowed_cidrs"] = cidrs
	}
	if raw, ok := items["nebius_oidc_providers"]; ok {
		var providers []map[string]any
		if err := json.Unmarshal([]byte(raw), &providers); err != nil || providers == nil {
			return fmt.Errorf("nebius_oidc_providers must be a JSON array of objects")
		}
		for _, provider := range providers {
			if provider == nil {
				return fmt.Errorf("nebius_oidc_providers must be a JSON array of objects")
			}
		}
		vars["oidc_providers"] = providers
	}
	return nil
}

// nebiusTofuVariables maps only explicitly supported pool fields to OpenTofu.
// Other inherited config items can contain secrets and must not enter state.
func nebiusTofuVariables(cluster *api.Cluster) (map[string]any, error) {
	vars := map[string]any{}
	if err := applyNebiusTofuConfigItems(cluster.ConfigItems, vars); err != nil {
		return nil, err
	}
	if _, ok := vars["cluster_name"]; !ok {
		vars["cluster_name"] = cluster.Alias
	}
	clusterName, ok := vars["cluster_name"].(string)
	if !ok || len(clusterName) > 63 || !nebiusResourceName.MatchString(clusterName) {
		return nil, fmt.Errorf("nebius cluster_name must be 1-63 letters, digits, hyphens or underscores and start and end with a letter or digit")
	}
	allowEmpty := cluster.ConfigItems["nebius_allow_empty_node_pools"]
	if allowEmpty != "" && allowEmpty != "true" && allowEmpty != "false" {
		return nil, fmt.Errorf("nebius_allow_empty_node_pools must be true or false")
	}
	if len(cluster.NodePools) == 0 && allowEmpty != "true" {
		return nil, fmt.Errorf("at least one Nebius node pool is required; set nebius_allow_empty_node_pools to true to explicitly manage a cluster without node pools")
	}
	pools := make(map[string]nebiusTofuNodePool, len(cluster.NodePools))
	for _, pool := range cluster.NodePools {
		if pool == nil {
			return nil, fmt.Errorf("nebius node pool must not be null")
		}
		if !nebiusResourceName.MatchString(pool.Name) || len(clusterName)+1+len(pool.Name) > 63 {
			return nil, fmt.Errorf("nebius node pool %q must have a valid name and its cluster-name prefix must fit within 63 characters", pool.Name)
		}
		if _, exists := pools[pool.Name]; exists {
			return nil, fmt.Errorf("duplicate nebius node pool name %q", pool.Name)
		}
		var kind string
		switch pool.Profile {
		case "worker-default":
			kind = "cpu"
		case "worker-gpu":
			kind = "gpu"
		default:
			return nil, fmt.Errorf("nebius node pool %q has unsupported profile %q; use worker-default or worker-gpu", pool.Name, pool.Profile)
		}
		if pool.DiscountStrategy != "none" {
			return nil, fmt.Errorf("nebius node pool %q only supports discount_strategy none", pool.Name)
		}
		if len(pool.InstanceTypes) != 1 || strings.TrimSpace(string(pool.InstanceTypes[0])) == "" || strings.TrimSpace(string(pool.InstanceTypes[0])) != string(pool.InstanceTypes[0]) {
			return nil, fmt.Errorf("nebius node pool %q requires exactly one nonempty preset in instance_types", pool.Name)
		}
		platform := pool.ConfigItems["nebius_platform"]
		if platform == "" || strings.TrimSpace(platform) != platform {
			return nil, fmt.Errorf("nebius node pool %q requires a nonempty nebius_platform", pool.Name)
		}
		if pool.MinSize < 0 || pool.MaxSize < pool.MinSize {
			return nil, fmt.Errorf("nebius node pool %q requires 0 <= min_size <= max_size", pool.Name)
		}
		diskSize := int64(128)
		if raw, ok := pool.ConfigItems["nebius_disk_size_gib"]; ok {
			var err error
			diskSize, err = strconv.ParseInt(raw, 10, 64)
			if err != nil || diskSize <= 0 {
				return nil, fmt.Errorf("nebius node pool %q requires a positive integer nebius_disk_size_gib", pool.Name)
			}
		}
		item := nebiusTofuNodePool{Kind: kind, Platform: platform, Preset: string(pool.InstanceTypes[0]), MinSize: pool.MinSize, MaxSize: pool.MaxSize, DiskSizeGiB: diskSize}
		if kind == "gpu" {
			item.GPUDRA = true
			if raw, ok := pool.ConfigItems["nebius_gpu_dra"]; ok {
				if raw != "true" && raw != "false" {
					return nil, fmt.Errorf("nebius node pool %q requires nebius_gpu_dra to be true or false", pool.Name)
				}
				item.GPUDRA = raw == "true"
			}
			if driver := pool.ConfigItems["nebius_gpu_drivers_preset"]; driver != "" {
				if strings.TrimSpace(driver) != driver {
					return nil, fmt.Errorf("nebius node pool %q has an invalid nebius_gpu_drivers_preset", pool.Name)
				}
				item.GPUDriversPreset = &driver
			}
		} else {
			for _, key := range []string{"nebius_gpu_dra", "nebius_gpu_drivers_preset"} {
				if _, exists := pool.ConfigItems[key]; exists {
					return nil, fmt.Errorf("nebius node pool %q cannot set %s on a CPU pool", pool.Name, key)
				}
			}
		}
		pools[pool.Name] = item
	}
	vars["node_pools"] = pools
	return vars, nil
}
