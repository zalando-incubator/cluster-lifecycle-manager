package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/channel"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/aws/eks"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/kubernetes"
	"github.com/zalando-incubator/cluster-lifecycle-manager/registry"
	"golang.org/x/oauth2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	deletionsContent = `
pre_apply:
- name: secretary-pre
  namespace: kube-system
  kind: deployment
- name: mate-pre
  kind: priorityclass
- name: options-pre
  namespace: kube-system
  kind: deployment
  propagation_policy: Orphan
post_apply:
- name: secretary-post
  namespace: kube-system
  kind: deployment
- name: mate-post
  kind: priorityclass
- name: options-post
  namespace: kube-system
  kind: deployment
  grace_period_seconds: 10
`

	deletionsContent2 = `
pre_apply:
- name: {{.Cluster.Alias}}-pre
  namespace: templated
  kind: deployment
post_apply:
- name: {{.Cluster.Alias}}-post
  namespace: templated
  kind: deployment
`

	deletionsContent3 = `
pre_apply:
- name: has-no-owner-pre
  namespace: kube-system
  kind: ReplicaSet
  labels:
    foo: bar
    baz: qux
  has_owner: false
- name: require-owner-pre
  namespace: kube-system
  kind: ReplicaSet
  labels:
    foo: bar
    baz: qux
  has_owner: true
`

	deletionsContent4 = `
pre_apply:
- namespace: kube-system
  kind: Deployment
  selector: version != v1
`
)

func TestGetInfrastructureID(t *testing.T) {
	expected := "12345678910"
	awsAccountID := getAWSAccountID(fmt.Sprintf("aws:%s", expected))
	if awsAccountID != expected {
		t.Errorf("expected: %s, got: %s", expected, awsAccountID)
	}
}

func TestHasTag(t *testing.T) {
	for _, tc := range []struct {
		msg      string
		tags     []ec2types.Tag
		tag      ec2types.Tag
		expected bool
	}{
		{
			msg: "test finding tag in list successfully",
			tags: []ec2types.Tag{
				{
					Key:   aws.String("key"),
					Value: aws.String("val"),
				},
			},
			tag: ec2types.Tag{
				Key:   aws.String("key"),
				Value: aws.String("val"),
			},
			expected: true,
		},
		{
			msg: "test both key and value must match",
			tags: []ec2types.Tag{
				{
					Key:   aws.String("key"),
					Value: aws.String("val"),
				},
			},
			tag: ec2types.Tag{
				Key:   aws.String("key"),
				Value: aws.String(""),
			},
			expected: false,
		},
		{
			msg:  "test finding no tag in empty list",
			tags: []ec2types.Tag{},
			tag: ec2types.Tag{
				Key:   aws.String("key"),
				Value: aws.String(""),
			},
			expected: false,
		},
	} {
		t.Run(tc.msg, func(t *testing.T) {
			assert.Equal(t, hasTag(tc.tags, tc.tag), tc.expected)
		})
	}
}

func TestFilterSubnets(tt *testing.T) {
	tt.Run("configured IDs", func(tt *testing.T) {
		for _, tc := range []struct {
			msg             string
			subnets         []ec2types.Subnet
			subnetIDs       []string
			expectedSubnets []ec2types.Subnet
		}{

			{
				msg: "test filtering out a single subnet",
				subnets: []ec2types.Subnet{
					{
						SubnetId: aws.String("id-1"),
					},
					{
						SubnetId: aws.String("id-2"),
					},
				},
				subnetIDs: []string{"id-1"},
				expectedSubnets: []ec2types.Subnet{
					{
						SubnetId: aws.String("id-1"),
					},
				},
			},
			{
				msg: "test filtering invalid subnets",
				subnets: []ec2types.Subnet{
					{
						SubnetId: aws.String("id-1"),
					},
				},
				subnetIDs:       []string{"id-2"},
				expectedSubnets: nil,
			},
		} {
			tt.Run(tc.msg, func(t *testing.T) {
				subnets := filterSubnets(tc.subnets, subnetIDIncluded(tc.subnetIDs))
				require.EqualValues(t, tc.expectedSubnets, subnets)
			})
		}
	})

	tt.Run("ignore custom", func(tt *testing.T) {
		for _, test := range []struct {
			msg                      string
			subnets, expectedSubnets []ec2types.Subnet
		}{{
			msg: "has no custom",
			subnets: []ec2types.Subnet{{
				SubnetId: aws.String("id-1"),
			}, {
				SubnetId: aws.String("id-2"),
			}, {
				SubnetId: aws.String("id-3"),
			}},
			expectedSubnets: []ec2types.Subnet{{
				SubnetId: aws.String("id-1"),
			}, {
				SubnetId: aws.String("id-2"),
			}, {
				SubnetId: aws.String("id-3"),
			}},
		}, {
			msg: "has custom",
			subnets: []ec2types.Subnet{{
				SubnetId: aws.String("id-1"),
			}, {
				SubnetId: aws.String("id-2"),
				Tags: []ec2types.Tag{{
					Key:   aws.String(customSubnetTag),
					Value: aws.String("foo"),
				}},
			}, {
				SubnetId: aws.String("id-3"),
			}},
			expectedSubnets: []ec2types.Subnet{{
				SubnetId: aws.String("id-1"),
			}, {
				SubnetId: aws.String("id-3"),
			}},
		}} {
			tt.Run(test.msg, func(t *testing.T) {
				subnets := filterSubnets(test.subnets, subnetNot(isCustomSubnet))
				require.EqualValues(t, test.expectedSubnets, subnets)
			})
		}
	})
}

func TestPropagateConfigItemsToNodePool(tt *testing.T) {
	for _, tc := range []struct {
		cluster  map[string]string
		nodePool map[string]string
		expected map[string]string
	}{
		{
			cluster:  nil,
			nodePool: nil,
			expected: map[string]string{},
		},
		{
			cluster:  map[string]string{"foo": "bar"},
			nodePool: nil,
			expected: map[string]string{"foo": "bar"},
		},
		{
			cluster:  nil,
			nodePool: map[string]string{"foo": "wambo"},
			expected: map[string]string{"foo": "wambo"},
		},
		{
			cluster:  map[string]string{"foo": "bar"},
			nodePool: map[string]string{"foo": "wambo"},
			expected: map[string]string{"foo": "wambo"},
		},
	} {
		cluster := &api.Cluster{
			ConfigItems: tc.cluster,
			NodePools:   []*api.NodePool{{ConfigItems: tc.nodePool}},
		}

		p := clusterpyProvisioner{}
		p.propagateConfigItemsToNodePools(cluster)
		assert.Equal(tt, tc.expected, cluster.NodePools[0].ConfigItems)
	}
}

func TestLabelsString(t *testing.T) {
	labels := kubernetes.Labels(map[string]string{"key": "value", "foo": "bar"})
	expected := []string{"key=value,foo=bar", "foo=bar,key=value"}
	labelStr := labels.String()
	if labelStr != expected[0] && labelStr != expected[1] {
		t.Errorf("expected labels format: %+v, got %+v", expected, labels)
	}
}

type mockConfig struct {
	deletions   []channel.Manifest
	cfDeletions []channel.Manifest
}

func (c *mockConfig) StackManifest(_ string) (channel.Manifest, error) {
	return channel.Manifest{}, errors.New("unsupported: StackManifest")
}

func (c *mockConfig) EtcdManifest(_ string) (channel.Manifest, error) {
	return channel.Manifest{}, errors.New("unsupported: EtcdManifest")
}

func (c *mockConfig) CFManifests() ([]channel.Manifest, error) {
	return nil, errors.New("unsupported: CFManifests")
}

func (c *mockConfig) NodePoolManifest(_ string, _ string) (channel.Manifest, error) {
	return channel.Manifest{}, errors.New("unsupported: NodePoolManifest")
}

func (c *mockConfig) DefaultsManifests() ([]channel.Manifest, error) {
	return nil, errors.New("unsupported: DefaultsManifests")
}

func (c *mockConfig) DeletionsManifests() ([]channel.Manifest, error) {
	return c.deletions, nil
}

func (c *mockConfig) CFDeletionsManifests() ([]channel.Manifest, error) {
	return c.cfDeletions, nil
}

func (c *mockConfig) Components() ([]channel.Component, error) {
	return nil, errors.New("unsupported: Components")
}

func (c *mockConfig) Delete() error {
	return nil
}

func TestParseDeletions(t *testing.T) {
	cfg := &mockConfig{
		deletions: []channel.Manifest{
			{Path: "deletions.yaml", Contents: []byte(deletionsContent)},
			{Path: "deletions.yaml", Contents: []byte(deletionsContent2)},
			{Path: "deletions.yaml", Contents: []byte(deletionsContent3)},
			{Path: "deletions.yaml", Contents: []byte(deletionsContent4)},
		},
	}

	exampleCluster := &api.Cluster{
		Alias: "foobar",
	}
	orphan := metav1.DeletionPropagation("Orphan")
	gps10 := int64(10)
	yes, no := true, false
	expected := &deletions{
		PreApply: []*kubernetes.Resource{
			{Name: "secretary-pre", Namespace: "kube-system", Kind: "deployment"},
			{Name: "mate-pre", Namespace: "", Kind: "priorityclass"},
			{Name: "options-pre", Namespace: "kube-system", Kind: "deployment", PropagationPolicy: &orphan},
			{Name: "foobar-pre", Namespace: "templated", Kind: "deployment"},
			{Name: "has-no-owner-pre", HasOwner: &no, Namespace: "kube-system", Kind: "ReplicaSet", Labels: map[string]string{"foo": "bar", "baz": "qux"}},
			{Name: "require-owner-pre", HasOwner: &yes, Namespace: "kube-system", Kind: "ReplicaSet", Labels: map[string]string{"foo": "bar", "baz": "qux"}},
			{Namespace: "kube-system", Kind: "Deployment", Selector: "version != v1"},
		},
		PostApply: []*kubernetes.Resource{
			{Name: "secretary-post", Namespace: "kube-system", Kind: "deployment"},
			{Name: "mate-post", Namespace: "", Kind: "priorityclass"},
			{Name: "options-post", Namespace: "kube-system", Kind: "deployment", GracePeriodSeconds: &gps10},
			{Name: "foobar-post", Namespace: "templated", Kind: "deployment"},
		},
	}

	deletions, err := parseDeletions(cfg, exampleCluster, nil, nil, nil)
	require.NoError(t, err)
	require.EqualValues(t, expected, deletions)
}

func TestRemarshalYAML(t *testing.T) {
	for _, tc := range []struct {
		name     string
		source   string
		expected string
	}{
		{
			name: "basic",
			source: `
foo: bar
int: 1
num: 1.111
map:
  a: b
list:
  - 1
  - 2
nil: ~
`,
			expected: `
foo: bar
int: 1
list:
- 1
- 2
map:
  a: b
nil: null
num: 1.111
`,
		},
		{
			name: "references are inlined",
			source: `
value: &foo 123
ref1: *foo
ref2: *foo
`,
			expected: `
ref1: 123
ref2: 123
value: 123
`,
		},
		{
			name: "manifests with multiple documents are parsed correctly",
			source: `
first: 1
---
second: 2
---
`,
			expected: `
first: 1
---
second: 2
`,
		},
		{
			name:     "empty manifest",
			source:   "",
			expected: "",
		},
		{
			name:     "empty manifest with newline",
			source:   "\n",
			expected: "",
		},
		{
			name:     "empty manifest with newlines",
			source:   "\n\n",
			expected: "",
		},
		{
			name: "empty manifest with comments",
			source: `
# this manifest consists only

  # of comments and

    # whitespace lines
`,
			expected: "",
		},
		{
			name:     "empty manifest with multiple documents",
			source:   "---",
			expected: "",
		},
		{
			name:     "empty manifest with multiple documents",
			source:   "\n---",
			expected: "",
		},
		{
			name:     "empty manifest with multiple documents",
			source:   "---\n",
			expected: "",
		},
		{
			name:     "empty manifest with multiple documents",
			source:   "\n---\n",
			expected: "",
		},
		{
			name: "empty manifest with multiple documents and comments",
			source: `

# this multidoc manifest
# consists only


---
  # of comments and

---
    # whitespace lines
---
---

---
`,
			expected: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remarshaled, err := remarshalYAML(tc.source)
			require.NoError(t, err)
			require.Equal(t, strings.TrimPrefix(tc.expected, "\n"), remarshaled)
		})
	}
}

func TestWaitForAPIServer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		responseCode int
	}{
		{
			name:         "test successful response from wait",
			responseCode: 200,
		},
		{
			name:         "test unuccessful response during wait",
			responseCode: 500,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.responseCode)
			}))
			defer ts.Close()

			cluster := &api.Cluster{
				APIServerURL: ts.URL,
			}

			tokenSource := oauth2.StaticTokenSource(&oauth2.Token{})
			err := waitForAPIServer(log.WithField("cluster", "test"), cluster, 1*time.Millisecond, tokenSource)
			if tc.responseCode == http.StatusOK {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestProvisionDoesNotSupportProvider(t *testing.T) {
	cluster := &api.Cluster{
		Provider: "unsupported",
	}

	p := clusterpyProvisioner{}
	err := p.Provision(context.TODO(), nil, cluster, nil)
	assert.Equal(t, ErrProviderNotSupported, err)
}

func TestDecommissionDoesNotSupportProvider(t *testing.T) {
	cluster := &api.Cluster{
		Provider: "unsupported",
	}

	p := clusterpyProvisioner{}
	err := p.Decommission(context.TODO(), nil, cluster)
	assert.Equal(t, ErrProviderNotSupported, err)
}

func TestApplyCFManifests_SkipsEmptyManifests(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rendered string
		skip     bool
	}{
		{
			name:     "empty manifest",
			rendered: "",
			skip:     true,
		},
		{
			name:     "only whitespace",
			rendered: "\n\n  \n",
			skip:     true,
		},
		{
			name:     "only comments",
			rendered: "# comment\n# another comment\n",
			skip:     true,
		},
		{
			name:     "manifest with content",
			rendered: "Metadata:\n  StackName: test-stack",
			skip:     false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remarshaled, err := remarshalYAML(tc.rendered)
			require.NoError(t, err)
			shouldSkip := remarshaled == ""
			assert.Equal(t, tc.skip, shouldSkip)
		})
	}
}

func TestSelectSubnetIDsKeepsIPv4CIDR(t *testing.T) {
	subnets := []ec2types.Subnet{
		{
			SubnetId:         aws.String("subnet-1a"),
			AvailabilityZone: aws.String("eu-central-1a"),
			CidrBlock:        aws.String("10.0.0.0/22"),
			Tags:             []ec2types.Tag{{Key: aws.String(subnetNodeRoleTagName), Value: aws.String("enabled")}},
			Ipv6CidrBlockAssociationSet: []ec2types.SubnetIpv6CidrBlockAssociation{
				{Ipv6CidrBlock: aws.String("2001:db8::/64")},
			},
		},
		{
			// not tagged as a node subnet, so the tagged one is preferred
			SubnetId:         aws.String("subnet-1a-other"),
			AvailabilityZone: aws.String("eu-central-1a"),
			CidrBlock:        aws.String("10.0.4.0/24"),
		},
		{
			SubnetId:         aws.String("subnet-1b"),
			AvailabilityZone: aws.String("eu-central-1b"),
			CidrBlock:        aws.String("10.0.8.0/22"),
			Tags:             []ec2types.Tag{{Key: aws.String(subnetNodeRoleTagName), Value: aws.String("enabled")}},
		},
	}

	azInfo := selectSubnetIDs(subnets, subnetNodeRoleTagName)

	require.Equal(t, map[string]SubnetInfo{
		"eu-central-1a": {SubnetID: "subnet-1a", SubnetIPV4CIDR: "10.0.0.0/22", SubnetIPV6CIDRs: []string{"2001:db8::/64"}},
		"eu-central-1b": {SubnetID: "subnet-1b", SubnetIPV4CIDR: "10.0.8.0/22"},
	}, azInfo.subnets)

	maxNodes, err := azInfo.MaxNodes(100)
	require.NoError(t, err)
	require.EqualValues(t, 2*1019, maxNodes)
}

func TestNodeSubnetsUsablePercent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		configItems   map[string]string
		expected      int64
		expectedError bool
	}{
		{
			name:     "default if not set",
			expected: 90,
		},
		{
			name:        "configured",
			configItems: map[string]string{"node_subnet_usable_percent": "75"},
			expected:    75,
		},
		{
			name:          "error: not a number",
			configItems:   map[string]string{"node_subnet_usable_percent": "foo"},
			expectedError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			percent, err := nodeSubnetsUsablePercent(&api.Cluster{ConfigItems: tc.configItems})
			if tc.expectedError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, tc.expected, percent)
		})
	}
}

type (
	mockAWSAdapter struct{}
	mockRegistry   struct{}
)

func (m *mockAWSAdapter) GetEKSClusterDetails(_ context.Context, _ *api.Cluster) (*EKSClusterDetails, error) {
	return &EKSClusterDetails{
		Endpoint:             "https://api.cluster.local",
		CertificateAuthority: "YmxhaA==",
		OIDCIssuerURL:        "https://oidc.provider.local/id/foo",
	}, nil
}

func (r *mockRegistry) ListClusters(_ registry.Filter) (
	[]*api.Cluster,
	error,
) {
	return []*api.Cluster{}, nil
}

func (r *mockRegistry) UpdateLifecycleStatus(_ *api.Cluster) error {
	return nil
}

func (r *mockRegistry) UpdateConfigItems(_ *api.Cluster, _ map[string]string) error {
	return nil
}

func TestDiscoverEKS(t *testing.T) {
	cluster := &api.Cluster{}
	p := &clusterpyProvisioner{registry: &mockRegistry{}}

	caData, err := p.discoverEKS(context.Background(), &mockAWSAdapter{}, cluster)

	require.NoError(t, err)
	require.Equal(t, []byte("blah"), caData)
	require.Equal(t, "https://api.cluster.local", cluster.APIServerURL)
}

func TestClusterTokenSource(t *testing.T) {
	injected := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "injected"})
	p := &clusterpyProvisioner{tokenSource: injected}
	adapter := &awsAdapter{}

	ts := p.clusterTokenSource(adapter, &api.Cluster{Provider: api.ZalandoAWSProvider})
	assert.Equal(t, injected, ts)

	ts = p.clusterTokenSource(adapter, &api.Cluster{Provider: api.ZalandoEKSProvider, Alias: "foo"})
	assert.IsType(t, &eks.TokenSource{}, ts)
}

func TestIsEKSClusterNotFound(t *testing.T) {
	apiErr := func(code, msg string) error {
		return &smithy.GenericAPIError{Code: code, Message: msg}
	}
	for _, tc := range []struct {
		name     string
		err      error
		expected bool
	}{
		{"nil", nil, false},
		{"not an API error", errors.New("boom"), false},
		{"cluster not found", apiErr("ResourceNotFoundException", "No cluster found for name: foo."), true},
		{"wrapped cluster not found", fmt.Errorf("wrapped: %w", apiErr("ResourceNotFoundException", "No cluster found for name: foo.")), true},
		{"other not found", apiErr("ResourceNotFoundException", "No nodegroup found"), false},
		{"other code", apiErr("AccessDenied", "No cluster found for name: foo."), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, isEKSClusterNotFound(tc.err))
		})
	}
}

type stubEKSAdapter struct {
	details *EKSClusterDetails
	err     error
}

func (s *stubEKSAdapter) GetEKSClusterDetails(_ context.Context, _ *api.Cluster) (*EKSClusterDetails, error) {
	return s.details, s.err
}

func TestLookupEKSCluster(t *testing.T) {
	details := &EKSClusterDetails{Endpoint: "https://api", CertificateAuthority: "YmxhaA=="}

	got, caData, err := lookupEKSCluster(context.Background(), &stubEKSAdapter{details: details}, &api.Cluster{})
	require.NoError(t, err)
	assert.Equal(t, details, got)
	assert.Equal(t, []byte("blah"), caData)

	// adapter error is returned unchanged so callers can inspect it
	boom := errors.New("boom")
	_, _, err = lookupEKSCluster(context.Background(), &stubEKSAdapter{err: boom}, &api.Cluster{})
	assert.Equal(t, boom, err)

	// CA that isn't valid base64
	bad := &EKSClusterDetails{CertificateAuthority: "!!!"}
	_, _, err = lookupEKSCluster(context.Background(), &stubEKSAdapter{details: bad}, &api.Cluster{})
	assert.Error(t, err)
}
