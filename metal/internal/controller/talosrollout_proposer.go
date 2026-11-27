package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/opencontainers/go-digest"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	metalv1alpha1 "github.com/dennisklein/platform-kit/metal/api/v1alpha1"
)

// RolloutProposer proposes, and never starts, the rollout a cluster needs:
// a TalosUpgrade when a machine runs another Talos version than the spec
// asks for, then a KubernetesUpgrade when the API runs another Kubernetes
// version, then a Config rollout for the nodes whose dry run reports drift.
// While the cluster's secrets bundle is held (SecretsBundleHeld=True) it
// proposes no rollout that applies configs. One rollout per cluster at a
// time: while one is unfinished nothing new is proposed. A proposal is named
// after what it proposes, so the same need never spawns twice; a failed or
// aborted rollout stays until a person deletes it, which is how they ask for
// the proposal again.
type RolloutProposer struct {
	client.Client
	// Proposer is the operator's own username, stamped as proposedBy.
	Proposer string
	// CredentialsNamespace is the operator's namespace. It also holds the
	// patch ConfigMaps, and the proposer reads them from no other.
	CredentialsNamespace string
	// APIReader lists the rollouts straight from the API server before a
	// proposal. Defaults to the manager's API reader in SetupWithManager.
	APIReader client.Reader
}

// labelProposal marks a rollout the operator proposed with the hash of what
// it proposes.
const labelProposal = "os.platform-kit.org/proposal"

// maxProposalRounds bounds how often one need is proposed again after
// earlier rounds completed (an out-of-band change undone by a Config rollout,
// then made again).
const maxProposalRounds = 20

// +kubebuilder:rbac:groups=os.platform-kit.org,resources=talosrollouts,verbs=get;list;watch;create

// Reconcile proposes the rollout a cluster needs, if any.
func (r *RolloutProposer) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	cluster := &osv1alpha1.TalosCluster{}
	if err := r.Get(ctx, req.NamespacedName, cluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// Day 0 is the provisioning path's: nothing runs yet to roll through.
	if !cluster.DeletionTimestamp.IsZero() || cluster.Status.BootstrappedAt == nil {
		return ctrl.Result{}, nil
	}
	rollouts, err := r.clusterRollouts(ctx, cluster.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	existing := map[string]*osv1alpha1.TalosRollout{}
	for i := range rollouts {
		ro := &rollouts[i]
		if ro.Spec.ClusterRef.Name != cluster.Name {
			continue
		}
		if !rolloutFinished(ro) {
			return ctrl.Result{}, nil
		}
		existing[ro.Name] = ro
	}
	members, err := clusterMembers(ctx, r.Client, cluster.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	hosts, err := hostsByNode(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	ro := needed(cluster, members, hosts, rollouts)
	if ro == nil {
		return ctrl.Result{}, nil
	}
	ro.Spec.ProposedBy = r.Proposer
	if ro.Spec.RequestedBy, err = clusterRequesters(ctx, r.Client, r.CredentialsNamespace, cluster, members); err != nil {
		return ctrl.Result{}, err
	}
	base := ro.Name
	for round := 1; round <= maxProposalRounds; round++ {
		if round > 1 {
			ro.Name = fmt.Sprintf("%s-%d", base, round)
		}
		prev, ok := existing[ro.Name]
		if !ok {
			break
		}
		// A round that completed, or whose plan moved under its approval
		// (nothing ran), is proposed again. One that failed or was aborted
		// stays: a person decides what next, and deleting it asks again.
		planChanged := meta.FindStatusCondition(prev.Status.Conditions, osv1alpha1.ConditionComplete).Reason == osv1alpha1.ReasonPlanChanged
		again := meta.IsStatusConditionTrue(prev.Status.Conditions, osv1alpha1.ConditionComplete) || planChanged
		if prev.Spec.Abort || !again {
			return ctrl.Result{}, nil
		}
		if round == maxProposalRounds {
			return ctrl.Result{}, nil
		}
	}
	if err := r.Create(ctx, ro); client.IgnoreAlreadyExists(err) != nil {
		return ctrl.Result{}, fmt.Errorf("propose rollout %s: %w", ro.Name, err)
	}
	logf.FromContext(ctx).Info("proposed rollout", "cluster", cluster.Name, "rollout", ro.Name, "kind", ro.Spec.Kind)
	return ctrl.Result{}, nil
}

// clusterRollouts lists the rollouts of cluster from the API server, not
// the cache. The event of a node whose drift moves on can arrive before the
// cache shows the rollout this lane proposed a moment ago; from the cache,
// the cluster would get a second rollout for another set of nodes.
//
//pk:uncached
func (r *RolloutProposer) clusterRollouts(ctx context.Context, cluster string) ([]osv1alpha1.TalosRollout, error) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	rollouts := &osv1alpha1.TalosRolloutList{}
	if err := reader.List(ctx, rollouts, client.MatchingFields{rolloutClusterField: cluster}); err != nil {
		return nil, err
	}
	return rollouts.Items, nil
}

// clusterRequesters names the people who last changed what a cluster's
// rollout applies (metal.platform-kit.org/requested-by): the cluster, its nodes, and
// the patch ConfigMaps that either names. Any of their edits may be in the
// plan, so none of them approves it where the site forbids self-approval.
// A ConfigMap that is gone, or outside namespace (the operator's, the only
// one it reads patches from), adds nothing: the render holds on it.
func clusterRequesters(ctx context.Context, c client.Reader, namespace string, cluster *osv1alpha1.TalosCluster,
	members []osv1alpha1.TalosNode) ([]string, error) {
	annotations := []map[string]string{cluster.Annotations}
	patches := slices.Clone(cluster.Spec.Patches)
	for i := range members {
		annotations = append(annotations, members[i].Annotations)
		patches = append(patches, members[i].Spec.Patches...)
	}
	seen := map[types.NamespacedName]bool{}
	for _, p := range patches {
		if p.ConfigMapRef == nil || p.ConfigMapRef.Namespace != namespace {
			continue
		}
		key := types.NamespacedName{Namespace: p.ConfigMapRef.Namespace, Name: p.ConfigMapRef.Name}
		if seen[key] {
			continue
		}
		seen[key] = true
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, key, cm); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			continue
		}
		annotations = append(annotations, cm.Annotations)
	}
	return metalv1alpha1.RequestedBy(annotations...), nil
}

// needed is the rollout the cluster needs first, nil when none. A node whose
// drift is stale after a step of one of rollouts waits for its next dry run.
func needed(cluster *osv1alpha1.TalosCluster, members []osv1alpha1.TalosNode, hosts map[string]string,
	rollouts []osv1alpha1.TalosRollout) *osv1alpha1.TalosRollout {
	var skewed, drifted []string
	for _, n := range members {
		if hosts[n.Name] == "" {
			continue
		}
		if v := n.Status.Version; v != "" && v != cluster.Spec.TalosVersion {
			skewed = append(skewed, n.Name)
		}
		if c := meta.FindStatusCondition(n.Status.Conditions, osv1alpha1.ConditionConfigInSync); c != nil &&
			c.Status == metav1.ConditionFalse && c.Reason == osv1alpha1.ReasonConfigDrift && !staleDrift(&n, rollouts) {
			drifted = append(drifted, n.Name+"="+n.Status.ConfigDigest)
		}
	}
	mk := func(kind osv1alpha1.RolloutKind, target *osv1alpha1.RolloutTarget, what string) *osv1alpha1.TalosRollout {
		h := digest.FromString(cluster.Name + "/" + string(kind) + "/" + what).Encoded()[:8]
		return &osv1alpha1.TalosRollout{
			ObjectMeta: metav1.ObjectMeta{
				Name:   fmt.Sprintf("%s-%s-%s", cluster.Name, strings.ToLower(string(kind)), h),
				Labels: map[string]string{labelProposal: h},
			},
			Spec: osv1alpha1.TalosRolloutSpec{ClusterRef: osv1alpha1.Reference{Name: cluster.Name}, Kind: kind, Target: target},
		}
	}
	// While the secrets bundle is held, the operator renders with the copy
	// of the old bundle. A person is rotating a CA by hand, and the drift the
	// dry run reports is that rotation: a rollout that applies configs (Config,
	// KubernetesUpgrade) would push the old CA back onto the machines.
	held := meta.IsStatusConditionTrue(cluster.Status.Conditions, osv1alpha1.ConditionSecretsBundleHeld)
	switch {
	case len(skewed) > 0:
		return mk(osv1alpha1.RolloutTalosUpgrade, &osv1alpha1.RolloutTarget{TalosVersion: cluster.Spec.TalosVersion},
			cluster.Spec.TalosVersion)
	case held:
		return nil
	case cluster.Status.KubernetesVersion != "" && cluster.Status.KubernetesVersion != cluster.Spec.KubernetesVersion:
		return mk(osv1alpha1.RolloutKubernetesUpgrade, &osv1alpha1.RolloutTarget{KubernetesVersion: cluster.Spec.KubernetesVersion},
			cluster.Spec.KubernetesVersion)
	case len(drifted) > 0:
		slices.Sort(drifted)
		return mk(osv1alpha1.RolloutConfig, nil, strings.Join(drifted, ","))
	}
	return nil
}

func (r *RolloutProposer) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&osv1alpha1.TalosCluster{}).
		Watches(&osv1alpha1.TalosNode{}, handler.EnqueueRequestsFromMapFunc(clusterForNode)).
		Watches(&osv1alpha1.TalosRollout{}, handler.EnqueueRequestsFromMapFunc(clusterForRollout)).
		Named("rolloutproposer").
		Complete(r)
}

// rolloutLane wires the rollout controller and its proposer together.
type rolloutLane struct {
	run     *TalosRolloutReconciler
	propose *RolloutProposer
}

func (l rolloutLane) SetupWithManager(mgr ctrl.Manager) error {
	if err := l.run.SetupWithManager(mgr); err != nil {
		return err
	}
	return l.propose.SetupWithManager(mgr)
}
