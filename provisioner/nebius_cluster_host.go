package provisioner

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/zalando-incubator/cluster-lifecycle-manager/config"
)

// hostClient is the part of the Kubernetes API of the host cluster that cluster creation needs. It exists so tests
// can replace the API server.
type hostClient interface {
	// Get returns an object or nil if it does not exist.
	Get(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
	// Apply applies the object with server-side apply, forcing conflicts with other field managers on the fields it
	// sets. Applying an unchanged object changes nothing.
	Apply(ctx context.Context, gvr schema.GroupVersionResource, obj *unstructured.Unstructured) error
}

var (
	gvrSecret        = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	gvrOCIRepository = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"}
	gvrTerraform     = schema.GroupVersionResource{Group: "infra.contrib.fluxcd.io", Version: "v1alpha2", Resource: "terraforms"}
)

type dynamicHostClient struct {
	client       dynamic.Interface
	fieldManager string
}

func (c *dynamicHostClient) Get(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	obj, err := c.client.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return obj, err
}

func (c *dynamicHostClient) Apply(ctx context.Context, gvr schema.GroupVersionResource, obj *unstructured.Unstructured) error {
	_, err := c.client.Resource(gvr).Namespace(obj.GetNamespace()).Apply(ctx, obj.GetName(), obj,
		metav1.ApplyOptions{FieldManager: c.fieldManager, Force: true})
	if err != nil {
		return fmt.Errorf("apply %s %s: %w", obj.GetKind(), obj.GetName(), err)
	}
	return nil
}

// EnableClusterCreation lets the provisioner create clusters with the config item cluster_creation set to
// tofu-controller. It talks to the host cluster only.
func (p *NebiusProvisioner) EnableClusterCreation(cfg config.NebiusClusterCreation) error {
	restConfig, err := hostRESTConfig(cfg.HostKubeconfig)
	if err != nil {
		return err
	}
	client, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create client of the host cluster: %w", err)
	}
	p.clusterCreator = newTofuClusterCreator(&dynamicHostClient{client: client, fieldManager: cfg.Name}, tofuRenderer{cfg})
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
