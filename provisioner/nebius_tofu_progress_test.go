package provisioner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/cluster-lifecycle-manager/api"
	"github.com/zalando-incubator/cluster-lifecycle-manager/channel"
)

func TestTofuApplyOutputProgress(t *testing.T) {
	var logs bytes.Buffer
	logger := log.New()
	logger.SetOutput(&logs)
	output := &tofuApplyOutput{logger: log.NewEntry(logger).WithField("cluster", "my-cluster")}
	chunks := []string{
		"Plan: secret = plan-secret\n  plan-secret.value: Creating...\nmodule.cluster.resource.this: Cre",
		"ating...\nmodule.cluster.resource.this: Still creating... [10s elapsed]\n",
		"module.cluster.resource.this: Still destroying... [id=private-id, 30s elapsed]\n",
		"module.cluster.resource.this: Creation complete after 20s [id=private-id]\n",
		strings.Repeat("x", 65*1024),
		"\nmodule.cluster.resource.this: Refreshing state... [id=private-id]",
	}
	for _, chunk := range chunks {
		_, err := output.Write([]byte(chunk))
		require.NoError(t, err)
	}
	require.Equal(t, strings.Join(chunks, ""), string(output.finish()))
	for _, want := range []string{"my-cluster", "Creating...", "Still creating... [10s elapsed]", "Still destroying... [30s elapsed]", "Creation complete after 20s", "Refreshing state..."} {
		require.Contains(t, logs.String(), want)
	}
	require.NotContains(t, logs.String(), "plan-secret")
	require.NotContains(t, logs.String(), "private-id")
	require.NotContains(t, logs.String(), strings.Repeat("x", 1024))
}

type tofuProgressLogWriter struct{ lines chan string }

func (w tofuProgressLogWriter) Write(p []byte) (int, error) {
	select {
	case w.lines <- string(p):
	default:
	}
	return len(p), nil
}

func TestTofuApplyHeartbeat(t *testing.T) {
	lines := make(chan string, 1)
	logger := log.New()
	logger.SetOutput(tofuProgressLogWriter{lines: lines})
	ticks, done, stopped := make(chan time.Time), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tofuApplyHeartbeats(log.NewEntry(logger), ticks, done)
	}()
	ticks <- time.Now()
	select {
	case line := <-lines:
		require.Contains(t, line, "OpenTofu apply is still running")
	case <-time.After(5 * time.Second):
		t.Error("heartbeat was not logged")
	}
	close(done)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("heartbeat did not stop")
	}
}

func TestNebiusTofuApplyLogsProgressWhileRunning(t *testing.T) {
	dir := t.TempDir()
	module := filepath.Join(dir, "cluster/nebius/tofu")
	require.NoError(t, os.MkdirAll(module, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(module, "main.tf"), []byte("# module"), 0600))
	creds := filepath.Join(dir, "credentials.json")
	require.NoError(t, os.WriteFile(creds, []byte("{}"), 0600))
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	gate := filepath.Join(dir, "gate")
	require.NoError(t, syscall.Mkfifo(gate, 0600))
	script := `#!/bin/sh
if [ "$1" = apply ]; then
  echo 'module.cluster.nebius_mk8s_v1_cluster.this: Creating...'
  read -r value < "$TEST_PROGRESS_GATE"
fi
if [ "$1" = output ]; then echo '"mk8scluster-created"'; fi
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tofu"), []byte(script), 0700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TEST_PROGRESS_GATE", gate)
	config, err := channel.NewSimpleConfig("main", dir, false)
	require.NoError(t, err)
	p := NewNebiusProvisioner(nil, "", nil, creds, false).(*NebiusProvisioner)
	cluster := &api.Cluster{ID: "registry-id", Alias: "test", ConfigItems: map[string]string{"nebius_tofu_state_bucket": "bucket", "nebius_tofu_state_region": "region", "nebius_allow_empty_node_pools": "true"}}
	adapter := &awsAdapter{config: aws.Config{Credentials: credentials.NewStaticCredentialsProvider("key", "secret", "token")}}
	lines := make(chan string, 16)
	logger := log.New()
	logger.SetOutput(tofuProgressLogWriter{lines: lines})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		id  string
		err error
	}
	results := make(chan result, 1)
	go func() {
		id, err := p.provisionTofu(ctx, log.NewEntry(logger), adapter, cluster, config, nil)
		results <- result{id, err}
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
waitForProgress:
	for {
		select {
		case line := <-lines:
			if strings.Contains(line, "nebius_mk8s_v1_cluster.this: Creating...") {
				break waitForProgress
			}
		case result := <-results:
			t.Fatalf("apply ended before reporting progress: %v", result.err)
		case <-timer.C:
			t.Fatal("apply progress was not logged while the command was running")
		}
	}
	f, err := os.OpenFile(gate, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = fmt.Fprintln(f, "continue")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	select {
	case result := <-results:
		require.NoError(t, result.err)
		require.Equal(t, "mk8scluster-created", result.id)
	case <-time.After(5 * time.Second):
		t.Fatal("apply did not finish after the gate was released")
	}
}
