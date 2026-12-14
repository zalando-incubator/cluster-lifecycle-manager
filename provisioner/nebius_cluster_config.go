package provisioner

import (
	"fmt"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// ClusterCreationConfig configures the creation of Nebius clusters through tofu-controller on the host cluster.
type ClusterCreationConfig struct {
	// HostKubeconfig is the path to the kubeconfig of the host cluster. Empty means in-cluster configuration.
	HostKubeconfig string
	// Namespace of all created resources on the host cluster.
	Namespace string
	// Name is the component name, used for labels and as field manager.
	Name                       string
	RunnerServiceAccount       string
	RunnerCredentialsSecret    string
	RunnerCredentialsEnv       string
	RunnerCredentialsMountPath string
	RunnerCredentialsFile      string
	ProviderConfigSecret       string
	OCIPullSecret              string
	OCIProvider                string
	RunnerPodApplication       string
	RunnerPodComponent         string
}

func (c ClusterCreationConfig) renderConfig() tofuRenderConfig {
	component := c.RunnerPodComponent
	if component == "" {
		component = c.Name
	}
	return tofuRenderConfig{
		Namespace:                  c.Namespace,
		Name:                       c.Name,
		RunnerServiceAccount:       c.RunnerServiceAccount,
		RunnerCredentialsSecret:    c.RunnerCredentialsSecret,
		RunnerCredentialsEnv:       c.RunnerCredentialsEnv,
		RunnerCredentialsMountPath: c.RunnerCredentialsMountPath,
		RunnerCredentialsFile:      c.RunnerCredentialsFile,
		ProviderConfigSecret:       c.ProviderConfigSecret,
		OCIPullSecret:              c.OCIPullSecret,
		OCIProvider:                c.OCIProvider,
		RunnerPodApplication:       c.RunnerPodApplication,
		RunnerPodComponent:         component,
	}
}

// EnableClusterCreation lets the provisioner create clusters with the config item cluster_creation set to
// tofu-controller. It talks to the host cluster only.
func (p *NebiusProvisioner) EnableClusterCreation(cfg ClusterCreationConfig) error {
	restConfig, err := hostRESTConfig(cfg.HostKubeconfig)
	if err != nil {
		return err
	}
	client, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create client of the host cluster: %w", err)
	}
	p.WithClusterCreation(newDynamicHostClient(client, cfg.Name), cfg.renderConfig())
	return nil
}

func hostRESTConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig == "" {
		cfg, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("in-cluster configuration of the host cluster: %w", err)
		}
		return cfg, nil
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig of the host cluster %s: %w", kubeconfig, err)
	}
	return cfg, nil
}
