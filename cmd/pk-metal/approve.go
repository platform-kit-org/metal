package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/GSI-HPC/go-clikit/termtext"
	"github.com/spf13/cobra"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	metalv1alpha1 "github.com/dennisklein/platform-kit/metal/api/v1alpha1"
	"github.com/dennisklein/platform-kit/metal/internal/phase"
)

// approveCmd stamps spec.approval.approvedBy with the caller's own cluster
// username — the only value admission accepts (approve as yourself,
// write-once). Who YOU are is asked of the apiserver (SelfSubjectReview), not
// guessed from the environment.
func approveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "approve [-n namespace] [--yes] [<operation> | <namespace>/<operation> ...]",
		Short:       "list waiting operations, or show the plan of one and approve it",
		GroupID:     groupChanges,
		Annotations: needsCluster(),
		Long: `The operator never acts on a machine before a person approves the plan.
approve prints the plan first: the machine, its BMC, each step in order, the
media it mounts, the boot target, and for an OS install the node, its address
and the disk that will be overwritten. Then it asks "Approve? [y/N]".
The question waits five minutes. After a yes, approve reads the operation
again and approves it only if it is the same object and its plan reads the
same; otherwise nothing changes and you look at the new plan.

The approval is recorded as your cluster user, and it cannot be changed
afterwards. Whether you can approve an operation that you proposed yourself is
a site setting (selfApproval, default Allowed); where the site forbids it,
another person must approve. The operator's own identity never approves.

Operations live in the operator's namespace, pk-metal. You can give the name
as it appears in pk-metal status (pk-metal/<name>) or use -n.

Without a name, approve lists the operations that wait for approval, in every
namespace or only in -n, and approves none. --yes needs a name.

With several names, approve shows the plan of each in turn and asks about
each one on its own. A no leaves that operation as it is and goes on with the
next. The exit status is 1 if any of them was not approved.

The plan also lists the guards that annotations lift for the operation
(metal.platform-kit.org/override-cluster-guard, metal.platform-kit.org/ignore-window), with the
reason each one gives. Read them before you answer.

Without a terminal (in a script or a pipe), approve does not ask: it refuses
unless you give --yes.`,
		Example: `  pk-metal approve                                  list what waits for approval
  pk-metal approve pk-metal/provision-node1-1a2b3c4d
  pk-metal approve pk-metal/reboot-w-1-x7k2p pk-metal/reboot-w-2-q9r4s
  pk-metal approve --yes provision-node1-1a2b3c4d   approve in a script`,
	}
	ns := cmd.Flags().StringP("namespace", "n", operatorNamespace, "namespace of the operation")
	yes := cmd.Flags().Bool("yes", false, "approve without asking (for scripts); the plan is still printed")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		nsGiven := cmd.Flags().Changed("namespace")
		refs, err := approveRefs(args, *ns, nsGiven, *yes)
		if err != nil {
			return cobratree.Usage(err)
		}
		return onCluster(func(ctx context.Context, cl client.Client) error {
			if len(refs) == 0 {
				listNS := ""
				if nsGiven {
					listNS = *ns
				}
				return listPending(ctx, cl, listNS, os.Stdout, os.Stderr, time.Now())
			}
			user, err := whoAmI(ctx, cl)
			if err != nil {
				return err
			}
			// One reader for all the questions: each answer is one line, and a
			// line meant for the next operation must not be read with this one.
			in := oneByteAtATime{os.Stdin}
			return approveAll(ctx, cl, refs, approval{
				User: user, Yes: *yes, In: in, Interactive: isTerminal(os.Stdin), Out: os.Stdout,
			}, os.Stderr)
		})
	}
	return cmd
}

// approveRefs reads the operations the command line names, in order, each
// once. A wrong name stops the command before any plan is shown.
func approveRefs(args []string, ns string, nsGiven, yes bool) ([]types.NamespacedName, error) {
	if len(args) == 0 && yes {
		// An empty $OP in a script must not list and exit 0.
		return nil, errors.New("--yes approves only the operations that you name; " +
			"pk-metal status lists the ones that wait for approval")
	}
	var refs []types.NamespacedName
	for _, arg := range args {
		namespace, name, err := splitRef(arg, ns, nsGiven)
		if err != nil {
			return nil, err
		}
		ref := types.NamespacedName{Namespace: namespace, Name: name}
		if !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

// approveAll shows the plan of each operation in turn and asks about each
// one on its own: one plan, one answer. A no, or an operation that cannot be
// approved, leaves that one as it is and goes on with the next. A question
// that cannot be asked at all (no terminal, no answer in time, interrupted)
// ends the run: the plans not yet shown are not approved. The reason that
// one was not approved goes to errOut, away from the plans.
func approveAll(ctx context.Context, cl client.Client, refs []types.NamespacedName, tmpl approval, errOut io.Writer) error {
	var notApproved []string
	for i, ref := range refs {
		if i > 0 {
			fmt.Fprintln(tmpl.Out)
		}
		a := tmpl
		a.Namespace, a.Name = ref.Namespace, ref.Name
		err := approve(ctx, cl, a)
		if err == nil {
			continue
		}
		if len(refs) == 1 {
			return err
		}
		notApproved = append(notApproved, ref.String())
		fmt.Fprintf(errOut, "%s: %s\n", ref, termtext.Escape(err.Error()))
		if errors.Is(err, errCannotAsk) || errors.Is(err, errNoAnswer) || ctx.Err() != nil {
			for _, rest := range refs[i+1:] {
				notApproved = append(notApproved, rest.String())
			}
			break
		}
	}
	if len(notApproved) > 0 {
		return fmt.Errorf("%d of %d operations not approved: %s", len(notApproved), len(refs), strings.Join(notApproved, ", "))
	}
	return nil
}

// oneByteAtATime hands its reader's bytes on one at a time, so that a
// buffered line reader on top of it stops at the end of a line and leaves
// the next line for the next question.
type oneByteAtATime struct{ r io.Reader }

func (o oneByteAtATime) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return o.r.Read(p)
}

// isTerminal: stdin is a character device, so a person can answer a prompt.
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// whoAmI is the caller's username, as the API server says it
// (SelfSubjectReview), so that each record names who the cluster says the
// caller is.
func whoAmI(ctx context.Context, cl client.Client) (string, error) {
	ssr := &authenticationv1.SelfSubjectReview{}
	if err := cl.Create(ctx, ssr); err != nil {
		return "", fmt.Errorf("cannot ask the cluster who you are (pk-metal records your name on each change): %w", err)
	}
	if ssr.Status.UserInfo.Username == "" {
		return "", fmt.Errorf("the cluster did not say who you are; check your kubeconfig user")
	}
	return ssr.Status.UserInfo.Username, nil
}

// approvalWindow is how long a shown plan can be approved. A person who
// answers later, or presses y in pk-metal top later, approves nothing and is
// asked to look at the plan again.
const approvalWindow = 5 * time.Minute

// approval is one approve call: the operation, who approves, and how to ask.
type approval struct {
	Namespace, Name string
	User            string
	Yes             bool
	In              io.Reader
	Interactive     bool
	Out             io.Writer
	// Expect is the plan the person saw and agreed to somewhere else (pk-metal
	// top), and ExpectUID the operation it was read from. When set, approve
	// refuses if the plan reads differently now, or belongs to another
	// operation of the same name.
	Expect    string
	ExpectUID types.UID
	Window    time.Duration // see prompt
}

// prompt is how a verb asks its one y/N question: on In and Out, only on a
// terminal (Interactive), and within Window (zero: approvalWindow). Yes
// skips the question.
type prompt struct {
	Yes, Interactive bool
	In               io.Reader
	Out              io.Writer
	Window           time.Duration
}

// The outcomes of a question other than yes. Each one changes nothing.
var (
	errCannotAsk   = errors.New("stdin is not a terminal, so pk-metal cannot ask; rerun with --yes")
	errNoAnswer    = errors.New("no answer")
	errInterrupted = errors.New("interrupted; nothing changed")
)

// declined is the answer no to the question whether to do what it names
// ("approved", "aborted", "moved").
type declined string

func (d declined) Error() string { return "not " + string(d) + "; nothing changed" }

// errDeclined: the person did not approve.
const errDeclined = declined("approved")

// confirm asks the question and returns nil for y or yes, and at once for
// Yes. Every other outcome changes nothing: errCannotAsk without a terminal,
// errInterrupted on Ctrl-C, errNoAnswer when the window ends first, and
// declined(done) for any other answer.
func (p prompt) confirm(ctx context.Context, question, done string) error {
	if p.Yes {
		return nil
	}
	if !p.Interactive {
		return errCannotAsk
	}
	window := cmp.Or(p.Window, approvalWindow)
	fmt.Fprintf(p.Out, "%s [y/N] ", question)
	line, err := ask(ctx, p.In, window)
	switch {
	case ctx.Err() != nil:
		fmt.Fprintln(p.Out)
		return errInterrupted
	case err != nil:
		fmt.Fprintln(p.Out)
		return fmt.Errorf("%w within %s; nothing changed", errNoAnswer, shortDuration(window))
	}
	if s := strings.ToLower(strings.TrimSpace(line)); s != "y" && s != "yes" {
		return declined(done)
	}
	return nil
}

// patchAttempts bounds how often an approval is sent again after the
// object changed under it in a way that does not touch the plan (the
// operator writing its status).
const patchAttempts = 3

// approveAsShown sets the approval spec on exactly the object that was
// shown: the uid and resourceVersion make the API server refuse the patch
// (409 Conflict) when the object was made again under the same name or
// changed in any way since it was read. The operator writes status often, so
// after a conflict, and first when the answer took a while (reread), it
// reads the object again with read. read returns changed, or the reason the
// object cannot be approved now, unless it is the same object with the same
// plan.
func approveAsShown(ctx context.Context, cl client.Client, obj client.Object, reread bool,
	read func() (client.Object, error), approval map[string]any, what string, changed error) error {
	for attempt := 0; ; attempt++ {
		if reread {
			var err error
			if obj, err = read(); err != nil {
				return err
			}
		}
		err := mergePatch(ctx, cl, obj, mergeSpec{UID: obj.GetUID(), ResourceVersion: obj.GetResourceVersion(), Spec: approval})
		switch {
		case err == nil:
			return nil
		case !apierrors.IsConflict(err):
			return refused("approve "+what+"; nothing changed", err)
		case attempt+1 >= patchAttempts:
			return changed
		}
		reread = true
	}
}

func approve(ctx context.Context, cl client.Client, a approval) error {
	op, plan, err := approvalPlan(ctx, cl, a.Namespace, a.Name, a.User)
	if err != nil {
		return err
	}
	ref := op.Namespace + "/" + op.Name
	changed := fmt.Errorf("operation %s changed since its plan was shown; nothing changed. "+
		"Look at the plan as it is now and approve again", ref)
	if a.Expect != "" && (plan != a.Expect || (a.ExpectUID != "" && op.UID != a.ExpectUID)) {
		return changed
	}
	fmt.Fprint(a.Out, plan)
	if role := ownRole(a.User, op.Spec.ProposedBy, op.Spec.RequestedBy); role != "" && a.Expect == "" {
		// approvalPlan refused it if the site forbids it. pk-metal top (a
		// set Expect) showed the plan on its own screen and reports only the
		// outcome.
		fmt.Fprint(a.Out, "\n"+readSelfApproval(ctx, cl).note("operation", role))
	}

	p := prompt{Yes: a.Yes, Interactive: a.Interactive, In: a.In, Out: a.Out, Window: a.Window}
	if err := p.confirm(ctx, "\nApprove as "+a.User+"?", "approved"); err != nil {
		if errors.Is(err, errDeclined) {
			// A no leaves the proposal waiting; abort is how to refuse it.
			return fmt.Errorf("%w. It still waits; to refuse it: pk-metal abort --reason \"<why>\" %s", err, ref)
		}
		return err
	}
	read := func() (client.Object, error) {
		now, nowPlan, err := approvalPlan(ctx, cl, a.Namespace, a.Name, a.User)
		if err != nil {
			return nil, err
		}
		if now.UID != op.UID || nowPlan != plan {
			return nil, changed
		}
		return now, nil
	}
	approval := map[string]any{"approval": map[string]any{"approvedBy": a.User}}
	if err := approveAsShown(ctx, cl, op, !a.Yes, read, approval, "operation "+ref, changed); err != nil {
		return err
	}
	fmt.Fprintf(a.Out, "approved %s as %s; the operator starts it now. Follow it with: pk-metal status\n", ref, a.User)
	return nil
}

// ask reads one answer line, giving up after window. A reader that cannot be
// interrupted (a terminal) leaves its goroutine blocked until the process
// exits, which follows the refusal at once.
func ask(ctx context.Context, in io.Reader, window time.Duration) (string, error) {
	answer := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(in).ReadString('\n')
		answer <- line
	}()
	timer := time.NewTimer(window)
	defer timer.Stop()
	select {
	case line := <-answer:
		return line, nil
	case <-timer.C:
		return "", errNoAnswer
	case <-ctx.Done():
		return "", errNoAnswer
	}
}

// approvalPlan reads an operation, refuses one that user cannot approve, and
// renders its plan: what a person must see before an approval.
func approvalPlan(ctx context.Context, cl client.Client, namespace, name, user string) (*metalv1alpha1.HostOperation, string, error) {
	op := &metalv1alpha1.HostOperation{}
	if err := getNamed(ctx, cl, "operation", op, &metalv1alpha1.HostOperationList{}, namespace, name); err != nil {
		return nil, "", err
	}
	ref := op.Namespace + "/" + op.Name
	switch {
	case op.Spec.Approval.ApprovedBy != "":
		return nil, "", fmt.Errorf("operation %s is already approved by %s (an approval cannot be changed)",
			ref, op.Spec.Approval.ApprovedBy)
	case op.Finished():
		return nil, "", fmt.Errorf("operation %s has finished (%s); there is nothing to approve", ref, opPhase(op))
	case !op.ApprovalRequired():
		return nil, "", fmt.Errorf("operation %s does not need approval; the operator runs it on its own", ref)
	}
	if role := ownRole(user, op.Spec.ProposedBy, op.Spec.RequestedBy); role != "" {
		// Admission decides; refusing here, where the setting is readable,
		// spares the person a plan they cannot approve.
		if err := readSelfApproval(ctx, cl).ownProposal("operation "+ref, user, role); err != nil {
			return nil, "", err
		}
	}
	pc, err := loadPlanContext(ctx, cl, op)
	if err != nil {
		return nil, "", err
	}
	return op, renderPlan(op, pc), nil
}

// opPhase derives the operation's phase from its conditions. The stored
// phase is a summary for people to read, written after the conditions; a
// decision reads the conditions themselves, so a phase that lags behind them
// cannot make approve or retry act on the wrong operation.
func opPhase(op *metalv1alpha1.HostOperation) metalv1alpha1.OperationPhase {
	p, _ := phase.ForOperation(op.Status.Conditions)
	return p
}

// listPending prints one line for each operation that waits for approval,
// in namespace (every namespace when empty). The notes go to errOut.
func listPending(ctx context.Context, cl client.Client, namespace string, w, errOut io.Writer, now time.Time) error {
	ops := &metalv1alpha1.HostOperationList{}
	if err := cl.List(ctx, ops, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list operations: %w", err)
	}
	pending := slices.DeleteFunc(ops.Items, func(op metalv1alpha1.HostOperation) bool { return !op.AwaitsApproval() })
	if len(pending) == 0 {
		fmt.Fprintln(errOut, "no operation waits for approval")
		return nil
	}
	slices.SortFunc(pending, func(a, b metalv1alpha1.HostOperation) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	var rows [][]string
	for _, op := range pending {
		age := "-"
		if !op.CreationTimestamp.IsZero() {
			age = shortDuration(now.Sub(op.CreationTimestamp.Time))
		}
		rows = append(rows, []string{op.Namespace + "/" + op.Name, op.Spec.HostRef.Name,
			orDash(op.Spec.Reason), strconv.Itoa(len(op.Spec.Actions)), orDash(op.Spec.ProposedBy), age})
	}
	if err := writeTable(w, "OPERATION\tHOST\tWHY\tSTEPS\tPROPOSED BY\tAGE", rows); err != nil {
		return err
	}
	first := pending[0].Namespace + "/" + pending[0].Name
	fmt.Fprintf(errOut, "\nNothing was approved. Name the operations to see their plans and approve them, for example:\n"+
		"  pk-metal approve %s\n", first)
	return nil
}

// planContext is what the plan names besides the operation itself. Any part
// may be missing (deleted, not yet created, no permission to read it); the
// plan then says so instead of failing.
type planContext struct {
	Host       *metalv1alpha1.Host
	Endpoints  []metalv1alpha1.ManagementEndpoint // the host's BMC paths, in path order
	BootAssets map[string]*osv1alpha1.BootAsset
	Nodes      map[string]*osv1alpha1.TalosNode
	// Hidden are the kinds the caller may not read. The plan says so: an
	// approver who cannot read a BMC's endpoint does not see that nobody
	// checks its certificate, and must not take that for "none".
	Hidden []string
}

// missing says why the plan lacks an object of kind.
func (pc planContext) missing(kind string) string {
	if slices.Contains(pc.Hidden, kind) {
		return "not readable with your rights"
	}
	return "not found in the cluster"
}

func loadPlanContext(ctx context.Context, cl client.Client, op *metalv1alpha1.HostOperation) (planContext, error) {
	pc := planContext{BootAssets: map[string]*osv1alpha1.BootAsset{}, Nodes: map[string]*osv1alpha1.TalosNode{}}
	// optional reads a cluster-scoped object; not found, or not readable,
	// leaves it out.
	optional := func(name string, obj client.Object, kind string) (bool, error) {
		err := cl.Get(ctx, client.ObjectKey{Name: name}, obj)
		switch {
		case err == nil:
			return true, nil
		case apierrors.IsForbidden(err):
			if !slices.Contains(pc.Hidden, kind) {
				pc.Hidden = append(pc.Hidden, kind)
			}
			return false, nil
		case apierrors.IsNotFound(err):
			return false, nil
		}
		return false, fmt.Errorf("read %s for the plan: %w", name, err)
	}
	h := &metalv1alpha1.Host{}
	if ok, err := optional(op.Spec.HostRef.Name, h, "Host"); err != nil {
		return pc, err
	} else if ok {
		pc.Host = h
		for _, p := range h.Status.ManagedBy {
			ep := &metalv1alpha1.ManagementEndpoint{}
			if ok, err := optional(p.EndpointRef.Name, ep, "ManagementEndpoint"); err != nil {
				return pc, err
			} else if ok {
				pc.Endpoints = append(pc.Endpoints, *ep)
			}
		}
	}
	for _, a := range op.Spec.Actions {
		if a.InsertMedia != nil && a.InsertMedia.BootAssetRef != nil {
			name := a.InsertMedia.BootAssetRef.Name
			ba := &osv1alpha1.BootAsset{}
			if ok, err := optional(name, ba, "BootAsset"); err != nil {
				return pc, err
			} else if ok {
				pc.BootAssets[name] = ba
			}
		}
		if name := a.NodeName(); name != "" && pc.Nodes[name] == nil {
			n := &osv1alpha1.TalosNode{}
			if ok, err := optional(name, n, "TalosNode"); err != nil {
				return pc, err
			} else if ok {
				pc.Nodes[name] = n
			}
		}
	}
	return pc, nil
}

// renderPlan says in plain words what the operation will do, in order. The
// plan quotes the operation, its host and its BMCs, so it is escaped.
func renderPlan(op *metalv1alpha1.HostOperation, pc planContext) string {
	var b strings.Builder
	fmt.Fprintf(&b, "operation %s/%s\n", op.Namespace, op.Name)
	if op.Spec.Reason != "" {
		fmt.Fprintf(&b, "  why:         %s\n", op.Spec.Reason)
	}
	fmt.Fprintf(&b, "  proposed by: %s\n", orDash(op.Spec.ProposedBy))
	if len(op.Spec.RequestedBy) > 0 {
		fmt.Fprintf(&b, "  asked by:    %s\n", strings.Join(op.Spec.RequestedBy, ", "))
	}
	if r := op.Spec.RolloutRef; r != nil {
		fmt.Fprintf(&b, "  rollout:     %s (plan %s); the rollout's approval covers this operation\n", r.Name, r.PlanHash)
	}

	if len(pc.Hidden) > 0 {
		fmt.Fprintf(&b, "INCOMPLETE: you may not read %s, so this plan leaves out what they say; get read access before you approve\n",
			strings.Join(pc.Hidden, ", "))
	}
	fmt.Fprintf(&b, "host %s", op.Spec.HostRef.Name)
	if pc.Host == nil {
		fmt.Fprintf(&b, " (%s)\n", pc.missing("Host"))
	} else {
		var facts []string
		if assets := assetsOf(pc.Endpoints); len(assets) > 0 {
			facts = append(facts, "asset "+strings.Join(assets, ", "))
		}
		if id := pc.Host.Status.Identity; id != nil && id.Serial != "" {
			facts = append(facts, "serial "+id.Serial)
		}
		if len(facts) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(facts, ", "))
		}
		b.WriteString("\n")
		if slices.Contains(pc.Hidden, "ManagementEndpoint") {
			b.WriteString("  BMC: not readable with your rights\n")
		} else if len(pc.Endpoints) == 0 {
			b.WriteString("  BMC: none known\n")
		}
		for _, ep := range pc.Endpoints {
			fmt.Fprintf(&b, "  BMC: %s (endpoint %s)\n", ep.Spec.Address, ep.Name)
			if t := ep.Spec.TLS; t != nil && t.CASecretRef == nil && t.InsecureSkipVerify {
				b.WriteString("    TLS not checked (insecureSkipVerify): any device that answers at this address gets the BMC password and runs these steps\n")
			}
		}
	}

	if lifted := liftedGuards(op); len(lifted) > 0 {
		b.WriteString("guards lifted for this operation:\n")
		for _, l := range lifted {
			fmt.Fprintf(&b, "  %s\n", l)
		}
	}

	b.WriteString("steps, in this order:\n")
	for i, a := range op.Spec.Actions {
		fmt.Fprintf(&b, "  %2d. %s\n", i+1, describeAction(a, pc))
	}

	for _, note := range configCarriers(op, pc) {
		fmt.Fprintf(&b, "note: %s\n", note)
	}

	for _, a := range op.Spec.Actions {
		if a.AwaitCheckIn == nil {
			continue
		}
		name := a.AwaitCheckIn.NodeRef.Name
		n := pc.Nodes[name]
		if n == nil {
			fmt.Fprintf(&b, "boots TalosNode %s (%s: the disk it installs onto is unknown)\n", name, pc.missing("TalosNode"))
			continue
		}
		fmt.Fprintf(&b, "boots TalosNode %s: address %s, role %s\n", name, orDash(nodeAddress(n)), n.Spec.Role)
		fmt.Fprintf(&b, "  installs Talos onto the disk that matches %s; everything on that disk is overwritten\n",
			diskSelector(n.Spec.InstallDiskSelector))
	}
	return termtext.EscapeLines(b.String())
}

// guardEffect says in plain words which rule an annotation lifts.
var guardEffect = map[string]string{
	metalv1alpha1.AnnotationOverrideClusterGuard: "a control plane may go down although etcd is not fully healthy without it",
	metalv1alpha1.AnnotationIgnoreWindow:         "it may start outside every maintenance window",
}

// liftedGuards lists the annotations on the operation that lift a safety
// rule, each with who lifted it, why, and the rule it lifts. The approver
// must see them: the plan alone does not show that a rule no longer holds.
// An annotation with an empty value lifts nothing (the operator ignores
// it), and the plan says so; one whose value names nobody (written before
// admission asked for "<username>: <reason>") says that too.
func liftedGuards(op *metalv1alpha1.HostOperation) []string {
	var out []string
	for _, key := range metalv1alpha1.GuardAnnotations {
		raw, ok := op.Annotations[key]
		if !ok {
			continue
		}
		if strings.TrimSpace(raw) == "" {
			out = append(out, key+" (empty: lifts nothing)")
			continue
		}
		who, why, named := metalv1alpha1.ParseGuardLift(raw)
		if !named {
			who = "nobody named"
		}
		out = append(out, fmt.Sprintf("%s, lifted by %s (%s): %s", key, who, why, guardEffect[key]))
	}
	return out
}

func describeAction(a metalv1alpha1.HostOperationAction, pc planContext) string {
	switch {
	case a.EjectMedia != nil:
		return fmt.Sprintf("eject whatever is mounted on virtual media slot %s", a.EjectMedia.MediaID)
	case a.InsertMedia != nil:
		im := a.InsertMedia
		what := "the image " + im.ImageURL
		if im.BootAssetRef != nil {
			what = describeBootAsset(im.BootAssetRef.Name, pc.BootAssets[im.BootAssetRef.Name], pc.missing("BootAsset"))
		}
		s := fmt.Sprintf("mount %s on virtual media slot %s", what, im.MediaID)
		if im.Digest != "" {
			s += " (content " + shortDigest(im.Digest) + ")"
		}
		return s
	case a.SetBootOverride != nil:
		o := a.SetBootOverride
		s := fmt.Sprintf("boot from %s at the next start only", o.Target)
		if o.Once != nil && !*o.Once {
			s = fmt.Sprintf("boot from %s at every start, until changed", o.Target)
		}
		if o.Mode != "" {
			s += ", in " + o.Mode + " mode"
		}
		return s
	case a.PowerCycle != nil:
		return "power cycle: if the machine is on, force it off (no clean shutdown) and on again; if it is off, power it on"
	case a.PowerOff != nil:
		if t := a.PowerOff.GracefulTimeoutSeconds; t > 0 {
			return fmt.Sprintf("power the machine off: ask the OS to shut down, wait up to %s for it, then force it off",
				shortDuration(time.Duration(t)*time.Second))
		}
		return "power the machine off (forced; the OS is not asked to shut down)"
	case a.ApplyBios != nil:
		var kv []string
		for _, k := range slices.Sorted(maps.Keys(a.ApplyBios.Attributes)) {
			kv = append(kv, k+"="+string(a.ApplyBios.Attributes[k].Raw))
		}
		return fmt.Sprintf("change %d BIOS setting(s): %s (takes effect at the next start)", len(kv), strings.Join(kv, ", "))
	case a.FlashFirmware != nil:
		return fmt.Sprintf("flash firmware version %s from %s", a.FlashFirmware.Version, a.FlashFirmware.Image)
	case a.StageFirmware != nil:
		return fmt.Sprintf("stage firmware version %s from %s for %s, to install at the next start of the machine",
			a.StageFirmware.Version, a.StageFirmware.Image, strings.Join(a.StageFirmware.Targets, ", "))
	case a.AwaitCheckIn != nil:
		node := a.AwaitCheckIn.NodeRef.Name
		timeout, _ := a.Budget()
		where := ""
		if n := pc.Nodes[node]; n != nil && nodeAddress(n) != "" {
			where = " at " + nodeAddress(n)
		}
		return fmt.Sprintf("wait up to %s for TalosNode %s to report in%s", shortDuration(timeout), node, where)
	case a.EtcdRecover != nil:
		return describeEtcdRecover(a.EtcdRecover)
	case a.EtcdForfeitLeadership != nil:
		return fmt.Sprintf("if TalosNode %s leads etcd, hand the leadership to another member (a follower is left as it is)",
			a.EtcdForfeitLeadership.NodeRef.Name)
	case a.DeleteKubernetesNode != nil:
		return fmt.Sprintf("delete the Kubernetes Node %s from its cluster (its pods are gone with it)", a.DeleteKubernetesNode.NodeRef.Name)
	}
	if s, ok := describeTalosAction(a, pc); ok {
		return s
	}
	if key := a.Key(); key != "unknown" {
		// An action the API defines but this renderer does not describe
		// yet: name it, so the approver knows to read spec.actions.
		return key + " (not described by this pk-metal; read it in spec.actions)"
	}
	return "unknown step (this pk-metal is older than the operator; update it)"
}

func describeBootAsset(name string, ba *osv1alpha1.BootAsset, missing string) string {
	if ba == nil {
		return fmt.Sprintf("boot asset %s (%s)", name, missing)
	}
	switch ba.Spec.Strategy {
	case osv1alpha1.StrategyFactory:
		from := ""
		if ba.Status.URL != "" {
			from = ", downloaded by the operator from " + ba.Status.URL
		}
		return fmt.Sprintf("the Talos %s installer (boot asset %s%s)", orDash(ba.Spec.TalosVersion), name, from)
	case osv1alpha1.StrategyConfigISO:
		node := "-"
		if ba.Spec.NodeRef != nil {
			node = ba.Spec.NodeRef.Name
		}
		return fmt.Sprintf("the machine config of TalosNode %s (boot asset %s)", node, name)
	case osv1alpha1.StrategyEmbeddedInstaller:
		node := "-"
		if ba.Spec.NodeRef != nil {
			node = ba.Spec.NodeRef.Name
		}
		return fmt.Sprintf("the Talos %s installer with the machine config of TalosNode %s built in (boot asset %s)",
			orDash(ba.Spec.TalosVersion), node, name)
	}
	return fmt.Sprintf("boot asset %s", name)
}

// configCarriers explains each mounted installer that carries a node's
// machine config. Such an installer looks like any other in the step list,
// but it is a secret: the config holds the node's keys and tokens. The person
// who approves should see that, and that it is built for one node only.
func configCarriers(op *metalv1alpha1.HostOperation, pc planContext) []string {
	var out []string
	// The operator serves every medium from its media service. No BMC that
	// pk-metal drives verifies the certificate of what it mounts, and the
	// approver should know what that transport is worth.
	if slices.ContainsFunc(op.Spec.Actions, func(a metalv1alpha1.HostOperationAction) bool { return a.InsertMedia != nil }) {
		out = append(out, "the BMC fetches each medium from the operator's media service over HTTPS, "+
			"certificate not verified by the BMC; a grant, bound to the first address that fetches it, "+
			"and the digest of each medium protect it")
	}
	for _, a := range op.Spec.Actions {
		im := a.InsertMedia
		if im == nil || im.BootAssetRef == nil {
			continue
		}
		ba := pc.BootAssets[im.BootAssetRef.Name]
		if ba == nil || ba.Spec.NodeRef == nil || ba.Spec.Strategy != osv1alpha1.StrategyEmbeddedInstaller {
			continue
		}
		out = append(out, fmt.Sprintf(
			"the installer on slot %s carries the machine config of TalosNode %s, with its keys and tokens. "+
				"It is built for this node only, the BMC fetches it under a grant made for this boot, "+
				"and it is ejected when the node reports in",
			im.MediaID, ba.Spec.NodeRef.Name))
	}
	return out
}

func nodeAddress(n *osv1alpha1.TalosNode) string {
	if n.Spec.Address != "" {
		return n.Spec.Address
	}
	return n.Status.Address
}

// diskSelector renders the install-disk selector as the admin would match it.
func diskSelector(d osv1alpha1.DiskSelector) string {
	var parts []string
	for _, f := range []struct{ k, v string }{
		{"serial", d.Serial}, {"model", d.Model}, {"wwid", d.WWID}, {"busPath", d.BusPath}, {"match", d.Match},
	} {
		if f.v != "" {
			parts = append(parts, f.k+"="+f.v)
		}
	}
	if len(parts) == 0 {
		return "no selector (Talos picks a disk)"
	}
	return strings.Join(parts, " and ")
}

func shortDigest(d string) string {
	if algo, hex, ok := strings.Cut(d, ":"); ok && len(hex) > 12 {
		return algo + ":" + hex[:12] + "…"
	}
	return d
}

// assetsOf lists the distinct assets the endpoints serve, in order.
func assetsOf(eps []metalv1alpha1.ManagementEndpoint) []string {
	var out []string
	for _, ep := range eps {
		if a := ep.Spec.AssetRef.Name; a != "" && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// shortDuration prints 45s, 30m, 1h30m, 2h, 3d: no zero units.
func shortDuration(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d >= time.Hour:
		d = d.Round(time.Minute)
		h, m := int(d.Hours()), int(d.Minutes())%60
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Round(time.Minute).Minutes()))
	}
	return fmt.Sprintf("%ds", int(d.Round(time.Second).Seconds()))
}
