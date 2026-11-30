package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/spf13/cobra"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	metalv1alpha1 "github.com/dennisklein/platform-kit/metal/api/v1alpha1"
)

// The node lifecycle verbs. None of them touches a machine: each writes the
// request onto the object it concerns, the operator proposes the operation,
// and a person approves it with pk-metal approve, as for every other change.

func wipeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "wipe [--talos-version v] <host>",
		Short:       "ask for a wipe of a released machine (the operator proposes it)",
		GroupID:     groupChanges,
		Annotations: needsCluster(),
		Long: `A machine released while its node did not answer could not be reset: its
disk may still hold the node, with its cluster's credentials. The operator
marks such a Host (DiskWiped=False) and installs nothing else on it until it
is wiped. wipe asks for that: the operator proposes an operation that boots a
Talos image which erases the system disk, and stops there. Approve it with
pk-metal approve.

The image's Talos version defaults to the version of the cluster the node
on the disk belonged to.`,
	}
	fs := cmd.Flags()
	version := fs.String("talos-version", "", "Talos version of the wipe image (default: the version of the node's cluster)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return cobratree.Usagef("give exactly one host")
		}
		return onCluster(func(ctx context.Context, cl client.Client) error {
			return wipe(ctx, cl, args[0], *version, os.Stdout)
		})
	}
	return cmd
}

// wipe marks a not-wiped host for a wipe.
func wipe(ctx context.Context, cl client.Client, name, version string, w io.Writer) error {
	host := &metalv1alpha1.Host{}
	if err := getCluster(ctx, cl, "Host", host, name, listHosts); err != nil {
		return err
	}
	mark, ok := host.Annotations[metalv1alpha1.AnnotationDiskNotWiped]
	if !ok {
		return fmt.Errorf("host %s is not marked as holding an install (%s); a release that reset it through Talos wiped it already",
			name, metalv1alpha1.AnnotationDiskNotWiped)
	}
	if version == "" {
		clusterName, _, _ := strings.Cut(mark, "/")
		cluster := &osv1alpha1.TalosCluster{}
		if err := cl.Get(ctx, client.ObjectKey{Name: clusterName}, cluster); err != nil {
			return fmt.Errorf("cluster %s of the node on host %s is not readable (%v); give the image's version: --talos-version v1.x.y",
				clusterName, name, err)
		}
		version = cluster.Spec.TalosVersion
	}
	user, err := whoAmI(ctx, cl)
	if err != nil {
		return err
	}
	set := requestedBy(user, "")
	set[metalv1alpha1.AnnotationWipe] = version
	if err := mergePatch(ctx, cl, host, mergeSpec{Annotations: set}); err != nil {
		return refused("update host "+name, err)
	}
	fmt.Fprintf(w, "host %s: wipe asked for (it may still hold node %s).\n", name, mark)
	fmt.Fprintf(w, "The operator proposes an operation that boots a Talos %s image which erases the system disk; approve it with: pk-metal approve\n", version)
	return nil
}

func reinstallCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "reinstall [-n namespace] [--ack-etcd-risk reason] <claim> | <node>",
		Short:       "ask for a new install of a node on the same machine",
		GroupID:     groupChanges,
		Annotations: needsCluster(),
		Long: `reinstall wipes and installs the same node on the same machine again: for a
corrupted install, or after a disk was replaced (edit the TalosNode's
installDiskSelector first). The operation drains the node, takes a control
plane out of etcd, resets the system disk, boots the installer and waits for
the node to check in again. Approve it with pk-metal approve.

A control plane of a three-member cluster is down to two members while it
reinstalls, an even count the operator refuses without --ack-etcd-risk.`,
	}
	fs := cmd.Flags()
	ns := fs.StringP("namespace", "n", claimNamespace, "namespace of the claim")
	ack := fs.String("ack-etcd-risk", "", "reason to accept an even or short etcd membership while a control plane reinstalls; stored on the claim as \"<your username>: <reason>\"")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return cobratree.Usagef("give exactly one claim or node")
		}
		return onCluster(func(ctx context.Context, cl client.Client) error {
			return reinstall(ctx, cl, *ns, cmd.Flags().Changed("namespace"), args[0], *ack, os.Stdout)
		})
	}
	return cmd
}

// findClaim reads a claim by namespace/name or name, or else the claim whose
// OS intent names the node.
func findClaim(ctx context.Context, cl client.Client, namespace string, nsGiven bool, ref string) (*metalv1alpha1.HostClaim, error) {
	ns, name, err := splitRef(ref, namespace, nsGiven)
	if err != nil {
		return nil, err
	}
	c := &metalv1alpha1.HostClaim{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, c); err == nil {
		return c, nil
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("read claim %s/%s: %w", ns, name, err)
	}
	claims := &metalv1alpha1.HostClaimList{}
	if err := cl.List(ctx, claims); err != nil {
		return nil, err
	}
	for i := range claims.Items {
		if os := claims.Items[i].Spec.OS; os != nil && os.NodeRef.Name == ref {
			return &claims.Items[i], nil
		}
	}
	return nil, fmt.Errorf("no claim %s/%s, and no claim names a node %s", ns, name, ref)
}

// reinstall asks for the claim's node to be installed again.
func reinstall(ctx context.Context, cl client.Client, namespace string, nsGiven bool, ref, ack string, w io.Writer) error {
	c, err := findClaim(ctx, cl, namespace, nsGiven, ref)
	if err != nil {
		return err
	}
	cref := c.Namespace + "/" + c.Name
	h := c.Status.HandOff
	if h == nil {
		return fmt.Errorf("claim %s records no install to replace; a claim that never handed off installs on its own", cref)
	}
	user, err := whoAmI(ctx, cl)
	if err != nil {
		return err
	}
	set := requestedBy(user, ack)
	set[metalv1alpha1.AnnotationReinstall] = h.At.UTC().Format(time.RFC3339)
	if err := mergePatch(ctx, cl, c, mergeSpec{Annotations: set}); err != nil {
		return refused("update claim "+cref, err)
	}
	fmt.Fprintf(w, "claim %s: reinstall of node %s on host %s asked for (the install of %s).\n",
		cref, h.Node, h.Host, h.At.UTC().Format(time.RFC3339))
	fmt.Fprintln(w, "The operator proposes one operation: drain, leave etcd (control plane), reset the system disk, install, wait for the check-in.")
	fmt.Fprintln(w, "Approve it with: pk-metal approve. pk-metal status shows what it waits for.")
	return nil
}

func replaceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "replace [-n namespace] --host <host> [--ack-etcd-risk reason] <claim> | <node>",
		Short:       "move a node to another machine, for failed hardware",
		GroupID:     groupChanges,
		Annotations: needsCluster(),
		Long: `replace moves a node to another machine, for hardware that failed: the
claim is pointed at the new machine, the old one is released first (its node
leaves the cluster and its etcd member is removed; a machine that does not
answer is powered off and marked for a wipe), and then the node is
installed on the new machine. The node keeps its name, so its etcd member
must go before it joins again: a control plane of a three-member cluster is
at two members in between, which needs --ack-etcd-risk.

A TalosNode that names its install disk by serial or its network link by
MAC address fits one machine only: edit those to the new machine's values
before replace, or the install finds no disk and the node no link. If the old
machine still answers, edit them after its release instead: an earlier edit
makes the operator propose a Config rollout for the old machine.

For hardware that still works, add the new node first and remove the old
one after (see https://metal.platform-kit.org/operate/day-2/replace-a-node/):
etcd then never runs short.`,
	}
	fs := cmd.Flags()
	ns := fs.StringP("namespace", "n", claimNamespace, "namespace of the claim")
	hostName := fs.String("host", "", "the machine (Host) to move the node to; it must be Available")
	ack := fs.String("ack-etcd-risk", "", "reason to accept an even or short etcd membership while a control plane moves; stored on the claim as \"<your username>: <reason>\"")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 || *hostName == "" {
			return cobratree.Usagef("give one claim or node, and --host")
		}
		return onCluster(func(ctx context.Context, cl client.Client) error {
			return replace(ctx, cl, *ns, cmd.Flags().Changed("namespace"), args[0], *hostName, *ack, os.Stdout)
		})
	}
	return cmd
}

// hostAsset is the Asset and the system id a claim selects to bind host. A
// management endpoint carries the name of its Asset, and the host's first
// management path names the endpoint and the system behind it.
func hostAsset(host *metalv1alpha1.Host) (asset, system string, err error) {
	if len(host.Status.ManagedBy) == 0 || host.Status.ManagedBy[0].EndpointRef.Name == "" {
		return "", "", fmt.Errorf("host %s has no management path yet; wait until the operator has discovered it", host.Name)
	}
	p := host.Status.ManagedBy[0]
	return p.EndpointRef.Name, p.SystemID, nil
}

// freeHost: the host can be claimed for a new node now.
func freeHost(host *metalv1alpha1.Host) string {
	switch _, dirty := host.Annotations[metalv1alpha1.AnnotationDiskNotWiped]; {
	case host.Spec.ClaimRef != nil:
		return "claimed by " + host.Spec.ClaimRef.Namespace + "/" + host.Spec.ClaimRef.Name
	case dirty:
		return "not wiped (pk-metal wipe " + host.Name + ")"
	case host.Status.Phase != metalv1alpha1.HostAvailable:
		return "phase " + string(host.Status.Phase)
	}
	return ""
}

// replace points the claim at another machine.
func replace(ctx context.Context, cl client.Client, namespace string, nsGiven bool, ref, hostName, ack string, w io.Writer) error {
	c, err := findClaim(ctx, cl, namespace, nsGiven, ref)
	if err != nil {
		return err
	}
	cref := c.Namespace + "/" + c.Name
	host := &metalv1alpha1.Host{}
	if err := getCluster(ctx, cl, "Host", host, hostName, listHosts); err != nil {
		return err
	}
	if why := freeHost(host); why != "" {
		return fmt.Errorf("host %s cannot take the node: %s", hostName, why)
	}
	asset, system, err := hostAsset(host)
	if err != nil {
		return err
	}
	spec := map[string]any{"assetRef": map[string]any{"name": asset}}
	if system != "" {
		spec["systemRef"] = map[string]any{"name": system}
	}
	user, err := whoAmI(ctx, cl)
	if err != nil {
		return err
	}
	old := hostOf(c)
	if err := mergePatch(ctx, cl, c, mergeSpec{Annotations: requestedBy(user, ack), Spec: spec}); err != nil {
		return refused("update claim "+cref, err)
	}
	fmt.Fprintf(w, "claim %s now selects host %s (asset %s); it ran on host %s.\n", cref, hostName, asset, old)
	fmt.Fprintln(w, "The operator first releases the old machine (its node leaves the cluster; a machine that does not answer is powered off and marked for a wipe),")
	fmt.Fprintln(w, "then installs the node on the new one. Each step waits for: pk-metal approve")
	return nil
}

func scaleCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "scale [-n namespace] --control-planes N --workers M [--apply] [--ack-etcd-risk reason] <cluster>",
		Short:       "show the machines a cluster gains or gives back; --apply does it",
		GroupID:     groupChanges,
		Annotations: needsCluster(),
		Long: `scale prints the plan that takes a cluster to the given number of control
planes and workers: which TalosNodes get a machine, which free hosts they
claim, which claims are deleted, and in which order the operator works
through them. Nothing changes without --apply.

Growing needs TalosNodes written ahead (their network, disk and role are
yours to say) and free hosts (Available, unclaimed, wiped). Each new node
gets a HostClaim named after it. Control planes join one at a time.

Shrinking deletes the claims of the highest-named nodes: their nodes leave
the cluster, the machines are reset and go back to the pool. The TalosNodes
stay, without a machine, ready for the next scale-up. Control planes leave
one at a time, the etcd leader last. A plan that passes through an even
number of control planes needs --ack-etcd-risk.

Claims written here are not in git; if you keep them in git, write the
plan's claims there instead.`,
	}
	fs := cmd.Flags()
	ns := fs.StringP("namespace", "n", claimNamespace, "namespace for the claims of new nodes")
	cps := fs.Int("control-planes", 0, "control planes wanted (required)")
	workers := fs.Int("workers", 0, "workers wanted (required)")
	apply := fs.Bool("apply", false, "create and delete the claims of the plan")
	ack := fs.String("ack-etcd-risk", "", "reason to accept passing through an even number of control planes; stored on the claim as \"<your username>: <reason>\"")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 || !cmd.Flags().Changed("control-planes") || !cmd.Flags().Changed("workers") || *cps < 0 || *workers < 0 {
			return cobratree.Usagef("give one cluster, --control-planes and --workers")
		}
		return onCluster(func(ctx context.Context, cl client.Client) error {
			plan, err := planScale(ctx, cl, args[0], *cps, *workers, *ns)
			if err != nil {
				return err
			}
			plan.print(os.Stdout)
			if *apply {
				return plan.apply(ctx, cl, *ack, os.Stdout)
			}
			return plan.dryRun(*ack, os.Stdout)
		})
	}
	return cmd
}

// scalePlan is what scale does: claims to create and claims to delete, in
// the order the operator works through them.
type scalePlan struct {
	cluster string
	// now and want are control planes and workers.
	nowCP, nowW, wantCP, wantW int
	add                        []scaleAdd
	remove                     []*metalv1alpha1.HostClaim
	// evenStep: the control-plane count passes through an even number.
	evenStep bool
	problems []string
}

type scaleAdd struct {
	node  string
	role  osv1alpha1.NodeRole
	host  string
	claim *metalv1alpha1.HostClaim
}

// planScale reads the cluster and pairs nodes with hosts.
func planScale(ctx context.Context, cl client.Client, cluster string, wantCP, wantW int, namespace string) (*scalePlan, error) {
	if err := getCluster(ctx, cl, "TalosCluster", &osv1alpha1.TalosCluster{}, cluster, listClusters); err != nil {
		return nil, err
	}
	if wantCP == 0 {
		return nil, fmt.Errorf("a cluster needs at least one control plane; to remove the cluster, delete its claims and its TalosCluster")
	}
	nodes := &osv1alpha1.TalosNodeList{}
	claims := &metalv1alpha1.HostClaimList{}
	hosts := &metalv1alpha1.HostList{}
	for _, l := range []client.ObjectList{nodes, claims, hosts} {
		if err := cl.List(ctx, l); err != nil {
			return nil, err
		}
	}
	claimOf := map[string]*metalv1alpha1.HostClaim{}
	for i := range claims.Items {
		c := &claims.Items[i]
		if c.Spec.OS != nil && c.DeletionTimestamp.IsZero() {
			claimOf[c.Spec.OS.NodeRef.Name] = c
		}
	}
	p := &scalePlan{cluster: cluster, wantCP: wantCP, wantW: wantW}
	var members, spare [2][]string // by role: 0 control plane, 1 worker
	roleIx := func(n *osv1alpha1.TalosNode) int {
		if n.Spec.Role == osv1alpha1.RoleControlPlane {
			return 0
		}
		return 1
	}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if n.Spec.ClusterRef.Name != cluster || !n.DeletionTimestamp.IsZero() {
			continue
		}
		if claimOf[n.Name] != nil {
			members[roleIx(n)] = append(members[roleIx(n)], n.Name)
		} else {
			spare[roleIx(n)] = append(spare[roleIx(n)], n.Name)
		}
	}
	for i := range members {
		slices.Sort(members[i])
		slices.Sort(spare[i])
	}
	p.nowCP, p.nowW = len(members[0]), len(members[1])
	var free []string
	for i := range hosts.Items {
		if freeHost(&hosts.Items[i]) == "" {
			if _, _, err := hostAsset(&hosts.Items[i]); err == nil {
				free = append(free, hosts.Items[i].Name)
			}
		}
	}
	slices.Sort(free)
	hostByName := map[string]*metalv1alpha1.Host{}
	for i := range hosts.Items {
		hostByName[hosts.Items[i].Name] = &hosts.Items[i]
	}
	// Control planes first: a cluster grows its etcd before its workers,
	// and shrinks its workers before its etcd.
	var removing [2][]*metalv1alpha1.HostClaim
	spareNames := map[string]bool{}
	for _, names := range spare {
		for _, n := range names {
			spareNames[n] = true
		}
	}
	for ix, want := range []int{wantCP, wantW} {
		role := []osv1alpha1.NodeRole{osv1alpha1.RoleControlPlane, osv1alpha1.RoleWorker}[ix]
		have := len(members[ix])
		for k := 0; k < want-have; k++ {
			if k >= len(spare[ix]) {
				p.problems = append(p.problems, fmt.Sprintf("%d more %s TalosNode(s) of cluster %s are needed: write them (address, disk, links) first",
					want-have-k, role, cluster))
				break
			}
			if len(free) == 0 {
				p.problems = append(p.problems, fmt.Sprintf("no free host left for %s: an Available, unclaimed, wiped Host is needed", spare[ix][k]))
				break
			}
			// A TalosNode often fits one machine only (its install disk by
			// serial, its link by MAC): the host of the asset named like the
			// node is taken when it is free.
			// A host written for another spare node is left for that one.
			pick := -1
			for j, h := range free {
				a, _, _ := hostAsset(hostByName[h])
				if a == spare[ix][k] {
					pick = j
					break
				}
				if pick < 0 && !spareNames[a] {
					pick = j
				}
			}
			if pick < 0 {
				pick = 0
			}
			hostName := free[pick]
			free = slices.Delete(free, pick, pick+1)
			asset, system, _ := hostAsset(hostByName[hostName])
			c := &metalv1alpha1.HostClaim{}
			c.Namespace, c.Name = namespace, spare[ix][k]
			c.Spec.AssetRef = metalv1alpha1.Reference{Name: asset}
			if system != "" {
				c.Spec.SystemRef = &metalv1alpha1.Reference{Name: system}
			}
			c.Spec.OS = &metalv1alpha1.ClaimOS{NodeRef: metalv1alpha1.Reference{Name: spare[ix][k]}}
			p.add = append(p.add, scaleAdd{node: spare[ix][k], role: role, host: hostName, claim: c})
		}
		// The highest-named go first; the operator itself keeps the etcd
		// leader for last among control planes leaving together.
		for k := have - 1; k >= want; k-- {
			removing[ix] = append(removing[ix], claimOf[members[ix][k]])
		}
	}
	p.remove = append(removing[1], removing[0]...)
	for n := p.nowCP - 1; n >= wantCP && n > 0; n-- {
		if n%2 == 0 {
			p.evenStep = true
		}
	}
	return p, nil
}

func (p *scalePlan) print(w io.Writer) {
	fmt.Fprintf(w, "cluster %s: %d control plane(s) and %d worker(s) now, %d and %d wanted\n", p.cluster, p.nowCP, p.nowW, p.wantCP, p.wantW)
	if p.wantCP%2 == 0 {
		fmt.Fprintf(w, "warning: %d control planes is an even number: it tolerates no more failures than %d\n", p.wantCP, p.wantCP-1)
	}
	if len(p.add) == 0 && len(p.remove) == 0 {
		fmt.Fprintln(w, "nothing to do")
	}
	step := 1
	for _, a := range p.add {
		how := "installed"
		if a.role == osv1alpha1.RoleControlPlane {
			how = "joins etcd once every member is healthy and the one before has joined"
		}
		fmt.Fprintf(w, "%2d. add %s %s on host %s: claim %s/%s; %s\n", step, a.role, a.node, a.host, a.claim.Namespace, a.claim.Name, how)
		step++
	}
	if len(p.add) > 0 {
		fmt.Fprintln(w, "check: each added TalosNode's install disk and network links must fit the host it is paired with")
	}
	for _, c := range p.remove {
		fmt.Fprintf(w, "%2d. remove %s from host %s: delete claim %s/%s; the node is drained and leaves the cluster, the machine is reset and returns to the pool\n",
			step, c.Spec.OS.NodeRef.Name, hostOf(c), c.Namespace, c.Name)
		step++
	}
	if p.evenStep {
		fmt.Fprintln(w, "note: control planes leave one at a time, the etcd leader last; on the way the cluster has an even number of them,")
		fmt.Fprintln(w, "      which the operator refuses unless the removals carry --ack-etcd-risk")
	}
	for _, s := range p.problems {
		fmt.Fprintln(w, "cannot: "+s)
	}
}

func hostOf(c *metalv1alpha1.HostClaim) string {
	if c.Status.HostRef != nil {
		return c.Status.HostRef.Name
	}
	return "(none)"
}

// ready says why apply refuses the plan, or nil.
func (p *scalePlan) ready(ack string) error {
	if len(p.problems) > 0 {
		return fmt.Errorf("the plan cannot be carried out as it is; nothing was changed")
	}
	if p.evenStep && strings.TrimSpace(ack) == "" {
		return fmt.Errorf("the plan passes through an even number of control planes; give --ack-etcd-risk \"<reason>\" to accept it")
	}
	return nil
}

// dryRun ends a run without --apply. It fails as apply does on a problem,
// so that a script can check a plan before it applies it, and it names the
// flags that apply needs.
func (p *scalePlan) dryRun(ack string, w io.Writer) error {
	err := p.ready(ack)
	switch {
	case len(p.problems) > 0:
		return err
	case len(p.add)+len(p.remove) == 0:
	case err != nil:
		fmt.Fprintln(w, "\nNothing changed. To do it: add --apply --ack-etcd-risk \"<reason>\"")
	default:
		fmt.Fprintln(w, "\nNothing changed. To do it: add --apply")
	}
	return nil
}

// apply creates and deletes the plan's claims. Each operation the operator
// proposes from them still waits for approval.
func (p *scalePlan) apply(ctx context.Context, cl client.Client, ack string, w io.Writer) error {
	if err := p.ready(ack); err != nil {
		return err
	}
	user, err := whoAmI(ctx, cl)
	if err != nil {
		return err
	}
	for _, a := range p.add {
		metav1.SetMetaDataAnnotation(&a.claim.ObjectMeta, metalv1alpha1.AnnotationRequestedBy, user)
		if err := cl.Create(ctx, a.claim); err != nil {
			return refused("create claim "+a.claim.Namespace+"/"+a.claim.Name, err)
		}
		fmt.Fprintf(w, "created claim %s/%s\n", a.claim.Namespace, a.claim.Name)
	}
	for _, c := range p.remove {
		// The release is the caller's request: the name goes on the claim
		// before the delete (the requested-by policy).
		if err := mergePatch(ctx, cl, c, mergeSpec{Annotations: requestedBy(user, ack)}); err != nil {
			return refused("name the request on claim "+c.Namespace+"/"+c.Name, err)
		}
		if err := cl.Delete(ctx, c); client.IgnoreNotFound(err) != nil {
			return refused("delete claim "+c.Namespace+"/"+c.Name, err)
		}
		fmt.Fprintf(w, "deleted claim %s/%s\n", c.Namespace, c.Name)
	}
	fmt.Fprintln(w, "The operator proposes the operations; approve each with: pk-metal approve")
	return nil
}
