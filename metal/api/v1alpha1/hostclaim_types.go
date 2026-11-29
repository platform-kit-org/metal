package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AnnotationHold on a HostClaim stops the operator from proposing an
// install, a reinstall, a release or a node removal for it. Install and
// release proposals still waiting for approval are withdrawn; a node removal
// waiting for approval stays until a person approves it. An operation already
// approved runs on. BIOS and firmware proposals are not held: the Host's
// maintenance annotation stops those. The value is an optional reason, shown
// in the claim's Provisioned condition. Remove the annotation to go on.
const AnnotationHold = "metal.platform-kit.org/hold"

// The keys that join the operator's objects to the HostClaim they serve.
// Operations live in the operator's namespace, claims wherever they are.
const (
	// LabelClaimNamespace on an operation the operator proposed for a
	// claim: the namespace of the claim.
	LabelClaimNamespace = "metal.platform-kit.org/claim-namespace"
	// LabelClaimName on an operation the operator proposed for a claim: the
	// name of the claim. pk-metal retry reads it to say what comes back.
	LabelClaimName = "metal.platform-kit.org/claim-name"
	// LabelClaimUID on an operation the operator proposed for a claim: the
	// UID of the claim. A claim made again under the same name has another
	// UID, so it does not take the operations of the earlier claim. pk-metal
	// pivot rewrites it on the target, where the claim has another UID.
	LabelClaimUID = "metal.platform-kit.org/claim-uid"
	// AnnotationReleasePowerOff on a Host names the UID of the claim whose
	// release powers the machine off. The executor writes it when a boot of
	// the claim starts, before its first BMC write; the release writes it
	// when it decides. It keeps that decision after the records it was read
	// from are gone: the boot operations are deleted to stop the boot or by
	// pk-metal retry, and the release operation itself can be deleted by
	// pk-metal retry or by its TTL. Without it, the next pass would find no
	// boot and hand back a machine that is still mid-boot. The release
	// removes it when the host is unbound.
	AnnotationReleasePowerOff = "metal.platform-kit.org/release-power-off"
)

// ClaimPhase says how many machines the claim's selection resolved to: none yet
// (Pending), exactly one (Bound), or more than one with nothing to choose between
// them (Ambiguous). Ambiguous is a stop — the cluster will not guess.
// +kubebuilder:validation:Enum=Pending;Bound;Ambiguous
type ClaimPhase string

const (
	ClaimPending   ClaimPhase = "Pending"
	ClaimBound     ClaimPhase = "Bound"
	ClaimAmbiguous ClaimPhase = "Ambiguous"
)

// HostClaimSpec says which machine you want and what it should run. You pick
// the machine by its Asset, because you know the Asset name before the
// operator has found the machine and named its Host.
//
// A claim that you point at another machine (pk-metal replace) moves. The
// operator first releases the machine that the claim holds, as a deletion of
// the claim does: the node leaves the cluster, and the machine is reset or
// marked as not wiped. This needs approval where it turns a node off. Only
// then does the operator bind the new machine, so two machines never run the
// same node. Only an admin can do this
// (config/policy/hostclaim-provisioning.yaml). It moves the config of a node
// to another machine, and on a control plane also the keys of the cluster.
type HostClaimSpec struct {
	// AssetRef names the Asset whose machine this claim binds.
	AssetRef Reference `json:"assetRef"`

	// SystemRef picks one machine by its Redfish system id when the BMC
	// manages more than one (a multi-node chassis). Leave it out when the BMC
	// manages one machine.
	// +optional
	SystemRef *Reference `json:"systemRef,omitempty"`

	// Labels are copied onto the bound Host and removed when the claim goes
	// away, for example role: worker. EndpointProfiles and firmware plans
	// select machines by them. Keys have no prefix (no "/"), so they never
	// clash with the labels the operator sets under metal.platform-kit.org/.
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule="self.all(k, size(k) <= 63 && k.matches('^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$'))",message="label keys must be unprefixed valid label names"
	// +optional
	Labels map[string]LabelValue `json:"labels,omitempty"`

	// OS names the TalosNode the machine should run. Setting it proposes an
	// install that erases the disk chosen by the TalosNode's
	// installDiskSelector. Without it the claim only reserves the machine and
	// nothing is done to it.
	// +optional
	OS *ClaimOS `json:"os,omitempty"`

	// Provisioning tunes how the operator installs the OS onto the machine.
	// +optional
	Provisioning *ClaimProvisioning `json:"provisioning,omitempty"`
}

// ProvisioningApproval says whether the operations the operator proposes for
// this claim (install, and shutting down a running node on release) wait for a
// person.
// +kubebuilder:validation:Enum=Required;Automatic
type ProvisioningApproval string

const (
	// ProvisioningApprovalRequired: each operation waits for a person to
	// approve it (pk-metal approve). The default, because these operations
	// erase disks and power machines off.
	ProvisioningApprovalRequired ProvisioningApproval = "Required"
	// ProvisioningApprovalAutomatic: the operations run without approval.
	// Use it for machines you can reinstall at any time, where merging the
	// claim is the decision.
	ProvisioningApprovalAutomatic ProvisioningApproval = "Automatic"
)

// ClaimProvisioning is the claim's say in how its machine is provisioned.
type ClaimProvisioning struct {
	// Approval: Required (default) or Automatic.
	// +kubebuilder:default=Required
	// +optional
	Approval ProvisioningApproval `json:"approval,omitempty"`
}

// LabelValue is one label value. It must be a valid Kubernetes label value,
// so that a value the Host would reject is refused when you apply the claim.
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:Pattern=`^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$`
type LabelValue string

// ClaimOS names what the machine should run. The node cannot be changed in
// place: an install belongs to one node. To switch, remove spec.os (which
// stops an install still running) and set it again.
// +kubebuilder:validation:XValidation:rule="self.nodeRef == oldSelf.nodeRef",message="os.nodeRef is immutable: drop the OS intent first, or create another claim"
type ClaimOS struct {
	// NodeRef names the TalosNode (os.platform-kit.org) whose config the machine boots.
	NodeRef Reference `json:"nodeRef"`
}

// ClaimHandOff is the record of one finished install.
type ClaimHandOff struct {
	// Host is the Host the node was installed on.
	Host string `json:"host"`
	// Node is the TalosNode the machine runs.
	Node string `json:"node"`
	// ConfigDigest is sha256:<hex> of the rendered config the machine booted
	// with; empty when the record was rebuilt from an operation that did not
	// carry it.
	// +optional
	ConfigDigest string `json:"configDigest,omitempty"`
	// Operation is the boot operation (namespace/name) that installed the
	// machine. Empty when the machine already ran the node when the claim
	// found it: the operator never touched it, so a release leaves its
	// power alone.
	// +optional
	Operation string `json:"operation,omitempty"`
	// At is when the operator saw the hand-off.
	At metav1.Time `json:"at"`
}

// HostClaimStatus says which machine the claim holds and how far its install
// got. The Host's spec.claimRef is what actually holds the machine; the first
// claim to set it wins.
type HostClaimStatus struct {
	// HostRef names the bound Host.
	// +optional
	HostRef *Reference `json:"hostRef,omitempty"`

	// HandOff records that the machine was installed: which host runs which
	// TalosNode, from which config, since when. The operator writes it one
	// time, when the boot finishes. This record tells the operator that the
	// work is done. A node that is down later is not installed again. A
	// deletion of old HostOperations changes nothing. It goes away with the
	// claim.
	// +optional
	HandOff *ClaimHandOff `json:"handOff,omitempty"`

	// Conditions are the truth — the only thing reconcilers branch on.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Phase summarizes the conditions below for people and for kubectl columns.
	// It is a summary, not the contract: automation should read conditions.
	// +optional
	Phase ClaimPhase `json:"phase,omitempty"`

	// BlockedOn says why the claim does not continue. Before the bind, it
	// tells why the claim cannot bind (AssetNotFound, AssetNotMaterialized,
	// HostAlreadyClaimed). After the bind, it tells why the install waits
	// (Approval(Provisioning), HeldByUser, HostInMaintenance, OperationFailed).
	// kubectl describe shows the message with the command to run.
	// +optional
	BlockedOn string `json:"blockedOn,omitempty"`
}

// HostClaim takes one machine for your use. What it does to the machine:
//
//   - Creating it with spec.os proposes installing that TalosNode. Once the
//     install is approved, the disk picked by the TalosNode's
//     installDiskSelector is erased and overwritten.
//   - Deleting it releases the machine. If the operator installed the machine,
//     it is shut down: a graceful shutdown first, then forced off after 5
//     minutes (the manager's --release-shutdown-timeout). If the machine runs
//     a node, the shutdown waits for approval unless
//     spec.provisioning.approval is Automatic. A machine the claim never
//     installed is left running.
//   - Without spec.os the claim only reserves the machine; nothing is done to
//     it.
//
// Each proposed step is a HostOperation; with approval Required (the
// default) it waits until you run pk-metal approve <namespace>/<operation>.
// To stop all proposals for a claim, set the metal.platform-kit.org/hold annotation on
// it. After a finished install, status.handOff records which machine runs
// which node; the operator does not install it again.
//
// A claim binds exactly one Host, and only one claim can hold a Host. Keep
// claims in git, so that taking a machine is a reviewed change.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=metal
// +kubebuilder:printcolumn:name="Asset",type=string,JSONPath=`.spec.assetRef.name`
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.status.hostRef.name`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.os.nodeRef.name`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Provisioned",type=string,JSONPath=`.status.conditions[?(@.type=="Provisioned")].reason`
// +kubebuilder:printcolumn:name="Blocked",type=string,JSONPath=`.status.blockedOn`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type HostClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec HostClaimSpec `json:"spec"`
	// +optional
	Status HostClaimStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type HostClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HostClaim `json:"items"`
}
