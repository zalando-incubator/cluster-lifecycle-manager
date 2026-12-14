package provisioner

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/pkg/decrypter"
)

// Config items of a Nebius cluster that CLM creates through tofu-controller.
const (
	// ConfigItemClusterCreation switches the creation on. Without it CLM expects the cluster to exist.
	ConfigItemClusterCreation = "cluster_creation"
	// ClusterCreationTofuController is the only supported value of ConfigItemClusterCreation.
	ClusterCreationTofuController = "tofu-controller"

	ConfigItemProvisionModuleRepo = "provision_module_repo"
	ConfigItemProvisionModuleRef  = "provision_module_ref"
	ConfigItemProvisionModulePath = "provision_module_path"
	ConfigItemProvisionApprove    = "provision_approve"
	ConfigItemProvisionVars       = "provision_vars"

	tofuApproveAuto   = "auto"
	tofuApproveManual = "manual"

	defaultTofuModulePath = "." // the root of the module artifact
)

// tofuClusterSpec is the typed form of the config items that describe how to create a cluster with OpenTofu.
type tofuClusterSpec struct {
	Alias string

	ModuleRepo string
	ModuleRef  string
	ModulePath string
	Approve    string
	Vars       map[string]interface{}
}

// tofuClusterCreationEnabled tells whether the cluster is created through tofu-controller.
func tofuClusterCreationEnabled(cluster *api.Cluster) bool {
	return strings.TrimSpace(cluster.ConfigItems[ConfigItemClusterCreation]) == ClusterCreationTofuController
}

var terraformVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// parseTofuClusterSpec parses the config items of a cluster. All problems are reported in one error, so a broken
// module variable is a clear failure of the cluster update.
func parseTofuClusterSpec(cluster *api.Cluster) (*tofuClusterSpec, error) {
	items := cluster.ConfigItems
	spec := &tofuClusterSpec{
		Alias:      cluster.Alias,
		ModuleRepo: strings.TrimSpace(items[ConfigItemProvisionModuleRepo]),
		ModuleRef:  strings.TrimSpace(items[ConfigItemProvisionModuleRef]),
		ModulePath: strings.TrimSpace(items[ConfigItemProvisionModulePath]),
		Approve:    strings.TrimSpace(items[ConfigItemProvisionApprove]),
	}

	var problems []string
	for key, value := range map[string]string{
		ConfigItemProvisionModuleRepo: spec.ModuleRepo,
		ConfigItemProvisionModuleRef:  spec.ModuleRef,
	} {
		if value == "" {
			problems = append(problems, fmt.Sprintf("missing required config item %q", key))
		}
	}
	if spec.ModulePath == "" {
		spec.ModulePath = defaultTofuModulePath
	}
	if spec.Approve == "" {
		spec.Approve = tofuApproveAuto
	}
	if spec.Approve != tofuApproveAuto && spec.Approve != tofuApproveManual {
		problems = append(problems, fmt.Sprintf("config item %q must be %q or %q, got %q",
			ConfigItemProvisionApprove, tofuApproveAuto, tofuApproveManual, spec.Approve))
	}

	vars, err := parseYAMLMap(items[ConfigItemProvisionVars])
	if err != nil {
		problems = append(problems, fmt.Sprintf("config item %q: %v", ConfigItemProvisionVars, err))
	}
	spec.Vars = vars
	for name := range vars {
		if !terraformVarName.MatchString(name) {
			problems = append(problems, fmt.Sprintf("config item %q: %q is not a valid variable name", ConfigItemProvisionVars, name))
		}
	}

	// Encrypted values are not supported yet: refuse them instead of passing the ciphertext on as the value.
	for key, value := range items {
		if strings.HasPrefix(strings.TrimSpace(value), decrypter.AWSKMSSecretPrefix) {
			problems = append(problems, fmt.Sprintf("config item %q is encrypted, which is not supported for the cluster module", key))
		}
	}

	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("invalid config items for cluster %s: %s", cluster.Alias, strings.Join(problems, "; "))
	}
	return spec, nil
}

// terraformVars returns the variables for the "vars" field of the Terraform resource, sorted by name. Values keep
// the type they have in the YAML.
func (s *tofuClusterSpec) terraformVars() []interface{} {
	names := make([]string, 0, len(s.Vars))
	for name := range s.Vars {
		names = append(names, name)
	}
	sort.Strings(names)
	vars := make([]interface{}, 0, len(names))
	for _, name := range names {
		vars = append(vars, map[string]interface{}{"name": name, "value": s.Vars[name]})
	}
	return vars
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
