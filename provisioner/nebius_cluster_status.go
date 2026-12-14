package provisioner

import (
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type tofuPhase string

const (
	tofuPhasePending          tofuPhase = "Pending"
	tofuPhasePlanning         tofuPhase = "Planning"
	tofuPhaseAwaitingApproval tofuPhase = "AwaitingApproval"
	tofuPhaseApplying         tofuPhase = "Applying"
	tofuPhaseReady            tofuPhase = "Ready"
	tofuPhaseFailed           tofuPhase = "Failed"
)

const (
	tofuReasonNoProgress = "NoProgress"
	// tofuDefaultStuckAfter is how long a not yet finished state may last before it is reported as no progress.
	tofuDefaultStuckAfter = 15 * time.Minute
)

// tofuStatus is the derived state of the Terraform resource of a cluster.
type tofuStatus struct {
	Phase   tofuPhase
	Reason  string
	Message string
}

func (s tofuStatus) String() string {
	if s.Phase == tofuPhaseFailed && s.Reason != "" {
		return fmt.Sprintf("Failed(%s)", s.Reason)
	}
	return string(s.Phase)
}

// tofuStatusInput is what the phase is derived from.
type tofuStatusInput struct {
	// Terraform and Source are nil if the object does not exist.
	Terraform *unstructured.Unstructured
	Source    *unstructured.Unstructured
	// OutputsReady is true if the outputs Secret has the endpoint and CA.
	OutputsReady bool
	Approve      string
	Now          time.Time
	StuckAfter   time.Duration
}

type tofuCondition struct {
	Status         string
	Reason         string
	Message        string
	LastTransition time.Time
}

func tofuConditionsOf(obj *unstructured.Unstructured) map[string]tofuCondition {
	out := map[string]tofuCondition{}
	if obj == nil {
		return out
	}
	items, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, item := range items {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		c := tofuCondition{}
		c.Status, _ = m["status"].(string)
		c.Reason, _ = m["reason"].(string)
		c.Message, _ = m["message"].(string)
		if ts, _ := m["lastTransitionTime"].(string); ts != "" {
			c.LastTransition, _ = time.Parse(time.RFC3339, ts)
		}
		if t, _ := m["type"].(string); t != "" {
			out[t] = c
		}
	}
	return out
}

func tofuFailed(c tofuCondition) tofuStatus {
	reason := c.Reason
	if reason == "" {
		reason = "Failed"
	}
	return tofuStatus{Phase: tofuPhaseFailed, Reason: reason, Message: c.Message}
}

// deriveTofuStatus derives the phase of a cluster from its Terraform resource and the outputs Secret.
//
// The Ready condition alone is not enough: it stays Unknown while the runner pod cannot start, and it can be
// Unknown while apply and outputs have already succeeded. Apply and Output decide whether the cluster exists.
func deriveTofuStatus(in tofuStatusInput) tofuStatus {
	if in.StuckAfter <= 0 {
		in.StuckAfter = tofuDefaultStuckAfter
	}
	if in.Terraform == nil {
		return tofuStatus{Phase: tofuPhasePending, Message: "Terraform resource does not exist yet"}
	}
	tf := tofuConditionsOf(in.Terraform)

	// tofu-controller reconciles a new Terraform resource before its source has fetched the artifact and reports
	// ArtifactFailed. Look at the source itself: waiting is not a failure, and a failing source says why.
	if st, ok := in.artifactStatus(tf); ok {
		return st
	}

	if c, ok := tf["Stalled"]; ok && c.Status == "True" {
		return tofuFailed(c)
	}
	// Plan=False with "no changes" is the success case.
	if c, ok := tf["Plan"]; ok && c.Status == "False" && c.Reason != "TerraformPlannedNoChanges" {
		return tofuFailed(c)
	}
	if c, ok := tf["Apply"]; ok && c.Status == "False" {
		return tofuFailed(c)
	}
	if c, ok := tf["Ready"]; ok && c.Status == "False" {
		return tofuFailed(c)
	}

	if c, ok := tf["Plan"]; ok && c.Status == "True" && c.Reason == "TerraformPlannedWithChanges" {
		if in.Approve == tofuApproveManual {
			return tofuStatus{Phase: tofuPhaseAwaitingApproval, Reason: c.Reason, Message: c.Message}
		}
		return in.noProgress(tofuStatus{Phase: tofuPhaseApplying, Reason: c.Reason, Message: c.Message}, tf["Ready"])
	}
	if c, ok := tf["Apply"]; ok && c.Status == "Unknown" {
		return in.noProgress(tofuStatus{Phase: tofuPhaseApplying, Reason: c.Reason, Message: c.Message}, tf["Ready"])
	}

	apply, output := tf["Apply"], tf["Output"]
	if apply.Status != "True" || output.Status != "True" || !in.OutputsReady {
		ready, hasReady := tf["Ready"]
		st := tofuStatus{Phase: tofuPhasePlanning, Reason: ready.Reason, Message: ready.Message}
		if !hasReady {
			st.Phase = tofuPhasePending
		}
		return in.noProgress(st, ready)
	}
	return tofuStatus{Phase: tofuPhaseReady, Reason: apply.Reason, Message: "the cluster exists"}
}

// noProgress marks a status that is not final and has not changed for too long.
func (in tofuStatusInput) noProgress(st tofuStatus, ready tofuCondition) tofuStatus {
	if ready.LastTransition.IsZero() || in.Now.IsZero() {
		return st
	}
	if age := in.Now.Sub(ready.LastTransition); age > in.StuckAfter {
		st.Message = fmt.Sprintf("no progress for %s: %s", age.Truncate(time.Minute), st.Message)
		st.Reason = tofuReasonNoProgress
	}
	return st
}

// artifactStatus handles a Terraform resource that reports ArtifactFailed. It returns false if the failure is not
// about the artifact, or if the source is ready and the failure is real.
func (in tofuStatusInput) artifactStatus(tf map[string]tofuCondition) (tofuStatus, bool) {
	failedOnArtifact := false
	for _, t := range []string{"Ready", "Plan", "Apply"} {
		if c, ok := tf[t]; ok && c.Status == "False" && c.Reason == "ArtifactFailed" {
			failedOnArtifact = true
		}
	}
	if !failedOnArtifact {
		return tofuStatus{}, false
	}
	if in.Source == nil {
		return tofuStatus{Phase: tofuPhasePending, Reason: "WaitingForSource", Message: "module source does not exist yet"}, true
	}
	src := tofuConditionsOf(in.Source)["Ready"]
	switch src.Status {
	case "True":
		return tofuStatus{}, false
	case "False":
		return tofuStatus{Phase: tofuPhaseFailed, Reason: src.Reason, Message: "module source: " + src.Message}, true
	}
	return tofuStatus{Phase: tofuPhasePending, Reason: "WaitingForSource", Message: "module source is not ready yet: " + src.Message}, true
}
