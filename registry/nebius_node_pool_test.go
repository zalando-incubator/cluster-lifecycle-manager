package registry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/cluster-registry/models"
)

func TestNebiusNodePoolFromFileRegistry(t *testing.T) {
	previous := fileClusters
	fileClusters = &FileRegistryData{}
	t.Cleanup(func() { fileClusters = previous })
	path := filepath.Join(t.TempDir(), "clusters.yaml")
	contents := `clusters:
- id: registry-id
  alias: test
  local_id: test
  api_server_url: https://kubernetes.example.com
  infrastructure_account: aws:123456789012
  provider: zalando-nebius
  node_pools:
  - name: gpu-1
    profile: worker-gpu
    instance_types: ["1gpu-16vcpu-200gb"]
    discount_strategy: none
    min_size: 0
    max_size: 2
    config_items:
      nebius_platform: gpu-h200-sxm
      nebius_gpu_dra: "true"
`
	require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
	clusters, err := NewFileRegistry(path).ListClusters(Filter{})
	require.NoError(t, err)
	require.Len(t, clusters, 1)
	require.Len(t, clusters[0].NodePools, 1)
	pool := clusters[0].NodePools[0]
	require.Equal(t, "gpu-1", pool.Name)
	require.Equal(t, "worker-gpu", pool.Profile)
	require.Equal(t, []ec2types.InstanceType{"1gpu-16vcpu-200gb"}, pool.InstanceTypes)
	require.Equal(t, "gpu-h200-sxm", pool.ConfigItems["nebius_platform"])
	require.Equal(t, int64(2), pool.MaxSize)
}

func TestNebiusNodePoolFromHTTPRegistry(t *testing.T) {
	pool, err := convertFromNodePoolModel(&models.NodePool{
		Name: aws.String("gpu-1"), Profile: aws.String("worker-gpu"), DiscountStrategy: aws.String("none"),
		InstanceTypes: []string{"1gpu-16vcpu-200gb"}, MinSize: aws.Int64(0), MaxSize: aws.Int64(2),
		ConfigItems: map[string]string{"nebius_platform": "gpu-h200-sxm"},
	})
	require.NoError(t, err)
	require.Equal(t, "gpu-1", pool.Name)
	require.Equal(t, []ec2types.InstanceType{"1gpu-16vcpu-200gb"}, pool.InstanceTypes)
	require.Equal(t, "gpu-h200-sxm", pool.ConfigItems["nebius_platform"])
}
