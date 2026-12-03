package reconciler

import (
	"time"

	kingpin "github.com/alecthomas/kingpin/v2"
)

const (
	defaultRegistry  = "file://clusters.yaml"
	defaultName      = "reconciler"
	defaultProvider  = "zalando-nebius"
	defaultNamespace = "flux-system"
	defaultInterval  = "15s"
)

// Config is the configuration of the reconciler.
type Config struct {
	// Registry is a registry URI: file://<path> for a local file, or an
	// http(s) URL for a cluster registry.
	Registry string
	// RegistryToken is a static bearer token for an http(s) registry. If it
	// is empty, the token is read from the platform credentials directory.
	RegistryToken string
	// RegistryTokenName is the name of the platform credentials token used
	// for an http(s) registry.
	RegistryTokenName string
	// CredentialsDir is the directory with the platform credentials.
	CredentialsDir string
	// Name is the component name. The reconciler handles registry entries
	// whose config item "managed_by" equals it.
	Name string
	// Providers are the registry providers the reconciler is responsible for.
	Providers []string
	// Namespace is the host cluster namespace all resources are created in.
	Namespace string
	// Kubeconfig is the path to the kubeconfig of the host cluster. Empty
	// means in-cluster configuration.
	Kubeconfig string
	Interval   time.Duration
	Once       bool
	Debug      bool
	// StuckAfter is how long a cluster may stay in an unfinished phase before
	// it is reported as making no progress.
	StuckAfter time.Duration
	// DryRun prints what would change instead of changing it.
	DryRun bool

	Render RenderConfig
}

// ParseFlags parses flags and environment variables into the config.
func (cfg *Config) ParseFlags() {
	kingpin.Flag("registry", "Cluster registry: file://<path> or the URL of a cluster registry.").Envar("REGISTRY_URL").Default(defaultRegistry).StringVar(&cfg.Registry)
	kingpin.Flag("registry-token", "Bearer token for an http(s) registry.").Envar("REGISTRY_TOKEN").StringVar(&cfg.RegistryToken)
	kingpin.Flag("name", "Component name. Handles registry entries with the config item managed_by set to this name.").Envar("COMPONENT_NAME").Default(defaultName).StringVar(&cfg.Name)
	kingpin.Flag("registry-token-name", "Name of the platform credentials token used for an http(s) registry.").Envar("REGISTRY_TOKEN_NAME").Default("cluster-registry-rw").StringVar(&cfg.RegistryTokenName)
	kingpin.Flag("credentials-dir", "Directory with the platform credentials.").Envar("CREDENTIALS_DIR").Default("/meta/credentials").StringVar(&cfg.CredentialsDir)
	kingpin.Flag("provider", "Provider of the registry entries to handle. Can be repeated.").Envar("PROVIDER").Default(defaultProvider).StringsVar(&cfg.Providers)
	kingpin.Flag("namespace", "Host cluster namespace for all created resources.").Envar("NAMESPACE").Default(defaultNamespace).StringVar(&cfg.Namespace)
	kingpin.Flag("kubeconfig", "Path to the kubeconfig of the host cluster. Defaults to in-cluster configuration.").Envar("HOST_KUBECONFIG").StringVar(&cfg.Kubeconfig)
	kingpin.Flag("interval", "Interval between loop iterations.").Default(defaultInterval).DurationVar(&cfg.Interval)
	kingpin.Flag("once", "Run a single iteration and exit.").BoolVar(&cfg.Once)
	kingpin.Flag("debug", "Enable debug logging.").BoolVar(&cfg.Debug)
	kingpin.Flag("stuck-after", "How long an unfinished phase may last before it is reported as making no progress.").Default(DefaultStuckAfter.String()).DurationVar(&cfg.StuckAfter)
	kingpin.Flag("dry-run", "Do not change anything, print a diff of what would change.").BoolVar(&cfg.DryRun)

	kingpin.Flag("runner-service-account", "Service account of the infrastructure runner pods.").Default("tofu-runner").StringVar(&cfg.Render.RunnerServiceAccount)
	kingpin.Flag("runner-credentials-secret", "Secret with the provider credentials mounted into the runner pods.").Default("nebius-service-account").StringVar(&cfg.Render.RunnerCredentialsSecret)
	kingpin.Flag("runner-credentials-env", "Environment variable that points the runner to the provider credentials file.").Default("NEBIUS_CREDENTIALS_FILE").StringVar(&cfg.Render.RunnerCredentialsEnv)
	kingpin.Flag("runner-credentials-mount-path", "Directory the provider credentials are mounted at in the runner pods.").Default("/var/run/secrets/nebius").StringVar(&cfg.Render.RunnerCredentialsMountPath)
	kingpin.Flag("runner-credentials-file", "File name of the provider credentials in the credentials Secret.").Default("credentials.json").StringVar(&cfg.Render.RunnerCredentialsFile)
	kingpin.Flag("cluster-token-secret", "Secret with the token used in the kubeconfigs of created clusters.").Default("nebius-deployment-credentials").StringVar(&cfg.Render.ClusterToken.Name)
	kingpin.Flag("cluster-token-secret-namespace", "Namespace of the token Secret. Defaults to the namespace of the resources.").StringVar(&cfg.Render.ClusterToken.Namespace)
	kingpin.Flag("cluster-token-secret-key", "Key of the token in the token Secret.").Default("kubernetes-api-token-secret").StringVar(&cfg.Render.ClusterToken.Key)
	kingpin.Flag("credentials-set-secret", "Format of the name of the Secret of a credentials set, with the set name as the only argument. Used by entries with the config item provision_credentials. Empty disables credentials sets.").Default("nebius-token-%s").StringVar(&cfg.Render.CredentialsSetSecret)
	kingpin.Flag("credentials-set-runner-env", "Environment variable of the runner pods that takes the token of a credentials set.").Default("NEBIUS_IAM_TOKEN").StringVar(&cfg.Render.CredentialsSetRunnerEnv)
	kingpin.Flag("credentials-set-runner-key", "Key of the runner token in the Secret of a credentials set.").Default("iam-token").StringVar(&cfg.Render.CredentialsSetRunnerKey)
	kingpin.Flag("credentials-set-cluster-key", "Key of the kubeconfig token in the Secret of a credentials set.").Default("kubernetes-api-token-secret").StringVar(&cfg.Render.CredentialsSetClusterKey)
	kingpin.Flag("channel-repo-url", "Git repository with the channels (one branch per channel). Used by entries that have a channel.").Envar("CHANNEL_REPO_URL").StringVar(&cfg.Render.ChannelRepoURL)
	kingpin.Flag("channel-repo-secret", "Secret with the credentials to read the channel repository.").Envar("CHANNEL_REPO_SECRET").StringVar(&cfg.Render.ChannelRepoSecret)
	kingpin.Flag("channel-bootstrap-release", "Release of a channel that is installed first and creates the namespace for the Helm records.").Default("cluster-base").StringVar(&cfg.Render.ChannelBootstrap)
	kingpin.Flag("helm-records-namespace", "Namespace on the created clusters where Helm keeps its release records.").Default("helm-releases").StringVar(&cfg.Render.HelmRecordsNamespace)
	kingpin.Flag("identity-runner-cpu", "CPU request and limit of the runner pod of the AWS side of a cluster.").Default("500m").StringVar(&cfg.Render.IdentityRunnerCPU)
	kingpin.Flag("identity-runner-memory", "Memory request and limit of the runner pod of the AWS side of a cluster. The AWS provider needs about 1Gi.").Default("1Gi").StringVar(&cfg.Render.IdentityRunnerMemory)
	kingpin.Flag("oci-provider", "Flux provider used to authenticate to the module repository: generic, aws, azure or gcp. Default: the Flux default.").Envar("OCI_PROVIDER").EnumVar(&cfg.Render.OCIProvider, "", "generic", "aws", "azure", "gcp")
	kingpin.Flag("runner-pod-application", "Value of the application label of the runner pods.").Default("kubernetes").StringVar(&cfg.Render.RunnerPodApplication)
	kingpin.Flag("runner-pod-component", "Value of the component label of the runner pods. Defaults to --name.").StringVar(&cfg.Render.RunnerPodComponent)
	kingpin.Flag("oci-pull-secret", "Optional Secret with registry credentials for the infrastructure module repository.").StringVar(&cfg.Render.OCIPullSecret)
	kingpin.Parse()
	cfg.Render.Namespace = cfg.Namespace
	cfg.Render.Name = cfg.Name
	if cfg.Render.RunnerPodComponent == "" {
		cfg.Render.RunnerPodComponent = cfg.Name
	}
	if cfg.Render.ClusterToken.Namespace == "" {
		cfg.Render.ClusterToken.Namespace = cfg.Namespace
	}
}
