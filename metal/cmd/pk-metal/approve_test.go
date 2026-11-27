package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	osv1alpha1 "github.com/dennisklein/platform-kit/metal/api/os/v1alpha1"
	metalv1alpha1 "github.com/dennisklein/platform-kit/metal/api/v1alpha1"
)

const operator = "system:serviceaccount:pk-metal:pk-metal-manager"

// bootPlan is the operation the operator proposes to install a node, with
// everything the plan names.
func bootPlan() (*metalv1alpha1.HostOperation, []client.Object) {
	op := &metalv1alpha1.HostOperation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "pk-metal", Name: "provision-node1-1a2b3c4d",
			CreationTimestamp: metav1.NewTime(time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)),
			Labels:            map[string]string{metalv1alpha1.LabelClaimNamespace: "default", metalv1alpha1.LabelClaimName: "node-1"}},
		Spec: metalv1alpha1.HostOperationSpec{
			HostRef:    metalv1alpha1.Reference{Name: "pk0001"},
			Reason:     "Provisioning",
			ProposedBy: operator,
			Approval:   metalv1alpha1.OperationApproval{Required: ptr.To(true)},
			Actions: []metalv1alpha1.HostOperationAction{
				{EjectMedia: &metalv1alpha1.EjectMediaAction{MediaID: "CD"}},
				{EjectMedia: &metalv1alpha1.EjectMediaAction{MediaID: "USBStick"}},
				{InsertMedia: &metalv1alpha1.InsertMediaAction{MediaID: "CD",
					BootAssetRef: &metalv1alpha1.Reference{Name: "installer-v1.14.6"}}},
				{InsertMedia: &metalv1alpha1.InsertMediaAction{MediaID: "USBStick",
					BootAssetRef: &metalv1alpha1.Reference{Name: "node-1-config"},
					Digest:       "sha256:0123456789abcdef0123456789abcdef"}},
				{SetBootOverride: &metalv1alpha1.SetBootOverrideAction{Target: "Cd", Once: ptr.To(true), Mode: "UEFI"}},
				{PowerCycle: &metalv1alpha1.PowerCycleAction{}},
				{AwaitCheckIn: &metalv1alpha1.AwaitCheckInAction{NodeRef: metalv1alpha1.Reference{Name: "node-1"}, TimeoutSeconds: 1800}},
				{EjectMedia: &metalv1alpha1.EjectMediaAction{MediaID: "USBStick"}},
				{EjectMedia: &metalv1alpha1.EjectMediaAction{MediaID: "CD"}},
			},
		},
		Status: metalv1alpha1.HostOperationStatus{
			Phase: metalv1alpha1.OperationAwaitingApproval, BlockedOn: metalv1alpha1.ReasonAwaitingApproval,
			Conditions: []metav1.Condition{{Type: metalv1alpha1.ConditionApproved, Status: metav1.ConditionFalse,
				Reason: metalv1alpha1.ReasonAwaitingApproval}}},
	}
	host := &metalv1alpha1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: "pk0001"},
		Status: metalv1alpha1.HostStatus{
			Identity:  &metalv1alpha1.HostIdentity{Serial: "PK0001", Vendor: "QEMU"},
			ManagedBy: []metalv1alpha1.ManagementPath{{EndpointRef: metalv1alpha1.Reference{Name: "node-1-bmc"}, SystemID: "1", Reachable: true}},
		},
	}
	ep := &metalv1alpha1.ManagementEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1-bmc"},
		Spec:       metalv1alpha1.ManagementEndpointSpec{AssetRef: metalv1alpha1.Reference{Name: "node-1"}, Address: "https://10.0.0.1:8441"},
	}
	installer := &osv1alpha1.BootAsset{
		ObjectMeta: metav1.ObjectMeta{Name: "installer-v1.14.6"},
		Spec:       osv1alpha1.BootAssetSpec{Strategy: osv1alpha1.StrategyFactory, TalosVersion: "v1.14.6"},
	}
	config := &osv1alpha1.BootAsset{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1-config"},
		Spec:       osv1alpha1.BootAssetSpec{Strategy: osv1alpha1.StrategyConfigISO, NodeRef: &osv1alpha1.Reference{Name: "node-1"}},
	}
	node := &osv1alpha1.TalosNode{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec: osv1alpha1.TalosNodeSpec{Role: osv1alpha1.RoleControlPlane, Address: "10.0.0.11",
			InstallDiskSelector: osv1alpha1.DiskSelector{Serial: "disk-0001"}},
	}
	return op, []client.Object{op, host, ep, installer, config, node}
}

func TestRenderPlan(t *testing.T) {
	op, objs := bootPlan()
	cl := fakeClient(objs...)
	pc, err := loadPlanContext(context.Background(), cl, op)
	require.NoError(t, err)

	want := `operation pk-metal/provision-node1-1a2b3c4d
  why:         Provisioning
  proposed by: system:serviceaccount:pk-metal:pk-metal-manager
host pk0001 (asset node-1, serial PK0001)
  BMC: https://10.0.0.1:8441 (endpoint node-1-bmc)
steps, in this order:
   1. eject whatever is mounted on virtual media slot CD
   2. eject whatever is mounted on virtual media slot USBStick
   3. mount the Talos v1.14.6 installer (boot asset installer-v1.14.6) on virtual media slot CD
   4. mount the machine config of TalosNode node-1 (boot asset node-1-config) on virtual media slot USBStick (content sha256:0123456789ab…)
   5. boot from Cd at the next start only, in UEFI mode
   6. power cycle: if the machine is on, force it off (no clean shutdown) and on again; if it is off, power it on
   7. wait up to 30m for TalosNode node-1 to report in at 10.0.0.11
   8. eject whatever is mounted on virtual media slot USBStick
   9. eject whatever is mounted on virtual media slot CD
note: the BMC fetches each medium from the operator's media service over HTTPS, certificate not verified by the BMC; a grant, bound to the first address that fetches it, and the digest of each medium protect it
boots TalosNode node-1: address 10.0.0.11, role controlplane
  installs Talos onto the disk that matches serial=disk-0001; everything on that disk is overwritten
`
	assert.Equal(t, want, renderPlan(op, pc))
}

// A machine behind a one-slot BMC boots one installer that carries its
// config. The step list alone would read like a generic install; the plan
// says that this medium is a secret built for this node.
func TestRenderEmbeddedInstallerPlan(t *testing.T) {
	op, objs := bootPlan()
	op.Spec.Actions = []metalv1alpha1.HostOperationAction{
		{EjectMedia: &metalv1alpha1.EjectMediaAction{MediaID: "CD"}},
		{InsertMedia: &metalv1alpha1.InsertMediaAction{MediaID: "CD",
			BootAssetRef: &metalv1alpha1.Reference{Name: "node-1-embedded"},
			Digest:       "sha256:fedcba9876543210fedcba9876543210"}},
		{SetBootOverride: &metalv1alpha1.SetBootOverrideAction{Target: "Cd", Once: ptr.To(true)}},
		{PowerCycle: &metalv1alpha1.PowerCycleAction{}},
		{AwaitCheckIn: &metalv1alpha1.AwaitCheckInAction{NodeRef: metalv1alpha1.Reference{Name: "node-1"}, TimeoutSeconds: 1800}},
		{EjectMedia: &metalv1alpha1.EjectMediaAction{MediaID: "CD"}},
	}
	embedded := &osv1alpha1.BootAsset{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1-embedded"},
		Spec: osv1alpha1.BootAssetSpec{Strategy: osv1alpha1.StrategyEmbeddedInstaller, TalosVersion: "v1.14.6",
			NodeRef: &osv1alpha1.Reference{Name: "node-1"}},
	}
	pc, err := loadPlanContext(context.Background(), fakeClient(append([]client.Object{embedded}, objs[1:]...)...), op)
	require.NoError(t, err)

	want := `operation pk-metal/provision-node1-1a2b3c4d
  why:         Provisioning
  proposed by: system:serviceaccount:pk-metal:pk-metal-manager
host pk0001 (asset node-1, serial PK0001)
  BMC: https://10.0.0.1:8441 (endpoint node-1-bmc)
steps, in this order:
   1. eject whatever is mounted on virtual media slot CD
   2. mount the Talos v1.14.6 installer with the machine config of TalosNode node-1 built in (boot asset node-1-embedded) on virtual media slot CD (content sha256:fedcba987654…)
   3. boot from Cd at the next start only
   4. power cycle: if the machine is on, force it off (no clean shutdown) and on again; if it is off, power it on
   5. wait up to 30m for TalosNode node-1 to report in at 10.0.0.11
   6. eject whatever is mounted on virtual media slot CD
note: the BMC fetches each medium from the operator's media service over HTTPS, certificate not verified by the BMC; a grant, bound to the first address that fetches it, and the digest of each medium protect it
note: the installer on slot CD carries the machine config of TalosNode node-1, with its keys and tokens. It is built for this node only, the BMC fetches it under a grant made for this boot, and it is ejected when the node reports in
boots TalosNode node-1: address 10.0.0.11, role controlplane
  installs Talos onto the disk that matches serial=disk-0001; everything on that disk is overwritten
`
	assert.Equal(t, want, renderPlan(op, pc))
}

// TestRenderPlanLiftedGuards: an operation that comes with a guard lifted
// (pk-metal restore --propose sets both) says so in its plan, with the
// reason, so that the approver sees which rule no longer holds.
func TestRenderPlanLiftedGuards(t *testing.T) {
	op, objs := bootPlan()
	pc, err := loadPlanContext(context.Background(), fakeClient(objs...), op)
	require.NoError(t, err)
	assert.NotContains(t, renderPlan(op, pc), "guards lifted")

	p := &restorePlan{Cluster: "lab", in: restoreInput{User: "carol"}}
	restore := p.op("pk0001", "recover", op.Spec.Actions[:1])
	restore.Annotations[metalv1alpha1.AnnotationIgnoreWindow] = " "
	out := renderPlan(restore, pc)
	assert.Contains(t, out, "guards lifted for this operation:\n"+
		"  metal.platform-kit.org/override-cluster-guard, lifted by carol (pk-metal restore: etcd of cluster lab is broken and this operation is its repair): "+
		"a control plane may go down although etcd is not fully healthy without it\n"+
		"  metal.platform-kit.org/ignore-window (empty: lifts nothing)\n"+
		"steps, in this order:\n")

	// The plan is what approve compares before it writes: a guard lifted
	// after the plan was shown makes the approval refuse.
	shown := renderPlan(op, pc)
	op.Annotations = map[string]string{metalv1alpha1.AnnotationOverrideClusterGuard: "later"}
	later := renderPlan(op, pc)
	assert.NotEqual(t, shown, later)
	assert.Contains(t, later, "metal.platform-kit.org/override-cluster-guard, lifted by nobody named (later)",
		"a value from before admission asked for a name says it names nobody")
}

// TestRenderPlanInsecureBMC: a BMC whose certificate nobody checks is named
// as such in the plan, so that the approver knows the steps may go to a
// device that poses as the BMC.
func TestRenderPlanInsecureBMC(t *testing.T) {
	op, objs := bootPlan()
	pc, err := loadPlanContext(context.Background(), fakeClient(objs...), op)
	require.NoError(t, err)
	assert.NotContains(t, renderPlan(op, pc), "TLS not checked")

	pc.Endpoints[0].Spec.TLS = &metalv1alpha1.EndpointTLS{InsecureSkipVerify: true}
	assert.Contains(t, renderPlan(op, pc), "  BMC: https://10.0.0.1:8441 (endpoint node-1-bmc)\n"+
		"    TLS not checked (insecureSkipVerify): any device that answers at this address gets the BMC password and runs these steps\n")
}

// TestRenderPlanMissingObjects: a plan whose host or node is gone still
// renders, and says what it cannot know.
func TestRenderPlanMissingObjects(t *testing.T) {
	op, _ := bootPlan()
	pc, err := loadPlanContext(context.Background(), fakeClient(op), op)
	require.NoError(t, err)
	out := renderPlan(op, pc)
	assert.Contains(t, out, "host pk0001 (not found in the cluster)")
	assert.Contains(t, out, "boot asset installer-v1.14.6 (not found in the cluster)")
	assert.Contains(t, out, "boots TalosNode node-1 (not found in the cluster: the disk it installs onto is unknown)")
}

// An approver who may not read a part of the plan sees that it is missing,
// not that it does not exist: an endpoint they cannot read hides that
// nobody checks the BMC's certificate.
func TestRenderPlanSaysWhatTheApproverCannotRead(t *testing.T) {
	op, objs := bootPlan()
	for i := range objs {
		if ep, ok := objs[i].(*metalv1alpha1.ManagementEndpoint); ok {
			ep.Spec.TLS = &metalv1alpha1.EndpointTLS{InsecureSkipVerify: true}
		}
	}
	cl := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj.(type) {
			case *metalv1alpha1.ManagementEndpoint:
				return apierrors.NewForbidden(metalv1alpha1.GroupVersion.WithResource("managementendpoints").GroupResource(), key.Name, errors.New("no"))
			case *osv1alpha1.BootAsset:
				return apierrors.NewForbidden(osv1alpha1.GroupVersion.WithResource("bootassets").GroupResource(), key.Name, errors.New("no"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	pc, err := loadPlanContext(context.Background(), cl, op)
	require.NoError(t, err)
	out := renderPlan(op, pc)
	assert.Contains(t, out, "INCOMPLETE: you may not read ManagementEndpoint, BootAsset, so this plan leaves out what they say")
	assert.Contains(t, out, "  BMC: not readable with your rights\n")
	assert.NotContains(t, out, "BMC: none known")
	assert.Contains(t, out, "boot asset installer-v1.14.6 (not readable with your rights)")
}

// TestEveryActionIsDescribed: the approver reads every step in plain words;
// none falls back to "read it in spec.actions".
func TestEveryActionIsDescribed(t *testing.T) {
	node := metalv1alpha1.Reference{Name: "cp-2"}
	digest := "sha256:" + strings.Repeat("a", 64)
	all := metalv1alpha1.HostOperationAction{
		PowerCycle: &metalv1alpha1.PowerCycleAction{}, PowerOff: &metalv1alpha1.PowerOffAction{},
		SetBootOverride: &metalv1alpha1.SetBootOverrideAction{Target: "Cd"},
		InsertMedia:     &metalv1alpha1.InsertMediaAction{MediaID: "Cd", ImageURL: "https://x/i.iso"},
		EjectMedia:      &metalv1alpha1.EjectMediaAction{MediaID: "Cd"},
		ApplyBios:       &metalv1alpha1.ApplyBiosAction{}, FlashFirmware: &metalv1alpha1.FlashFirmwareAction{},
		AwaitCheckIn: &metalv1alpha1.AwaitCheckInAction{NodeRef: node},
		Cordon:       &metalv1alpha1.CordonAction{NodeRef: node}, Drain: &metalv1alpha1.DrainAction{NodeRef: node},
		Uncordon:      &metalv1alpha1.UncordonAction{NodeRef: node},
		TalosReboot:   &metalv1alpha1.TalosRebootAction{NodeRef: node},
		TalosShutdown: &metalv1alpha1.TalosShutdownAction{NodeRef: node},
		TalosUpgrade:  &metalv1alpha1.TalosUpgradeAction{NodeRef: node, Image: "factory.talos.dev/installer/x:v1.14.7@" + digest, Version: "v1.14.7"},
		TalosApplyConfig: &metalv1alpha1.TalosApplyConfigAction{NodeRef: node,
			ConfigSecretRef: metalv1alpha1.Reference{Name: "machineconfig-cp-2"}, Digest: digest, Mode: "Reboot"},
		EtcdLeave:        &metalv1alpha1.EtcdLeaveAction{NodeRef: node},
		EtcdRemoveMember: &metalv1alpha1.EtcdRemoveMemberAction{NodeRef: node, MemberID: "8e9e05c52164694d", Hostname: "cp-2"},
		TalosReset:       &metalv1alpha1.TalosResetAction{NodeRef: node, Graceful: ptr.To(false), UserDisks: []string{"/dev/sdb"}},
		WaitNodeReady:    &metalv1alpha1.WaitNodeReadyAction{NodeRef: node, Version: "v1.14.7"},
		WaitEtcdHealthy:  &metalv1alpha1.WaitEtcdHealthyAction{NodeRef: node},
		EtcdRecover: &metalv1alpha1.EtcdRecoverAction{NodeRef: node,
			SnapshotRef: metalv1alpha1.Reference{Name: "lab-daily"}, SHA256: digest},
		EtcdForfeitLeadership: &metalv1alpha1.EtcdForfeitLeadershipAction{NodeRef: node},
		DeleteKubernetesNode:  &metalv1alpha1.DeleteKubernetesNodeAction{NodeRef: node},
		StageFirmware: &metalv1alpha1.StageFirmwareAction{Image: "https://x/fw.bin", Version: "2.1",
			Targets: []string{"/redfish/v1/UpdateService/FirmwareInventory/BIOS"}},
	}
	pc := planContext{Nodes: map[string]*osv1alpha1.TalosNode{"cp-2": talosNodeObj("cp-2", osv1alpha1.RoleControlPlane)}}
	// One action at a time: copy each set field into an otherwise empty union.
	v := reflect.ValueOf(all)
	for i := range v.NumField() {
		require.Falsef(t, v.Field(i).IsNil(), "set %s in all", metalv1alpha1.ActionKeys()[i])
		one := metalv1alpha1.HostOperationAction{}
		reflect.ValueOf(&one).Elem().Field(i).Set(v.Field(i))
		got := describeAction(one, pc)
		assert.NotContains(t, got, "not described", one.Key())
		if _, talos := describeTalosAction(one, pc); talos {
			assert.Contains(t, got, "node cp-2 (control plane of cluster lab)", one.Key())
		}
	}

	reset := describeAction(metalv1alpha1.HostOperationAction{TalosReset: all.TalosReset}, pc)
	assert.Contains(t, reset, "WIPE the system disk and the user disks /dev/sdb of")
	bare := describeAction(metalv1alpha1.HostOperationAction{TalosReset: &metalv1alpha1.TalosResetAction{NodeRef: node}}, pc)
	assert.Contains(t, bare, "WIPE the system disk and no user disk of", "a reset that names no user disk says so")
	assert.Contains(t, reset, "not graceful")
	upgrade := describeAction(metalv1alpha1.HostOperationAction{TalosUpgrade: all.TalosUpgrade}, pc)
	assert.Contains(t, upgrade, "UPGRADE Talos on node cp-2 (control plane of cluster lab) to v1.14.7 from factory.talos.dev/installer/x:v1.14.7")
	assert.Contains(t, upgrade, "wait up to 45m", "the executor's budget")
	reboot := describeAction(metalv1alpha1.HostOperationAction{TalosReboot: all.TalosReboot}, pc)
	assert.Contains(t, reboot, "wait up to 20m", "the executor's budget")
	drain := describeAction(metalv1alpha1.HostOperationAction{Drain: all.Drain}, pc)
	assert.Contains(t, drain, "wait up to 15m")
	assert.Contains(t, drain, "a pod with emptyDir data fails the step")
}

func TestDescribeOtherActions(t *testing.T) {
	pc := planContext{}
	assert.Equal(t, "change 2 BIOS setting(s): BootMode=\"Uefi\", SriovGlobalEnable=true (takes effect at the next start)",
		describeAction(metalv1alpha1.HostOperationAction{ApplyBios: &metalv1alpha1.ApplyBiosAction{
			Attributes: map[string]apiextensionsv1.JSON{"SriovGlobalEnable": {Raw: []byte("true")}, "BootMode": {Raw: []byte(`"Uefi"`)}},
		}}, pc))
	assert.Equal(t, "power the machine off (forced; the OS is not asked to shut down)",
		describeAction(metalv1alpha1.HostOperationAction{PowerOff: &metalv1alpha1.PowerOffAction{}}, pc))
	assert.Equal(t, "power the machine off: ask the OS to shut down, wait up to 5m for it, then force it off",
		describeAction(metalv1alpha1.HostOperationAction{PowerOff: &metalv1alpha1.PowerOffAction{GracefulTimeoutSeconds: 300}}, pc),
		"a graceful power-off is not described as forced")
	assert.Equal(t, "boot from Pxe at every start, until changed",
		describeAction(metalv1alpha1.HostOperationAction{SetBootOverride: &metalv1alpha1.SetBootOverrideAction{Target: "Pxe", Once: ptr.To(false)}}, pc))
	assert.Equal(t, "flash firmware version 1.2.3 from https://repo.example/bmc.bin",
		describeAction(metalv1alpha1.HostOperationAction{FlashFirmware: &metalv1alpha1.FlashFirmwareAction{Version: "1.2.3", Image: "https://repo.example/bmc.bin"}}, pc))
	assert.Equal(t, "model=SAMSUNG* and busPath=/pci0000:00/*", diskSelector(osv1alpha1.DiskSelector{Model: "SAMSUNG*", BusPath: "/pci0000:00/*"}))
	assert.Equal(t, "no selector (Talos picks a disk)", diskSelector(osv1alpha1.DiskSelector{}))
}

func TestSplitRef(t *testing.T) {
	for _, tc := range []struct {
		arg, ns  string
		nsSet    bool
		wantNS   string
		wantName string
		wantErr  string
	}{
		{arg: "op", ns: "pk-metal", wantNS: "pk-metal", wantName: "op"},
		{arg: "op", ns: "other", nsSet: true, wantNS: "other", wantName: "op"},
		{arg: "pk-metal/op", ns: "default", wantNS: "pk-metal", wantName: "op"},
		{arg: "pk-metal/op", ns: "pk-metal", nsSet: true, wantNS: "pk-metal", wantName: "op"},
		{arg: "pk-metal/op", ns: "default", nsSet: true, wantErr: "-n says default"},
		{arg: "hostoperation.metal.platform-kit.org/op", ns: "pk-metal", wantNS: "pk-metal", wantName: "op"},
		{arg: "hostoperation.metal.platform-kit.org/op", ns: "other", nsSet: true, wantNS: "other", wantName: "op"},
		{arg: "/op", wantErr: "not a name"},
		{arg: "ns/", wantErr: "not a name"},
		{arg: "a/b/c", wantErr: "not a name"},
		{arg: "", wantErr: "empty"},
	} {
		ns, name, err := splitRef(tc.arg, tc.ns, tc.nsSet)
		if tc.wantErr != "" {
			assert.ErrorContains(t, err, tc.wantErr, tc.arg)
			continue
		}
		require.NoError(t, err, tc.arg)
		assert.Equal(t, tc.wantNS, ns, tc.arg)
		assert.Equal(t, tc.wantName, name, tc.arg)
	}
}

func TestNotFoundHint(t *testing.T) {
	op, _ := bootPlan()
	twin := op.DeepCopy()
	twin.Namespace, twin.ResourceVersion = "lab", ""
	ctx := context.Background()

	err := getNamed(ctx, fakeClient(op), "operation", &metalv1alpha1.HostOperation{}, &metalv1alpha1.HostOperationList{},
		"default", op.Name)
	assert.EqualError(t, err, "no operation provision-node1-1a2b3c4d in namespace default; "+
		"it is in namespace pk-metal: use pk-metal/provision-node1-1a2b3c4d")

	err = getNamed(ctx, fakeClient(op, twin), "operation", &metalv1alpha1.HostOperation{}, &metalv1alpha1.HostOperationList{},
		"default", op.Name)
	assert.ErrorContains(t, err, "it is in namespaces lab, pk-metal")

	err = getNamed(ctx, fakeClient(), "operation", &metalv1alpha1.HostOperation{}, &metalv1alpha1.HostOperationList{},
		"pk-metal", "nope")
	assert.EqualError(t, err, "no operation nope in namespace pk-metal, and in no other namespace")
}

// approvedBy reads back who approved obj, an operation or a rollout.
func approvedBy(t *testing.T, cl client.Client, obj client.Object) string {
	t.Helper()
	switch got := fetch(t, cl, obj).(type) {
	case *metalv1alpha1.HostOperation:
		return got.Spec.Approval.ApprovedBy
	case *osv1alpha1.TalosRollout:
		return got.Spec.Approval.ApprovedBy
	}
	t.Fatalf("%T has no approval", obj)
	return ""
}

func TestApprove(t *testing.T) {
	ctx := context.Background()
	req := func(op *metalv1alpha1.HostOperation, out *bytes.Buffer) approval {
		return approval{Namespace: op.Namespace, Name: op.Name, User: "alice", Out: out}
	}

	t.Run("no terminal and no --yes refuses after printing the plan", func(t *testing.T) {
		op, objs := bootPlan()
		cl := fakeClient(objs...)
		var out bytes.Buffer
		err := approve(ctx, cl, req(op, &out))
		assert.ErrorContains(t, err, "rerun with --yes")
		assert.Contains(t, out.String(), "steps, in this order:")
		assert.Empty(t, approvedBy(t, cl, op))
	})

	t.Run("a person who answers no changes nothing", func(t *testing.T) {
		op, objs := bootPlan()
		cl := fakeClient(objs...)
		var out bytes.Buffer
		a := req(op, &out)
		a.Interactive, a.In = true, strings.NewReader("\n")
		assert.ErrorIs(t, approve(ctx, cl, a), errDeclined)
		assert.Contains(t, out.String(), "Approve as alice? [y/N] ")
		assert.Empty(t, approvedBy(t, cl, op))
	})

	t.Run("a person who answers yes approves", func(t *testing.T) {
		op, objs := bootPlan()
		cl := fakeClient(objs...)
		var out bytes.Buffer
		a := req(op, &out)
		a.Interactive, a.In = true, strings.NewReader("y\n")
		require.NoError(t, approve(ctx, cl, a))
		assert.Equal(t, "alice", approvedBy(t, cl, op))
	})

	t.Run("--yes approves without asking", func(t *testing.T) {
		op, objs := bootPlan()
		cl := fakeClient(objs...)
		var out bytes.Buffer
		a := req(op, &out)
		a.Yes = true
		require.NoError(t, approve(ctx, cl, a))
		assert.Equal(t, "alice", approvedBy(t, cl, op))
		assert.NotContains(t, out.String(), "[y/N]")
	})

	t.Run("any user name reaches the patch intact", func(t *testing.T) {
		// Go's %q and JSON escape differently: \x01 and \a are Go escapes
		// that JSON does not have, so such a name broke the patch.
		const user = "oidc:Alice \"A\" O'Neil\x01\a "
		op, objs := bootPlan()
		cl := fakeClient(objs...)
		var out bytes.Buffer
		a := req(op, &out)
		a.User, a.Yes = user, true
		require.NoError(t, approve(ctx, cl, a))
		assert.Equal(t, user, approvedBy(t, cl, op))
	})

	t.Run("an approved operation stays as it is", func(t *testing.T) {
		op, objs := bootPlan()
		op.Spec.Approval.ApprovedBy = "bob"
		var out bytes.Buffer
		a := req(op, &out)
		a.Yes = true
		assert.ErrorContains(t, approve(ctx, fakeClient(objs...), a), "already approved by bob")
	})

	t.Run("a finished operation has nothing to approve", func(t *testing.T) {
		op, objs := bootPlan()
		op.Status.Conditions = append(op.Status.Conditions, executed(metav1.ConditionFalse))
		var out bytes.Buffer
		a := req(op, &out)
		a.Yes = true
		assert.ErrorContains(t, approve(ctx, fakeClient(objs...), a), "has finished (Failed)")
	})

	t.Run("the conditions decide, not a stale phase", func(t *testing.T) {
		// The phase is written after the conditions and can lag behind them.
		op, objs := bootPlan()
		op.Status.Phase = metalv1alpha1.OperationFailed
		var out bytes.Buffer
		a := req(op, &out)
		a.Yes = true
		require.NoError(t, approve(ctx, fakeClient(objs...), a), "no Executed outcome: the operation still waits")

		op, objs = bootPlan()
		op.Status.Conditions = append(op.Status.Conditions, executed(metav1.ConditionTrue))
		out.Reset()
		a = req(op, &out)
		a.Yes = true
		assert.ErrorContains(t, approve(ctx, fakeClient(objs...), a), "has finished (Succeeded)",
			"an AwaitingApproval phase does not hide a recorded outcome")
	})
}

// answerAfter is a person who answers only after something else changed the
// cluster while the question was open.
type answerAfter struct {
	meanwhile func()
	answer    io.Reader
}

func (a *answerAfter) Read(p []byte) (int, error) {
	if a.meanwhile != nil {
		a.meanwhile()
		a.meanwhile = nil
	}
	return a.answer.Read(p)
}

// conflictOnce answers the first approval patch with a write of its own just
// before it, the way the operator writing the operation's status between the
// read and the patch does.
type conflictOnce struct {
	client.Client
	meanwhile func()
}

func (c *conflictOnce) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if c.meanwhile != nil {
		c.meanwhile()
		c.meanwhile = nil
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

// TestApproveWhatWasShown: an approval lands on the operation object whose
// plan the person read, or on nothing.
func TestApproveWhatWasShown(t *testing.T) {
	ctx := context.Background()
	asked := func(op *metalv1alpha1.HostOperation, in io.Reader, out *bytes.Buffer) approval {
		return approval{Namespace: op.Namespace, Name: op.Name, User: "alice", Interactive: true, In: in, Out: out}
	}

	for _, tc := range []struct {
		name   string
		shrink bool // the new object has another plan
	}{
		{"an operation created again under the name while the question was open", true},
		{"the same plan on a new object is still another object", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op, objs := bootPlan()
			op.UID = "first"
			cl := fakeClient(objs...)
			var out bytes.Buffer
			// ask reads the answer on a goroutine of its own: assert, not require.
			in := &answerAfter{answer: strings.NewReader("y\n"), meanwhile: func() {
				old := &metalv1alpha1.HostOperation{}
				assert.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(op), old))
				assert.NoError(t, cl.Delete(ctx, old))
				again := op.DeepCopy()
				again.UID, again.ResourceVersion = "second", ""
				if tc.shrink {
					again.Spec.Actions = again.Spec.Actions[:1]
				}
				assert.NoError(t, cl.Create(ctx, again))
			}}
			err := approve(ctx, cl, asked(op, in, &out))
			assert.ErrorContains(t, err, "changed since its plan was shown; nothing changed")
			assert.Empty(t, approvedBy(t, cl, op))
		})
	}

	t.Run("a status write while the question was open does not stop it", func(t *testing.T) {
		op, objs := bootPlan()
		cl := fakeClient(objs...)
		var out bytes.Buffer
		in := &answerAfter{answer: strings.NewReader("y\n"), meanwhile: func() {
			now := &metalv1alpha1.HostOperation{}
			assert.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(op), now))
			now.Status.Conditions[0].Message = "still waiting"
			assert.NoError(t, cl.Update(ctx, now))
		}}
		require.NoError(t, approve(ctx, cl, asked(op, in, &out)))
		assert.Equal(t, "alice", approvedBy(t, cl, op))
	})

	for _, tc := range []struct {
		name    string
		change  func(*metalv1alpha1.HostOperation)
		wantErr string
	}{
		{"a write between the read and the patch is caught by the resourceVersion",
			func(now *metalv1alpha1.HostOperation) { now.Spec.Actions = now.Spec.Actions[:1] }, "changed since its plan was shown"},
		{"a status write between the read and the patch is retried",
			func(now *metalv1alpha1.HostOperation) { now.Status.Conditions[0].Message = "still waiting" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op, objs := bootPlan()
			inner := fakeClient(objs...)
			cl := &conflictOnce{Client: inner, meanwhile: func() { edit(t, inner, op, tc.change) }}
			a := asked(op, nil, &bytes.Buffer{})
			a.Yes = true
			err := approve(ctx, cl, a)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, approvedBy(t, inner, op))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "alice", approvedBy(t, inner, op))
		})
	}

	t.Run("no answer within the window approves nothing", func(t *testing.T) {
		op, objs := bootPlan()
		cl := fakeClient(objs...)
		var out bytes.Buffer
		never, w := io.Pipe()
		defer w.Close()
		a := asked(op, never, &out)
		a.Window = 20 * time.Millisecond
		assert.ErrorContains(t, approve(ctx, cl, a), "no answer within 0s; nothing changed")
		assert.Empty(t, approvedBy(t, cl, op))
	})
}

// TestApproveSeveral: several names give one plan and one answer each.
func TestApproveSeveral(t *testing.T) {
	ctx := context.Background()
	three := func() (client.Client, []*metalv1alpha1.HostOperation, []types.NamespacedName) {
		first, objs := bootPlan()
		var ops []*metalv1alpha1.HostOperation
		var refs []types.NamespacedName
		for _, name := range []string{"op-a", "op-b", "op-c"} {
			op := first.DeepCopy()
			op.Name = name
			ops = append(ops, op)
			refs = append(refs, types.NamespacedName{Namespace: op.Namespace, Name: name})
			objs = append(objs, op)
		}
		return fakeClient(objs[1:]...), ops, refs
	}

	t.Run("each operation gets its own question", func(t *testing.T) {
		cl, ops, refs := three()
		var out, errOut bytes.Buffer
		err := approveAll(ctx, cl, refs, approval{User: "alice", Interactive: true, Out: &out,
			In: oneByteAtATime{strings.NewReader("y\nn\nyes\n")}}, &errOut)
		assert.EqualError(t, err, "1 of 3 operations not approved: pk-metal/op-b")
		assert.Equal(t, 3, strings.Count(out.String(), "Approve as alice? [y/N] "))
		assert.Equal(t, 3, strings.Count(out.String(), "steps, in this order:"))
		assert.Equal(t, "pk-metal/op-b: not approved; nothing changed. "+
			"It still waits; to refuse it: pk-metal abort --reason \"<why>\" pk-metal/op-b\n", errOut.String(),
			"the reason goes to stderr, away from the plans, and a no says how to refuse")
		assert.NotContains(t, out.String(), "pk-metal/op-b:")
		assert.Equal(t, "alice", approvedBy(t, cl, ops[0]))
		assert.Empty(t, approvedBy(t, cl, ops[1]))
		assert.Equal(t, "alice", approvedBy(t, cl, ops[2]))
	})

	t.Run("one that cannot be approved does not stop the others", func(t *testing.T) {
		cl, ops, refs := three()
		missing := types.NamespacedName{Namespace: "pk-metal", Name: "gone"}
		var out bytes.Buffer
		err := approveAll(ctx, cl, append([]types.NamespacedName{missing}, refs...),
			approval{User: "alice", Yes: true, Out: &out}, io.Discard)
		assert.EqualError(t, err, "1 of 4 operations not approved: pk-metal/gone")
		for _, op := range ops {
			assert.Equal(t, "alice", approvedBy(t, cl, op))
		}
	})

	t.Run("without a terminal nothing is approved and the rest is not shown", func(t *testing.T) {
		cl, ops, refs := three()
		var out bytes.Buffer
		err := approveAll(ctx, cl, refs, approval{User: "alice", Out: &out}, io.Discard)
		assert.EqualError(t, err, "3 of 3 operations not approved: pk-metal/op-a, pk-metal/op-b, pk-metal/op-c")
		assert.Equal(t, 1, strings.Count(out.String(), "steps, in this order:"))
		for _, op := range ops {
			assert.Empty(t, approvedBy(t, cl, op))
		}
	})

	t.Run("an interrupt ends the run and changes nothing", func(t *testing.T) {
		cl, ops, refs := three()
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		never, w := io.Pipe()
		defer w.Close()
		var out, errOut bytes.Buffer
		err := approveAll(cancelled, cl, refs, approval{User: "alice", Interactive: true, In: never, Out: &out}, &errOut)
		assert.ErrorContains(t, err, "3 of 3 operations not approved")
		assert.Equal(t, "pk-metal/op-a: interrupted; nothing changed\n", errOut.String())
		for _, op := range ops {
			assert.Empty(t, approvedBy(t, cl, op))
		}
	})

	t.Run("one name keeps the error as it is", func(t *testing.T) {
		cl, _, refs := three()
		var out bytes.Buffer
		err := approveAll(ctx, cl, refs[:1], approval{User: "alice", Interactive: true, Out: &out,
			In: strings.NewReader("n\n")}, io.Discard)
		assert.ErrorIs(t, err, errDeclined)
	})
}

func TestApproveRefs(t *testing.T) {
	refs, err := approveRefs([]string{"a", "pk-metal/b", "pk-metal/a"}, "pk-metal", false, true)
	require.NoError(t, err)
	assert.Equal(t, []types.NamespacedName{{Namespace: "pk-metal", Name: "a"}, {Namespace: "pk-metal", Name: "b"}}, refs,
		"in order, each once")
	_, err = approveRefs([]string{"a", "x/y/z"}, "pk-metal", false, false)
	assert.ErrorContains(t, err, "not a name", "a wrong name stops the command before any plan")
	refs, err = approveRefs(nil, "pk-metal", false, false)
	require.NoError(t, err)
	assert.Empty(t, refs)
	_, err = approveRefs(nil, "pk-metal", false, true)
	assert.ErrorContains(t, err, "--yes approves only the operations that you name",
		"an empty name list in a script fails, and does not list and exit 0")
}

func TestListPending(t *testing.T) {
	op, objs := bootPlan()
	auto := op.DeepCopy()
	auto.Name, auto.ResourceVersion = "auto", ""
	auto.Spec.Approval.Required = ptr.To(false)
	done := op.DeepCopy()
	done.Name, done.ResourceVersion = "done", ""
	done.Status.Conditions = append(done.Status.Conditions, executed(metav1.ConditionTrue))
	elsewhere := op.DeepCopy()
	elsewhere.Namespace, elsewhere.ResourceVersion = "elsewhere", ""
	cl := fakeClient(append(objs, auto, done, elsewhere)...)

	now := op.CreationTimestamp.Add(90 * time.Minute)
	var out, errOut bytes.Buffer
	require.NoError(t, listPending(context.Background(), cl, "", &out, &errOut, now))
	assert.Regexp(t, `(?m)^OPERATION\s+HOST\s+WHY\s+STEPS\s+PROPOSED BY\s+AGE$`, out.String())
	assert.Regexp(t, `(?m)^pk-metal/provision-node1-1a2b3c4d\s+pk0001\s+Provisioning\s+9\s+`+operator+`\s+1h30m$`, out.String())
	assert.Contains(t, out.String(), "elsewhere/provision-node1-1a2b3c4d", "without -n, every namespace")
	assert.NotContains(t, out.String(), "auto", "an operation that needs no approval is not pending")
	assert.NotContains(t, out.String(), "pk-metal/done")
	assert.NotContains(t, out.String(), "Nothing was approved", "stdout holds the header and the rows only")
	assert.Equal(t, "\nNothing was approved. Name the operations to see their plans and approve them, "+
		"for example:\n  pk-metal approve elsewhere/provision-node1-1a2b3c4d\n", errOut.String(),
		"a list without a name says that it approved nothing, and how to approve")

	out.Reset()
	require.NoError(t, listPending(context.Background(), cl, "pk-metal", &out, io.Discard, now))
	assert.NotContains(t, out.String(), "elsewhere", "-n limits the list to its namespace")

	out.Reset()
	errOut.Reset()
	require.NoError(t, listPending(context.Background(), fakeClient(), "", &out, &errOut, now))
	assert.Empty(t, out.String())
	assert.Equal(t, "no operation waits for approval\n", errOut.String())
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		45 * time.Second: "45s", 30 * time.Minute: "30m", 90 * time.Minute: "1h30m",
		2 * time.Hour: "2h", 72 * time.Hour: "3d",
	} {
		assert.Equal(t, want, shortDuration(d))
	}
}
