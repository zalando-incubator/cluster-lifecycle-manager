// Package reconciler turns cluster registry entries into the desired state of
// an infrastructure and delivery toolchain running on a host cluster.
package reconciler

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/decrypter"
)

// Config items understood by the reconciler.
const (
	ConfigItemProvisionModuleRepo  = "provision_module_repo"
	ConfigItemProvisionModuleRef   = "provision_module_ref"
	ConfigItemProvisionModulePath  = "provision_module_path"
	ConfigItemProvisionApprove     = "provision_approve"
	ConfigItemProvisionCredentials = "provision_credentials"
	ConfigItemProvisionVars        = "provision_vars"

	// The AWS side of a cluster (IAM OIDC provider and roles of its components) is a second module of the
	// channel, run after the cluster exists. Without the path the cluster has none.
	ConfigItemProvisionIdentityModulePath = "provision_identity_module_path"
	ConfigItemProvisionIdentityVars       = "provision_identity_vars"

	ConfigItemDeliveryRepoURL         = "delivery_repo_url"
	ConfigItemDeliveryRepoType        = "delivery_repo_type"
	ConfigItemDeliveryChart           = "delivery_chart"
	ConfigItemDeliveryChartVersion    = "delivery_chart_version"
	ConfigItemDeliveryRelease         = "delivery_release"
	ConfigItemDeliveryTargetNamespace = "delivery_target_namespace"
	ConfigItemDeliveryValues          = "delivery_values"
)

// Defaults for optional config items.
const (
	DefaultProvisionApprove    = ApproveAuto
	DefaultProvisionModulePath = "." // the root of the module artifact
	DefaultDeliveryRepoType    = RepoTypeOCI

	ApproveAuto   = "auto"
	ApproveManual = "manual"

	RepoTypeOCI = "oci"
)

// ClusterSpec is the typed form of the reconciler config items of a cluster.
// Optional items have their defaults applied; ProvisionVars and DeliveryValues
// are never nil.
type ClusterSpec struct {
	// ChannelName is the channel of the cluster in the registry. It selects the
	// branch of the channel repository.
	ChannelName string
	Alias       string
	ID          string

	// The identity of the cluster, handed to every release of a channel as the
	// values "cluster" (see ClusterValues). The names are the ones of CLM
	// (.Cluster.LocalID, .Cluster.Region, ...), so that ported manifests keep them.
	LocalID                 string
	Provider                string
	Region                  string
	Environment             string
	InfrastructureAccountID string

	ProvisionModuleRepo string
	ProvisionModuleRef  string
	ProvisionModulePath string
	ProvisionApprove    string
	// ProvisionCredentials names the credentials set (for example a tenant or
	// an account) whose Secret holds the tokens used for this cluster. Empty
	// means the default credentials of the reconciler.
	ProvisionCredentials string
	ProvisionVars        map[string]interface{}

	// IdentityModulePath is the directory of the module of the AWS side of the cluster in the channel; empty
	// means there is none. IdentityVars are extra variables of that module (for example app_roles).
	IdentityModulePath string
	IdentityVars       map[string]interface{}

	DeliveryRepoURL         string
	DeliveryRepoType        string
	DeliveryChart           string
	DeliveryChartVersion    string
	DeliveryRelease         string
	DeliveryTargetNamespace string
	DeliveryValues          map[string]interface{}
}

// credentialsSetName limits the name of a credentials set, because it becomes part of a Secret name.
var credentialsSetName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// ParseSpec parses the config items of a cluster. All problems (missing
// required items and invalid YAML) are reported in a single error.
func ParseSpec(cluster *api.Cluster) (*ClusterSpec, error) {
	items := cluster.ConfigItems

	spec := &ClusterSpec{
		Alias:                   cluster.Alias,
		ID:                      cluster.ID,
		ChannelName:             cluster.Channel,
		LocalID:                 cluster.LocalID,
		Provider:                string(cluster.Provider),
		Region:                  cluster.Region,
		Environment:             cluster.Environment,
		InfrastructureAccountID: cluster.InfrastructureAccountID(),
		ProvisionModuleRepo:     items[ConfigItemProvisionModuleRepo],
		ProvisionModuleRef:      items[ConfigItemProvisionModuleRef],
		ProvisionModulePath:     items[ConfigItemProvisionModulePath],
		ProvisionApprove:        items[ConfigItemProvisionApprove],
		ProvisionCredentials:    strings.TrimSpace(items[ConfigItemProvisionCredentials]),
		IdentityModulePath:      strings.TrimSpace(items[ConfigItemProvisionIdentityModulePath]),
		DeliveryRepoURL:         items[ConfigItemDeliveryRepoURL],
		DeliveryRepoType:        items[ConfigItemDeliveryRepoType],
		DeliveryChart:           items[ConfigItemDeliveryChart],
		DeliveryChartVersion:    items[ConfigItemDeliveryChartVersion],
		DeliveryRelease:         items[ConfigItemDeliveryRelease],
		DeliveryTargetNamespace: items[ConfigItemDeliveryTargetNamespace],
	}

	var problems []string

	// Without provision_module_repo the module comes from the channel (the same
	// branch as the charts); without delivery_chart the releases come from the
	// channel file. Each part can be given explicitly instead.
	var required []string
	if spec.ProvisionModuleRepo != "" {
		required = append(required, ConfigItemProvisionModuleRef)
	} else if strings.TrimSpace(items[ConfigItemProvisionModulePath]) == "" {
		problems = append(problems, fmt.Sprintf("missing config item %q: it is the directory of the module in the channel", ConfigItemProvisionModulePath))
	}
	if spec.DeliveryChart != "" {
		required = append(required, ConfigItemDeliveryRepoURL, ConfigItemDeliveryChartVersion, ConfigItemDeliveryTargetNamespace)
	}
	if (spec.ChannelModule() || spec.ChannelReleases()) && spec.ChannelName == "" {
		problems = append(problems, "the cluster has no channel, which is needed to find its module and releases")
	}
	for _, key := range required {
		if strings.TrimSpace(items[key]) == "" {
			problems = append(problems, fmt.Sprintf("missing required config item %q", key))
		}
	}

	if c := spec.ProvisionCredentials; c != "" && !credentialsSetName.MatchString(c) {
		problems = append(problems, fmt.Sprintf("config item %q: %q is not a valid name (lowercase letters, digits and '-', at most 40 characters)",
			ConfigItemProvisionCredentials, c))
	}

	if spec.IdentityModule() {
		if spec.ChannelName == "" {
			problems = append(problems, fmt.Sprintf("config item %q needs a channel: the module is in the channel", ConfigItemProvisionIdentityModulePath))
		}
		if spec.LocalID == "" || spec.InfrastructureAccountID == "" {
			problems = append(problems, fmt.Sprintf("config item %q needs the local id and the infrastructure account of the cluster (aws:<12 digits>)", ConfigItemProvisionIdentityModulePath))
		}
	}

	var err error
	if spec.IdentityVars, err = parseYAMLMap(items[ConfigItemProvisionIdentityVars]); err != nil {
		problems = append(problems, fmt.Sprintf("config item %q: %v", ConfigItemProvisionIdentityVars, err))
	}
	if spec.ProvisionVars, err = parseYAMLMap(items[ConfigItemProvisionVars]); err != nil {
		problems = append(problems, fmt.Sprintf("config item %q: %v", ConfigItemProvisionVars, err))
	}
	if spec.DeliveryValues, err = parseYAMLMap(items[ConfigItemDeliveryValues]); err != nil {
		problems = append(problems, fmt.Sprintf("config item %q: %v", ConfigItemDeliveryValues, err))
	}

	// Secrets are not supported yet: refuse encrypted values instead of
	// passing the ciphertext on as if it were the real value.
	for key, value := range items {
		if strings.HasPrefix(strings.TrimSpace(value), decrypter.AWSKMSSecretPrefix) {
			problems = append(problems, fmt.Sprintf("config item %q is encrypted (%s), secrets are not supported", key, decrypter.AWSKMSSecretPrefix))
		}
	}

	spec.applyDefaults()
	problems = append(problems, spec.validate()...)

	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("invalid config items for cluster %s: %s", cluster.Alias, strings.Join(problems, "; "))
	}

	return spec, nil
}

func (spec *ClusterSpec) applyDefaults() {
	if spec.ProvisionApprove == "" {
		spec.ProvisionApprove = DefaultProvisionApprove
	}
	if strings.TrimSpace(spec.ProvisionModulePath) == "" {
		spec.ProvisionModulePath = DefaultProvisionModulePath
	}
	if spec.DeliveryRepoType == "" {
		spec.DeliveryRepoType = DefaultDeliveryRepoType
	}
	if spec.DeliveryRelease == "" {
		spec.DeliveryRelease = spec.DeliveryChart
	}
}

// terraformVarName is the identifier syntax of Terraform/OpenTofu variables.
var terraformVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// validate returns one message per problem with the values of a spec.
func (spec *ClusterSpec) validate() []string {
	var problems []string

	switch spec.ProvisionApprove {
	case ApproveAuto, ApproveManual:
	default:
		problems = append(problems, fmt.Sprintf("config item %q must be %q or %q, got %q",
			ConfigItemProvisionApprove, ApproveAuto, ApproveManual, spec.ProvisionApprove))
	}

	if spec.DeliveryRepoType != RepoTypeOCI {
		problems = append(problems, fmt.Sprintf("config item %q must be %q, got %q",
			ConfigItemDeliveryRepoType, RepoTypeOCI, spec.DeliveryRepoType))
	}

	for name := range spec.ProvisionVars {
		if !terraformVarName.MatchString(name) {
			problems = append(problems, fmt.Sprintf("config item %q: %q is not a valid variable name",
				ConfigItemProvisionVars, name))
		}
	}

	return problems
}

// TerraformVars returns the variables for the "vars" field of the Terraform
// resource, sorted by name. Values keep the type they have in the YAML:
// strings, numbers, booleans, lists and maps are passed on unchanged.
func (spec *ClusterSpec) TerraformVars() []interface{} {
	names := make([]string, 0, len(spec.ProvisionVars))
	for name := range spec.ProvisionVars {
		names = append(names, name)
	}
	sort.Strings(names)

	vars := make([]interface{}, 0, len(names))
	for _, name := range names {
		vars = append(vars, map[string]interface{}{"name": name, "value": spec.ProvisionVars[name]})
	}
	return vars
}

// IdentityModule reports whether the cluster has a module for its AWS side.
func (spec *ClusterSpec) IdentityModule() bool {
	return spec.IdentityModulePath != ""
}

// IdentityTerraformVars returns the variables of the module of the AWS side: the identity of the cluster, then
// the config item provision_identity_vars (which wins). The outputs of the cluster module (the issuer) arrive
// through varsFrom of the outputs Secret.
func (spec *ClusterSpec) IdentityTerraformVars() []interface{} {
	vars := map[string]interface{}{
		"cluster_local_id": spec.LocalID,
		"account_id":       spec.InfrastructureAccountID,
	}
	if spec.Region != "" {
		vars["region"] = spec.Region
	}
	for k, v := range spec.IdentityVars {
		vars[k] = v
	}
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]interface{}, 0, len(names))
	for _, name := range names {
		out = append(out, map[string]interface{}{"name": name, "value": vars[name]})
	}
	return out
}

// HelmValues returns the values for the "values" field of the HelmRelease,
// unchanged from the config item.
func (spec *ClusterSpec) HelmValues() map[string]interface{} {
	return spec.DeliveryValues
}

// parseYAMLMap parses a YAML map. An empty value is an empty map.
func parseYAMLMap(value string) (map[string]interface{}, error) {
	if strings.TrimSpace(value) == "" {
		return map[string]interface{}{}, nil
	}
	var parsed interface{}
	if err := yaml.UnmarshalStrict([]byte(value), &parsed); err != nil {
		return nil, fmt.Errorf("invalid YAML: %s", shortYAMLError(err))
	}
	switch v := parsed.(type) {
	case nil:
		return map[string]interface{}{}, nil
	case map[string]interface{}:
		return v, nil
	case []interface{}:
		return nil, fmt.Errorf("must be a YAML map, got a list")
	case string:
		return nil, fmt.Errorf("must be a YAML map, got a string")
	default:
		return nil, fmt.Errorf("must be a YAML map, got %T", v)
	}
}

// shortYAMLError removes the wrapping the YAML library adds to its errors.
func shortYAMLError(err error) string {
	msg := err.Error()
	for _, prefix := range []string{"error converting YAML to JSON: ", "error unmarshaling JSON: ", "while decoding JSON: "} {
		msg = strings.TrimPrefix(msg, prefix)
	}
	return msg
}

// ChannelModule is true if the OpenTofu module comes from the channel.
func (spec *ClusterSpec) ChannelModule() bool { return spec.ProvisionModuleRepo == "" }

// ChannelReleases is true if the Helm releases come from the channel file
// and not from the config items of a single chart.
func (spec *ClusterSpec) ChannelReleases() bool { return spec.DeliveryChart == "" }
