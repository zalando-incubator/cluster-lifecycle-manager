package provisioner

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// hostClient is the part of the Kubernetes API of the host cluster that cluster creation needs. It exists so tests
// can replace the API server.
type hostClient interface {
	// Get returns an object or nil if it does not exist.
	Get(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
	// Apply applies the object with server-side apply, forcing conflicts with other field managers on the fields it
	// sets. Applying an unchanged object changes nothing.
	Apply(ctx context.Context, obj *unstructured.Unstructured) error
}

var (
	gvrSecret        = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	gvrOCIRepository = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"}
	gvrTerraform     = schema.GroupVersionResource{Group: "infra.contrib.fluxcd.io", Version: "v1alpha2", Resource: "terraforms"}
)

func hostGVRFor(obj *unstructured.Unstructured) (schema.GroupVersionResource, error) {
	switch obj.GetAPIVersion() + "/" + obj.GetKind() {
	case "source.toolkit.fluxcd.io/v1/OCIRepository":
		return gvrOCIRepository, nil
	case "infra.contrib.fluxcd.io/v1alpha2/Terraform":
		return gvrTerraform, nil
	}
	return schema.GroupVersionResource{}, fmt.Errorf("unsupported kind %s %s", obj.GetAPIVersion(), obj.GetKind())
}

type dynamicHostClient struct {
	client       dynamic.Interface
	fieldManager string
}

// newDynamicHostClient returns a hostClient on top of a dynamic Kubernetes client.
func newDynamicHostClient(client dynamic.Interface, fieldManager string) hostClient {
	return &dynamicHostClient{client: client, fieldManager: fieldManager}
}

func (c *dynamicHostClient) Get(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	obj, err := c.client.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return obj, err
}

func (c *dynamicHostClient) Apply(ctx context.Context, obj *unstructured.Unstructured) error {
	gvr, err := hostGVRFor(obj)
	if err != nil {
		return err
	}
	_, err = c.client.Resource(gvr).Namespace(obj.GetNamespace()).Apply(ctx, obj.GetName(), obj,
		metav1.ApplyOptions{FieldManager: c.fieldManager, Force: true})
	if err != nil {
		return fmt.Errorf("apply %s %s: %w", obj.GetKind(), obj.GetName(), err)
	}
	return nil
}
