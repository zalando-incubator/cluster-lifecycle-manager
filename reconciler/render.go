package reconciler

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	sourceInterval  = "10m"
	releaseInterval = "10m"

	// Keys of the outputs Secret written by the Terraform resource. The
	// infrastructure module must provide at least these.
	OutputClusterID     = "cluster_id"
	OutputEndpoint      = "endpoint"
	OutputCACertificate = "ca_certificate"
	OutputOIDCIssuer    = "oidc_issuer"

	// Keys of the outputs Secret of the module of the AWS side.
	OutputRoleARNs        = "role_arns"
	OutputOIDCProviderARN = "oidc_provider_arn"

	// KubeconfigKey is the key of the kubeconfig Secret.
	KubeconfigKey = "value"

	labelManagedBy = "app.kubernetes.io/managed-by"
)

// SecretRef points at a key of a Secret.
type SecretRef struct {
	Namespace string
	Name      string
	Key       string
}

// RenderConfig is the part of the configuration that decides how resources
// look. Everything provider specific is configuration.
type RenderConfig struct {
	// Namespace of all created resources on the host cluster.
	Namespace string
	// Name is the component name, used for labels and as field manager.
	Name string

	// RunnerServiceAccount is the service account of the Terraform runner pods.
	RunnerServiceAccount string
	// Provider credentials mounted into the runner pods.
	RunnerCredentialsSecret    string
	RunnerCredentialsEnv       string
	RunnerCredentialsMountPath string
	RunnerCredentialsFile      string

	// ClusterToken is the Secret holding the token used in the kubeconfig
	// of the created cluster.
	ClusterToken SecretRef

	// Credentials sets: an entry with the config item provision_credentials
	// uses the Secret CredentialsSetSecret (a fmt pattern with the name of the
	// set, for example "nebius-token-%s") instead of the credentials above. The
	// Secret holds a short-lived token for the runner pods (key
	// CredentialsSetRunnerKey, handed to the runner as the environment variable
	// CredentialsSetRunnerEnv) and one for the kubeconfig (key
	// CredentialsSetClusterKey). Empty CredentialsSetSecret disables sets.
	CredentialsSetSecret     string
	CredentialsSetRunnerEnv  string
	CredentialsSetRunnerKey  string
	CredentialsSetClusterKey string

	// The channel: a git repository whose branches are the channels. A cluster
	// follows the branch named in its registry entry. The module and the
	// charts come from there unless the entry says otherwise.
	ChannelRepoURL    string
	ChannelRepoSecret string // optional Secret with the credentials to read the repository
	// IdentityRunnerCPU and IdentityRunnerMemory are the requests and limits of the runner pod of the AWS side of
	// a cluster. The AWS provider needs about a gigabyte; the platform gives pods without resources 100Mi, which
	// kills the provider ("timeout while waiting for plugin to start"). Empty leaves the default of the platform.
	IdentityRunnerCPU    string
	IdentityRunnerMemory string
	// ChannelBootstrap is the release of a channel that creates the namespace
	// for the Helm release records. Every other release depends on it.
	ChannelBootstrap string
	// HelmRecordsNamespace is the namespace on the target cluster where Helm
	// keeps the records of all releases.
	HelmRecordsNamespace string

	// OCIPullSecret is the optional name of a Secret with registry credentials
	// for the module repository.
	OCIPullSecret string
	// OCIProvider is the optional Flux provider used to authenticate to the
	// module repository (generic, aws, azure or gcp). Empty means the default.
	OCIProvider string

	// RunnerPodApplication and RunnerPodComponent are the labels of the runner
	// pods. Without an application label kube-janitor deletes a pod after
	// seven days.
	RunnerPodApplication string
	RunnerPodComponent   string
}

// Names of the resources of one cluster.
type names struct {
	provisionSource string // OCIRepository
	channelSource   string // GitRepository, shared by all clusters of a channel
	identity        string // Terraform of the AWS side of the cluster
	identityOutputs string // Secret
	terraform       string
	outputs         string // Secret written by tofu-controller
	kubeconfig      string // Secret
	deliverySource  string // HelmRepository
	release         string // HelmRelease
	status          string // ConfigMap
}

func resourceNames(spec *ClusterSpec) names {
	return names{
		provisionSource: "provision-" + spec.Alias,
		channelSource:   "channel-" + spec.ChannelName,
		identity:        "identity-" + spec.Alias,
		identityOutputs: "tfout-identity-" + spec.Alias,
		terraform:       "cluster-" + spec.Alias,
		outputs:         "tfout-" + spec.Alias,
		kubeconfig:      "kubeconfig-" + spec.Alias,
		deliverySource:  "delivery-" + spec.Alias,
		release:         spec.DeliveryRelease + "-" + spec.Alias,
		status:          "status-" + spec.Alias,
	}
}

// validateNames checks that all derived names and the label value are valid
// and returns readable errors.
func (c RenderConfig) validateNames(spec *ClusterSpec) error {
	if errs := validation.IsValidLabelValue(spec.Alias); len(errs) > 0 || spec.Alias == "" {
		return fmt.Errorf("cluster alias %q is not usable as a label value: %v", spec.Alias, errs)
	}
	n := resourceNames(spec)
	list := []string{n.provisionSource, n.terraform, n.outputs, n.kubeconfig, n.status}
	if spec.IdentityModule() {
		list = append(list, n.identity, n.identityOutputs, n.channelSource)
	}
	if spec.ChannelReleases() {
		list = append(list, n.channelSource)
	} else {
		list = append(list, n.deliverySource, n.release)
	}
	for _, name := range list {
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
			return fmt.Errorf("cluster %s: derived resource name %q is invalid: %v", spec.Alias, name, errs)
		}
	}
	// Helm release names are limited to 53 characters.
	if len(n.release) > 53 {
		return fmt.Errorf("cluster %s: release name %q is longer than 53 characters", spec.Alias, n.release)
	}
	return nil
}

func (c RenderConfig) labels(spec *ClusterSpec) map[string]interface{} {
	return map[string]interface{}{
		labelManagedBy:      c.Name,
		c.Name + "/cluster": spec.Alias,
	}
}

func (c RenderConfig) object(apiVersion, kind, name string, spec *ClusterSpec) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": c.Namespace,
			"labels":    c.labels(spec),
		},
	}}
}

// ProvisionSource renders the OCIRepository holding the infrastructure
// module.
func (c RenderConfig) ProvisionSource(spec *ClusterSpec) *unstructured.Unstructured {
	o := c.object("source.toolkit.fluxcd.io/v1", "OCIRepository", resourceNames(spec).provisionSource, spec)
	s := map[string]interface{}{
		"interval": sourceInterval,
		"url":      spec.ProvisionModuleRepo,
		"ref":      map[string]interface{}{"tag": spec.ProvisionModuleRef},
	}
	if c.OCIPullSecret != "" {
		s["secretRef"] = map[string]interface{}{"name": c.OCIPullSecret}
	}
	if c.OCIProvider != "" {
		s["provider"] = c.OCIProvider
	}
	o.Object["spec"] = s
	return o
}

// Terraform renders the Terraform resource that creates the cluster.
func (c RenderConfig) Terraform(spec *ClusterSpec) *unstructured.Unstructured {
	n := resourceNames(spec)
	o := c.object("infra.contrib.fluxcd.io/v1alpha2", "Terraform", n.terraform, spec)

	s := map[string]interface{}{
		"interval": sourceInterval,
		"path":     spec.ProvisionModulePath,
		// Deleting the resource must never destroy the cluster.
		"destroyResourcesOnDeletion": false,
		"sourceRef":                  c.moduleSourceRef(spec),
		"serviceAccountName":         c.RunnerServiceAccount,
		"vars":                       spec.TerraformVars(),
		"writeOutputsToSecret": map[string]interface{}{
			"name": n.outputs,
			"outputs": []interface{}{
				OutputClusterID, OutputEndpoint, OutputCACertificate, OutputOIDCIssuer,
			},
		},
		"runnerPodTemplate": map[string]interface{}{
			"metadata": map[string]interface{}{"labels": c.runnerPodLabels()},
			"spec":     c.runnerPodSpec(spec),
		},
	}
	// "auto" approves every plan; for manual approval the field stays unset
	// and the plan is approved on the resource.
	if spec.ProvisionApprove == ApproveAuto {
		s["approvePlan"] = "auto"
	}
	o.Object["spec"] = s
	return o
}

// IdentityTerraform renders the Terraform resource of the AWS side of a cluster: the module is in the channel, the
// issuer and the other outputs of the cluster module arrive as variables from its outputs Secret, and it waits for
// the Terraform resource of the cluster. The runner uses the AWS identity of its service account; there are no
// provider credentials of the cluster's tenant in it.
func (c RenderConfig) IdentityTerraform(spec *ClusterSpec) *unstructured.Unstructured {
	n := resourceNames(spec)
	o := c.object("infra.contrib.fluxcd.io/v1alpha2", "Terraform", n.identity, spec)
	s := map[string]interface{}{
		"interval":                   sourceInterval,
		"path":                       spec.IdentityModulePath,
		"destroyResourcesOnDeletion": false,
		"sourceRef":                  map[string]interface{}{"kind": "GitRepository", "name": n.channelSource, "namespace": c.Namespace},
		"serviceAccountName":         c.RunnerServiceAccount,
		"dependsOn":                  []interface{}{map[string]interface{}{"name": n.terraform}},
		"varsFrom":                   []interface{}{map[string]interface{}{"kind": "Secret", "name": n.outputs}},
		"vars":                       spec.IdentityTerraformVars(),
		"writeOutputsToSecret": map[string]interface{}{
			"name":    n.identityOutputs,
			"outputs": []interface{}{OutputRoleARNs, OutputOIDCProviderARN},
		},
		"runnerPodTemplate": map[string]interface{}{
			"metadata": map[string]interface{}{"labels": c.runnerPodLabels()},
		},
	}
	if c.IdentityRunnerCPU != "" || c.IdentityRunnerMemory != "" {
		// Requests equal limits: the admission controller of the platform rejects limits above requests.
		res := map[string]interface{}{}
		if c.IdentityRunnerCPU != "" {
			res["cpu"] = c.IdentityRunnerCPU
		}
		if c.IdentityRunnerMemory != "" {
			res["memory"] = c.IdentityRunnerMemory
		}
		s["runnerPodTemplate"].(map[string]interface{})["spec"] = map[string]interface{}{
			"resources": map[string]interface{}{"requests": res, "limits": copyMap(res)},
		}
	}
	if spec.ProvisionApprove == ApproveAuto {
		s["approvePlan"] = "auto"
	}
	o.Object["spec"] = s
	return o
}

func copyMap(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (c RenderConfig) runnerPodLabels() map[string]interface{} {
	labels := map[string]interface{}{}
	if c.RunnerPodApplication != "" {
		labels["application"] = c.RunnerPodApplication
	}
	if c.RunnerPodComponent != "" {
		labels["component"] = c.RunnerPodComponent
	}
	return labels
}

// Status renders the status ConfigMap without data. The data is owned by the
// status reporting, so applying this object never overwrites it.
func (c RenderConfig) Status(spec *ClusterSpec) *unstructured.Unstructured {
	return c.object("v1", "ConfigMap", resourceNames(spec).status, spec)
}

// Kubeconfig renders the Secret holding the kubeconfig of the created cluster.
func (c RenderConfig) Kubeconfig(spec *ClusterSpec, kubeconfig []byte) *unstructured.Unstructured {
	o := c.object("v1", "Secret", resourceNames(spec).kubeconfig, spec)
	o.Object["type"] = "Opaque"
	o.Object["data"] = map[string]interface{}{KubeconfigKey: base64Encode(kubeconfig)}
	return o
}

// DeliverySource renders the HelmRepository of the chart.
func (c RenderConfig) DeliverySource(spec *ClusterSpec) *unstructured.Unstructured {
	o := c.object("source.toolkit.fluxcd.io/v1", "HelmRepository", resourceNames(spec).deliverySource, spec)
	o.Object["spec"] = map[string]interface{}{
		"type":     spec.DeliveryRepoType,
		"interval": sourceInterval,
		"url":      spec.DeliveryRepoURL,
	}
	return o
}

// Release renders the HelmRelease that installs the chart on the created
// cluster.
func (c RenderConfig) Release(spec *ClusterSpec) *unstructured.Unstructured {
	n := resourceNames(spec)
	o := c.object("helm.toolkit.fluxcd.io/v2", "HelmRelease", n.release, spec)
	s := map[string]interface{}{
		"interval":        releaseInterval,
		"releaseName":     spec.DeliveryRelease,
		"targetNamespace": spec.DeliveryTargetNamespace,
		// Helm keeps its release record in the storage namespace, which defaults to the
		// namespace of the HelmRelease. That is the namespace of this reconciler on the
		// host cluster and does not exist on the target cluster ("namespaces not found").
		"storageNamespace": spec.DeliveryTargetNamespace,
		"chart": map[string]interface{}{
			"spec": map[string]interface{}{
				"chart":   spec.DeliveryChart,
				"version": spec.DeliveryChartVersion,
				"sourceRef": map[string]interface{}{
					"kind":      "HelmRepository",
					"name":      n.deliverySource,
					"namespace": c.Namespace,
				},
			},
		},
		"kubeConfig": map[string]interface{}{
			"secretRef": map[string]interface{}{"name": n.kubeconfig},
		},
		"install": map[string]interface{}{"createNamespace": true},
	}
	if len(spec.DeliveryValues) > 0 {
		s["values"] = spec.HelmValues()
	}
	o.Object["spec"] = s
	return o
}

// credentialsSetSecretName is the Secret of the credentials set of a cluster.
func (c RenderConfig) credentialsSetSecretName(spec *ClusterSpec) string {
	return fmt.Sprintf(c.CredentialsSetSecret, spec.ProvisionCredentials)
}

// runnerPodSpec gives the runner pods their provider credentials: a mounted
// credentials file by default, or the token of the credentials set of the
// cluster in an environment variable.
func (c RenderConfig) runnerPodSpec(spec *ClusterSpec) map[string]interface{} {
	if spec.ProvisionCredentials != "" {
		return map[string]interface{}{
			"env": []interface{}{
				map[string]interface{}{
					"name": c.CredentialsSetRunnerEnv,
					"valueFrom": map[string]interface{}{
						"secretKeyRef": map[string]interface{}{
							"name": c.credentialsSetSecretName(spec),
							"key":  c.CredentialsSetRunnerKey,
						},
					},
				},
			},
		}
	}
	return map[string]interface{}{
		"volumes": []interface{}{
			map[string]interface{}{
				"name":   "provider-credentials",
				"secret": map[string]interface{}{"secretName": c.RunnerCredentialsSecret},
			},
		},
		"env": []interface{}{
			map[string]interface{}{
				"name":  c.RunnerCredentialsEnv,
				"value": c.RunnerCredentialsMountPath + "/" + c.RunnerCredentialsFile,
			},
		},
		"volumeMounts": []interface{}{
			map[string]interface{}{
				"name":      "provider-credentials",
				"mountPath": c.RunnerCredentialsMountPath,
				"readOnly":  true,
			},
		},
	}
}

// ClusterTokenFor is the Secret and key with the token for the kubeconfig of
// the cluster.
func (c RenderConfig) ClusterTokenFor(spec *ClusterSpec) SecretRef {
	if spec.ProvisionCredentials != "" {
		return SecretRef{Namespace: c.Namespace, Name: c.credentialsSetSecretName(spec), Key: c.CredentialsSetClusterKey}
	}
	return c.ClusterToken
}

// moduleSourceRef points the Terraform resource to the channel or to the
// OCI repository of the module.
func (c RenderConfig) moduleSourceRef(spec *ClusterSpec) map[string]interface{} {
	n := resourceNames(spec)
	if spec.ChannelModule() {
		return map[string]interface{}{"kind": "GitRepository", "name": n.channelSource, "namespace": c.Namespace}
	}
	return map[string]interface{}{"kind": "OCIRepository", "name": n.provisionSource, "namespace": c.Namespace}
}

// ChannelSource renders the GitRepository of the channel of a cluster. It is
// shared by all clusters of the channel, so it carries the channel instead of
// the cluster as a label.
func (c RenderConfig) ChannelSource(spec *ClusterSpec) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "source.toolkit.fluxcd.io/v1",
		"kind":       "GitRepository",
		"metadata": map[string]interface{}{
			"name":      resourceNames(spec).channelSource,
			"namespace": c.Namespace,
			"labels": map[string]interface{}{
				labelManagedBy:      c.Name,
				c.Name + "/channel": spec.ChannelName,
			},
		},
	}}
	s := map[string]interface{}{
		"interval": sourceInterval,
		"url":      c.ChannelRepoURL,
		"ref":      map[string]interface{}{"branch": spec.ChannelName},
	}
	if c.ChannelRepoSecret != "" {
		s["secretRef"] = map[string]interface{}{"name": c.ChannelRepoSecret}
	}
	o.Object["spec"] = s
	return o
}

// ChannelReleases renders one HelmRelease per release of the channel. The
// charts are directories of the channel; the Helm records of all releases are
// kept in one namespace of the target cluster, which the bootstrap release
// creates, so every other release depends on it.
func (c RenderConfig) ChannelReleases(spec *ClusterSpec, ch *Channel) []*unstructured.Unstructured {
	n := resourceNames(spec)
	var out []*unstructured.Unstructured
	for _, rel := range ch.Releases {
		o := c.object("helm.toolkit.fluxcd.io/v2", "HelmRelease", releaseObjectName(rel.Name, spec), spec)
		s := map[string]interface{}{
			"interval":    releaseInterval,
			"releaseName": rel.Name,
			"chart": map[string]interface{}{
				"spec": map[string]interface{}{
					"chart": "./" + rel.Name,
					"sourceRef": map[string]interface{}{
						"kind":      "GitRepository",
						"name":      n.channelSource,
						"namespace": c.Namespace,
					},
				},
			},
			"kubeConfig": map[string]interface{}{
				"secretRef": map[string]interface{}{"name": n.kubeconfig},
			},
			"storageNamespace": c.HelmRecordsNamespace,
			"install":          map[string]interface{}{"createNamespace": true},
		}
		// The identity of the cluster, for the role names and account ids that charts build.
		s["values"] = map[string]interface{}{"cluster": ClusterValues(spec)}
		if rel.Name == c.ChannelBootstrap {
			s["targetNamespace"] = c.HelmRecordsNamespace
		} else {
			s["targetNamespace"] = rel.Namespace
			deps := []string{c.ChannelBootstrap}
			for _, d := range rel.DependsOn {
				if d != c.ChannelBootstrap {
					deps = append(deps, d)
				}
			}
			list := make([]interface{}, 0, len(deps))
			for _, d := range deps {
				list = append(list, map[string]interface{}{"name": releaseObjectName(d, spec)})
			}
			s["dependsOn"] = list
		}
		o.Object["spec"] = s
		out = append(out, o)
	}
	return out
}

// ClusterValues is the value "cluster" of every release of a channel: the identity of the cluster, with the
// names of CLM (.Cluster.LocalID, .Cluster.Region, ...) in lower camel case. Charts use it for what differs
// per cluster and is not a config item, for example the ARN of an IAM role:
// arn:aws:iam::<infrastructureAccountID>:role/<localID>-app-<component>. Nothing in it is secret.
func ClusterValues(spec *ClusterSpec) map[string]interface{} {
	return map[string]interface{}{
		"id":                      spec.ID,
		"alias":                   spec.Alias,
		"localID":                 spec.LocalID,
		"provider":                spec.Provider,
		"region":                  spec.Region,
		"environment":             spec.Environment,
		"channel":                 spec.ChannelName,
		"infrastructureAccountID": spec.InfrastructureAccountID,
	}
}

// releaseObjectName is the name of the HelmRelease of a channel release.
func releaseObjectName(release string, spec *ClusterSpec) string {
	return release + "-" + spec.Alias
}
