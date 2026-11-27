package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	metalv1alpha1 "github.com/dennisklein/platform-kit/metal/api/v1alpha1"
	"github.com/dennisklein/platform-kit/metal/internal/metrics"
	"github.com/dennisklein/platform-kit/metal/internal/poll"
	"github.com/dennisklein/platform-kit/metal/internal/talos/render"
)

func init() {
	verbHelp["upgrade"] = `
upgrade changes the version a TalosCluster asks for, then waits for the
rollout the operator proposes for it and prints its plan. Nothing on a machine
changes until a person approves that plan with pk-metal rollout approve.

  talos <cluster> <version>        for example v1.14.7: each node is drained,
                                   upgraded with the installer for that version
                                   and rebooted, control planes first
  kubernetes <cluster> <version>   for example v1.36.3: each node gets the new
                                   kubelet and control-plane images, then
                                   kube-proxy follows

Talos says which Kubernetes versions each Talos release supports and from
which releases it can be upgraded; upgrade refuses a step Talos does not
support, before it changes anything. Kubernetes moves one minor at a time:
from v1.35 the next step is v1.36, not v1.37.

examples:
  pk-metal upgrade talos lab v1.14.7
  pk-metal upgrade kubernetes lab v1.36.3`
}

var versionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

func upgradeCmd(args []string) {
	fs := newFlags("upgrade")
	wait := fs.Duration("wait", 2*time.Minute, "how long to wait for the proposed rollout (0: do not wait)")
	addGlobalFlags(fs)
	parseFlags(fs, args)
	if fs.NArg() != 3 {
		badUsage(fs, "give what to upgrade (talos or kubernetes), the cluster and the version")
	}
	what, cluster, version := fs.Arg(0), fs.Arg(1), fs.Arg(2)
	if what != "talos" && what != "kubernetes" {
		badUsage(fs, "upgrade talos or kubernetes, not "+what)
	}
	cl, err := newClient()
	if err != nil {
		die(err)
	}
	ctx := context.Background()
	if err := upgrade(ctx, cl, what, cluster, version, *wait, time.Second*2, os.Stdout); err != nil {
		die(err)
	}
}

// upgradeCheck refuses a version step Talos does not support, before the
// spec changes. The operator checks again per node when it plans.
func upgradeCheck(c *osv1alpha1.TalosCluster, what, version string) error {
	if !versionPattern.MatchString(version) {
		return fmt.Errorf("version %q is not of the form v1.2.3", version)
	}
	talos, k8s := c.Spec.TalosVersion, c.Spec.KubernetesVersion
	if what == "talos" {
		if render.CompareVersions(version, talos) < 0 {
			return fmt.Errorf("cluster %s asks for Talos %s; going back to %s is not an upgrade", c.Name, talos, version)
		}
		if err := render.UpgradeableFrom(talos, version); err != nil {
			return err
		}
		talos = version
	} else {
		if render.CompareVersions(version, k8s) < 0 {
			return fmt.Errorf("cluster %s asks for Kubernetes %s; going back to %s is not supported", c.Name, k8s, version)
		}
		// From what the API server reports as well as from the spec: a
		// cluster still on its way to the spec's version must not be asked
		// to skip one more minor.
		for _, from := range []string{k8s, c.Status.KubernetesVersion} {
			if from == "" {
				continue
			}
			if err := render.KubernetesUpgradeable(from, version); err != nil {
				return err
			}
		}
		k8s = version
	}
	return render.SupportedPair(talos, k8s)
}

func upgrade(ctx context.Context, cl client.Client, what, name, version string, wait, every time.Duration, w io.Writer) error {
	c := &osv1alpha1.TalosCluster{}
	if err := cl.Get(ctx, client.ObjectKey{Name: name}, c); err != nil {
		return fmt.Errorf("read cluster %s: %w", name, err)
	}
	field, current, kind := "talosVersion", c.Spec.TalosVersion, osv1alpha1.RolloutTalosUpgrade
	if what == "kubernetes" {
		field, current, kind = "kubernetesVersion", c.Spec.KubernetesVersion, osv1alpha1.RolloutKubernetesUpgrade
	}
	asks := current == version
	if asks {
		fmt.Fprintf(w, "cluster %s already asks for %s %s\n", name, what, version)
	} else {
		if err := upgradeCheck(c, what, version); err != nil {
			return fmt.Errorf("nothing changed: %w", err)
		}
		user, err := requester(ctx, cl)
		if err != nil {
			return fmt.Errorf("nothing changed: %w", err)
		}
		// resourceVersion: refuse when someone changed the cluster since it
		// was read and checked.
		patch, _ := json.Marshal(map[string]any{
			"metadata": map[string]any{"uid": c.UID, "resourceVersion": c.ResourceVersion,
				"annotations": map[string]any{metalv1alpha1.AnnotationRequestedBy: user}},
			"spec": map[string]any{field: version},
		})
		if err := cl.Patch(ctx, c, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return fmt.Errorf("set %s of cluster %s: %w", field, name, err)
		}
		fmt.Fprintf(w, "cluster %s now asks for %s %s (was %s); nothing on a machine changed yet\n", name, what, version, current)
	}
	if wait <= 0 {
		fmt.Fprintln(w, "the operator proposes a rollout for it; see: pk-metal rollout list")
		return nil
	}
	deadline := time.Now().Add(wait)
	for said := false; ; said = true {
		ro, err := proposedRollout(ctx, cl, name, kind, version, asks)
		if err != nil {
			return err
		}
		var notPlanned error
		if ro != nil {
			// The rollout of a version that the cluster asked for before has
			// ended: the operator proposes no other until it is deleted.
			if st := metrics.RolloutStateOf(ro); st.Ended || ro.Spec.Abort {
				fmt.Fprint(w, "\n"+renderRollout(ro))
				if !st.Succeeded {
					return fmt.Errorf("rollout %s ended as %s; delete it to get a new proposal: kubectl delete talosrollout %s",
						ro.Name, st.Reason, ro.Name)
				}
				return nil
			}
			// The wait ends when the plan can be approved: the operator
			// writes the plan hash before it knows that every node can take
			// the plan.
			if notPlanned = approvableRollout(ro); notPlanned == nil || ro.Spec.Approval.ApprovedBy != "" {
				fmt.Fprint(w, "\n"+renderRollout(ro))
				if notPlanned == nil {
					fmt.Fprintf(w, "\nNothing runs until someone approves it: pk-metal rollout approve %s\n", ro.Name)
				}
				return nil
			}
		}
		if !said {
			// The operator proposes and plans the rollout on its own
			// schedule, which can take minutes: say so, or the wait looks
			// like a hang.
			fmt.Fprintf(w, "waiting up to %s for the operator to propose and plan the rollout "+
				"(interrupting stops only the wait; see it later with: pk-metal rollout list)\n", shortDuration(wait))
		}
		if time.Now().After(deadline) {
			if notPlanned != nil {
				return fmt.Errorf("after %s: %w", shortDuration(wait), notPlanned)
			}
			return fmt.Errorf("no rollout planned for %s %s on cluster %s after %s; the operator proposes one once it "+
				"has seen every node's version and no other rollout of the cluster is open. See: pk-metal rollout list, "+
				"and the cluster's conditions",
				what, version, name, shortDuration(wait))
		}
		if err := poll.Sleep(ctx, every); err != nil {
			return err
		}
	}
}

// proposedRollout is the newest rollout of kind toward version on the
// cluster that has not ended, nil while there is none. With ended set, it
// may also be one that ended or that a person aborted.
func proposedRollout(ctx context.Context, cl client.Client, cluster string, kind osv1alpha1.RolloutKind,
	version string, ended bool) (*osv1alpha1.TalosRollout, error) {
	list := &osv1alpha1.TalosRolloutList{}
	if err := cl.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list rollouts: %w", err)
	}
	var newest *osv1alpha1.TalosRollout
	for i := range list.Items {
		ro := &list.Items[i]
		if ro.Spec.ClusterRef.Name != cluster || ro.Spec.Kind != kind || ro.Spec.Target == nil {
			continue
		}
		if ro.Spec.Target.TalosVersion != version && ro.Spec.Target.KubernetesVersion != version {
			continue
		}
		if !ended && (ro.Spec.Abort || metrics.RolloutStateOf(ro).Ended) {
			continue
		}
		if newest == nil || newest.CreationTimestamp.Before(&ro.CreationTimestamp) {
			newest = ro
		}
	}
	return newest, nil
}
