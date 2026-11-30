package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/GSI-HPC/go-clikit/termtext"
	"github.com/spf13/cobra"
	"sigs.k8s.io/controller-runtime/pkg/client"

	metalv1alpha1 "github.com/dennisklein/platform-kit/metal/api/v1alpha1"
)

func retryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "retry [-n namespace] <operation> | <namespace>/<operation>",
		Short:       "make the operator propose a failed or aborted operation again",
		GroupID:     groupChanges,
		Annotations: needsCluster(),
		Long: `A failed operation stays in the cluster, so that you can read why it failed
(pk-metal status shows the reason). The operator does not try again while it
is there. retry deletes it; the operator then proposes the same plan again,
and the new operation waits for approval like the first one. A BIOS,
firmware or system firmware proposal is not deleted by retry but marked for
retry: the operator itself replaces it, because deleting a proposal is how it
is refused.

Only what the operator proposed comes back by itself. For an operation that a
person made (pk-metal reboot, pk-metal restore) or a step of a rollout, retry
deletes it and names the command that makes it again.

To stop an install or a release from coming back instead, hold the claim:
  pk-metal hold default/<claim>
For a BIOS or firmware proposal, put the Host in maintenance.`,
	}
	fs := cmd.Flags()
	ns := fs.StringP("namespace", "n", operatorNamespace, "namespace of the operation")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		namespace, name, err := oneRef(cmd, args, *ns, "operation")
		if err != nil {
			return err
		}
		return onCluster(func(ctx context.Context, cl client.Client) error {
			return retry(ctx, cl, namespace, name, os.Stdout)
		})
	}
	return cmd
}

// retry deletes a failed operation, or marks a failed convergence proposal
// for retry, after saying what happens next.
func retry(ctx context.Context, cl client.Client, namespace, name string, w io.Writer) error {
	op := &metalv1alpha1.HostOperation{}
	if err := getNamed(ctx, cl, "operation", op, &metalv1alpha1.HostOperationList{}, namespace, name); err != nil {
		return err
	}
	ref := op.Namespace + "/" + op.Name
	p := opPhase(op)
	if p != metalv1alpha1.OperationFailed && p != metalv1alpha1.OperationAborted {
		return fmt.Errorf("operation %s is %s, not Failed or Aborted; retry deletes finished operations that did not succeed only",
			ref, orDash(string(p)))
	}
	if why := explain(op.Status.Conditions, "", metalv1alpha1.ConditionExecuted); why != "" {
		verb := "failed"
		if p == metalv1alpha1.OperationAborted {
			verb = "was aborted"
		}
		fmt.Fprintf(w, "operation %s %s: %s\n", ref, verb, termtext.Escape(why))
	}
	if metalv1alpha1.ConvergenceReason(op.Spec.Reason) {
		// Deleting a convergence proposal reads as refusing it, so the
		// operator would never propose it again. The mark asks for the
		// retry; the operator deletes this operation and proposes anew.
		set := map[string]any{metalv1alpha1.AnnotationRetry: time.Now().UTC().Format(time.RFC3339)}
		if err := mergePatch(ctx, cl, op, mergeSpec{Annotations: set}); err != nil {
			return refused("mark "+ref+" for retry", err)
		}
		fmt.Fprintf(w, "marked %s for retry.\n", ref)
		fmt.Fprintf(w, "The operator replaces it with a new proposal of the same plan for host %s in a few seconds; "+
			"it then waits for approval: pk-metal approve\n", op.Spec.HostRef.Name)
		return nil
	}
	claim := ""
	if n := op.Labels[metalv1alpha1.LabelClaimName]; n != "" {
		claim = op.Labels[metalv1alpha1.LabelClaimNamespace] + "/" + n
	}
	if err := cl.Delete(ctx, op); client.IgnoreNotFound(err) != nil {
		return refused("delete "+ref, err)
	}
	fmt.Fprintf(w, "deleted %s.\n", ref)
	if claim == "" {
		fmt.Fprintln(w, recreateHint(op))
		return nil
	}
	fmt.Fprintf(w, "The operator proposes it again for claim %s in a few seconds; "+
		"it then waits for approval: pk-metal approve\n", claim)
	c := &metalv1alpha1.HostClaim{}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: op.Labels[metalv1alpha1.LabelClaimNamespace], Name: op.Labels[metalv1alpha1.LabelClaimName]}, c); err == nil {
		if _, held := c.Annotations[metalv1alpha1.AnnotationHold]; held {
			fmt.Fprintf(w, "Claim %s is on hold, so nothing is proposed until: pk-metal unhold %s\n", claim, claim)
		}
	}
	return nil
}

// recreateHint says how the same plan comes back after retry deleted an
// operation that no claim stands behind. The operator proposes such an
// operation again only if it proposed it in the first place; one a person
// made, or a rollout's step, does not come back by itself.
func recreateHint(op *metalv1alpha1.HostOperation) string {
	if r := op.Spec.RolloutRef; r != nil {
		return fmt.Sprintf("It was a step of rollout %s, which does not propose it again. "+
			"Read the rollout: pk-metal rollout show %s. To make the change again, delete the rollout "+
			"(kubectl delete talosrollout %s); the operator proposes a new one for a config or version change, "+
			"and a reboot rollout you create again.", r.Name, r.Name, r.Name)
	}
	if cluster := op.Labels[labelRestoreCluster]; cluster != "" {
		return fmt.Sprintf("Nothing proposes it again. Propose the repair again: pk-metal restore plan %s --propose", cluster)
	}
	if op.Spec.Reason == metalv1alpha1.OperationReasonReboot {
		if node := rebootedNode(op); node != "" {
			cmd := "pk-metal reboot " + node
			if failedStep(op) == "drain" {
				cmd = "pk-metal reboot --drain-timeout 30m " + node +
					" (the drain did not finish: give it more time, or see --grace-period and --delete-emptydir-data)"
			}
			return "Nothing proposes a reboot again. Propose it again: " + cmd
		}
	}
	if strings.HasPrefix(op.Spec.ProposedBy, "system:serviceaccount:") {
		return "The operator proposed it, so it proposes it again in a few seconds; " +
			"it then waits for approval: pk-metal approve"
	}
	return fmt.Sprintf("%s created it, so nothing proposes it again. Create it again if it is still needed.",
		orDash(op.Spec.ProposedBy))
}

// rebootedNode is the node a reboot operation reboots, or "".
func rebootedNode(op *metalv1alpha1.HostOperation) string {
	for _, a := range op.Spec.Actions {
		if a.TalosReboot != nil {
			return a.TalosReboot.NodeRef.Name
		}
	}
	return ""
}

// failedStep is the key of the step that failed ("drain", "talosReboot"),
// or "" when the record does not say.
func failedStep(op *metalv1alpha1.HostOperation) string {
	for _, st := range op.Status.Steps {
		if st.Phase == "Failed" {
			return st.Action
		}
	}
	return ""
}

func holdCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "hold [-n namespace] [--reason text] <claim> | <namespace>/<claim>",
		Short:       "stop new operations for a claim; nothing on the machine changes",
		GroupID:     groupChanges,
		Annotations: needsCluster(),
		Long: `A hold tells the operator to propose no install, reinstall, release or node
removal for the claim. It withdraws the install and release proposals of the
claim that wait for approval. A node removal that waits for approval stays
until you approve it, and an approved operation keeps running. A hold changes
nothing on the machine, and it does not stop BIOS or firmware proposals: put
the Host in maintenance for those. The reason is stored on the claim, so that
others can see why.

Claims usually live in namespace default, so that is the default here.`,
		Example: `  pk-metal hold --reason "disk swap, ticket 123" default/node-1
  pk-metal unhold default/node-1`,
	}
	fs := cmd.Flags()
	ns := fs.StringP("namespace", "n", claimNamespace, "namespace of the claim")
	reason := fs.String("reason", "", "why, for the people who see the hold (stored on the claim)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		namespace, name, err := oneRef(cmd, args, *ns, "claim")
		if err != nil {
			return err
		}
		return onCluster(func(ctx context.Context, cl client.Client) error {
			return hold(ctx, cl, namespace, name, *reason, true, os.Stdout)
		})
	}
	return cmd
}

func unholdCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "unhold [-n namespace] <claim> | <namespace>/<claim>",
		Short:       "remove a hold, so that the operator proposes operations again",
		GroupID:     groupChanges,
		Annotations: needsCluster(),
	}
	fs := cmd.Flags()
	ns := fs.StringP("namespace", "n", claimNamespace, "namespace of the claim")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		namespace, name, err := oneRef(cmd, args, *ns, "claim")
		if err != nil {
			return err
		}
		return onCluster(func(ctx context.Context, cl client.Client) error {
			return hold(ctx, cl, namespace, name, "", false, os.Stdout)
		})
	}
	return cmd
}

// hold sets (on) or removes the hold annotation on a claim.
func hold(ctx context.Context, cl client.Client, namespace, name, reason string, on bool, w io.Writer) error {
	c := &metalv1alpha1.HostClaim{}
	if err := getNamed(ctx, cl, "claim", c, &metalv1alpha1.HostClaimList{}, namespace, name); err != nil {
		return err
	}
	ref := c.Namespace + "/" + c.Name
	var value any // JSON null removes the annotation in a merge patch
	if on {
		value = reason
	} else if _, held := c.Annotations[metalv1alpha1.AnnotationHold]; !held {
		fmt.Fprintf(w, "claim %s is not on hold; nothing changed\n", ref)
		return nil
	}
	if err := mergePatch(ctx, cl, c, mergeSpec{Annotations: map[string]any{metalv1alpha1.AnnotationHold: value}}); err != nil {
		return refused("update claim "+ref, err)
	}
	if on {
		fmt.Fprintf(w, "claim %s is on hold: the operator proposes no install, reinstall, release or node removal for it,\n"+
			"and withdraws its install and release proposals that wait for approval. Remove the hold with: pk-metal unhold %s\n", ref, ref)
	} else {
		fmt.Fprintf(w, "claim %s is no longer on hold: the operator proposes operations for it again\n", ref)
	}
	return nil
}
