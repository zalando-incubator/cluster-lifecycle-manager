package reconciler

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

// ChannelContent is what the reconciler needs from a channel artifact.
type ChannelContent struct {
	// File is the content of channel.yaml.
	File []byte
	// Dirs are the directories in the root that hold a Helm chart.
	Dirs map[string]bool
}

// ChannelReader reads a channel from the artifact of its source.
type ChannelReader interface {
	// Read returns the content of the artifact at the URL.
	Read(ctx context.Context, artifactURL string) (*ChannelContent, error)
}

// DefaultMaxArtifactBytes limits how much of an artifact is read.
const DefaultMaxArtifactBytes = 64 << 20

// HTTPChannelReader downloads the artifact (a .tar.gz) that the Flux
// source-controller serves for a GitRepository. The URL contains the commit,
// so a result never goes stale and is cached.
type HTTPChannelReader struct {
	Client   *http.Client
	MaxBytes int64

	mu    sync.Mutex
	cache map[string]*ChannelContent
	order []string
}

const channelCacheSize = 16

// NewHTTPChannelReader returns a reader with a timeout of one minute.
func NewHTTPChannelReader() *HTTPChannelReader {
	return &HTTPChannelReader{Client: &http.Client{Timeout: time.Minute}}
}

// Read implements ChannelReader.
func (r *HTTPChannelReader) Read(ctx context.Context, artifactURL string) (*ChannelContent, error) {
	r.mu.Lock()
	if c, ok := r.cache[artifactURL]; ok {
		r.mu.Unlock()
		return c, nil
	}
	r.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifactURL, nil)
	if err != nil {
		return nil, err
	}
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download channel artifact: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download channel artifact: %s", resp.Status)
	}
	limit := r.MaxBytes
	if limit <= 0 {
		limit = DefaultMaxArtifactBytes
	}
	content, err := readChannelArtifact(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache == nil {
		r.cache = map[string]*ChannelContent{}
	}
	if _, ok := r.cache[artifactURL]; !ok {
		r.order = append(r.order, artifactURL)
		if len(r.order) > channelCacheSize {
			delete(r.cache, r.order[0])
			r.order = r.order[1:]
		}
	}
	r.cache[artifactURL] = content
	return content, nil
}

// readChannelArtifact reads channel.yaml and the chart directories from a
// gzipped tarball. Nothing is written to disk.
func readChannelArtifact(r io.Reader) (*ChannelContent, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("channel artifact is not gzip: %w", err)
	}
	tr := tar.NewReader(gz)
	content := &ChannelContent{Dirs: map[string]bool{}}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read channel artifact: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := strings.TrimPrefix(path.Clean(hdr.Name), "./")
		switch parts := strings.Split(name, "/"); {
		case name == ChannelFile:
			data, err := io.ReadAll(io.LimitReader(tr, 1<<20))
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", ChannelFile, err)
			}
			content.File = data
		case len(parts) == 2 && parts[1] == "Chart.yaml":
			content.Dirs[parts[0]] = true
		}
	}
	if content.File == nil {
		return nil, fmt.Errorf("the channel artifact has no %s in its root", ChannelFile)
	}
	return content, nil
}
