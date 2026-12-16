package provisioner

import (
	"bytes"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const tofuApplyHeartbeatInterval = 30 * time.Second

// Only emit resource lifecycle status, not plans, attributes or resource IDs.
var tofuResourceProgress = regexp.MustCompile(`^([A-Za-z_][^[:space:]]*\.[^[:space:]]+): ((?:Creating|Modifying|Destroying|Reading|Refreshing state|Still creating|Still modifying|Still destroying|Still reading)\.\.\.|(?:Creation|Modifications|Destruction|Read) complete after [0-9hms]+)(?: \[[^\r\n]*\])?$`)
var tofuProgressElapsed = regexp.MustCompile(`(?:\[|, )([0-9hms]+ elapsed)\]$`)

// tofuApplyOutput captures complete diagnostics while logging selected progress
// lines as they arrive. It handles lines split across writes from either stream.
type tofuApplyOutput struct {
	mu          sync.Mutex
	logger      *log.Entry
	all         bytes.Buffer
	pending     []byte
	discardLine bool
}

func (w *tofuApplyOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.all.Write(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		part := p
		if end >= 0 {
			part = p[:end]
		}
		if !w.discardLine {
			if len(w.pending)+len(part) > 64*1024 {
				w.pending = nil
				w.discardLine = true
			} else {
				w.pending = append(w.pending, part...)
			}
		}
		if end < 0 {
			break
		}
		if !w.discardLine {
			w.logProgress(w.pending)
		}
		w.pending = nil
		w.discardLine = false
		p = p[end+1:]
	}
	return n, err
}

func (w *tofuApplyOutput) logProgress(line []byte) {
	text := strings.TrimSuffix(string(line), "\r")
	match := tofuResourceProgress.FindStringSubmatch(text)
	if match != nil {
		status := match[2]
		if elapsed := tofuProgressElapsed.FindStringSubmatch(text); elapsed != nil {
			status += " [" + elapsed[1] + "]"
		}
		w.logger.WithField("tofu_command", "apply").Infof("OpenTofu %s: %s", match[1], status)
	}
}

func (w *tofuApplyOutput) finish() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.discardLine && len(w.pending) > 0 {
		w.logProgress(w.pending)
	}
	return w.all.Bytes()
}

func tofuApplyHeartbeats(logger *log.Entry, ticks <-chan time.Time, done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case <-ticks:
			logger.WithField("tofu_command", "apply").Info("OpenTofu apply is still running")
		}
	}
}

func runTofuApply(cmd *exec.Cmd, logger *log.Entry) ([]byte, error) {
	output := &tofuApplyOutput{logger: logger}
	cmd.Stdout, cmd.Stderr = output, output
	ticker := time.NewTicker(tofuApplyHeartbeatInterval)
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tofuApplyHeartbeats(logger, ticker.C, done)
	}()
	err := cmd.Run()
	close(done)
	<-stopped
	ticker.Stop()
	return output.finish(), err
}
