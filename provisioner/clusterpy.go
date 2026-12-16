package provisioner

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/cenkalti/backoff"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/channel"
	"github.com/zalando-incubator/cluster-lifecycle-manager/config"
	awsUtils "github.com/zalando-incubator/cluster-lifecycle-manager/pkg/aws"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/aws/eks"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/cluster-registry/models"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/decrypter"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/kubernetes"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/updatestrategy"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/util"
	"github.com/zalando-incubator/cluster-lifecycle-manager/registry"
	"github.com/zalando-incubator/kube-ingress-aws-controller/certs"
	"golang.org/x/oauth2"
	"gopkg.in/yaml.v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	etcdStackFileName                  = "stack.yaml"
	clusterStackFileName               = "cluster.yaml"
	etcdStackNameDefault               = "etcd-cluster-etcd"
	etcdStackNameConfigItemKey         = "etcd_stack_name"
	defaultNamespace                   = "default"
	tagNameKubernetesClusterPrefix     = "kubernetes.io/cluster/"
	subnetELBRoleTagName               = "kubernetes.io/role/elb"
	subnetNodeRoleTagName              = "kubernetes.io/role/node"
	subnetInternalNodeRoleTagName      = "kubernetes.io/role/internal-node"
	subnetPodRoleTagName               = "kubernetes.io/role/pod"
	resourceLifecycleShared            = "shared"
	resourceLifecycleOwned             = "owned"
	mainStackTagKey                    = "cluster-lifecycle-controller.zalando.org/main-stack"
	stackTagValueTrue                  = "true"
	subnetsConfigItemKey               = "subnets"
	subnetsValueKey                    = "subnets"
	subnetIPV6CIDRsKey                 = "subnet_ipv6_cidrs"
	nodeSubnetsMaxNodesKey             = "node_subnets_max_nodes"
	nodeSubnetsUsablePercentConfigItem = "node_subnet_usable_percent"
	defaultNodeSubnetsUsablePercent    = 90
	availabilityZonesConfigItemKey     = "availability_zones"
	availabilityZonesValueKey          = "availability_zones"
	vpcIDConfigItemKey                 = "vpc_id"
	subnetAllAZName                    = "*"
	maxApplyRetries                    = 15
	configKeyUpdateStrategy            = "update_strategy"
	updateStrategyRolling              = "rolling"
	updateStrategyCLC                  = "clc"
	defaultMaxRetryTime                = 5 * time.Minute
	clcPollingInterval                 = 10 * time.Second
	clusterStackOutputKey              = "ClusterStackOutputs"
	decommissionNodeNoScheduleTaintKey = "decommission_node_no_schedule_taint"
	customSubnetTag                    = "zalando.org/custom-subnet"
	etcdKMSKeyAlias                    = "alias/etcd-cluster"
	karpenterNodePoolProfile           = "worker-karpenter"

	applicationTagKey = "application"
	componentTagKey   = "component"
)

type clusterpyProvisioner struct {
	awsConfigOptions []func(*awsconfig.LoadOptions) error
	secretDecrypter  decrypter.Decrypter
	assumedRole      string
	dryRun           bool
	tokenSource      oauth2.TokenSource
	applyOnly        bool
	updateStrategy   config.UpdateStrategy
	registry         registry.Registry
	removeVolumes    bool
	manageEtcdStack  bool
}

// New returns the provisioner for both zalando-aws and zalando-eks clusters.
// tokenSource is only used for zalando-aws; EKS builds its own from the AWS
// config.
func New(
	tokenSource oauth2.TokenSource,
	secretDecrypter decrypter.Decrypter,
	assumedRole string,
	awsConfigOptions []func(*awsconfig.LoadOptions) error,
	clusterRegistry registry.Registry,
	options *Options,
) Provisioner {
	p := &clusterpyProvisioner{
		awsConfigOptions: awsConfigOptions,
		assumedRole:      assumedRole,
		secretDecrypter:  secretDecrypter,
		tokenSource:      tokenSource,
		registry:         clusterRegistry,
	}
	if options != nil {
		p.dryRun = options.DryRun
		p.applyOnly = options.ApplyOnly
		p.updateStrategy = options.UpdateStrategy
		p.removeVolumes = options.RemoveVolumes
		p.manageEtcdStack = options.ManageEtcdStack
	}
	return p
}

// Provision creates or updates the cluster.
func (p *clusterpyProvisioner) Provision(
	ctx context.Context,
	logger *log.Entry,
	cluster *api.Cluster,
	channelConfig channel.Config,
) error {
	if err := checkProvider(cluster); err != nil {
		return err
	}

	awsAdapter, err := p.setupAWSAdapter(ctx, logger, cluster)
	if err != nil {
		return fmt.Errorf("failed to setup AWS Adapter: %v", err)
	}

	logger.Infof("clusterpy: Prepare for provisioning cluster %s (%s)..", cluster.ID, cluster.LifecycleStatus)

	// EKS has no etcd stack and no master nodes of its own
	isEKS := cluster.Provider == api.ZalandoEKSProvider
	manageEtcdStack := p.manageEtcdStack && !isEKS
	manageMasterNodes := !isEKS

	// create or update the AWS side of the cluster
	infra, err := p.provisionInfrastructure(ctx, logger, awsAdapter, cluster, channelConfig, manageEtcdStack)
	if err != nil {
		return err
	}

	// EKS only knows its API server and CA after the cluster stack exists
	var caData []byte
	if isEKS {
		caData, err = p.discoverEKS(ctx, awsAdapter, cluster)
		if err != nil {
			return err
		}
	}

	// create the node pools and apply the manifests; for zalando-aws the master
	// node pool is what brings the API server up, EKS already has one
	return p.configureCluster(ctx, logger, awsAdapter, p.clusterTokenSource(awsAdapter, cluster), cluster, channelConfig, infra, caData, manageMasterNodes)
}

// Decommission deletes the cluster. A EKS cluster that no longer exists is
// treated as already deleted.
func (p *clusterpyProvisioner) Decommission(
	ctx context.Context,
	logger *log.Entry,
	cluster *api.Cluster,
) error {
	if err := checkProvider(cluster); err != nil {
		return err
	}

	awsAdapter, err := p.setupAWSAdapter(ctx, logger, cluster)
	if err != nil {
		return fmt.Errorf("failed to setup AWS Adapter: %v", err)
	}

	// EKS needs its API server and CA to clean up the Kubernetes side
	var caData []byte
	if cluster.Provider == api.ZalandoEKSProvider {
		caData, err = resolveEKSCluster(ctx, awsAdapter, cluster)
		if isEKSClusterNotFound(err) {
			logger.Infof("EKS cluster not found: %s", cluster.ID)
			return nil
		}
		if err != nil {
			return err
		}
	}

	return p.deleteCluster(ctx, logger, awsAdapter, p.clusterTokenSource(awsAdapter, cluster), cluster, caData)
}

// checkProvider fails for providers this provisioner doesn't handle, before
// anything in AWS is touched.
func checkProvider(cluster *api.Cluster) error {
	if cluster.Provider != api.ZalandoAWSProvider && cluster.Provider != api.ZalandoEKSProvider {
		return ErrProviderNotSupported
	}
	return nil
}

// resolveEKSCluster sets the cluster's API server URL from the EKS cluster and
// returns its CA data.
func resolveEKSCluster(ctx context.Context, awsAdapter *awsAdapter, cluster *api.Cluster) ([]byte, error) {
	details, caData, err := lookupEKSCluster(ctx, awsAdapter, cluster)
	if err != nil {
		return nil, err
	}
	cluster.APIServerURL = details.Endpoint
	return caData, nil
}

// clusterTokenSource returns the token source for talking to the cluster API:
// EKS derives it from the AWS config, zalando-aws uses the injected one.
func (p *clusterpyProvisioner) clusterTokenSource(adapter *awsAdapter, cluster *api.Cluster) oauth2.TokenSource {
	if cluster.Provider == api.ZalandoEKSProvider {
		return eks.NewTokenSource(adapter.config, cluster.Alias)
	}
	return p.tokenSource
}

type manifestPackage struct {
	name      string
	manifests []*kubernetes.ResourceManifest
}

func (p *clusterpyProvisioner) updateDefaults(cluster *api.Cluster, channelConfig channel.Config, adapter *awsAdapter, instanceTypes *awsUtils.InstanceTypes) error {
	defaultsFiles, err := channelConfig.DefaultsManifests()
	if err != nil {
		return err
	}

	withoutConfigItems := *cluster
	withoutConfigItems.ConfigItems = make(map[string]string)

	allDefaults := make(map[string]string)

	for _, file := range defaultsFiles {
		result, err := renderSingleTemplate(file, &withoutConfigItems, nil, nil, adapter, instanceTypes)
		if err != nil {
			return err
		}

		var defaults map[string]string
		err = yaml.Unmarshal([]byte(result), &defaults)
		if err != nil {
			return fmt.Errorf("failed to unmarshal defaults file %s: %w", file.Path, err)
		}

		for k, v := range defaults {
			allDefaults[k] = v
		}
	}

	for k, v := range allDefaults {
		if _, ok := cluster.ConfigItems[k]; !ok {
			cluster.ConfigItems[k] = v
		}
	}

	return nil
}

// decryptConfigItems tries to decrypt encrypted config items in the cluster
// config and modifies the passed cluster config so encrypted items has been
// decrypted.
func (p *clusterpyProvisioner) decryptConfigItems(ctx context.Context, cluster *api.Cluster) error {
	for key, item := range cluster.ConfigItems {
		plaintext, err := p.secretDecrypter.Decrypt(ctx, item)
		if err != nil {
			return fmt.Errorf("failed to decrypt config-item: %s: %w", key, err)
		}
		cluster.ConfigItems[key] = plaintext
	}
	return nil
}

// propagateConfigItemsToNodePools propagates cluster-wide config items
// to each node pool unless the node pool defines its own value.
func (p *clusterpyProvisioner) propagateConfigItemsToNodePools(cluster *api.Cluster) {
	for _, nodePool := range cluster.NodePools {
		// If the node pool doesn't define any config items, we need to initialize it here.
		if nodePool.ConfigItems == nil {
			nodePool.ConfigItems = map[string]string{}
		}
		for name, value := range cluster.ConfigItems {
			if _, ok := nodePool.ConfigItems[name]; !ok {
				nodePool.ConfigItems[name] = value
			}
		}
	}
}

// clusterInfra is what provisionInfrastructure hands over to configureCluster.
type clusterInfra struct {
	instanceTypes *awsUtils.InstanceTypes
	values        map[string]interface{}
	bucketName    string
	azInfoNodes   *AZInfo
}

// provisionInfrastructure prepares and creates the AWS side of the cluster
// (subnets, S3 bucket, optional etcd stack and the cluster stack).
func (p *clusterpyProvisioner) provisionInfrastructure(
	ctx context.Context,
	logger *log.Entry,
	awsAdapter *awsAdapter,
	cluster *api.Cluster,
	channelConfig channel.Config,
	manageEtcdStack bool,
) (*clusterInfra, error) {
	// fetch instance data that will be used by all the render functions
	instanceTypes, err := awsUtils.NewInstanceTypesFromAWS(ctx, awsAdapter.ec2Client)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch instance types from AWS")
	}

	// fill in the cluster's config item defaults
	err = p.applyDefaultsToManifests(ctx, awsAdapter, cluster, channelConfig, instanceTypes)
	if err != nil {
		return nil, err
	}

	// get VPC information
	vpc, err := discoverVPC(ctx, awsAdapter, cluster)
	if err != nil {
		return nil, err
	}

	// stop here if the run was cancelled, before looking up subnets
	if err = ctx.Err(); err != nil {
		return nil, err
	}

	// pick the subnets of the VPC for each role
	azs, err := selectAZInfos(ctx, awsAdapter, cluster, aws.ToString(vpc.VpcId))
	if err != nil {
		return nil, err
	}

	// build the template values describing the network
	values, err := networkValues(ctx, awsAdapter, cluster, vpc, azs)
	if err != nil {
		return nil, err
	}

	// create S3 bucket with AWS account ID to ensure uniqueness across
	// accounts
	bucketName := fmt.Sprintf(clmCFBucketPattern, strings.TrimPrefix(cluster.InfrastructureAccount, "aws:"), cluster.Region)
	err = awsAdapter.createS3Bucket(ctx, bucketName)
	if err != nil {
		return nil, err
	}

	// create or update the etcd stack
	if manageEtcdStack {
		err = provisionEtcdStack(ctx, logger, awsAdapter, cluster, channelConfig, values, bucketName, instanceTypes)
		if err != nil {
			return nil, err
		}
	}

	// stop here if the run was cancelled, before touching the cluster stack
	if err = ctx.Err(); err != nil {
		return nil, err
	}

	// create or update the cluster stack and expose its outputs to the templates
	outputs, err := createOrUpdateClusterStack(ctx, channelConfig, cluster, values, awsAdapter, bucketName, instanceTypes)
	if err != nil {
		return nil, err
	}
	values[clusterStackOutputKey] = outputs

	// don't hand over to configureCluster if the run was cancelled meanwhile
	if err = ctx.Err(); err != nil {
		return nil, err
	}

	return &clusterInfra{
		instanceTypes: instanceTypes,
		values:        values,
		bucketName:    bucketName,
		azInfoNodes:   azs.nodes,
	}, nil
}

// discoverVPC returns the cluster's VPC, falling back to the default VPC
// (and recording its ID in the config items) when none is configured.
func discoverVPC(ctx context.Context, awsAdapter *awsAdapter, cluster *api.Cluster) (*ec2types.Vpc, error) {
	vpcID, ok := cluster.ConfigItems[vpcIDConfigItemKey]
	if ok {
		return awsAdapter.GetVPC(ctx, vpcID)
	}

	vpc, err := awsAdapter.GetDefaultVPC(ctx)
	if err != nil {
		return nil, err
	}
	cluster.ConfigItems[vpcIDConfigItemKey] = aws.ToString(vpc.VpcId)
	return vpc, nil
}

// azInfos holds the best subnet of each AZ for every subnet role.
type azInfos struct {
	lbs, nodes, internalNodes, pods *AZInfo
}

// selectAZInfos picks the subnets of the VPC for each role, honoring the
// subnets and availability zones config items.
func selectAZInfos(ctx context.Context, awsAdapter *awsAdapter, cluster *api.Cluster, vpcID string) (*azInfos, error) {
	subnets, err := awsAdapter.GetSubnets(ctx, vpcID)
	if err != nil {
		return nil, err
	}

	if err = ctx.Err(); err != nil {
		return nil, err
	}

	subnets = filterSubnets(subnets, subnetNot(isCustomSubnet))

	// if subnets are defined in the config items, filter the subnet list
	if subnetIDs, ok := cluster.ConfigItems[subnetsConfigItemKey]; ok {
		ids := strings.Split(subnetIDs, ",")
		subnets = filterSubnets(subnets, subnetIDIncluded(ids))
		if len(subnets) != len(ids) {
			return nil, fmt.Errorf("invalid or unknown subnets; desired %v", ids)
		}
	}

	// find the best subnet for each AZ
	azs := &azInfos{
		lbs:           selectSubnetIDs(subnets, subnetELBRoleTagName),
		nodes:         selectSubnetIDs(subnets, subnetNodeRoleTagName),
		internalNodes: selectSubnetIDs(subnets, subnetInternalNodeRoleTagName),
		pods:          selectSubnetIDs(subnets, subnetPodRoleTagName),
	}

	// if availability zones are defined, filter the subnet list
	if azNames, ok := cluster.ConfigItems[availabilityZonesConfigItemKey]; ok {
		names := strings.Split(azNames, ",")
		azs.lbs = azs.lbs.RestrictAZs(names)
		azs.nodes = azs.nodes.RestrictAZs(names)
		azs.internalNodes = azs.internalNodes.RestrictAZs(names)
	}

	// optional config item to hard-code subnets. This is useful for
	// migrating between subnets.
	if _, ok := cluster.ConfigItems[subnetsConfigItemKey]; !ok {
		cluster.ConfigItems[subnetsConfigItemKey] = azs.nodes.SubnetsByAZ()[subnetAllAZName]
	}

	return azs, nil
}

// findLoadBalancerCertID returns the ID of the certificate that best matches
// the API server host.
func findLoadBalancerCertID(ctx context.Context, awsAdapter *awsAdapter, apiServerURL string) (string, error) {
	apiURL, err := url.Parse(apiServerURL)
	if err != nil {
		return "", err
	}

	certificates, err := awsAdapter.GetCertificates(ctx)
	if err != nil {
		return "", err
	}

	cert, err := certs.FindBestMatchingCertificate(certificates, apiURL.Host)
	if err != nil {
		return "", err
	}
	return cert.ID(), nil
}

// networkValues builds the template values describing the cluster's network.
func networkValues(ctx context.Context, awsAdapter *awsAdapter, cluster *api.Cluster, vpc *ec2types.Vpc, azs *azInfos) (map[string]interface{}, error) {
	// TODO: should this be done like this or via a config item?
	hostedZone, err := util.GetHostedZone(cluster.APIServerURL)
	if err != nil {
		return nil, err
	}

	loadBalancerCertID, err := findLoadBalancerCertID(ctx, awsAdapter, cluster.APIServerURL)
	if err != nil {
		return nil, err
	}

	vpcIPv6CIDRs := make([]string, 0, len(vpc.Ipv6CidrBlockAssociationSet))
	for _, ipv6Cidr := range vpc.Ipv6CidrBlockAssociationSet {
		vpcIPv6CIDRs = append(vpcIPv6CIDRs, aws.ToString(ipv6Cidr.Ipv6CidrBlock))
	}

	// The number of nodes the node subnets can hold, for clusters where
	// this is the limit instead of a pod CIDR.
	usablePercent, err := nodeSubnetsUsablePercent(cluster)
	if err != nil {
		return nil, err
	}

	maxNodes, err := azs.nodes.MaxNodes(usablePercent)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate the max number of nodes of the node subnets: %w", err)
	}

	return map[string]interface{}{
		subnetsValueKey:             azs.nodes.SubnetsByAZ(),
		availabilityZonesValueKey:   azs.nodes.AvailabilityZones(),
		subnetIPV6CIDRsKey:          strings.Join(azs.nodes.SubnetIPv6CIDRs(), ","),
		"lb_subnets":                azs.lbs.SubnetsByAZ(),
		"internal_node_subnets":     azs.internalNodes.SubnetsByAZ(),
		"pod_subnets":               azs.pods.SubnetsByAZ(),
		"hosted_zone":               hostedZone,
		"load_balancer_certificate": loadBalancerCertID,
		"vpc_ipv4_cidr":             aws.ToString(vpc.CidrBlock),
		"vpc_ipv6_cidrs":            vpcIPv6CIDRs,
		nodeSubnetsMaxNodesKey:      maxNodes,
	}, nil
}

// provisionEtcdStack creates or updates the etcd stack and records its KMS key
// in values.
func provisionEtcdStack(ctx context.Context, logger *log.Entry, awsAdapter *awsAdapter, cluster *api.Cluster, channelConfig channel.Config, values map[string]interface{}, bucketName string, instanceTypes *awsUtils.InstanceTypes) error {
	etcdKMSKeyARN, err := awsAdapter.resolveKeyID(ctx, etcdKMSKeyAlias)
	if err != nil {
		return err
	}
	values["etcd_kms_key_arn"] = etcdKMSKeyARN

	return createOrUpdateEtcdStack(ctx, logger, channelConfig, cluster, values, etcdKMSKeyARN, awsAdapter, bucketName, instanceTypes)
}

// configureCluster creates the node pools and applies the manifests on top of
// the existing infrastructure. For zalando-aws the master node pool is what
// brings the API server up, EKS already has one from the cluster stack.
func (p *clusterpyProvisioner) configureCluster(
	ctx context.Context,
	logger *log.Entry,
	awsAdapter *awsAdapter,
	tokenSource oauth2.TokenSource,
	cluster *api.Cluster,
	channelConfig channel.Config,
	infra *clusterInfra,
	caData []byte,
	manageMasterNodes bool,
) error {
	if err := cluster.InitOIDCProvider(); err != nil {
		return err
	}

	deletions, cfDeletions, err := renderDeletions(channelConfig, cluster, infra, awsAdapter)
	if err != nil {
		return err
	}

	err = applyCFManifests(ctx, logger, awsAdapter, channelConfig, cluster, infra.values, infra.bucketName)
	if err != nil {
		return err
	}

	// TODO: having it this late means late feedback on invalid manifests
	manifests, err := renderManifests(channelConfig, cluster, infra.values, awsAdapter, infra.instanceTypes)
	if err != nil {
		return err
	}

	caProvisioner, karProvisioner, err := newNodePoolProvisioners(logger, awsAdapter, tokenSource, cluster, channelConfig, infra, caData)
	if err != nil {
		return err
	}

	// group node pools based on their profile e.g. master
	nodePoolGroups := groupNodePools(logger, cluster, caProvisioner, karProvisioner, tokenSource)

	updater, err := p.updater(logger, awsAdapter, tokenSource, cluster, caData)
	if err != nil {
		return err
	}

	if manageMasterNodes {
		err = nodePoolGroups["masters"].provisionNodePoolGroup(ctx, infra.values, updater, cluster, p.applyOnly)
		if err != nil {
			return err
		}
	}

	err = nodePoolGroups["workers"].provisionNodePoolGroup(ctx, infra.values, updater, cluster, p.applyOnly)
	if err != nil {
		return err
	}

	err = p.apply(ctx, logger, tokenSource, cluster, awsAdapter, deletions, cfDeletions, manifests, caData)
	if err != nil {
		return err
	}

	err = nodePoolGroups["karpenterPools"].provisionNodePoolGroup(ctx, infra.values, updater, cluster, p.applyOnly)
	if err != nil {
		return err
	}

	// clean up removed node pools
	err = caProvisioner.Reconcile(ctx, updater)
	if err != nil {
		return err
	}
	return karProvisioner.Reconcile(ctx, updater)
}

// renderDeletions renders the deletions manifests to find out if they're valid.
func renderDeletions(channelConfig channel.Config, cluster *api.Cluster, infra *clusterInfra, awsAdapter *awsAdapter) (*deletions, *cfDeletions, error) {
	deletions, err := parseDeletions(channelConfig, cluster, infra.values, awsAdapter, infra.instanceTypes)
	if err != nil {
		return nil, nil, err
	}

	cfDeletions, err := parseCFDeletions(channelConfig, cluster, infra.values, awsAdapter, infra.instanceTypes)
	if err != nil {
		return nil, nil, err
	}
	return deletions, cfDeletions, nil
}

// newNodePoolRenderer returns the template renderer shared by both node pool
// provisioners; only the user data encoding differs.
func newNodePoolRenderer(logger *log.Entry, awsAdapter *awsAdapter, cluster *api.Cluster, channelConfig channel.Config, infra *clusterInfra, encodeUserData bool) NodePoolTemplateRenderer {
	return NodePoolTemplateRenderer{
		awsAdapter:     awsAdapter,
		config:         channelConfig,
		cluster:        cluster,
		bucketName:     infra.bucketName,
		logger:         logger,
		encodeUserData: encodeUserData,
		instanceTypes:  infra.instanceTypes,
	}
}

func newNodePoolProvisioners(logger *log.Entry, awsAdapter *awsAdapter, tokenSource oauth2.TokenSource, cluster *api.Cluster, channelConfig channel.Config, infra *clusterInfra, caData []byte) (*AWSNodePoolProvisioner, *KarpenterNodePoolProvisioner, error) {
	caProvisioner := &AWSNodePoolProvisioner{
		NodePoolTemplateRenderer: newNodePoolRenderer(logger, awsAdapter, cluster, channelConfig, infra, true),
		azInfo:                   infra.azInfoNodes,
	}

	karProvisioner, err := NewKarpenterNodePoolProvisioner(
		newNodePoolRenderer(logger, awsAdapter, cluster, channelConfig, infra, false),
		tokenSource,
		caData,
	)
	if err != nil {
		return nil, nil, err
	}
	return caProvisioner, karProvisioner, nil
}

func createOrUpdateEtcdStack(
	ctx context.Context,
	logger *log.Entry,
	config channel.Config,
	cluster *api.Cluster,
	values map[string]interface{},
	etcdKmsKeyARN string,
	adapter *awsAdapter,
	bucketName string,
	instanceTypes *awsUtils.InstanceTypes,
) error {

	template, err := config.EtcdManifest(etcdStackFileName)
	if err != nil {
		return err
	}

	etcdStackName := etcdStackNameDefault

	if v, ok := cluster.ConfigItems[etcdStackNameConfigItemKey]; ok {
		etcdStackName = v
	}

	renderer := &FilesRenderer{
		awsAdapter:    adapter,
		cluster:       cluster,
		config:        config,
		directory:     "etcd",
		nodePool:      nil,
		instanceTypes: instanceTypes,
	}
	etcdInstanceInfo, err := instanceTypes.InstanceInfo(ec2types.InstanceType(cluster.ConfigItems["etcd_instance_type"]))
	if err != nil {
		return err
	}
	values["etcd_instance_type_info"] = etcdInstanceInfo

	s3Path, err := renderer.RenderAndUploadFiles(ctx, values, bucketName, etcdKmsKeyARN)
	if err != nil {
		return err
	}

	logger.Debugf("Uploaded generated files to %s", s3Path)
	values[s3GeneratedFilesPathValuesKey] = s3Path

	rendered, err := renderSingleTemplate(template, cluster, nil, values, adapter, instanceTypes)
	if err != nil {
		return err
	}

	tags := map[string]string{
		applicationTagKey: "kubernetes",
		componentTagKey:   "etcd-cluster",
	}

	err = adapter.applyStack(ctx, etcdStackName, rendered, "", tags, true, &stackPolicy{
		Statements: []stackPolicyStatement{
			{
				Effect:    stackPolicyEffectAllow,
				Action:    []stackPolicyAction{stackPolicyActionUpdateAll},
				Principal: stackPolicyPrincipalAll,
				Resource:  []string{"*"},
			},
			{
				Effect:    stackPolicyEffectDeny,
				Action:    []stackPolicyAction{stackPolicyActionUpdateReplace, stackPolicyActionUpdateDelete},
				Principal: stackPolicyPrincipalAll,
				Condition: &stackPolicyCondition{
					StringEquals: stackPolicyConditionStringEquals{
						ResourceType: []string{"AWS::AutoScaling::AutoScalingGroup", "AWS::S3::Bucket", "AWS::IAM::Role"},
					},
				},
			},
		},
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, maxWaitTimeout)
	defer cancel()
	err = adapter.waitForStack(ctx, waitTime, etcdStackName)
	if err != nil {
		return err
	}

	return nil
}

func applyCFManifests(ctx context.Context, logger *log.Entry, adapter *awsAdapter, config channel.Config, cluster *api.Cluster, values map[string]any, bucketName string) error {
	manifests, err := config.CFManifests()
	if err != nil {
		return err
	}

	for _, manifest := range manifests {
		moduleName := extractModuleFromPath(manifest.Path)
		logger := logger.WithField("module", moduleName)

		rendered, err := renderSingleTemplate(manifest, cluster, nil, values, adapter, nil)
		if err != nil {
			return fmt.Errorf("failed to render manifest %s: %w", manifest.Path, err)
		}

		// If there's no content we skip the manifest (after remarshaling to strip comments)
		remarshaled, err := remarshalYAML(rendered)
		if err != nil {
			return fmt.Errorf("failed to remarshal manifest %s: %w", manifest.Path, err)
		}

		if remarshaled == "" {
			logger.Debugf("Skipping empty CloudFormation manifest: %s", manifest.Path)
			continue
		}

		cfManifest, err := parseCFTemplate(rendered)
		if err != nil {
			return fmt.Errorf("failed to parse stack for manifest %s: %w", manifest.Path, err)
		}

		cfManifest.Template = rendered
		cfManifest.Path = manifest.Path

		err = adapter.applyCFManifest(ctx, cfManifest, cluster.Name(), bucketName)
		if err != nil {
			return fmt.Errorf("failed to apply stack for manifest %s: %w", manifest.Path, err)
		}

		logger.Infof("%s applied", cfManifest.Metadata.StackName)

		ctx, cancel := context.WithTimeout(ctx, maxWaitTimeout)
		defer cancel()
		err = adapter.waitForStack(ctx, waitTime, cfManifest.Metadata.StackName)
		if err != nil {
			return fmt.Errorf("failed to wait for stack for manifest %s: %w", manifest.Path, err)
		}
	}

	return nil
}

func createOrUpdateClusterStack(ctx context.Context, config channel.Config, cluster *api.Cluster, values map[string]interface{}, adapter *awsAdapter, bucketName string, instanceTypes *awsUtils.InstanceTypes) (map[string]string, error) {
	template, err := config.StackManifest(clusterStackFileName)
	if err != nil {
		return nil, err
	}

	rendered, err := renderSingleTemplate(template, cluster, nil, values, adapter, instanceTypes)
	if err != nil {
		return nil, err
	}

	err = adapter.applyClusterStack(ctx, cluster.LocalID, rendered, cluster, bucketName)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, maxWaitTimeout)
	defer cancel()
	err = adapter.waitForStack(ctx, waitTime, cluster.LocalID)
	if err != nil {
		return nil, err
	}

	clusterStack, err := adapter.getStackByName(ctx, cluster.LocalID)
	if err != nil {
		return nil, err
	}

	outputs := map[string]string{}
	for _, o := range clusterStack.Outputs {
		outputs[aws.ToString(o.OutputKey)] = aws.ToString(o.OutputValue)
	}

	return outputs, nil
}

// nodeSubnetsUsablePercent returns the percentage of the addresses in the node
// subnets which can be used by nodes, as configured by the
// `node_subnet_usable_percent` config item. It falls back to a default if the
// config item is not set.
func nodeSubnetsUsablePercent(cluster *api.Cluster) (int64, error) {
	value, ok := cluster.ConfigItems[nodeSubnetsUsablePercentConfigItem]
	if !ok {
		return defaultNodeSubnetsUsablePercent, nil
	}

	percent, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid value for %s: %q: %v", nodeSubnetsUsablePercentConfigItem, value, err)
	}

	return percent, nil
}

func filterSubnets(subnets []ec2types.Subnet, filter func(*ec2types.Subnet) bool) []ec2types.Subnet {
	var filtered []ec2types.Subnet
	for _, subnet := range subnets {
		if filter(&subnet) {
			filtered = append(filtered, subnet)
		}
	}

	return filtered
}

func subnetIDIncluded(ids []string) func(*ec2types.Subnet) bool {
	return func(subnet *ec2types.Subnet) bool {
		for _, id := range ids {
			if aws.ToString(subnet.SubnetId) == id {
				return true
			}
		}

		return false
	}
}

func isCustomSubnet(subnet *ec2types.Subnet) bool {
	for _, tag := range subnet.Tags {
		if aws.ToString(tag.Key) == customSubnetTag {
			return true
		}
	}

	return false
}

func subnetNot(predicate func(*ec2types.Subnet) bool) func(*ec2types.Subnet) bool {
	return func(s *ec2types.Subnet) bool {
		return !predicate(s)
	}
}

// selectSubnetIDs finds the best suiting subnets based on tag for each AZ.
//
// It follows almost the same logic for finding subnets as the
// kube-controller-manager when finding subnets for ELBs used for services of
// type LoadBalancer.
// https://github.com/kubernetes/kubernetes/blob/65efeee64f772e0f38037e91a677138a335a7570/pkg/cloudprovider/providers/aws/aws.go#L2949-L3027
func selectSubnetIDs(subnets []ec2types.Subnet, tag string) *AZInfo {
	subnetsByAZ := make(map[string]ec2types.Subnet)
	for _, subnet := range subnets {
		az := aws.ToString(subnet.AvailabilityZone)

		existing, ok := subnetsByAZ[az]
		if !ok {
			subnetsByAZ[az] = subnet
			continue
		}

		// prefer subnet with a tag
		existingTags := tagsToMap(existing.Tags)
		subnetTags := tagsToMap(subnet.Tags)
		_, existingHasTag := existingTags[tag]
		_, subnetHasTag := subnetTags[tag]

		if existingHasTag != subnetHasTag {
			if subnetHasTag {
				subnetsByAZ[az] = subnet
			}
			continue
		}

		// If we have two subnets for the same AZ we arbitrarily choose
		// the one that is first lexicographically.
		if strings.Compare(aws.ToString(existing.SubnetId), aws.ToString(subnet.SubnetId)) > 0 {
			subnetsByAZ[az] = subnet
		}
	}

	result := make(map[string]SubnetInfo, len(subnetsByAZ))
	for az, subnet := range subnetsByAZ {
		subnetInfo := SubnetInfo{
			SubnetID:       aws.ToString(subnet.SubnetId),
			SubnetIPV4CIDR: aws.ToString(subnet.CidrBlock),
		}
		for _, ipv6Cidr := range subnet.Ipv6CidrBlockAssociationSet {
			subnetInfo.SubnetIPV6CIDRs = append(subnetInfo.SubnetIPV6CIDRs, aws.ToString(ipv6Cidr.Ipv6CidrBlock))
		}
		result[az] = subnetInfo
	}

	return &AZInfo{subnets: result}
}

// deleteCluster deletes the cluster's infrastructure. Cleaning up the
// Kubernetes side is best effort, failures deleting AWS resources are returned.
func (p *clusterpyProvisioner) deleteCluster(
	ctx context.Context,
	logger *log.Entry,
	awsAdapter *awsAdapter,
	tokenSource oauth2.TokenSource,
	cluster *api.Cluster,
	caData []byte,
) error {
	logger.Infof("Decommissioning cluster: %s (%s)", cluster.Alias, cluster.ID)

	// stop the controllers so they don't recreate what we delete next
	p.downscaleKubeSystem(ctx, logger, cluster, tokenSource, caData)

	// the karpenter controller is gone, so clean up its ec2 resources
	decommissionKarpenterNodes(ctx, logger, awsAdapter, cluster)

	// delete all cluster infrastructure stacks
	err := p.deleteClusterStacksUntilGone(ctx, awsAdapter, cluster)
	if err != nil {
		return err
	}

	// EKS leaves VPC CNI ENIs behind that block the deletion of the main stack
	if cluster.Provider == api.ZalandoEKSProvider {
		if err := awsAdapter.DeleteLeakedAWSVPCCNIENIs(ctx, cluster); err != nil {
			return err
		}
	}

	// delete the main cluster stack
	err = awsAdapter.DeleteStack(ctx, &cftypes.Stack{StackName: aws.String(cluster.LocalID)})
	if err != nil {
		return err
	}

	if p.removeVolumes {
		return p.removeEBSVolumesWithRetry(ctx, awsAdapter, cluster)
	}
	return nil
}

// downscaleKubeSystem scales down the kube-system deployments, retrying a few
// times. This is done to ensure controllers stop running so they don't
// recreate resources we delete afterwards. A failure is only logged.
func (p *clusterpyProvisioner) downscaleKubeSystem(ctx context.Context, logger *log.Entry, cluster *api.Cluster, tokenSource oauth2.TokenSource, caData []byte) {
	err := backoff.Retry(
		func() error {
			err := p.downscaleDeployments(ctx, logger, cluster, tokenSource, caData, "kube-system")
			if err != nil {
				logger.Debugf("Failed to downscale deployments, will retry: %s", err.Error())
			}
			return err
		},
		backoff.WithMaxRetries(backoff.NewConstantBackOff(10*time.Second), 5))
	if err != nil {
		logger.Errorf("Unable to downscale the deployments, proceeding anyway: %v", err)
	}
}

// decommissionKarpenterNodes terminates the ec2 instances of the karpenter node
// pools. A failure is only logged.
func decommissionKarpenterNodes(ctx context.Context, logger *log.Entry, awsAdapter *awsAdapter, cluster *api.Cluster) {
	ec2Backend := updatestrategy.NewEC2NodePoolBackend(cluster, awsAdapter.config, nil)
	err := ec2Backend.DecommissionKarpenterNodes(ctx)
	if err != nil {
		logger.Errorf("Unable to decommission karpenter node-pools, proceeding anyway: %v", err)
	}
}

// deleteClusterStacksUntilGone deletes the cluster's infrastructure stacks and
// repeats until none are left. This makes E2E tests and deletions less flaky:
// we scale down kube-ingress-aws-controller and delete the CF stacks right
// after, but while its pod is still running it breaks the CF deletion.
func (p *clusterpyProvisioner) deleteClusterStacksUntilGone(ctx context.Context, awsAdapter *awsAdapter, cluster *api.Cluster) error {
	var err error
	numberOfStacks := 1
	for i := 0; i < maxApplyRetries && numberOfStacks != 0; i++ {
		err = p.deleteClusterStacks(ctx, awsAdapter, cluster)
		cfstacks, err2 := p.listClusterStacks(ctx, awsAdapter, cluster)
		if err2 != nil {
			return err2
		}
		numberOfStacks = len(cfstacks)
	}
	return err
}

// removeEBSVolumesWithRetry deletes the cluster's EBS volumes, retrying while
// they are still detaching.
func (p *clusterpyProvisioner) removeEBSVolumesWithRetry(ctx context.Context, awsAdapter *awsAdapter, cluster *api.Cluster) error {
	backoffCfg := backoff.NewExponentialBackOff()
	backoffCfg.MaxElapsedTime = defaultMaxRetryTime
	return backoff.Retry(
		func() error {
			return p.removeEBSVolumes(ctx, awsAdapter, cluster)
		},
		backoffCfg)
}

func (p *clusterpyProvisioner) removeEBSVolumes(ctx context.Context, awsAdapter *awsAdapter, cluster *api.Cluster) error {
	clusterTag := fmt.Sprintf("kubernetes.io/cluster/%s", cluster.Name())
	volumes, err := awsAdapter.GetVolumes(ctx, map[string]string{clusterTag: "owned"})
	if err != nil {
		return err
	}

	for _, volume := range volumes {
		switch volume.State {
		case ec2types.VolumeStateDeleted, ec2types.VolumeStateDeleting:
			// skip
		case ec2types.VolumeStateAvailable:
			err := awsAdapter.DeleteVolume(ctx, aws.ToString(volume.VolumeId))
			if err != nil {
				return fmt.Errorf("failed to delete EBS volume %s: %s", aws.ToString(volume.VolumeId), err)
			}
		default:
			return fmt.Errorf("unable to delete EBS volume %s: volume in state %s", aws.ToString(volume.VolumeId), volume.State)
		}
	}

	return nil
}

// waitForAPIServer waits a cluster API server to be ready. It's considered
// ready when it's reachable.
func waitForAPIServer(logger *log.Entry, cluster *api.Cluster, maxTimeout time.Duration, tokenSource oauth2.TokenSource) error {
	logger.Infof("Waiting for API Server to be reachable")
	client := &http.Client{}
	timeout := time.Now().UTC().Add(maxTimeout)

	for time.Now().UTC().Before(timeout) {
		req, err := http.NewRequest(http.MethodGet, cluster.APIServerURL+"/readyz", nil)
		if err != nil {
			return err
		}

		token, err := tokenSource.Token()
		if err != nil {
			return err
		}

		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token.AccessToken))

		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			return nil
		}

		logger.Debugf("Waiting for API Server to be reachable")

		time.Sleep(15 * time.Second)
	}

	return fmt.Errorf("%q was not ready after %s", cluster.APIServerURL, maxTimeout.String())
}

// setupAWSAdapter sets up the AWS Adapter used for communicating with AWS.
func (p *clusterpyProvisioner) setupAWSAdapter(ctx context.Context, logger *log.Entry, cluster *api.Cluster) (*awsAdapter, error) {
	infrastructureAccount := strings.Split(cluster.InfrastructureAccount, ":")
	if len(infrastructureAccount) != 2 {
		return nil, fmt.Errorf("clusterpy: Unknown format for infrastructure account '%s", cluster.InfrastructureAccount)
	}

	if infrastructureAccount[0] != "aws" {
		return nil, fmt.Errorf("clusterpy: Cannot work with cloud provider '%s", infrastructureAccount[0])
	}

	roleArn := p.assumedRole
	if roleArn != "" {
		roleArn = fmt.Sprintf("arn:aws:iam::%s:role/%s", infrastructureAccount[1], p.assumedRole)
	}

	awsConfigOptions := p.awsConfigOptions
	awsConfigOptions = append(awsConfigOptions, awsconfig.WithRegion(cluster.Region))

	cfg, err := awsUtils.Config(ctx, roleArn, awsConfigOptions...)
	if err != nil {
		return nil, err
	}

	adapter := newAWSAdapter(logger, cluster.Region, cfg, p.dryRun)
	err = adapter.VerifyAccount(ctx, cluster.InfrastructureAccount)
	if err != nil {
		return nil, err
	}

	return adapter, nil
}

// applyDefaultsToManifests applies the default values to all manifests's Config
// Items.
func (p *clusterpyProvisioner) applyDefaultsToManifests(
	ctx context.Context,
	adapter *awsAdapter,
	cluster *api.Cluster,
	channelConfig channel.Config,
	instanceTypes *awsUtils.InstanceTypes,
) error {
	err := p.updateDefaults(cluster, channelConfig, adapter, instanceTypes)
	if err != nil {
		return fmt.Errorf("unable to read configuration defaults: %v", err)
	}

	err = p.decryptConfigItems(ctx, cluster)
	if err != nil {
		return fmt.Errorf("unable to decrypt config items: %v", err)
	}

	p.propagateConfigItemsToNodePools(cluster)

	return nil
}

func (p *clusterpyProvisioner) updater(
	logger *log.Entry,
	awsAdapter *awsAdapter,
	tokenSource oauth2.TokenSource,
	cluster *api.Cluster,
	decodedCA []byte,
) (updatestrategy.UpdateStrategy, error) {

	// allow clusters to override their update strategy.
	// use global update strategy if cluster doesn't define one.
	updateStrategy, ok := cluster.ConfigItems[configKeyUpdateStrategy]
	if !ok {
		updateStrategy = p.updateStrategy.Strategy
	}

	drainConfig := &updatestrategy.DrainConfig{
		ForceEvictionGracePeriod:       p.updateStrategy.ForceEvictionGracePeriod,
		MinPodLifetime:                 p.updateStrategy.MinPodLifetime,
		MinHealthyPDBSiblingLifetime:   p.updateStrategy.MinHealthyPDBSiblingLifetime,
		MinUnhealthyPDBSiblingLifetime: p.updateStrategy.MinUnhealthyPDBSiblingLifetime,
		ForceEvictionInterval:          p.updateStrategy.ForceEvictionInterval,
		PollInterval:                   p.updateStrategy.PollInterval,
	}

	client, err := kubernetes.NewClient(
		cluster.APIServerURL,
		tokenSource,
		decodedCA,
	)
	if err != nil {
		return nil, err
	}

	// setup updater

	// allow clusters to override their drain settings
	for _, setting := range []struct {
		key string
		fn  func(duration time.Duration)
	}{
		{"drain_grace_period", func(v time.Duration) { drainConfig.ForceEvictionGracePeriod = v }},
		{"drain_min_pod_lifetime", func(v time.Duration) { drainConfig.MinPodLifetime = v }},
		{"drain_min_healthy_sibling_lifetime", func(v time.Duration) { drainConfig.MinHealthyPDBSiblingLifetime = v }},
		{"drain_min_unhealthy_sibling_lifetime", func(v time.Duration) { drainConfig.MinUnhealthyPDBSiblingLifetime = v }},
		{"drain_force_evict_interval", func(v time.Duration) { drainConfig.ForceEvictionInterval = v }},
		{"drain_poll_interval", func(v time.Duration) { drainConfig.PollInterval = v }},
	} {
		if value, ok := cluster.ConfigItems[setting.key]; ok {
			parsed, err := time.ParseDuration(value)
			if err != nil {
				return nil, fmt.Errorf("invalid value for %s: %v", setting.key, err)
			}
			setting.fn(parsed)
		}
	}

	noScheduleTaint := false
	if v := cluster.ConfigItems[decommissionNodeNoScheduleTaintKey]; v == "true" {
		noScheduleTaint = true
	}

	controllerClient, err := kubernetes.NewControllerClient(
		cluster.APIServerURL,
		tokenSource,
		decodedCA,
	)
	if err != nil {
		return nil, err
	}

	additionalBackends := map[string]updatestrategy.ProviderNodePoolsBackend{
		karpenterNodePoolProfile: updatestrategy.NewEC2NodePoolBackend(cluster, awsAdapter.config, updatestrategy.NewKarpenterNodePoolClient(controllerClient)),
	}

	asgBackend := updatestrategy.NewASGNodePoolsBackend(cluster, awsAdapter.config)
	poolBackend := updatestrategy.NewProfileNodePoolsBackend(asgBackend, additionalBackends)
	poolManager := updatestrategy.NewKubernetesNodePoolManager(logger, client, poolBackend, drainConfig, noScheduleTaint)

	var updater updatestrategy.UpdateStrategy
	switch updateStrategy {
	case updateStrategyRolling:
		updater = updatestrategy.NewRollingUpdateStrategy(logger, poolManager, 3)
	case updateStrategyCLC:
		updater = updatestrategy.NewCLCUpdateStrategy(logger, poolManager, clcPollingInterval)
	default:
		return nil, fmt.Errorf("unknown update strategy: %s", p.updateStrategy)
	}

	return updater, nil
}

// downscaleDeployments scales down all deployments of a cluster in the
// specified namespace.
func (p *clusterpyProvisioner) downscaleDeployments(
	ctx context.Context,
	logger *log.Entry,
	cluster *api.Cluster,
	tokenSource oauth2.TokenSource,
	caData []byte,
	namespace string,
) error {
	client, err := kubernetes.NewClient(
		cluster.APIServerURL,
		tokenSource,
		caData,
	)
	if err != nil {
		return err
	}

	deployments, err := client.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}

	for _, deployment := range deployments.Items {
		if int32Value(deployment.Spec.Replicas) == 0 {
			continue
		}

		logger.Infof("Scaling down deployment %s/%s", namespace, deployment.Name)
		deployment.Spec.Replicas = int32Ptr(0)
		_, err := client.AppsV1().Deployments(namespace).Update(ctx, &deployment, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
	}

	return nil
}

func (p *clusterpyProvisioner) listClusterStacks(ctx context.Context, adapter *awsAdapter, cluster *api.Cluster) ([]cftypes.Stack, error) {
	includeTags := map[string]string{
		tagNameKubernetesClusterPrefix + cluster.Name(): resourceLifecycleOwned,
	}
	excludeTags := map[string]string{
		mainStackTagKey: stackTagValueTrue,
	}

	return adapter.ListStacks(ctx, includeTags, excludeTags)
}

// deleteClusterStacks deletes all stacks tagged by the cluster id.
func (p *clusterpyProvisioner) deleteClusterStacks(ctx context.Context, adapter *awsAdapter, cluster *api.Cluster) error {
	stacks, err := p.listClusterStacks(ctx, adapter, cluster)
	if err != nil {
		return err
	}
	errorsc := make(chan error, len(stacks))

	for _, stack := range stacks {
		go func(stack cftypes.Stack, errorsc chan error) {
			deleteStack := func() error {
				err := adapter.DeleteStack(ctx, &stack)
				if err != nil {
					return backoff.Permanent(err)
				}
				return nil
			}

			backoffCfg := backoff.NewExponentialBackOff()
			backoffCfg.MaxElapsedTime = defaultMaxRetryTime
			err := backoff.Retry(deleteStack, backoffCfg)
			if err != nil {
				err = fmt.Errorf("failed to delete stack %s: %s", aws.ToString(stack.StackName), err)
			}
			errorsc <- err
		}(stack, errorsc)
	}

	errorStrs := make([]string, 0, len(stacks))
	for i := 0; i < len(stacks); i++ {
		err := <-errorsc
		if err != nil {
			errorStrs = append(errorStrs, err.Error())
		}
	}

	if len(errorStrs) > 0 {
		return errors.New(strings.Join(errorStrs, ", "))
	}

	return nil
}

// hasTag returns true if tag is found in list of tags.
func hasTag(tags []ec2types.Tag, tag ec2types.Tag) bool {
	for _, t := range tags {
		if aws.ToString(t.Key) == aws.ToString(tag.Key) &&
			aws.ToString(t.Value) == aws.ToString(tag.Value) {
			return true
		}
	}
	return false
}

// deletions defines two list of resources to be deleted. One before applying
// all manifests and one after applying all manifests.
type deletions struct {
	PreApply  []*kubernetes.Resource `yaml:"pre_apply"`
	PostApply []*kubernetes.Resource `yaml:"post_apply"`
}

// Deletions deletes the provided kubernetes resources from the cluster.
func (p *clusterpyProvisioner) Deletions(
	ctx context.Context,
	logger *log.Entry,
	tokenSource oauth2.TokenSource,
	cluster *api.Cluster,
	deletions []*kubernetes.Resource,
	caData []byte,
) error {
	k8sClients, err := kubernetes.NewClientsCollection(
		cluster.APIServerURL,
		tokenSource,
		caData,
	)
	if err != nil {
		return err
	}

	for _, deletion := range deletions {
		err := k8sClients.DeleteResource(ctx, logger, deletion)
		if err != nil {
			return err
		}
	}

	return nil
}

// parseDeletions reads and parses the deletions from the config.
func parseDeletions(config channel.Config, cluster *api.Cluster, values map[string]interface{}, adapter *awsAdapter, instanceTypes *awsUtils.InstanceTypes) (*deletions, error) {
	result := &deletions{}

	deletionsFiles, err := config.DeletionsManifests()
	if err != nil {
		return nil, err
	}

	for _, deletionsFile := range deletionsFiles {
		res, err := renderSingleTemplate(deletionsFile, cluster, nil, values, adapter, instanceTypes)
		if err != nil {
			return nil, err
		}

		var deletions deletions
		err = yaml.Unmarshal([]byte(res), &deletions)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal deletions file %s: %w", deletionsFile.Path, err)
		}

		result.PreApply = append(result.PreApply, deletions.PreApply...)
		result.PostApply = append(result.PostApply, deletions.PostApply...)
	}

	return result, nil
}

// cfStackDeletion represents a CloudFormation stack to be deleted with optional selection criteria.
type cfStackDeletion struct {
	StackName string `yaml:"stackName"`
}

// cfDeletions defines two lists of CF stacks to be deleted. One before applying
// all manifests and one after applying all manifests.
type cfDeletions struct {
	PreApply  []*cfStackDeletion `yaml:"pre_apply"`
	PostApply []*cfStackDeletion `yaml:"post_apply"`
}

// CFDeletions deletes the CloudFormation stacks from the account.
func (p *clusterpyProvisioner) CFDeletions(
	ctx context.Context,
	adapter *awsAdapter,
	deletions []*cfStackDeletion,
) error {
	for _, deletion := range deletions {
		err := adapter.DeleteStack(ctx, &cftypes.Stack{
			StackName: &deletion.StackName,
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// parseCFDeletions reads and parses the deletions from the config for cloudformation manifests.
func parseCFDeletions(config channel.Config, cluster *api.Cluster, values map[string]interface{}, adapter *awsAdapter, instanceTypes *awsUtils.InstanceTypes) (*cfDeletions, error) {
	result := &cfDeletions{}

	deletionsFiles, err := config.CFDeletionsManifests()
	if err != nil {
		return nil, err
	}

	for _, deletionsFile := range deletionsFiles {
		res, err := renderSingleTemplate(deletionsFile, cluster, nil, values, adapter, instanceTypes)
		if err != nil {
			return nil, err
		}

		var cfDel cfDeletions
		err = yaml.Unmarshal([]byte(res), &cfDel)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal deletions file %s: %w", deletionsFile.Path, err)
		}

		result.PreApply = append(result.PreApply, cfDel.PreApply...)
		result.PostApply = append(result.PostApply, cfDel.PostApply...)
	}

	return result, nil
}

func remarshalYAML(contents string) (string, error) {
	decoder := yaml.NewDecoder(strings.NewReader(contents))
	result := &bytes.Buffer{}
	encoder := yaml.NewEncoder(result)

	for {
		var obj interface{}
		err := decoder.Decode(&obj)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if obj == nil {
			continue
		}

		err = encoder.Encode(obj)
		if err != nil {
			return "", err
		}
	}

	return result.String(), nil
}

func renderManifests(config channel.Config, cluster *api.Cluster, values map[string]interface{}, adapter *awsAdapter, instanceTypes *awsUtils.InstanceTypes) ([]manifestPackage, error) {
	var result []manifestPackage

	components, err := config.Components()
	if err != nil {
		return nil, err
	}

	for _, component := range components {
		fileData := make(map[string][]byte)
		for _, manifest := range component.Manifests {
			fileData[manifest.Path] = manifest.Contents
		}
		ctx := newTemplateContext(fileData, cluster, nil, values, adapter, instanceTypes)

		var parsedManifests []*kubernetes.ResourceManifest

		for _, manifest := range component.Manifests {
			rendered, err := renderTemplate(ctx, manifest.Path)
			if err != nil {
				return nil, fmt.Errorf("error rendering template %s: %v", manifest.Path, err)
			}

			// We remarshal the manifest here to get rid of references
			remarshaled, err := remarshalYAML(rendered)
			if err != nil {
				return nil, fmt.Errorf("error remarshaling manifest %s: %v", manifest.Path, err)
			}

			// If there's no content we skip the manifest
			if remarshaled == "" {
				log.Debugf("Skipping empty file: %s", manifest.Path)
			} else {
				parsedResourceManifests, err := kubernetes.ParseResourceManifest(remarshaled, manifest.Path)
				if err != nil {
					return nil, fmt.Errorf("error parsing manifest %s: %v", manifest.Path, err)
				}

				parsedManifests = append(parsedManifests, parsedResourceManifests...)
			}
		}

		if len(parsedManifests) > 0 {
			result = append(result, manifestPackage{
				name:      component.Name,
				manifests: parsedManifests,
			})
		}
	}

	return result, nil
}

// apply runs pre-apply deletions, applies pre-rendered manifests and then runs post-apply deletions
func (p *clusterpyProvisioner) apply(
	ctx context.Context,
	logger *log.Entry,
	tokenSource oauth2.TokenSource,
	cluster *api.Cluster,
	adapter *awsAdapter,
	deletions *deletions,
	cfDeletions *cfDeletions,
	renderedManifests []manifestPackage,
	caData []byte,
) error {
	logger.Debugf("Running PreApply deletions (%d)", len(deletions.PreApply))
	err := p.Deletions(
		ctx,
		logger,
		tokenSource,
		cluster,
		deletions.PreApply,
		caData,
	)
	if err != nil {
		return err
	}

	logger.Debugf("Running PreApply CF deletions (%d)", len(cfDeletions.PreApply))
	err = p.CFDeletions(ctx, adapter, cfDeletions.PreApply)
	if err != nil {
		return err
	}

	logger.Debugf("Starting Apply")

	//validating input
	if !strings.HasPrefix(cluster.InfrastructureAccount, "aws:") {
		return fmt.Errorf("wrong format for string InfrastructureAccount: %s", cluster.InfrastructureAccount)
	}

	kubectlApplier, err := kubernetes.NewApplier(kubernetes.NewConfigFromHost(cluster.APIServerURL, tokenSource, caData), maxApplyRetries)
	if err != nil {
		return err
	}

	for _, module := range renderedManifests {
		logger := logger.WithField("module", module.name)

		for _, m := range module.manifests {
			err := kubectlApplier.Apply(ctx, m)
			if err != nil {
				return errors.Wrapf(err, "kubectl apply failed for %s", m.SourceFile)
			}
			logger.Infof("%s/%s %s/%s applied", m.APIVersion, m.Kind, m.Namespace, m.Name)
		}
	}

	logger.Debugf("Running PostApply deletions (%d)", len(deletions.PostApply))
	err = p.Deletions(
		ctx,
		logger,
		tokenSource,
		cluster,
		deletions.PostApply,
		caData,
	)
	if err != nil {
		return err
	}

	logger.Debugf("Running PostApply CF deletions (%d)", len(cfDeletions.PostApply))
	err = p.CFDeletions(ctx, adapter, cfDeletions.PostApply)
	if err != nil {
		return err
	}

	return nil
}

func int32Ptr(i int32) *int32 { return &i }

func int32Value(v *int32) int32 {
	if v != nil {
		return *v
	}
	return 0
}

func extractModuleFromPath(path string) string {
	// Extract the first directory component from the path as the module name
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) > 0 && parts[0] != "" {
		return parts[0]
	}
	return "unknown"
}

type nodePoolGroup struct {
	NodePools   []*api.NodePool
	Provisioner NodePoolProvisioner
	ReadyFn     func() error
}

func groupNodePools(logger *log.Entry, cluster *api.Cluster, caProvisioner *AWSNodePoolProvisioner, karProvisioner *KarpenterNodePoolProvisioner, tokenSource oauth2.TokenSource) map[string]*nodePoolGroup {

	var masters, workers, karpenterPools []*api.NodePool
	for _, nodePool := range cluster.NodePools {
		if nodePool.IsMaster() {
			masters = append(masters, nodePool)
			continue
		}
		if nodePool.IsKarpenter() {
			karpenterPools = append(karpenterPools, nodePool)
			continue
		}

		workers = append(workers, nodePool)
	}

	return map[string]*nodePoolGroup{
		"masters": {
			NodePools:   masters,
			Provisioner: caProvisioner,
			ReadyFn: func() error {
				return waitForAPIServer(
					logger,
					cluster,
					15*time.Minute,
					tokenSource,
				)
			},
		},
		"workers": {
			NodePools:   workers,
			Provisioner: caProvisioner,
			ReadyFn: func() error {
				// TODO: EKS wait for at least one node?
				return nil
			},
		},
		"karpenterPools": {
			NodePools:   karpenterPools,
			Provisioner: karProvisioner,
			ReadyFn: func() error {
				return nil
			},
		},
	}
}

func (npg *nodePoolGroup) provisionNodePoolGroup(ctx context.Context, values map[string]interface{}, updater updatestrategy.UpdateStrategy, cluster *api.Cluster, applyOnly bool) error {
	err := npg.Provisioner.Provision(ctx, npg.NodePools, values)
	if err != nil {
		return err
	}

	// custom function that checks if the node pools are "ready"
	err = npg.ReadyFn()
	if err != nil {
		return err
	}

	if err = ctx.Err(); err != nil {
		return err
	}

	if !applyOnly {
		switch cluster.LifecycleStatus {
		case models.ClusterLifecycleStatusRequested, models.ClusterUpdateLifecycleStatusCreating:
			log.Warnf("New cluster (%s), skipping node pool update", cluster.LifecycleStatus)
		default:
			// update nodes
			for _, nodePool := range npg.NodePools {
				err := updater.Update(ctx, nodePool)
				if err != nil {
					return err
				}

				if err = ctx.Err(); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

const (
	KeyEKSEndpoint      = "eks_endpoint"
	KeyEKSCAData        = "eks_certificate_authority_data"
	KeyEKSOIDCIssuerURL = "eks_oidc_issuer_url"
)

// discoverEKS reads the API server URL, CA and service CIDR that are only
// known once the cluster stack exists, stores them on the cluster (and in the
// registry) and returns the decoded CA data.
func (p *clusterpyProvisioner) discoverEKS(
	ctx context.Context,
	adapter awsInterface,
	cluster *api.Cluster,
) ([]byte, error) {
	details, caData, err := lookupEKSCluster(ctx, adapter, cluster)
	if err != nil {
		return nil, err
	}

	if cluster.ConfigItems == nil {
		cluster.ConfigItems = map[string]string{}
	}

	toUpdate := map[string]string{}
	for k, v := range map[string]string{
		KeyEKSEndpoint:      details.Endpoint,
		KeyEKSCAData:        details.CertificateAuthority,
		KeyEKSOIDCIssuerURL: details.OIDCIssuerURL,
	} {
		if cluster.ConfigItems[k] != v {
			toUpdate[k] = v
		}
	}

	if err := p.registry.UpdateConfigItems(cluster, toUpdate); err != nil {
		return nil, err
	}

	if details.Endpoint != "" {
		cluster.APIServerURL = details.Endpoint
	}
	if details.ServiceCIDR != "" {
		cluster.ConfigItems["service_cidr"] = details.ServiceCIDR
	}

	return caData, nil
}

// lookupEKSCluster returns the details of an EKS cluster and its decoded CA.
func lookupEKSCluster(
	ctx context.Context,
	adapter awsInterface,
	cluster *api.Cluster,
) (*EKSClusterDetails, []byte, error) {
	details, err := adapter.GetEKSClusterDetails(ctx, cluster)
	if err != nil {
		return nil, nil, err
	}
	caData, err := base64.StdEncoding.DecodeString(details.CertificateAuthority)
	if err != nil {
		return nil, nil, err
	}
	return details, caData, nil
}

func isEKSClusterNotFound(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) &&
		apiErr.ErrorCode() == "ResourceNotFoundException" &&
		strings.Contains(apiErr.ErrorMessage(), "No cluster found for name")
}
