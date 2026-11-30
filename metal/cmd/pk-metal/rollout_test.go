package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	metalv1alpha1 "github.com/dennisklein/platform-kit/metal/api/v1alpha1"
)

const planHash = "sha256:00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

// planned is a Talos upgrade the operator proposed and planned: two control
// planes, then a worker.
func planned() *osv1alpha1.TalosRollout {
	step := func(node, host string, role osv1alpha1.NodeRole) osv1alpha1.RolloutStep {
		return osv1alpha1.RolloutStep{Kind: osv1alpha1.RolloutStepNode, Node: node, Host: host, Role: role,
			From: "v1.14.6", To: "v1.14.7", RebootRequired: true,
			Actions: []string{"drain", "talosUpgrade", "waitNodeReady", "uncordon"}}
	}
	return &osv1alpha1.TalosRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "lab-talosupgrade-1a2b3c4d", UID: "u1",
			CreationTimestamp: metav1.NewTime(time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC))},
		Spec: osv1alpha1.TalosRolloutSpec{
			ClusterRef: osv1alpha1.Reference{Name: "lab"}, Kind: osv1alpha1.RolloutTalosUpgrade,
			Target: &osv1alpha1.RolloutTarget{TalosVersion: "v1.14.7"}, ProposedBy: operator,
		},
		Status: osv1alpha1.TalosRolloutStatus{
			Plan: []osv1alpha1.RolloutStep{
				step("cp-1", "pk0001", osv1alpha1.RoleControlPlane),
				step("cp-2", "pk0002", osv1alpha1.RoleControlPlane),
				step("worker-1", "pk0003", osv1alpha1.RoleWorker),
			},
			PlanHash: planHash,
			Conditions: []metav1.Condition{
				{Type: osv1alpha1.ConditionPlanned, Status: metav1.ConditionTrue, Reason: osv1alpha1.ReasonPlanReady, Message: "3 nodes"},
				{Type: osv1alpha1.ConditionApproved, Status: metav1.ConditionFalse, Reason: osv1alpha1.ReasonAwaitingApproval},
			},
		},
	}
}

func TestRenderRollout(t *testing.T) {
	out := renderRollout(planned())
	assert.Contains(t, out, "TalosUpgrade on cluster lab to Talos v1.14.7")
	assert.Contains(t, out, "1. cp-1 (controlplane, host pk0001): v1.14.6 -> v1.14.7, REBOOTS")
	assert.Contains(t, out, "3. worker-1")
	assert.Contains(t, out, "pauses after the first node")
	assert.Contains(t, out, "state AwaitingApproval")
	assert.Less(t, strings.Index(out, "cp-2"), strings.Index(out, "worker-1"), "the order is the plan's order")
}

// rollout list says what status and the metric say: an abort that waits for
// a running step reads as the controller's reason, Aborted.
func TestListRollouts(t *testing.T) {
	aborting := planned()
	aborting.Name, aborting.UID, aborting.Spec.Abort = "lab-talosupgrade-0f0f0f0f", "u0", true
	aborting.Spec.Approval = osv1alpha1.RolloutApproval{ApprovedBy: "alice", PlanHash: planHash}
	aborting.Status.Conditions = append(aborting.Status.Conditions[:1], metav1.Condition{Type: osv1alpha1.ConditionProgressing,
		Status: metav1.ConditionTrue, Reason: osv1alpha1.ReasonRolloutAborted, Message: "waiting for 1 running step(s)"})
	now := time.Date(2030, 1, 1, 13, 0, 0, 0, time.UTC)
	var out, errOut bytes.Buffer
	require.NoError(t, listRollouts(context.Background(), fakeClient(), &out, &errOut, now))
	assert.Empty(t, out.String(), "a script that reads the rows gets none")
	assert.Equal(t, "no rollouts\n", errOut.String())

	cl := fakeClient(planned(), aborting)
	require.NoError(t, listRollouts(context.Background(), cl, &out, io.Discard, now))
	assert.Regexp(t, `(?m)^ROLLOUT\s+CLUSTER\s+KIND\s+TARGET\s+NODES\s+STATE\s+APPROVED\s+AGE$`, out.String())
	assert.Regexp(t, `(?m)^lab-talosupgrade-0f0f0f0f\s+lab\s+TalosUpgrade\s+Talos v1.14.7\s+0/3\s+Aborted\s+alice\s+1h\n`+
		`lab-talosupgrade-1a2b3c4d\s+lab\s+TalosUpgrade\s+Talos v1.14.7\s+0/3\s+AwaitingApproval\s+-\s+1h$`, out.String(),
		"by name, as status sorts")
}

func TestApproveRollout(t *testing.T) {
	ctx := context.Background()
	t.Run("binds the approval to the plan shown", func(t *testing.T) {
		cl := fakeClient(planned())
		var out bytes.Buffer
		require.NoError(t, approveRollout(ctx, cl, rolloutApproval{Name: "lab-talosupgrade-1a2b3c4d",
			User: "alice", In: strings.NewReader("y\n"), Interactive: true, Out: &out}))
		ro := fetch(t, cl, planned())
		assert.Equal(t, "alice", ro.Spec.Approval.ApprovedBy)
		assert.Equal(t, planHash, ro.Spec.Approval.PlanHash)
		assert.Contains(t, out.String(), "cp-1")
	})
	t.Run("no means nothing changes", func(t *testing.T) {
		cl := fakeClient(planned())
		err := approveRollout(ctx, cl, rolloutApproval{Name: "lab-talosupgrade-1a2b3c4d",
			User: "alice", In: strings.NewReader("n\n"), Interactive: true, Out: &bytes.Buffer{}})
		require.ErrorIs(t, err, errDeclined)
		assert.Empty(t, approvedBy(t, cl, planned()))
	})
	t.Run("refusals", func(t *testing.T) {
		blocked := planned()
		blocked.Status.Conditions[0].Status = metav1.ConditionFalse
		blocked.Status.Conditions[0].Message = "node worker-1 has no fresh dry run"
		assert.ErrorContains(t, approvableRollout(blocked), "no fresh dry run")
		empty := planned()
		empty.Status.PlanHash = ""
		assert.ErrorContains(t, approvableRollout(empty), "no plan yet")
		done := planned()
		done.Spec.Approval = osv1alpha1.RolloutApproval{ApprovedBy: "bob", PlanHash: planHash}
		assert.ErrorContains(t, approvableRollout(done), "already approved by bob")
		moved := planned()
		moved.Status.Conditions = append(moved.Status.Conditions, metav1.Condition{Type: osv1alpha1.ConditionComplete,
			Status: metav1.ConditionFalse, Reason: osv1alpha1.ReasonPlanChanged, Message: "the plan changed before approval"})
		assert.ErrorContains(t, approvableRollout(moved), "has ended (PlanChanged: the plan changed before approval)")
	})
	t.Run("no terminal and no --yes", func(t *testing.T) {
		cl := fakeClient(planned())
		err := approveRollout(ctx, cl, rolloutApproval{Name: "lab-talosupgrade-1a2b3c4d", User: "alice", Out: &bytes.Buffer{}})
		require.ErrorContains(t, err, "--yes")
	})
}

// patchRecorder keeps the body of every patch it passes on.
type patchRecorder struct {
	client.Client
	bodies [][]byte
}

func (p *patchRecorder) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	body, err := patch.Data(obj)
	if err != nil {
		return err
	}
	p.bodies = append(p.bodies, body)
	return p.Client.Patch(ctx, obj, patch, opts...)
}

// TestApproveRolloutWhatWasShown: --yes skips the question, never the
// preconditions. The approval lands on the rollout object that was read, with
// its plan, or on nothing.
func TestApproveRolloutWhatWasShown(t *testing.T) {
	ctx := context.Background()
	name := "lab-talosupgrade-1a2b3c4d"
	for _, yes := range []bool{true, false} {
		t.Run(fmt.Sprintf("the patch carries uid, resourceVersion and plan hash (yes=%v)", yes), func(t *testing.T) {
			inner := fakeClient(planned())
			read := fetch(t, inner, planned())
			cl := &patchRecorder{Client: inner}
			require.NoError(t, approveRollout(ctx, cl, rolloutApproval{Name: name, User: "alice", Yes: yes,
				In: strings.NewReader("y\n"), Interactive: true, Out: &bytes.Buffer{}}))
			require.Len(t, cl.bodies, 1)
			var body struct {
				Metadata struct {
					UID             string `json:"uid"`
					ResourceVersion string `json:"resourceVersion"`
				} `json:"metadata"`
				Spec struct {
					Approval osv1alpha1.RolloutApproval `json:"approval"`
				} `json:"spec"`
			}
			require.NoError(t, json.Unmarshal(cl.bodies[0], &body))
			assert.Equal(t, "u1", body.Metadata.UID)
			assert.Equal(t, read.ResourceVersion, body.Metadata.ResourceVersion)
			assert.Equal(t, osv1alpha1.RolloutApproval{ApprovedBy: "alice", PlanHash: planHash}, body.Spec.Approval)
		})
	}

	for _, tc := range []struct {
		name    string
		change  func(*osv1alpha1.TalosRollout)
		wantErr string
	}{
		{"a new plan between the read and the patch is refused with --yes", func(now *osv1alpha1.TalosRollout) {
			now.Status.PlanHash = "sha256:" + strings.Repeat("b", 64)
			now.Status.Plan = now.Status.Plan[:1]
		}, "changed since its plan was shown"},
		{"an abort between the read and the patch is refused with --yes",
			func(now *osv1alpha1.TalosRollout) { now.Spec.Abort = true }, "was aborted; there is nothing to approve"},
		{"a status write with the same plan is read again and approved",
			func(now *osv1alpha1.TalosRollout) { now.Status.Conditions[0].Message = "3 nodes, checked again" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := fakeClient(planned())
			cl := &conflictOnce{Client: inner, meanwhile: func() { edit(t, inner, planned(), tc.change) }}
			err := approveRollout(ctx, cl, rolloutApproval{Name: name, User: "alice", Yes: true, Out: &bytes.Buffer{}})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, approvedBy(t, inner, planned()))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "alice", approvedBy(t, inner, planned()))
		})
	}
}

func TestResumePauseAbort(t *testing.T) {
	ctx := context.Background()
	ro := planned()
	ro.Spec.Approval = osv1alpha1.RolloutApproval{ApprovedBy: "alice", PlanHash: planHash}
	ro.Spec.Paused = true
	ro.Status.Steps = []osv1alpha1.RolloutStepStatus{{State: osv1alpha1.RolloutNodeSucceeded}, {State: osv1alpha1.RolloutNodePending}, {State: osv1alpha1.RolloutNodePending}}
	cl := fakeClientAs("bob", ro)
	require.NoError(t, resumeRollout(ctx, cl, ro.Name, &bytes.Buffer{}))
	resumed := fetch(t, cl, ro)
	assert.False(t, resumed.Spec.Paused)
	assert.Equal(t, planHash, resumed.Annotations[osv1alpha1.AnnotationRolloutResume], "resume names the plan it lets go on")
	assert.Equal(t, "bob", resumed.Annotations[metalv1alpha1.AnnotationRequestedBy], "resume names who let the rollout go on")

	require.NoError(t, pauseRollout(ctx, cl, ro.Name, &bytes.Buffer{}))
	assert.True(t, fetch(t, cl, ro).Spec.Paused)

	require.ErrorContains(t, abortRollout(ctx, cl, ro.Name, prompt{Out: &bytes.Buffer{}}), "--yes")
	never, wr := io.Pipe()
	defer wr.Close()
	slow := prompt{Interactive: true, In: never, Out: &bytes.Buffer{}, Window: 20 * time.Millisecond}
	require.ErrorContains(t, abortRollout(ctx, cl, ro.Name, slow), "no answer within 0s; nothing changed")
	assert.False(t, fetch(t, cl, ro).Spec.Abort)
	require.NoError(t, abortRollout(ctx, cl, ro.Name, prompt{Yes: true, Out: &bytes.Buffer{}}))
	assert.True(t, fetch(t, cl, ro).Spec.Abort)

	unapproved := planned()
	unapproved.Name = "other"
	require.NoError(t, cl.Create(ctx, unapproved))
	require.ErrorContains(t, resumeRollout(ctx, cl, "other", &bytes.Buffer{}), "approve it first")
}

// A resume before the first node is done must not lift the pause after it:
// the controller skips that pause when the resume annotation names the plan.
func TestResumeKeepsTheFirstNodePause(t *testing.T) {
	ctx := context.Background()
	running := func(paused bool) *osv1alpha1.TalosRollout {
		ro := planned()
		ro.Spec.Approval = osv1alpha1.RolloutApproval{ApprovedBy: "alice", PlanHash: planHash}
		ro.Spec.Paused = paused
		ro.Status.Steps = []osv1alpha1.RolloutStepStatus{{State: osv1alpha1.RolloutNodeRunning}, {State: osv1alpha1.RolloutNodePending}, {State: osv1alpha1.RolloutNodePending}}
		return ro
	}

	t.Run("refused while the first node runs", func(t *testing.T) {
		ro := running(false)
		cl := fakeClientAs("bob", ro)
		require.ErrorContains(t, resumeRollout(ctx, cl, ro.Name, &bytes.Buffer{}), "pauses after it")
		assert.Empty(t, fetch(t, cl, ro).Annotations[osv1alpha1.AnnotationRolloutResume])
	})
	t.Run("a pause by a person is lifted, the pause after the first node stays", func(t *testing.T) {
		ro := running(true)
		cl := fakeClientAs("bob", ro)
		require.NoError(t, resumeRollout(ctx, cl, ro.Name, &bytes.Buffer{}))
		got := fetch(t, cl, ro)
		assert.False(t, got.Spec.Paused)
		assert.Empty(t, got.Annotations[osv1alpha1.AnnotationRolloutResume])
		assert.Equal(t, "bob", got.Annotations[metalv1alpha1.AnnotationRequestedBy])
	})
}
