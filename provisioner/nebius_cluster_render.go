package provisioner

import (
	"cmp"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/zalando-incubator/cluster-lifecycle-manager/config"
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

// tofuRenderer renders the resources on the host cluster from the configuration.
type tofuRenderer struct {
	config.NebiusClusterCreation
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
func (c tofuRenderer) validateNames(spec *tofuClusterSpec) error {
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

func (c tofuRenderer) object(apiVersion, kind, name string, spec *tofuClusterSpec) *unstructured.Unstructured {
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
func (c tofuRenderer) source(spec *tofuClusterSpec) *unstructured.Unstructured {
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
func (c tofuRenderer) terraform(spec *tofuClusterSpec) *unstructured.Unstructured {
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
	if c.ProviderConfigSecret != "" {
		s["fileMappings"] = []interface{}{
			map[string]interface{}{
				"secretRef": map[string]interface{}{"name": c.ProviderConfigSecret, "key": providerConfigKey},
				"location":  "workspace",
				"path":      providerConfigFile,
			},
		}
	}
	// "auto" approves every plan; for manual approval the field stays unset and the plan is approved on the resource.
	if spec.Approve == tofuApproveAuto {
		s["approvePlan"] = "auto"
	}
	o.Object["spec"] = s
	return o
}

func (c tofuRenderer) runnerPodLabels() map[string]interface{} {
	labels := map[string]interface{}{}
	if c.RunnerPodApplication != "" {
		labels["application"] = c.RunnerPodApplication
	}
	if component := cmp.Or(c.RunnerPodComponent, c.Name); component != "" {
		labels["component"] = component
	}
	return labels
}

// runnerPodSpec gives the runner pods their provider credentials as a mounted file.
func (c tofuRenderer) runnerPodSpec() map[string]interface{} {
	return map[string]interface{}{
		"volumes": []interface{}{
			map[string]interface{}{
				"name":   "provider-credentials",
				"secret": map[string]interface{}{"secretName": c.CredentialsSecret},
			},
		},
		"env": []interface{}{
			map[string]interface{}{
				"name":  c.CredentialsEnv,
				"value": c.CredentialsMountPath + "/" + c.CredentialsFile,
			},
		},
		"volumeMounts": []interface{}{
			map[string]interface{}{
				"name":      "provider-credentials",
				"mountPath": c.CredentialsMountPath,
				"readOnly":  true,
			},
		},
	}
}
