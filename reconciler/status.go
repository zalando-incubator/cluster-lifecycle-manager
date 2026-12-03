package reconciler

import (
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Phase is how far a cluster has come.
type Phase string

const (
	PhasePending          Phase = "Pending"
	PhasePlanning         Phase = "Planning"
	PhaseAwaitingApproval Phase = "AwaitingApproval"
	PhaseApplying         Phase = "Applying"
	PhaseInfraReady       Phase = "InfraReady"
	PhaseDelivering       Phase = "Delivering"
	PhaseReady            Phase = "Ready"
	PhaseFailed           Phase = "Failed"
)

// ReasonNoProgress is the reason of a phase that has not changed for a long
// time while the underlying object reports no failure.
const ReasonNoProgress = "NoProgress"

// DefaultStuckAfter is how long an object may stay in a not yet finished state
// before it is reported as making no progress.
const DefaultStuckAfter = 15 * time.Minute

// Status is the derived state of a cluster, with the reason and message of the
// underlying object.
type Status struct {
	Phase   Phase
	Reason  string
	Message string
}

// String renders the phase as in the contract: Failed(<reason>) or the phase.
func (s Status) String() string {
	if s.Phase == PhaseFailed && s.Reason != "" {
		return fmt.Sprintf("Failed(%s)", s.Reason)
	}
	return string(s.Phase)
}

// StatusInput is what the phase is derived from.
type StatusInput struct {
	// Terraform is nil if the object does not exist.
	Terraform *unstructured.Unstructured
	// HelmReleases are the HelmReleases of the cluster that exist.
	HelmReleases []*unstructured.Unstructured
	// ExpectedReleases is how many HelmReleases the cluster should have. Zero
	// means as many as exist.
	ExpectedReleases int
	// ProvisionSource is the OCIRepository of the infrastructure module, nil
	// if it does not exist.
	ProvisionSource *unstructured.Unstructured
	// OutputsReady is true if the outputs Secret has the endpoint and CA.
	OutputsReady bool
	// IdentityExpected is true if the cluster has a module for its AWS side. Identity is its Terraform resource
	// (nil if it does not exist) and IdentityOutputsReady tells that its outputs Secret exists.
	IdentityExpected     bool
	Identity             *unstructured.Unstructured
	IdentityOutputsReady bool
	// Approve is the config item provision_approve.
	Approve    string
	Now        time.Time
	StuckAfter time.Duration
}

type condition struct {
	Status         string
	Reason         string
	Message        string
	LastTransition time.Time
}

func conditionsOf(obj *unstructured.Unstructured) map[string]condition {
	out := map[string]condition{}
	if obj == nil {
		return out
	}
	items, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, item := range items {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		c := condition{}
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

func failed(c condition) Status {
	reason := c.Reason
	if reason == "" {
		reason = "Failed"
	}
	return Status{Phase: PhaseFailed, Reason: reason, Message: c.Message}
}

// Derive derives the phase of a cluster from its Terraform resource, the
// outputs Secret and its HelmRelease. See terraform-status.md and
// helmrelease-status.md for the conditions it relies on.
//
// The Ready condition of the Terraform resource is not enough: it stays
// Unknown while the runner pod cannot start, and it can be Unknown while apply
// and outputs have already succeeded. Apply and Output decide whether the
// infrastructure exists.
func Derive(in StatusInput) Status {
	if in.StuckAfter <= 0 {
		in.StuckAfter = DefaultStuckAfter
	}

	if in.Terraform == nil {
		return Status{Phase: PhasePending, Message: "Terraform resource does not exist yet"}
	}
	tf := conditionsOf(in.Terraform)

	// tofu-controller reconciles a new Terraform resource before its source has
	// fetched the artifact and reports ArtifactFailed. Look at the source
	// itself: waiting is not a failure, and a failing source says why.
	if st, ok := in.artifactStatus(tf); ok {
		return st
	}

	if c, ok := tf["Stalled"]; ok && c.Status == "True" {
		return failed(c)
	}
	// Plan=False with "no changes" is the success case.
	if c, ok := tf["Plan"]; ok && c.Status == "False" && c.Reason != "TerraformPlannedNoChanges" {
		return failed(c)
	}
	if c, ok := tf["Apply"]; ok && c.Status == "False" {
		return failed(c)
	}
	if c, ok := tf["Ready"]; ok && c.Status == "False" {
		return failed(c)
	}

	if c, ok := tf["Plan"]; ok && c.Status == "True" && c.Reason == "TerraformPlannedWithChanges" {
		if in.Approve == ApproveManual {
			return Status{Phase: PhaseAwaitingApproval, Reason: c.Reason, Message: c.Message}
		}
		return in.noProgress(Status{Phase: PhaseApplying, Reason: c.Reason, Message: c.Message}, tf["Ready"])
	}
	if c, ok := tf["Apply"]; ok && c.Status == "Unknown" {
		return in.noProgress(Status{Phase: PhaseApplying, Reason: c.Reason, Message: c.Message}, tf["Ready"])
	}

	apply, output := tf["Apply"], tf["Output"]
	if apply.Status != "True" || output.Status != "True" || !in.OutputsReady {
		ready, hasReady := tf["Ready"]
		st := Status{Phase: PhasePlanning, Reason: ready.Reason, Message: ready.Message}
		if !hasReady {
			st.Phase = PhasePending
		}
		return in.noProgress(st, ready)
	}

	// The cluster exists. If it has an AWS side, that has to exist before the delivery.
	if in.IdentityExpected {
		if st, waiting := in.deriveIdentity(); waiting {
			return st
		}
	}
	// The infrastructure exists. What is left is the delivery.
	return in.deriveDelivery(apply)
}

// deriveIdentity derives the state of the AWS side of the cluster. It returns true with a status while the AWS
// side does not exist yet or failed; false means it exists.
func (in StatusInput) deriveIdentity() (Status, bool) {
	const prefix = "AWS identity: "
	prefixed := func(st Status) Status {
		st.Message = prefix + st.Message
		return st
	}
	if in.Identity == nil {
		return Status{Phase: PhasePending, Message: prefix + "Terraform resource does not exist yet"}, true
	}
	tf := conditionsOf(in.Identity)

	// The source may not have its artifact yet: waiting, not a failure.
	if c, ok := tf["Ready"]; ok && c.Status == "False" && c.Reason == "ArtifactFailed" {
		return Status{Phase: PhasePending, Reason: "WaitingForSource", Message: prefix + c.Message}, true
	}
	// The resource waits for the Terraform resource of the cluster.
	if c, ok := tf["Ready"]; ok && c.Status == "False" && c.Reason == reasonDependencyNotReady {
		return Status{Phase: PhasePending, Reason: c.Reason, Message: prefix + c.Message}, true
	}
	if c, ok := tf["Stalled"]; ok && c.Status == "True" {
		return prefixed(failed(c)), true
	}
	if c, ok := tf["Plan"]; ok && c.Status == "False" && c.Reason != "TerraformPlannedNoChanges" {
		return prefixed(failed(c)), true
	}
	if c, ok := tf["Apply"]; ok && c.Status == "False" {
		return prefixed(failed(c)), true
	}
	if c, ok := tf["Ready"]; ok && c.Status == "False" {
		return prefixed(failed(c)), true
	}
	if c, ok := tf["Plan"]; ok && c.Status == "True" && c.Reason == "TerraformPlannedWithChanges" {
		if in.Approve == ApproveManual {
			return Status{Phase: PhaseAwaitingApproval, Reason: c.Reason, Message: prefix + c.Message}, true
		}
		return in.noProgress(prefixed(Status{Phase: PhaseApplying, Reason: c.Reason, Message: c.Message}), tf["Ready"]), true
	}
	if c, ok := tf["Apply"]; ok && c.Status == "Unknown" {
		return in.noProgress(prefixed(Status{Phase: PhaseApplying, Reason: c.Reason, Message: c.Message}), tf["Ready"]), true
	}
	apply, output := tf["Apply"], tf["Output"]
	if apply.Status != "True" || output.Status != "True" || !in.IdentityOutputsReady {
		ready := tf["Ready"]
		return in.noProgress(prefixed(Status{Phase: PhasePlanning, Reason: ready.Reason, Message: ready.Message}), ready), true
	}
	return Status{}, false
}

// reasonDependencyNotReady is what a HelmRelease reports while a release it
// depends on is not ready. That is waiting, not a failure of its own.
const reasonDependencyNotReady = "DependencyNotReady"

// deriveDelivery aggregates the HelmReleases of a cluster: any release that
// failed on its own fails the cluster, all ready means ready, anything else is
// delivering.
func (in StatusInput) deriveDelivery(apply condition) Status {
	expected := in.ExpectedReleases
	if expected < len(in.HelmReleases) {
		expected = len(in.HelmReleases)
	}
	if len(in.HelmReleases) == 0 {
		return Status{Phase: PhaseInfraReady, Reason: apply.Reason, Message: "infrastructure is ready, the delivery is not created yet"}
	}

	var (
		ready      int
		waiting    []condition
		firstFail  *Status
		failedName string
	)
	for _, hr := range in.HelmReleases {
		c := conditionsOf(hr)
		if st, ok := c["Stalled"]; ok && st.Status == "True" {
			if firstFail == nil {
				f := failed(st)
				firstFail, failedName = &f, hr.GetName()
			}
			continue
		}
		rd := c["Ready"]
		switch {
		case rd.Status == "True":
			ready++
		case rd.Status == "False" && rd.Reason != reasonDependencyNotReady:
			if firstFail == nil {
				f := failed(rd)
				firstFail, failedName = &f, hr.GetName()
			}
		default:
			waiting = append(waiting, rd)
		}
	}

	if firstFail != nil {
		if len(in.HelmReleases) > 1 || expected > 1 {
			firstFail.Message = fmt.Sprintf("%s: %s", failedName, firstFail.Message)
		}
		return *firstFail
	}
	if ready == len(in.HelmReleases) && ready == expected {
		msg := ""
		if expected > 1 {
			msg = fmt.Sprintf("%d of %d releases are ready", ready, expected)
		} else if len(in.HelmReleases) == 1 {
			msg = conditionsOf(in.HelmReleases[0])["Ready"].Message
		}
		reason := ""
		if expected == 1 {
			reason = conditionsOf(in.HelmReleases[0])["Ready"].Reason
		}
		return Status{Phase: PhaseReady, Reason: reason, Message: msg}
	}

	st := Status{Phase: PhaseDelivering}
	if expected > 1 {
		st.Message = fmt.Sprintf("%d of %d releases are ready", ready, expected)
	} else if len(waiting) > 0 {
		st.Reason, st.Message = waiting[0].Reason, waiting[0].Message
	}
	// Report no progress by the release that has waited the longest.
	var oldest condition
	for _, w := range waiting {
		if oldest.LastTransition.IsZero() || (!w.LastTransition.IsZero() && w.LastTransition.Before(oldest.LastTransition)) {
			oldest = w
		}
	}
	return in.noProgress(st, oldest)
}

// noProgress marks a status that is not final and has not changed for too long.
func (in StatusInput) noProgress(st Status, ready condition) Status {
	if ready.LastTransition.IsZero() || in.Now.IsZero() {
		return st
	}
	if age := in.Now.Sub(ready.LastTransition); age > in.StuckAfter {
		st.Message = fmt.Sprintf("no progress for %s: %s", age.Truncate(time.Minute), st.Message)
		st.Reason = ReasonNoProgress
	}
	return st
}

// artifactStatus handles a Terraform resource that reports ArtifactFailed. It
// returns false if the failure is not about the artifact, or if the source is
// ready and the failure is real.
func (in StatusInput) artifactStatus(tf map[string]condition) (Status, bool) {
	failedOnArtifact := false
	for _, t := range []string{"Ready", "Plan", "Apply"} {
		if c, ok := tf[t]; ok && c.Status == "False" && c.Reason == "ArtifactFailed" {
			failedOnArtifact = true
		}
	}
	if !failedOnArtifact {
		return Status{}, false
	}

	if in.ProvisionSource == nil {
		return Status{Phase: PhasePending, Reason: "WaitingForSource", Message: "module source does not exist yet"}, true
	}
	src := conditionsOf(in.ProvisionSource)["Ready"]
	switch src.Status {
	case "True":
		return Status{}, false
	case "False":
		return Status{Phase: PhaseFailed, Reason: src.Reason, Message: "module source: " + src.Message}, true
	}
	return Status{Phase: PhasePending, Reason: "WaitingForSource", Message: "module source is not ready yet: " + src.Message}, true
}
