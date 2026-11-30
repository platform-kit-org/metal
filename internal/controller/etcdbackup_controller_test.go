package controller

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	"github.com/dennisklein/platform-kit/metal/internal/talos"
)

// The policy's Ready condition and each snapshot read the same checks, in
// order. A failed check keeps what the checks before it read: retention
// still prunes with the sink.
func TestBackupTargetChecksInOrder(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	policy := func(recipient string) *osv1alpha1.EtcdBackupPolicy {
		return &osv1alpha1.EtcdBackupPolicy{Spec: osv1alpha1.EtcdBackupPolicySpec{
			ClusterRef: osv1alpha1.Reference{Name: "lab"},
			Sink:       osv1alpha1.EtcdBackupSink{PVC: &osv1alpha1.PVCSink{}},
			Encryption: osv1alpha1.EtcdBackupEncryption{AgeRecipients: []string{recipient}},
		}}
	}
	reason := func(err error) string {
		var se *sinkError
		if errors.As(err, &se) {
			return se.reason
		}
		return ""
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	b := &EtcdBackups{Client: cl, Dir: t.TempDir(), VolumeName: "backups"}
	ctx := t.Context()

	_, err = (&EtcdBackups{Client: cl}).target(ctx, policy(id.Recipient().String()))
	assert.Equal(t, osv1alpha1.ReasonSinkUnavailable, reason(err), "no backup volume")

	got, err := b.target(ctx, policy("not a key"))
	assert.Equal(t, osv1alpha1.ReasonRecipientsInvalid, reason(err))
	assert.NotNil(t, got.sink)

	got, err = b.target(ctx, policy(id.Recipient().String()))
	assert.Equal(t, osv1alpha1.ReasonClusterNotFound, reason(err))
	assert.NotNil(t, got.sink)
	assert.Len(t, got.recipients, 1)

	require.NoError(t, cl.Create(ctx, &osv1alpha1.TalosCluster{ObjectMeta: metav1.ObjectMeta{Name: "lab"}}))
	got, err = b.target(ctx, policy(id.Recipient().String()))
	require.NoError(t, err)
	assert.Equal(t, "lab/", got.prefix)
	assert.Equal(t, "lab", got.cluster.Name)
}

// The snapshot comes off a healthy follower first, the first by name, and
// off the leader only when no follower is healthy. A member that no
// control-plane TalosNode describes is never picked.
func TestPickMember(t *testing.T) {
	var cps []osv1alpha1.TalosNode
	for _, n := range []string{"cp-1", "cp-2", "cp-3"} {
		cps = append(cps, osv1alpha1.TalosNode{ObjectMeta: metav1.ObjectMeta{Name: n}, Spec: osv1alpha1.TalosNodeSpec{Address: "10.0.0." + n[3:]}})
	}
	report := func(sick ...uint64) *etcdReport {
		rep := &etcdReport{leader: 1, sick: map[uint64]string{}, learners: map[uint64]bool{},
			members: []talos.EtcdMember{{ID: 4, Hostname: "cp-0"}, {ID: 3, Hostname: "cp-3"}, {ID: 2, Hostname: "cp-2"}, {ID: 1, Hostname: "cp-1"}}}
		for _, id := range sick {
			rep.sick[id] = "knows no leader"
		}
		return rep
	}
	for name, tc := range map[string]struct {
		rep  *etcdReport
		want string
	}{
		"a follower, the first by name":                  {rep: report(), want: "cp-2"},
		"the next healthy follower":                      {rep: report(2), want: "cp-3"},
		"the leader, when no follower is healthy":        {rep: report(2, 3), want: "cp-1"},
		"no healthy member":                              {rep: report(1, 2, 3, 4)},
		"only a healthy member that no TalosNode is for": {rep: report(1, 2, 3)},
	} {
		t.Run(name, func(t *testing.T) {
			src, why := pickMember(tc.rep, cps)
			if tc.want == "" {
				require.Nil(t, src)
				assert.Contains(t, why, "member cp-1 (1) knows no leader")
				return
			}
			require.NotNil(t, src, why)
			assert.Equal(t, tc.want, src.node)
			assert.Equal(t, "10.0.0."+tc.want[3:], src.endpoint)
		})
	}
}

// backupSnapshot is a finished snapshot record of policy p, taken at at.
// A key names a stored object; a failed snapshot without a key failed
// before it streamed.
func backupSnapshot(name string, at time.Time, verified bool, key string) *osv1alpha1.EtcdSnapshot {
	complete, verifiedStatus := metav1.ConditionTrue, metav1.ConditionTrue
	if !verified {
		complete, verifiedStatus = metav1.ConditionFalse, metav1.ConditionFalse
	}
	return &osv1alpha1.EtcdSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{osv1alpha1.LabelSnapshotPolicy: "p"}},
		Spec:       osv1alpha1.EtcdSnapshotSpec{PolicyRef: osv1alpha1.Reference{Name: "p"}},
		Status: osv1alpha1.EtcdSnapshotStatus{
			TakenAt: &metav1.Time{Time: at}, Key: key,
			Conditions: []metav1.Condition{
				{Type: osv1alpha1.ConditionComplete, Status: complete, Reason: "Test", LastTransitionTime: metav1.Now()},
				{Type: osv1alpha1.ConditionVerified, Status: verifiedStatus, Reason: "Test", LastTransitionTime: metav1.Now()},
			},
		},
	}
}

// A sink that refuses deletes (a key without delete rights, a read-only
// volume) gives one error line for each pass, not one for each expired
// snapshot, and the records that have no stored object are still pruned.
func TestRetentionPausesOnARefusedDelete(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	policy := &osv1alpha1.EtcdBackupPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: osv1alpha1.EtcdBackupPolicySpec{
			ClusterRef: osv1alpha1.Reference{Name: "c"},
			Interval:   metav1.Duration{Duration: time.Hour},
			Retention:  osv1alpha1.EtcdBackupRetention{Count: 1},
			Sink:       osv1alpha1.EtcdBackupSink{PVC: &osv1alpha1.PVCSink{}},
			Encryption: osv1alpha1.EtcdBackupEncryption{AgeRecipients: []string{id.Recipient().String()}},
		},
	}
	objs := []client.Object{policy, &osv1alpha1.TalosCluster{ObjectMeta: metav1.ObjectMeta{Name: "c"}}}
	dir := t.TempDir()
	// Four verified snapshots, the oldest first: the newest stays, and the
	// sink refuses to delete the other three. A non-empty directory at the
	// key makes the delete fail, also for root.
	for i := range 4 {
		name := "v" + string(rune('1'+i))
		key := "c/" + name + ".db.age"
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "c", name+".db.age", "locked"), 0o700))
		objs = append(objs, backupSnapshot(name, now.Add(time.Duration(i-8)*time.Hour), true, key))
	}
	// Four failed snapshots without a key, newer than the verified ones:
	// the oldest of them is one too many (keepFailedSnapshots).
	for i := range 4 {
		objs = append(objs, backupSnapshot("f"+string(rune('1'+i)), now.Add(time.Duration(i-4)*time.Hour), false, ""))
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&osv1alpha1.EtcdBackupPolicy{}).WithObjects(objs...).Build()
	r := &EtcdBackupPolicyReconciler{&EtcdBackups{Client: cl, Dir: dir, Now: func() time.Time { return now }}}

	var errorLines []string
	ctx := logf.IntoContext(t.Context(), funcr.New(func(_, args string) {
		if strings.Contains(args, `"error"=`) {
			errorLines = append(errorLines, args)
		}
	}, funcr.Options{}))
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "p"}})
	require.NoError(t, err)

	assert.Len(t, errorLines, 1, "one line for the pass, not one for each snapshot")
	for _, name := range []string{"v1", "v2", "v3", "v4"} {
		assert.NoError(t, cl.Get(ctx, types.NamespacedName{Name: name}, &osv1alpha1.EtcdSnapshot{}),
			"%s keeps its record while its stored object stays", name)
	}
	err = cl.Get(ctx, types.NamespacedName{Name: "f1"}, &osv1alpha1.EtcdSnapshot{})
	assert.True(t, apierrors.IsNotFound(err), "a failed snapshot without a stored object is pruned: %v", err)
}

// One failed snapshot is one miss. While the next scheduled snapshot runs,
// the policy stays BackedUp: the snapshot is not missed until it ends.
func TestARunningSnapshotIsNotMissed(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	policy := &osv1alpha1.EtcdBackupPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: osv1alpha1.EtcdBackupPolicySpec{
			ClusterRef: osv1alpha1.Reference{Name: "c"},
			Interval:   metav1.Duration{Duration: time.Hour},
			Sink:       osv1alpha1.EtcdBackupSink{PVC: &osv1alpha1.PVCSink{}},
			Encryption: osv1alpha1.EtcdBackupEncryption{AgeRecipients: []string{id.Recipient().String()}},
		},
		Status: osv1alpha1.EtcdBackupPolicyStatus{LastScheduleTime: &metav1.Time{Time: now.Add(-10 * time.Minute)}},
	}
	running := backupSnapshot("s3", now.Add(-10*time.Minute), true, "c/s3.db.age")
	running.Status.Conditions = nil
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&osv1alpha1.EtcdBackupPolicy{}).
		WithObjects(policy, &osv1alpha1.TalosCluster{ObjectMeta: metav1.ObjectMeta{Name: "c"}},
			backupSnapshot("s1", now.Add(-130*time.Minute), true, "c/s1.db.age"),
			backupSnapshot("s2", now.Add(-70*time.Minute), false, "c/s2.db.age"),
			running).Build()
	r := &EtcdBackupPolicyReconciler{&EtcdBackups{Client: cl, Dir: t.TempDir(), Now: func() time.Time { return now }}}

	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "p"}})
	require.NoError(t, err)
	require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: "p"}, policy))
	c := meta.FindStatusCondition(policy.Status.Conditions, osv1alpha1.ConditionBackedUp)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status, c.Message)
}
