package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/spf13/cobra"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	"github.com/dennisklein/platform-kit/metal/internal/metrics"
	"github.com/dennisklein/platform-kit/metal/internal/poll"
	"github.com/dennisklein/platform-kit/metal/internal/talos/render"
)

var versionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

func upgradeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "upgrade [--wait 2m] talos|kubernetes <cluster> <version>",
		Short:       "set the Talos or Kubernetes version of a cluster; show the rollout",
		GroupID:     groupChanges,
		Annotations: needsCluster(),
		Long: `upgrade changes the version a TalosCluster asks for, then waits for the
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
from v1.35 the next step is v1.36, not v1.37.`,
		Example: `  pk-metal upgrade talos lab v1.14.7
  pk-metal upgrade kubernetes lab v1.36.3`,
	}
	fs := cmd.Flags()
	wait := fs.Duration("wait", 2*time.Minute, "how long to wait for the proposed rollout (0: do not wait)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 3 {
			return cobratree.Usagef("give what to upgrade (talos or kubernetes), the cluster and the version")
		}
		what, cluster, version := args[0], args[1], args[2]
		if what != "talos" && what != "kubernetes" {
			return cobratree.Usagef("upgrade talos or kubernetes, not %s", what)
		}
		return onCluster(func(ctx context.Context, cl client.Client) error {
			return upgrade(ctx, cl, what, cluster, version, *wait, time.Second*2, os.Stdout)
		})
	}
	return cmd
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
	if err := getCluster(ctx, cl, "TalosCluster", c, name, listClusters); err != nil {
		return err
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
		user, err := whoAmI(ctx, cl)
		if err != nil {
			return fmt.Errorf("nothing changed: %w", err)
		}
		// resourceVersion: refuse when someone changed the cluster since it
		// was read and checked.
		if err := mergePatch(ctx, cl, c, mergeSpec{UID: c.UID, ResourceVersion: c.ResourceVersion,
			Annotations: requestedBy(user, ""),
			Spec:        map[string]any{field: version}}); err != nil {
			return refused("set "+field+" of cluster "+name, err)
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
		if poll.Sleep(ctx, every) != nil {
			return fmt.Errorf("interrupted; cluster %s still asks for %s %s; see the rollout later with: pk-metal rollout list",
				name, what, version)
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
