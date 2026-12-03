package reconciler

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func tarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

var dirsOf = func(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

func TestParseChannelOrdersByDependencies(t *testing.T) {
	ch, err := ParseChannel([]byte(`
dummy: {dependsOn: [kube-state]}
kube-state: {dependsOn: [cluster-base], namespace: kube-system}
cluster-base: {}
alpha: {dependsOn: [cluster-base]}
`), dirsOf("dummy", "kube-state", "cluster-base", "alpha"), "cluster-base")
	require.NoError(t, err)
	var names []string
	for _, r := range ch.Releases {
		names = append(names, r.Name)
	}
	// the bootstrap release is first, dependencies come before dependents, the rest is alphabetical
	require.Equal(t, []string{"cluster-base", "alpha", "kube-state", "dummy"}, names)
	require.Equal(t, "kube-system", ch.Releases[2].Namespace)
	require.Equal(t, "dummy", ch.Releases[3].Namespace, "the namespace defaults to the release name")
}

func TestParseChannelReportsAllProblems(t *testing.T) {
	_, err := ParseChannel([]byte(`
a: {dependsOn: [missing]}
b: {dependsOn: [b]}
Bad_Name: {}
`), dirsOf("a", "b"), "cluster-base")
	require.Error(t, err)
	for _, want := range []string{
		`bootstrap release "cluster-base" is not listed`,
		`depends on "missing"`,
		`depends on itself`,
		`"Bad_Name" is not a valid name`,
		`release "Bad_Name" has no chart directory`,
	} {
		require.Contains(t, err.Error(), want)
	}
}

func TestParseChannelRejectsCyclesAndUnknownFields(t *testing.T) {
	_, err := ParseChannel([]byte("cluster-base: {}\na: {dependsOn: [b]}\nb: {dependsOn: [a]}\n"), dirsOf("cluster-base", "a", "b"), "cluster-base")
	require.ErrorContains(t, err, "dependency cycle")

	_, err = ParseChannel([]byte("cluster-base: {version: 1.0}\n"), dirsOf("cluster-base"), "cluster-base")
	require.Error(t, err, "chart versions do not belong into channel.yaml")

	_, err = ParseChannel([]byte("cluster-base: {dependsOn: [a]}\na: {}\n"), dirsOf("cluster-base", "a"), "cluster-base")
	require.ErrorContains(t, err, "must not depend on anything")

	_, err = ParseChannel([]byte("{}"), nil, "cluster-base")
	require.ErrorContains(t, err, "lists no releases")
}

func TestHTTPChannelReader(t *testing.T) {
	var hits int32
	body := tarball(t, map[string]string{
		"channel.yaml":               "cluster-base: {}\n",
		"cluster-base/Chart.yaml":    "name: cluster-base\n",
		"cluster-base/templates/a.y": "x",
		"modules/m/main.tf":          "x",
		"README.md":                  "x",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.URL.Path == "/missing.tar.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	reader := NewHTTPChannelReader()
	c, err := reader.Read(context.Background(), srv.URL+"/a.tar.gz")
	require.NoError(t, err)
	require.Equal(t, "cluster-base: {}\n", string(c.File))
	require.Equal(t, map[string]bool{"cluster-base": true}, c.Dirs, "only directories of the root with a Chart.yaml are charts")

	// the URL contains the commit, so a second read comes from the cache
	_, err = reader.Read(context.Background(), srv.URL+"/a.tar.gz")
	require.NoError(t, err)
	require.EqualValues(t, 1, atomic.LoadInt32(&hits))

	_, err = reader.Read(context.Background(), srv.URL+"/missing.tar.gz")
	require.ErrorContains(t, err, "404")
}

func TestChannelArtifactNeedsTheFile(t *testing.T) {
	_, err := readChannelArtifact(bytes.NewReader(tarball(t, map[string]string{"README.md": "x"})))
	require.ErrorContains(t, err, "no channel.yaml")
	_, err = readChannelArtifact(bytes.NewReader([]byte("not gzip")))
	require.ErrorContains(t, err, "not gzip")
}
