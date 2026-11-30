package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	metalv1alpha1 "github.com/dennisklein/platform-kit/metal/api/v1alpha1"
)

func TestUpgrade(t *testing.T) {
	ctx := context.Background()
	cluster := func() *osv1alpha1.TalosCluster {
		return &osv1alpha1.TalosCluster{ObjectMeta: metav1.ObjectMeta{Name: "lab"},
			Spec: osv1alpha1.TalosClusterSpec{TalosVersion: "v1.14.6", KubernetesVersion: "v1.36.2"}}
	}
	t.Run("sets the spec and shows the proposed plan", func(t *testing.T) {
		cl := fakeClientAs("bob", cluster(), planned())
		var out bytes.Buffer
		require.NoError(t, upgrade(ctx, cl, "talos", "lab", "v1.14.7", time.Second, time.Millisecond, &out))
		c := fetch(t, cl, cluster())
		assert.Equal(t, "v1.14.7", c.Spec.TalosVersion)
		assert.Equal(t, "bob", c.Annotations[metalv1alpha1.AnnotationRequestedBy], "the upgrade names who asked for it")
		assert.Contains(t, out.String(), "lab-talosupgrade-1a2b3c4d")
		assert.Contains(t, out.String(), "pk-metal rollout approve")
	})
	t.Run("refuses a downgrade and a bad version", func(t *testing.T) {
		cl := fakeClient(cluster())
		require.ErrorContains(t, upgrade(ctx, cl, "talos", "lab", "v1.14.5", 0, time.Millisecond, &bytes.Buffer{}), "not an upgrade")
		require.ErrorContains(t, upgrade(ctx, cl, "kubernetes", "lab", "1.36", 0, time.Millisecond, &bytes.Buffer{}), "v1.2.3")
		c := fetch(t, cl, cluster())
		assert.Equal(t, "v1.14.6", c.Spec.TalosVersion)
		assert.Equal(t, "v1.36.2", c.Spec.KubernetesVersion)
	})
	t.Run("waits for a complete plan", func(t *testing.T) {
		blocked := planned()
		blocked.Status.Conditions[0] = metav1.Condition{Type: osv1alpha1.ConditionPlanned, Status: metav1.ConditionFalse,
			Reason: osv1alpha1.ReasonPlanBlocked, Message: "node worker-1 has no fresh dry run"}
		cl := fakeClientAs("bob", cluster(), blocked)
		var out bytes.Buffer
		err := upgrade(ctx, cl, "talos", "lab", "v1.14.7", 5*time.Millisecond, time.Millisecond, &out)
		require.ErrorContains(t, err, "no fresh dry run")
		assert.NotContains(t, out.String(), "pk-metal rollout approve", "rollout approve refuses a plan that is blocked")
	})
	t.Run("shows the ended rollout of a version that the cluster asks for already", func(t *testing.T) {
		asks := func() *osv1alpha1.TalosCluster {
			c := cluster()
			c.Spec.TalosVersion = "v1.14.7"
			return c
		}
		ended := func(s metav1.ConditionStatus, reason string) *osv1alpha1.TalosRollout {
			ro := planned()
			ro.Status.Conditions = append(ro.Status.Conditions, metav1.Condition{Type: osv1alpha1.ConditionComplete,
				Status: s, Reason: reason, Message: "3 of 3 steps"})
			return ro
		}
		var out bytes.Buffer
		start := time.Now()
		require.NoError(t, upgrade(ctx, fakeClientAs("bob", asks(), ended(metav1.ConditionTrue, osv1alpha1.ReasonRolloutSucceeded)),
			"talos", "lab", "v1.14.7", time.Second, time.Millisecond, &out))
		assert.Less(t, time.Since(start), 500*time.Millisecond, "a rollout that ended is not waited for")
		assert.Contains(t, out.String(), "state "+osv1alpha1.ReasonRolloutSucceeded)

		out.Reset()
		err := upgrade(ctx, fakeClientAs("bob", asks(), ended(metav1.ConditionFalse, osv1alpha1.ReasonRolloutFailed)),
			"talos", "lab", "v1.14.7", time.Second, time.Millisecond, &out)
		require.ErrorContains(t, err, "delete it to get a new proposal: kubectl delete talosrollout lab-talosupgrade-1a2b3c4d")
		assert.Contains(t, out.String(), "state "+osv1alpha1.ReasonRolloutFailed)
	})
	t.Run("times out when nothing is proposed", func(t *testing.T) {
		cl := fakeClientAs("bob", cluster())
		var out bytes.Buffer
		err := upgrade(ctx, cl, "kubernetes", "lab", "v1.36.3", 5*time.Millisecond, time.Millisecond, &out)
		require.ErrorContains(t, err, "no rollout planned")
		assert.Equal(t, 1, strings.Count(out.String(), "waiting up to"), "the wait is said once, so it does not look like a hang")
	})
	t.Run("refuses a skipped Kubernetes minor", func(t *testing.T) {
		cl := fakeClient(cluster())
		err := upgrade(ctx, cl, "kubernetes", "lab", "v1.38.0", 0, time.Millisecond, &bytes.Buffer{})
		require.ErrorContains(t, err, "one minor at a time")
		c := fetch(t, cl, cluster())
		assert.Equal(t, "v1.36.2", c.Spec.KubernetesVersion, "nothing changed")

		// The spec already asks for v1.36, but the API server still runs
		// v1.35: v1.37 would skip a minor on the machines.
		behind := cluster()
		behind.Status.KubernetesVersion = "v1.35.2"
		cl = fakeClient(behind)
		err = upgrade(ctx, cl, "kubernetes", "lab", "v1.37.1", 0, time.Millisecond, &bytes.Buffer{})
		require.ErrorContains(t, err, "one minor at a time")
	})
	t.Run("an interrupt stops only the wait", func(t *testing.T) {
		cl := fakeClientAs("bob", cluster())
		interrupted, stop := context.WithCancel(ctx)
		stop()
		err := upgrade(interrupted, cl, "kubernetes", "lab", "v1.36.3", time.Minute, time.Millisecond, &bytes.Buffer{})
		require.ErrorContains(t, err, "interrupted; cluster lab still asks for kubernetes v1.36.3")
		assert.Equal(t, "v1.36.3", fetch(t, cl, cluster()).Spec.KubernetesVersion)
	})
}
