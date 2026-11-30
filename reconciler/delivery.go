package reconciler

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// moduleSource returns the source object of the infrastructure module: the
// GitRepository of the channel or the OCIRepository of the module.
func (r *Reconciler) moduleSource(ctx context.Context, spec *ClusterSpec) (*unstructured.Unstructured, error) {
	n := resourceNames(spec)
	if spec.ChannelModule() {
		src, err := r.Client.Get(ctx, gvrGitRepository, r.Config.Namespace, n.channelSource)
		if err != nil {
			return nil, fmt.Errorf("get GitRepository %s: %w", n.channelSource, err)
		}
		return src, nil
	}
	src, err := r.Client.Get(ctx, gvrOCIRepository, r.Config.Namespace, n.provisionSource)
	if err != nil {
		return nil, fmt.Errorf("get OCIRepository %s: %w", n.provisionSource, err)
	}
	return src, nil
}

// readChannel reads the releases of the channel of a cluster from the
// artifact of its GitRepository. If the channel is not available yet it
// returns nil and says what it waits for. An unusable channel file is an
// error.
func (r *Reconciler) readChannel(ctx context.Context, spec *ClusterSpec) (ch *Channel, waiting string, err error) {
	n := resourceNames(spec)
	if r.Channels == nil {
		return nil, "", fmt.Errorf("the cluster takes its releases from the channel, but no channel reader is configured")
	}
	src, err := r.Client.Get(ctx, gvrGitRepository, r.Config.Namespace, n.channelSource)
	if err != nil {
		return nil, "", fmt.Errorf("get GitRepository %s: %w", n.channelSource, err)
	}
	if src == nil {
		return nil, fmt.Sprintf("GitRepository %s does not exist yet", n.channelSource), nil
	}
	url, _, _ := unstructured.NestedString(src.Object, "status", "artifact", "url")
	if url == "" {
		msg := fmt.Sprintf("GitRepository %s has no artifact yet", n.channelSource)
		if c, ok := conditionsOf(src)["Ready"]; ok && c.Message != "" {
			msg += ": " + c.Message
		}
		return nil, msg, nil
	}
	content, err := r.Channels.Read(ctx, url)
	if err != nil {
		return nil, "", fmt.Errorf("read the channel %q: %w", spec.ChannelName, err)
	}
	ch, err = ParseChannel(content.File, content.Dirs, r.Config.ChannelBootstrap)
	if err != nil {
		return nil, "", fmt.Errorf("channel %q: %w", spec.ChannelName, err)
	}
	for _, rel := range ch.Releases {
		// A Helm release name has at most 53 characters; the object name at most 253.
		if len(rel.Name) > 53 {
			return nil, "", fmt.Errorf("channel %q: release name %q is longer than 53 characters", spec.ChannelName, rel.Name)
		}
	}
	return ch, "", nil
}

// deliveryObjects returns the HelmReleases of a cluster that exist, and how
// many there should be.
func (r *Reconciler) deliveryObjects(ctx context.Context, spec *ClusterSpec) (objs []*unstructured.Unstructured, expected int, err error) {
	ns := r.Config.Namespace
	if !spec.ChannelReleases() {
		hr, err := r.Client.Get(ctx, gvrHelmRelease, ns, resourceNames(spec).release)
		if err != nil {
			return nil, 0, fmt.Errorf("get HelmRelease %s: %w", resourceNames(spec).release, err)
		}
		if hr == nil {
			return nil, 1, nil
		}
		return []*unstructured.Unstructured{hr}, 1, nil
	}
	ch, _, err := r.readChannel(ctx, spec)
	if err != nil || ch == nil {
		// Without the channel nothing was created yet; the reconcile reports why.
		return nil, 0, nil
	}
	for _, rel := range ch.Releases {
		name := releaseObjectName(rel.Name, spec)
		hr, err := r.Client.Get(ctx, gvrHelmRelease, ns, name)
		if err != nil {
			return nil, 0, fmt.Errorf("get HelmRelease %s: %w", name, err)
		}
		if hr != nil {
			objs = append(objs, hr)
		}
	}
	return objs, len(ch.Releases), nil
}
