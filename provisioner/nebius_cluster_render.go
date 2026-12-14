package provisioner

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	tofuSourceInterval = "10m"

	// Keys of the outputs Secret written by the Terraform resource. The cluster module must provide these.
	tofuOutputClusterID     = "cluster_id"
	tofuOutputEndpoint      = "endpoint"
	tofuOutputCACertificate = "ca_certificate"
	tofuOutputOIDCIssuer    = "oidc_issuer"

	tofuLabelManagedBy = "app.kubernetes.io/managed-by"

	// providerConfigKey is the key of the provider configuration in its Secret, and providerConfigFile is the file
	// it is written to in the workspace of the runner.
	providerConfigKey  = "provider.tf"
	providerConfigFile = "platform-provider.tf"
)

// tofuRenderConfig is the part of the configuration that decides how the resources on the host cluster look.
type tofuRenderConfig struct {
	// Namespace of all created resources on the host cluster.
	Namespace string
	// Name is the component name, used for labels and as field manager.
	Name string
	// RunnerServiceAccount is the service account of the Terraform runner pods.
	RunnerServiceAccount string
	// RunnerCredentialsSecret holds the provider credentials file that is mounted into the runner pods.
	RunnerCredentialsSecret    string
	RunnerCredentialsEnv       string
	RunnerCredentialsMountPath string
	RunnerCredentialsFile      string
	// ProviderConfigSecret is the optional name of a Secret with a provider.tf that declares the Nebius provider
	// with the mounted credentials file. The Terraform resource injects it into the workspace (fileMappings).
	// Without it the module has to declare the provider itself.
	ProviderConfigSecret string
	// OCIPullSecret and OCIProvider are optional and authenticate to the module repository.
	OCIPullSecret string
	OCIProvider   string
	// RunnerPodApplication and RunnerPodComponent are the labels of the runner pods. Without an application
	// label kube-janitor deletes a pod after seven days.
	RunnerPodApplication string
	RunnerPodComponent   string
}

// tofuNames are the names of the resources of one cluster.
type tofuNames struct {
	source    string // OCIRepository
	terraform string
	outputs   string // Secret written by tofu-controller
}

func tofuResourceNames(spec *tofuClusterSpec) tofuNames {
	return tofuNames{
		source:    "provision-" + spec.Alias,
		terraform: "cluster-" + spec.Alias,
		outputs:   "tfout-" + spec.Alias,
	}
}

// validateNames checks that the alias works as a label value and in the derived resource names.
func (c tofuRenderConfig) validateNames(spec *tofuClusterSpec) error {
	if errs := validation.IsValidLabelValue(spec.Alias); len(errs) > 0 || spec.Alias == "" {
		return fmt.Errorf("cluster alias %q is not usable as a label value: %v", spec.Alias, errs)
	}
	n := tofuResourceNames(spec)
	for _, name := range []string{n.source, n.terraform, n.outputs} {
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
			return fmt.Errorf("cluster %s: derived resource name %q is invalid: %v", spec.Alias, name, errs)
		}
	}
	return nil
}

func (c tofuRenderConfig) object(apiVersion, kind, name string, spec *tofuClusterSpec) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": c.Namespace,
			"labels": map[string]interface{}{
				tofuLabelManagedBy:  c.Name,
				c.Name + "/cluster": spec.Alias,
			},
		},
	}}
}

// source renders the OCIRepository holding the cluster module.
func (c tofuRenderConfig) source(spec *tofuClusterSpec) *unstructured.Unstructured {
	o := c.object("source.toolkit.fluxcd.io/v1", "OCIRepository", tofuResourceNames(spec).source, spec)
	s := map[string]interface{}{
		"interval": tofuSourceInterval,
		"url":      spec.ModuleRepo,
		"ref":      map[string]interface{}{"tag": spec.ModuleRef},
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

// terraform renders the Terraform resource that creates the cluster.
func (c tofuRenderConfig) terraform(spec *tofuClusterSpec) *unstructured.Unstructured {
	n := tofuResourceNames(spec)
	o := c.object("infra.contrib.fluxcd.io/v1alpha2", "Terraform", n.terraform, spec)
	s := map[string]interface{}{
		"interval": tofuSourceInterval,
		"path":     spec.ModulePath,
		// Deleting the resource must never destroy the cluster.
		"destroyResourcesOnDeletion": false,
		"sourceRef": map[string]interface{}{
			"kind": "OCIRepository", "name": n.source, "namespace": c.Namespace,
		},
		"serviceAccountName": c.RunnerServiceAccount,
		"vars":               spec.terraformVars(),
		"writeOutputsToSecret": map[string]interface{}{
			"name": n.outputs,
			"outputs": []interface{}{
				tofuOutputClusterID, tofuOutputEndpoint, tofuOutputCACertificate, tofuOutputOIDCIssuer,
			},
		},
		"runnerPodTemplate": map[string]interface{}{
			"metadata": map[string]interface{}{"labels": c.runnerPodLabels()},
			"spec":     c.runnerPodSpec(),
		},
	}
	// "auto" approves every plan; for manual approval the field stays unset and the plan is approved on the resource.
	if c.ProviderConfigSecret != "" {
		s["fileMappings"] = []interface{}{
			map[string]interface{}{
				"secretRef": map[string]interface{}{"name": c.ProviderConfigSecret, "key": providerConfigKey},
				"location":  "workspace",
				"path":      providerConfigFile,
			},
		}
	}
	if spec.Approve == tofuApproveAuto {
		s["approvePlan"] = "auto"
	}
	o.Object["spec"] = s
	return o
}

func (c tofuRenderConfig) runnerPodLabels() map[string]interface{} {
	labels := map[string]interface{}{}
	if c.RunnerPodApplication != "" {
		labels["application"] = c.RunnerPodApplication
	}
	if c.RunnerPodComponent != "" {
		labels["component"] = c.RunnerPodComponent
	}
	return labels
}

// runnerPodSpec gives the runner pods their provider credentials as a mounted file.
func (c tofuRenderConfig) runnerPodSpec() map[string]interface{} {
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
