package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	metalv1alpha1 "github.com/dennisklein/platform-kit/metal/api/v1alpha1"
	"github.com/dennisklein/platform-kit/metal/internal/talos"
	talosfake "github.com/dennisklein/platform-kit/metal/internal/talos/fake"
)

// ---- the pure rules -------------------------------------------------------

// etcdReportOf builds an etcd reading: members by hostname, the healthy
// ones, the leader and the learners.
func etcdReportOf(members []string, healthy []string, leader string, learners ...string) *etcdReport {
	v := &etcdReport{via: "x", sick: map[uint64]string{}}
	for i, m := range members {
		id := uint64(i + 1)
		v.members = append(v.members, talos.EtcdMember{ID: id, Hostname: m, IsLearner: slices.Contains(learners, m)})
		if !slices.Contains(healthy, m) {
			v.sick[id] = "does not answer"
		}
		if m == leader {
			v.leader = id
		}
	}
	return v
}

func TestRemovalVerdict(t *testing.T) {
	three := []string{"cp-1", "cp-2", "cp-3"}
	for name, tc := range map[string]struct {
		v       *etcdReport
		node    string
		leaving []string
		acked   bool
		want    string
	}{
		"3 to 2 leaves an even count": {v: etcdReportOf(three, three, "cp-1"), node: "cp-3", want: metalv1alpha1.ReasonEtcdRiskRefused},
		"3 to 2, acknowledged":        {v: etcdReportOf(three, three, "cp-1"), node: "cp-3", acked: true},
		"4 to 3":                      {v: etcdReportOf([]string{"cp-1", "cp-2", "cp-3", "cp-4"}, []string{"cp-1", "cp-2", "cp-3", "cp-4"}, "cp-1"), node: "cp-4"},
		"2 to 1":                      {v: etcdReportOf([]string{"cp-1", "cp-2"}, []string{"cp-1", "cp-2"}, "cp-1"), node: "cp-2"},
		"the last member":             {v: etcdReportOf([]string{"cp-1"}, []string{"cp-1"}, "cp-1"), node: "cp-1", want: metalv1alpha1.ReasonEtcdRiskRefused},
		"a dead member of 4 leaves 3 healthy of 3": {v: etcdReportOf([]string{"cp-1", "cp-2", "cp-3", "cp-4"}, three, "cp-1"), node: "cp-4"},
		"a healthy member leaves too few healthy": {v: etcdReportOf([]string{"cp-1", "cp-2", "cp-3", "cp-4", "cp-5"}, []string{"cp-1", "cp-2", "cp-3"}, "cp-1"),
			node: "cp-3", want: metalv1alpha1.ReasonEtcdRiskRefused},
		"a learner is pending":            {v: etcdReportOf([]string{"cp-1", "cp-2", "cp-3", "cp-4"}, three, "cp-1", "cp-4"), node: "cp-3", want: metalv1alpha1.ReasonRemovalWaiting},
		"the leader waits for the others": {v: etcdReportOf(three, three, "cp-1"), node: "cp-1", leaving: []string{"cp-1", "cp-2"}, acked: true, want: metalv1alpha1.ReasonRemovalWaiting},
		"a follower goes first":           {v: etcdReportOf(three, three, "cp-1"), node: "cp-2", leaving: []string{"cp-1", "cp-2"}, acked: true},
		"not a member: nothing changes":   {v: etcdReportOf(three, three, "cp-1"), node: "cp-9"},
		"etcd unreadable waits":           {v: &etcdReport{}, node: "cp-1", want: metalv1alpha1.ReasonRemovalWaiting},
		"etcd unreadable, acknowledged":   {v: &etcdReport{}, node: "cp-1", acked: true},
	} {
		t.Run(name, func(t *testing.T) {
			reason, msg := removalVerdict(tc.v, "no answer", tc.node, "lab", tc.leaving, tc.acked)
			assert.Equal(t, tc.want, reason, msg)
			if reason == metalv1alpha1.ReasonEtcdRiskRefused || name == "etcd unreadable waits" {
				assert.Contains(t, msg, "hostclaim -n <namespace> <claim> "+metalv1alpha1.AnnotationAckEtcdRisk+namedLift,
					"the refusal says how to acknowledge it")
			}
		})
	}
}

func TestJoinVerdict(t *testing.T) {
	one := []string{"cp-1"}
	for name, tc := range map[string]struct {
		v       *etcdReport
		joining []string
		want    string // a fragment of the message; "" to go ahead
	}{
		"healthy, nobody joining":         {v: etcdReportOf(one, one, "cp-1")},
		"a learner waits for promotion":   {v: etcdReportOf([]string{"cp-1", "cp-2"}, one, "cp-1", "cp-2"), want: "still a learner"},
		"an unhealthy member":             {v: etcdReportOf([]string{"cp-1", "cp-2"}, one, "cp-1"), want: "not healthy"},
		"another control plane joining":   {v: etcdReportOf(one, one, "cp-1"), joining: []string{"cp-2"}, want: "join one at a time"},
		"a stale member of the same name": {v: etcdReportOf([]string{"cp-1", "cp-3"}, []string{"cp-1", "cp-3"}, "cp-1"), want: "still lists a member named cp-3"},
		"etcd unreadable":                 {v: &etcdReport{}, want: "no answer"},
	} {
		t.Run(name, func(t *testing.T) {
			msg := joinVerdict(tc.v, "no answer", "cp-3", "lab", tc.joining)
			if tc.want == "" {
				assert.Empty(t, msg)
				return
			}
			assert.Contains(t, msg, tc.want)
		})
	}
}

// ---- a cluster of fake machines ------------------------------------------

// lifecycleLab is a bootstrapped cluster "lab" of fake machines sharing one
// etcd, its TalosNodes, and a claim reconciler over a fake API.
type lifecycleLab struct {
	r        *HostClaimReconciler
	fleet    *talosfake.Fleet
	etcd     *talosfake.EtcdCluster
	machines map[string]*talosfake.Machine
}

func labNode(name string, role osv1alpha1.NodeRole, i int) *osv1alpha1.TalosNode {
	n := &osv1alpha1.TalosNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)},
		Spec: osv1alpha1.TalosNodeSpec{
			ClusterRef: osv1alpha1.Reference{Name: "lab"}, Role: role, Address: fmt.Sprintf("10.0.0.%d", i),
		},
	}
	n.Status.Conditions = []metav1.Condition{
		{Type: osv1alpha1.ConditionMachineReachable, Status: metav1.ConditionTrue, Reason: osv1alpha1.ReasonMachineAPI, LastTransitionTime: metav1.Now()},
		{Type: osv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: osv1alpha1.ReasonNodeReady, LastTransitionTime: metav1.Now()},
	}
	return n
}

// newLifecycleLab runs the control planes cps (members of one etcd, cps[0]
// leading) and the workers, each TalosNode named after its machine; extra
// objects go into the API too.
func newLifecycleLab(t *testing.T, cps, workers []string, extra ...client.Object) *lifecycleLab {
	t.Helper()
	cluster := &osv1alpha1.TalosCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "lab"},
		Spec: osv1alpha1.TalosClusterSpec{
			TalosVersion: "v1.14.6", SecretsRef: osv1alpha1.SecretReference{Namespace: "pk-metal", Name: "lab-secrets"},
		},
		Status: osv1alpha1.TalosClusterStatus{BootstrappedAt: ptr.To(metav1.Now())},
	}
	objs := []client.Object{cluster, bundleSecret(t, "pk-metal", "lab-secrets"), slotlessEndpoint()}
	lab := &lifecycleLab{fleet: talosfake.NewFleet(), etcd: talosfake.NewEtcdCluster(), machines: map[string]*talosfake.Machine{}}
	i := 1
	for _, group := range []struct {
		names []string
		role  osv1alpha1.NodeRole
	}{{cps, osv1alpha1.RoleControlPlane}, {workers, osv1alpha1.RoleWorker}} {
		for _, name := range group.names {
			n := labNode(name, group.role, i)
			m := lab.fleet.AddRunning(n.Spec.Address, name, "v1.14.6", []byte("config of "+name))
			if group.role == osv1alpha1.RoleControlPlane {
				m.JoinEtcd(lab.etcd, false)
			}
			lab.machines[name] = m
			objs = append(objs, n)
			i++
		}
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&metalv1alpha1.HostOperation{}, &metalv1alpha1.HostClaim{}, &osv1alpha1.TalosNode{}).
		WithObjects(append(objs, extra...)...).Build()
	lab.r = &HostClaimReconciler{
		Client: cl, Proposer: "operator",
		Dial: lab.fleet.Dialer(), CredentialsNamespace: "pk-metal",
	}
	return lab
}

func opActionKeys(op *metalv1alpha1.HostOperation) []string {
	return actionKeys(op.Spec.Actions)
}

func TestReadEtcdSeesStaleAndLearnerMembers(t *testing.T) {
	lab := newLifecycleLab(t, []string{"cp-1", "cp-2"}, nil)
	stale := lab.etcd.AddStale("cp-9")
	cluster := &osv1alpha1.TalosCluster{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "lab"}, cluster))

	v, why, err := lab.r.etcdOf(t.Context(), cluster)
	require.NoError(t, err)
	require.Empty(t, why)
	require.Len(t, v.members, 3, "a member no machine runs is still a member")
	voting, healthy := v.voting()
	assert.Equal(t, 3, voting)
	assert.Equal(t, 2, healthy, "nobody answers for the stale member")
	assert.Contains(t, v.unhealthy(), "cp-9")
	assert.Equal(t, lab.etcd.Leader(), v.leader)
	assert.NotNil(t, v.member("cp-9"))
	assert.Equal(t, stale, v.member("cp-9").ID)
}

// ---- removal on release ---------------------------------------------------

func TestReleaseOfAnsweringControlPlaneLeavesEtcdAndWipes(t *testing.T) {
	claim, host := claimOn("cp-3")
	claim.Annotations = map[string]string{metalv1alpha1.AnnotationAckEtcdRisk: "scaling 3 to 1"}
	lab := newLifecycleLab(t, []string{"cp-1", "cp-2", "cp-3"}, nil, host)

	require.False(t, releasePass(t, lab.r, claim))
	rel := releaseOps(t, lab.r, claim)
	require.Len(t, rel, 1)
	assert.Equal(t, []string{"cordon", "drain", "etcdLeave", "talosReset", "deleteKubernetesNode", "powerOff"},
		opActionKeys(&rel[0]), "leave etcd, wipe, then power off; no slot to eject behind this endpoint")
	reset := rel[0].Spec.Actions[3].TalosReset
	assert.False(t, *reset.Graceful, "the steps before did what a graceful reset does")
	assert.Empty(t, reset.Mode, "a release wipes every disk")
	assert.Empty(t, rel[0].Annotations[metalv1alpha1.AnnotationDiskNotWiped])
	assert.Contains(t, provisionedCond(t, claim).Message, "takes it out of etcd")

	got := &metalv1alpha1.Host{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "host-a"}, got))
	assert.NotContains(t, got.Annotations, metalv1alpha1.AnnotationDiskNotWiped)

	succeedOp(t, lab.r, &rel[0])
	require.True(t, releasePass(t, lab.r, claim))
	assert.False(t, hostBound(t, lab.r))
}

func TestReleaseOfTheOnlyControlPlanePlansNoEtcdStep(t *testing.T) {
	claim, host := claimOn("cp-1")
	claim.Annotations = map[string]string{metalv1alpha1.AnnotationAckEtcdRisk: "the cluster ends"}
	lab := newLifecycleLab(t, []string{"cp-1"}, nil, host)

	require.False(t, releasePass(t, lab.r, claim))
	rel := releaseOps(t, lab.r, claim)
	require.Len(t, rel, 1)
	assert.Equal(t, []string{"cordon", "drain", "talosReset", "powerOff"},
		opActionKeys(&rel[0]), "the only member has no peer to leave to, and once it is wiped no API is left to delete its Node")
}

func TestReleaseOfUnreachableControlPlaneRemovesItsMemberByID(t *testing.T) {
	claim, host := claimOn("cp-4")
	lab := newLifecycleLab(t, []string{"cp-1", "cp-2", "cp-3", "cp-4"}, nil, host)
	// cp-4's machine is dead: its node does not answer, and its member is
	// not healthy.
	lab.machines["cp-4"].SetUnreachable(true)
	node := &osv1alpha1.TalosNode{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "cp-4"}, node))
	meta.SetStatusCondition(&node.Status.Conditions, metav1.Condition{Type: osv1alpha1.ConditionMachineReachable,
		Status: metav1.ConditionFalse, Reason: osv1alpha1.ReasonDialFailed})
	require.NoError(t, lab.r.Status().Update(t.Context(), node))
	var id uint64
	for _, m := range lab.etcd.Members() {
		if m.Hostname == "cp-4" {
			id = m.ID
		}
	}

	require.False(t, releasePass(t, lab.r, claim))
	rel := releaseOps(t, lab.r, claim)
	require.Len(t, rel, 1)
	assert.Equal(t, []string{"etcdRemoveMember", "deleteKubernetesNode", "powerOff"}, opActionKeys(&rel[0]))
	assert.Equal(t, memberIDHex(id), rel[0].Spec.Actions[0].EtcdRemoveMember.MemberID, "the member read at proposal is frozen in")
	assert.Positive(t, rel[0].Spec.Actions[2].PowerOff.GracefulTimeoutSeconds, "the OS may still be up: ask it first")

	got := &metalv1alpha1.Host{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "host-a"}, got))
	assert.Equal(t, "lab/cp-4", got.Annotations[metalv1alpha1.AnnotationDiskNotWiped], "nothing wiped the disk")

	succeedOp(t, lab.r, &rel[0])
	require.True(t, releasePass(t, lab.r, claim))
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "host-a"}, got))
	assert.Nil(t, got.Spec.ClaimRef, "released to the pool")
	assert.Equal(t, "lab/cp-4", got.Annotations[metalv1alpha1.AnnotationDiskNotWiped], "and marked until a wipe")
}

func TestReleaseRefusesTwoToOneWithoutLeavingAnEvenCount(t *testing.T) {
	// 3 to 2 is refused without an acknowledgement.
	claim, host := claimOn("cp-3")
	lab := newLifecycleLab(t, []string{"cp-1", "cp-2", "cp-3"}, nil, host)
	require.False(t, releasePass(t, lab.r, claim))
	assert.Empty(t, releaseOps(t, lab.r, claim))
	c := provisionedCond(t, claim)
	assert.Equal(t, metalv1alpha1.ReasonEtcdRiskRefused, c.Reason)
	assert.Contains(t, c.Message, "even number")
	assert.True(t, hostBound(t, lab.r))
}

func TestOneControlPlaneLeavesAtATime(t *testing.T) {
	claim, host := claimOn("cp-4")
	lab := newLifecycleLab(t, []string{"cp-1", "cp-2", "cp-3", "cp-4", "cp-5"}, nil, host,
		// cp-5's removal is proposed and not finished yet.
		&metalv1alpha1.HostOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "release-host-b", Namespace: "pk-metal"},
			Spec: metalv1alpha1.HostOperationSpec{HostRef: metalv1alpha1.Reference{Name: "host-b"}, ProposedBy: "operator",
				Actions: []metalv1alpha1.HostOperationAction{{EtcdLeave: &metalv1alpha1.EtcdLeaveAction{NodeRef: metalv1alpha1.Reference{Name: "cp-5"}}}}},
		})
	require.False(t, releasePass(t, lab.r, claim))
	assert.Empty(t, releaseOps(t, lab.r, claim))
	c := provisionedCond(t, claim)
	assert.Equal(t, metalv1alpha1.ReasonRemovalWaiting, c.Reason)
	assert.Contains(t, c.Message, "release-host-b")
}

// ---- a deleted TalosNode --------------------------------------------------

func TestDeletedTalosNodeIsRemovedWhileTheClaimKeepsTheMachine(t *testing.T) {
	claim, host := claimOn("w-1")
	lab := newLifecycleLab(t, []string{"cp-1"}, []string{"w-1"}, host, claim)
	node := &osv1alpha1.TalosNode{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "w-1"}, node))
	node.Finalizers = []string{talosNodeMemberFinalizer}
	require.NoError(t, lab.r.Update(t.Context(), node))
	require.NoError(t, lab.r.Delete(t.Context(), node))

	require.NoError(t, lab.r.provision(t.Context(), claim, "host-a"))
	ops, err := lab.r.claimOps(t.Context(), claim, purposeRemove)
	require.NoError(t, err)
	require.Len(t, ops, 1)
	assert.Equal(t, []string{"cordon", "drain", "talosReset", "deleteKubernetesNode", "powerOff"}, opActionKeys(&ops[0]))
	assert.Equal(t, "w-1", ops[0].Labels[labelNode])
	assert.Equal(t, metalv1alpha1.ReasonRemovingNode, provisionedCond(t, claim).Reason)

	// The finalizer waits for the claim's record of the install.
	fin := &TalosNodeMemberReconciler{Client: lab.r.Client, Dial: lab.fleet.Dialer(), CredentialsNamespace: "pk-metal"}
	reason, msg, err := fin.blocked(t.Context(), node)
	require.NoError(t, err)
	assert.Equal(t, osv1alpha1.ReasonMachineAssigned, reason, msg)

	succeedOp(t, lab.r, &ops[0])
	require.NoError(t, lab.r.provision(t.Context(), claim, "host-a"))
	assert.Nil(t, claim.Status.HandOff, "the install is gone, and so is its record")
	assert.Equal(t, metalv1alpha1.ReasonNodeRemoved, provisionedCond(t, claim).Reason)
	assert.True(t, hostBound(t, lab.r), "the claim keeps the machine")

	fresh := &metalv1alpha1.HostClaim{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKeyFromObject(claim), fresh))
	fresh.Status = claim.Status
	require.NoError(t, lab.r.Status().Update(t.Context(), fresh))
	res, err := fin.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "w-1"}})
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	err = lab.r.Get(t.Context(), client.ObjectKey{Name: "w-1"}, node)
	assert.True(t, client.IgnoreNotFound(err) == nil && err != nil, "the finalizer let the node go")
}

// TestRemovalReadsPastAStaleCache: a removal that finds no boot of the node
// lets the TalosNode go, which cannot be taken back. A boot that has just
// captured its baseline, which the cache does not show yet, is seen through
// the API server, and the machine gets its removal.
func TestRemovalReadsPastAStaleCache(t *testing.T) {
	claim, host := claimOn("w-1")
	claim.Status.HandOff = nil // a first install: no hand-off yet
	lab := newLifecycleLab(t, []string{"cp-1"}, []string{"w-1"}, host, claim, bootOp("boot", "w-1", false, true))
	node := &osv1alpha1.TalosNode{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "w-1"}, node))
	node.Finalizers = []string{talosNodeMemberFinalizer}
	require.NoError(t, lab.r.Update(t.Context(), node))
	require.NoError(t, lab.r.Delete(t.Context(), node))
	store := lab.r.Client
	lab.r.APIReader = store
	lab.r.Client = &staleLists{Client: store, cache: claimReconcilerFor(t, bootOp("boot", "w-1", false, false)).Client}

	require.NoError(t, lab.r.provision(t.Context(), claim, "host-a"))
	assert.Equal(t, metalv1alpha1.ReasonRemovingNode, provisionedCond(t, claim).Reason)
	ops := &metalv1alpha1.HostOperationList{}
	require.NoError(t, store.List(t.Context(), ops, client.MatchingLabels{labelPurpose: purposeRemove}))
	assert.Len(t, ops.Items, 1, "the boot ran: the machine gets a removal")
}

func TestFinalizerWaitsForTheEtcdMember(t *testing.T) {
	lab := newLifecycleLab(t, []string{"cp-1", "cp-2"}, nil)
	node := &osv1alpha1.TalosNode{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "cp-2"}, node))
	fin := &TalosNodeMemberReconciler{Client: lab.r.Client, Dial: lab.fleet.Dialer(), CredentialsNamespace: "pk-metal"}

	_, err := fin.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "cp-2"}})
	require.NoError(t, err)
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "cp-2"}, node))
	require.Contains(t, node.Finalizers, talosNodeMemberFinalizer, "every node gets the finalizer")

	require.NoError(t, lab.r.Delete(t.Context(), node))
	res, err := fin.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "cp-2"}})
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "cp-2"}, node))
	c := meta.FindStatusCondition(node.Status.Conditions, osv1alpha1.ConditionRemovalBlocked)
	require.NotNil(t, c)
	assert.Equal(t, osv1alpha1.ReasonEtcdMemberRemains, c.Reason)

	// The member leaves (a removal ran): the deletion finishes.
	for _, m := range lab.etcd.Members() {
		if m.Hostname == "cp-2" {
			c, err := lab.fleet.Dialer()(t.Context(), talos.Target{Endpoint: "10.0.0.1", Talosconfig: []byte("x")})
			require.NoError(t, err)
			require.NoError(t, c.EtcdRemoveMemberByID(t.Context(), m.ID))
		}
	}
	_, err = fin.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "cp-2"}})
	require.NoError(t, err)
	assert.Error(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "cp-2"}, node), "gone")
}

// An etcd recovery that has not finished acts on its target node: the
// node's deletion waits for it, and an event of the operation wakes the node.
func TestFinalizerWaitsForAnEtcdRecovery(t *testing.T) {
	op := &metalv1alpha1.HostOperation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "pk-metal", Name: "lab-etcd-recover-cp-1"},
		Spec: metalv1alpha1.HostOperationSpec{HostRef: metalv1alpha1.Reference{Name: "host-a"}, Actions: []metalv1alpha1.HostOperationAction{{
			EtcdRecover: &metalv1alpha1.EtcdRecoverAction{NodeRef: metalv1alpha1.Reference{Name: "cp-1"}},
		}}},
	}
	lab := newLifecycleLab(t, []string{"cp-1", "cp-2"}, nil, op)
	node := &osv1alpha1.TalosNode{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "cp-1"}, node))
	fin := &TalosNodeMemberReconciler{Client: lab.r.Client, Dial: lab.fleet.Dialer(), CredentialsNamespace: "pk-metal"}

	reason, msg, err := fin.blocked(t.Context(), node)
	require.NoError(t, err)
	assert.Equal(t, osv1alpha1.ReasonMachineAssigned, reason, msg)
	assert.Contains(t, msg, "operation pk-metal/lab-etcd-recover-cp-1 acts on this node")
	assert.Equal(t, []ctrl.Request{requestFor("cp-1")}, nodesOfOperation(t.Context(), op))
}

// With no control plane to ask, the finalizer says how to let the node go,
// in the form that admission accepts.
func TestFinalizerHintWhenEtcdIsUnreadable(t *testing.T) {
	lab := newLifecycleLab(t, []string{"cp-1", "cp-2"}, nil)
	for _, m := range lab.machines {
		m.SetUnreachable(true)
	}
	node := &osv1alpha1.TalosNode{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "cp-2"}, node))
	fin := &TalosNodeMemberReconciler{Client: lab.r.Client, Dial: lab.fleet.Dialer(), CredentialsNamespace: "pk-metal"}

	reason, msg, err := fin.blocked(t.Context(), node)
	require.NoError(t, err)
	assert.Equal(t, osv1alpha1.ReasonEtcdUnreadable, reason, msg)
	assert.Contains(t, msg, "kubectl annotate --overwrite talosnode cp-2 "+metalv1alpha1.AnnotationAckEtcdRisk+namedLift)
}

// ---- joining ---------------------------------------------------------------

func TestControlPlanesJoinOneAtATime(t *testing.T) {
	// cp-2 and cp-3 are written, and nothing runs them yet.
	fresh := func(name string, i int) *osv1alpha1.TalosNode {
		n := labNode(name, osv1alpha1.RoleControlPlane, i)
		n.Status.Conditions = nil
		return n
	}
	lab := newLifecycleLab(t, []string{"cp-1"}, nil, fresh("cp-2", 7), fresh("cp-3", 8))
	cluster := &osv1alpha1.TalosCluster{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "lab"}, cluster))
	get := func(name string) *osv1alpha1.TalosNode {
		n := &osv1alpha1.TalosNode{}
		require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: name}, n))
		return n
	}

	msg, err := lab.r.joinGate(t.Context(), get("cp-2"), cluster, "")
	require.NoError(t, err)
	assert.Empty(t, msg, "one healthy member, nobody joining: cp-2 may go")

	// cp-2's boot is under way: cp-3 waits for it.
	boot := bootOp("provision-cp-2", "cp-2", false, true)
	require.NoError(t, lab.r.Create(t.Context(), boot))
	msg, err = lab.r.joinGate(t.Context(), get("cp-3"), cluster, "")
	require.NoError(t, err)
	assert.Contains(t, msg, "provision-cp-2")

	// It checked in and joined as a learner: cp-3 still waits.
	succeedOp(t, lab.r, boot)
	m2 := talosfake.NewMachine("v1.14.6")
	m2.Configure([]byte("x"))
	lab.fleet.Add("10.0.0.7", "cp-2", m2)
	m2.JoinEtcd(lab.etcd, true)
	msg, err = lab.r.joinGate(t.Context(), get("cp-3"), cluster, "")
	require.NoError(t, err)
	assert.Contains(t, msg, "learner")

	// Promoted: cp-3's turn.
	lab.etcd.Promote("cp-2")
	msg, err = lab.r.joinGate(t.Context(), get("cp-3"), cluster, "")
	require.NoError(t, err)
	assert.Empty(t, msg)
}

// ---- reinstall -------------------------------------------------------------

func TestReinstallRequestNamesOneInstall(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC))
	claim := testClaim("cp-1")
	claim.Status.HandOff = &metalv1alpha1.ClaimHandOff{Host: "host-a", Node: "cp-1", At: at}
	assert.False(t, reinstallRequested(claim, "host-a", "cp-1"))
	claim.Annotations = map[string]string{metalv1alpha1.AnnotationReinstall: "2026-11-01T10:00:00Z"}
	assert.True(t, reinstallRequested(claim, "host-a", "cp-1"))
	assert.False(t, reinstallRequested(claim, "host-b", "cp-1"), "another host's install")
	claim.Status.HandOff.At = metav1.Now()
	assert.False(t, reinstallRequested(claim, "host-a", "cp-1"), "the install it named was replaced: it asks for nothing")
}

func TestReinstallLeavesEtcdBeforeTheBoot(t *testing.T) {
	claim, host := claimOn("cp-2")
	lab := newLifecycleLab(t, []string{"cp-1", "cp-2", "cp-3"}, nil, host)
	cluster := &osv1alpha1.TalosCluster{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "lab"}, cluster))
	node := &osv1alpha1.TalosNode{}
	require.NoError(t, lab.r.Get(t.Context(), client.ObjectKey{Name: "cp-2"}, node))

	// 3 to 2 for the length of the reinstall: refused without a word.
	_, reason, _, err := lab.r.bootPrefix(t.Context(), claim, host, node, cluster, "cp-2", "provision-x")
	require.NoError(t, err)
	assert.Equal(t, metalv1alpha1.ReasonEtcdRiskRefused, reason)

	claim.Annotations = map[string]string{metalv1alpha1.AnnotationAckEtcdRisk: "disk swap"}
	steps, reason, msg, err := lab.r.bootPrefix(t.Context(), claim, host, node, cluster, "cp-2", "provision-x")
	require.NoError(t, err)
	require.Empty(t, reason, msg)
	op := &metalv1alpha1.HostOperation{Spec: metalv1alpha1.HostOperationSpec{Actions: steps}}
	assert.Equal(t, []string{"cordon", "drain", "etcdLeave", "talosReset", "deleteKubernetesNode"}, opActionKeys(op))
	assert.Equal(t, "SystemDisk", steps[3].TalosReset.Mode, "a reinstall keeps the user disks")
}

// ---- wipe ------------------------------------------------------------------

// wipeLab is a host that asks for a wipe, behind a BMC with a CD slot, a
// wipe reconciler, and the wipe image, ready.
func wipeLab(t *testing.T, host *metalv1alpha1.Host, objs ...client.Object) (*hostWipeReconciler, client.Client, *osv1alpha1.BootAsset) {
	t.Helper()
	ep := &metalv1alpha1.ManagementEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "bmc"}}
	ep.Status.Conditions = []metav1.Condition{{Type: metalv1alpha1.ConditionInventoried, Status: metav1.ConditionTrue, Reason: "x", LastTransitionTime: metav1.Now()}}
	ep.Status.VirtualMedia = []metalv1alpha1.DiscoveredMedia{{ID: "CD", MediaTypes: []string{"CD", "DVD"}}}
	ep.Status.Capabilities = &metalv1alpha1.EndpointCapabilities{MediaDialects: map[string]string{"CD": "insert-media"}}
	ep.Status.Systems = []metalv1alpha1.DiscoveredSystem{{ID: "1", BootTargets: []string{"Cd", "Pxe"}}}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&metalv1alpha1.HostOperation{}, &osv1alpha1.BootAsset{}, &metalv1alpha1.HostClaim{}).
		WithObjects(append(objs, onPath(host), ep)...).Build()
	w := &hostWipeReconciler{&HostClaimReconciler{Client: cl, CredentialsNamespace: "pk-metal", Proposer: "operator"}}
	a, err := w.ensureWipeAsset(t.Context(), host.Annotations[metalv1alpha1.AnnotationWipe])
	require.NoError(t, err)
	a.Status.URL = "https://factory.example/image.iso"
	a.Status.Digest, a.Status.BuildKey = "sha256:"+strings.Repeat("ab", 32), "k"
	a.Status.Conditions = []metav1.Condition{{Type: osv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "x", LastTransitionTime: metav1.Now()}}
	require.NoError(t, cl.Status().Update(t.Context(), a))
	return w, cl, a
}

// wipeAsked is host-a marked as not wiped, with a wipe asked for.
func wipeAsked() *metalv1alpha1.Host {
	return &metalv1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "host-a", Annotations: map[string]string{
		metalv1alpha1.AnnotationDiskNotWiped: "lab/w-1", metalv1alpha1.AnnotationWipe: "v1.14.6",
		metalv1alpha1.AnnotationRequestedBy: "alice",
	}}}
}

func TestWipeIsProposedOnRequestAndClearsTheMark(t *testing.T) {
	w, cl, a := wipeLab(t, wipeAsked())
	req := ctrl.Request{NamespacedName: client.ObjectKey{Name: "host-a"}}
	assert.Contains(t, a.Spec.Schematic.Customization.ExtraKernelArgs, wipeKernelArg)

	_, err := w.Reconcile(t.Context(), req)
	require.NoError(t, err)
	ops := &metalv1alpha1.HostOperationList{}
	require.NoError(t, cl.List(t.Context(), ops))
	require.Len(t, ops.Items, 1)
	op := &ops.Items[0]
	assert.Equal(t, []string{"ejectMedia", "insertMedia", "setBootOverride", "powerCycle"}, opActionKeys(op))
	assert.Equal(t, a.Status.Digest, op.Spec.Actions[1].InsertMedia.Digest, "the wipe image is pinned to what the operator downloaded")
	assert.True(t, *op.Spec.Approval.Required, "erasing a disk is a person's decision")
	assert.Equal(t, []string{"alice"}, op.Spec.RequestedBy, "the person who asked for the wipe is named")

	meta.SetStatusCondition(&op.Status.Conditions, metav1.Condition{Type: metalv1alpha1.ConditionExecuted,
		Status: metav1.ConditionTrue, Reason: metalv1alpha1.ReasonStepsSucceeded})
	require.NoError(t, cl.Status().Update(t.Context(), op))
	_, err = w.Reconcile(t.Context(), req)
	require.NoError(t, err)
	got := &metalv1alpha1.Host{}
	require.NoError(t, cl.Get(t.Context(), req.NamespacedName, got))
	assert.NotContains(t, got.Annotations, metalv1alpha1.AnnotationDiskNotWiped)
	assert.NotContains(t, got.Annotations, metalv1alpha1.AnnotationWipe)
}

// TestWipeAfterReplaceIsProposed: after pk-metal replace, the claim's
// hand-off still names the old machine until the new install succeeds. The
// old machine is free, so its wipe goes ahead; a machine that a claim holds
// and runs is not wiped.
func TestWipeAfterReplaceIsProposed(t *testing.T) {
	moved := testClaim("w-1")
	moved.Status.HandOff = &metalv1alpha1.ClaimHandOff{Host: "host-a", Node: "w-1", At: metav1.Now()}
	w, cl, _ := wipeLab(t, wipeAsked(), moved)
	_, err := w.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "host-a"}})
	require.NoError(t, err)
	ops := &metalv1alpha1.HostOperationList{}
	require.NoError(t, cl.List(t.Context(), ops))
	assert.Len(t, ops.Items, 1, "the old machine of a moved claim is wiped")

	held := wipeAsked()
	held.Spec.ClaimRef = &metalv1alpha1.ClaimReference{Namespace: moved.Namespace, Name: moved.Name, UID: moved.UID}
	w, cl, _ = wipeLab(t, held, moved.DeepCopy())
	_, err = w.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "host-a"}})
	require.NoError(t, err)
	require.NoError(t, cl.List(t.Context(), ops))
	assert.Empty(t, ops.Items, "a machine that runs its claim's node is not wiped")
}

// TestWipeNotProposedSaysWhy: each pass that proposes no wipe says why in
// the manager log, which the DiskWiped condition points to.
func TestWipeNotProposedSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*metalv1alpha1.Host, *osv1alpha1.BootAsset, *metalv1alpha1.ManagementEndpoint)
		why    string
	}{
		"maintenance": {func(h *metalv1alpha1.Host, _ *osv1alpha1.BootAsset, _ *metalv1alpha1.ManagementEndpoint) {
			h.Annotations[metalv1alpha1.AnnotationMaintenance] = "disk swap"
		}, "maintenance"},
		"failed image": {func(_ *metalv1alpha1.Host, a *osv1alpha1.BootAsset, _ *metalv1alpha1.ManagementEndpoint) {
			a.Status.Conditions[0].Status, a.Status.Conditions[0].Message = metav1.ConditionFalse, "no such version"
		}, "no such version"},
		"slots not read": {func(_ *metalv1alpha1.Host, _ *osv1alpha1.BootAsset, ep *metalv1alpha1.ManagementEndpoint) {
			ep.Status.Conditions[0].Status = metav1.ConditionFalse
		}, "media slots"},
	} {
		t.Run(name, func(t *testing.T) {
			w, cl, a := wipeLab(t, wipeAsked())
			host, ep := &metalv1alpha1.Host{}, &metalv1alpha1.ManagementEndpoint{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKey{Name: "host-a"}, host))
			require.NoError(t, cl.Get(t.Context(), client.ObjectKey{Name: "bmc"}, ep))
			tc.change(host, a, ep)
			require.NoError(t, cl.Update(t.Context(), host))
			require.NoError(t, cl.Update(t.Context(), ep))
			require.NoError(t, cl.Status().Update(t.Context(), a))
			var lines []string
			ctx := logf.IntoContext(t.Context(), funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{}))
			_, err := w.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "host-a"}})
			require.NoError(t, err)
			require.Len(t, lines, 1)
			assert.Contains(t, lines[0], "wipe not proposed")
			assert.Contains(t, lines[0], tc.why)
		})
	}
}

func TestNotWipedHostTakesNoOtherInstall(t *testing.T) {
	host := &metalv1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "host-a",
		Annotations: map[string]string{metalv1alpha1.AnnotationDiskNotWiped: "lab/w-1"}}}
	assert.Contains(t, notWipedHold(host, "lab", "w-2"), "pk-metal wipe host-a")
	assert.Empty(t, notWipedHold(host, "lab", "w-1"), "the node's own install is replaced by its boot")
	assert.NotEmpty(t, notWipedPowerHold(host))
	projectDiskWiped(host)
	c := meta.FindStatusCondition(host.Status.Conditions, metalv1alpha1.ConditionDiskWiped)
	require.NotNil(t, c)
	assert.Equal(t, metalv1alpha1.ReasonInstalledNodeRemains, c.Reason)
	host.Annotations[metalv1alpha1.AnnotationWipe] = "v1.14.6"
	projectDiskWiped(host)
	c = meta.FindStatusCondition(host.Status.Conditions, metalv1alpha1.ConditionDiskWiped)
	assert.Contains(t, c.Message, "manager log", "a wipe that no operation carries yet says where to look")
}

// TestClaimHeldForEtcdLooksAgain: what a claim held for etcd waits for (a
// member turning voter, another claim's operation finishing) is no event of
// its own, so the claim asks to be looked at again; other holds do not.
func TestClaimHeldForEtcdLooksAgain(t *testing.T) {
	held := func(reason string) *metalv1alpha1.HostClaim {
		c := testClaim("cp-3")
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type: metalv1alpha1.ConditionProvisioned, Status: metav1.ConditionFalse, Reason: reason, Message: "x",
		})
		return c
	}
	assert.Equal(t, etcdWaitPoll, etcdWaitResult(held(metalv1alpha1.ReasonEtcdJoinWaiting)).RequeueAfter)
	assert.Equal(t, etcdWaitPoll, etcdWaitResult(held(metalv1alpha1.ReasonRemovalWaiting)).RequeueAfter)
	assert.Zero(t, etcdWaitResult(held(metalv1alpha1.ReasonAwaitingOperation)).RequeueAfter,
		"an operation of its own wakes the claim through the watch")
	assert.Zero(t, etcdWaitResult(testClaim("cp-3")).RequeueAfter)
}
