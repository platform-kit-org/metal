// Package metal is the lab of the operator of platform-kit-org/metal: its lab
// file (lab.yaml) and the files that the lab runs the operator from. These
// are the fleet file and the tap list of the lab tool (package spec), the
// manifests a person would commit for a real site (Assets, TalosCluster and
// TalosNodes, HostClaims) and the operator's ledger.
//
// Those files must agree on serials, MACs, addresses and ports. Each machine's
// identity is derived from its index, so they agree by construction, and the
// size of the lab is a number.
package lab

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"

	"go.yaml.in/yaml/v4"

	"github.com/platform-kit-org/lab/spec"
)

// Spec is lab.yaml.
//
//	cluster: { name: lab, talosVersion: v1.14.6, kubernetesVersion: v1.36.2, vip: 10.77.0.10 }
//	controlPlanes: 1
//	workers: 2
//	controlPlane: { memoryMiB: 4096, cpus: 2 }
//	worker: { memoryMiB: 2048, cpus: 2 }
//	nodes:
//	  node-3: { personality: supermicro-x12 }
//	patches:
//	  - inline: |
//	      apiVersion: v1alpha1
//	      kind: ResolverConfig
//	      ...
//	workload: { name: work, vip: 10.77.0.9, controlPlanes: 1, workers: 0 }
//	arch: arm64
//	accel: tcg
type Spec struct {
	Cluster       Cluster `yaml:"cluster"`
	ControlPlanes int     `yaml:"controlPlanes"`
	Workers       int     `yaml:"workers"`
	// ControlPlane and Worker are what every machine of that role gets.
	ControlPlane Machine `yaml:"controlPlane"`
	Worker       Machine `yaml:"worker"`
	// Nodes override the role's values for single machines, by name
	// (node-1, node-2, ...). An entry for a machine the current size does not
	// have is ignored, so that a smaller lab needs no other spec.
	Nodes map[string]Machine `yaml:"nodes"`
	// Patches are Talos configuration patches for every node, copied into
	// the TalosCluster as they are.
	Patches []Patch `yaml:"patches"`
	// Workload is a second Talos cluster, for the pivot round: the operator
	// moves from kind onto the first cluster and installs this one from
	// there. Absent, the lab has one cluster.
	Workload *Workload `yaml:"workload"`
	// Arch is the machines' CPU architecture, amd64 or arm64. Empty is the
	// workstation's own (Resolve).
	Arch string `yaml:"arch"`
	// Accel is how QEMU runs the machines: kvm (the workstation's CPU) or
	// tcg (an emulated CPU, several times slower). Empty is kvm where the
	// workstation can run the machines with it, else tcg (Resolve).
	Accel string `yaml:"accel"`
	// KindConfig is the kind cluster definition of the operator. It is not a
	// key of the lab file: the lab script gives it (kind.yaml, or
	// PK_LAB_KIND_CONFIG). Empty is a lab without a kind cluster.
	KindConfig string `yaml:"-"`
}

// Resolve fills an empty Arch and Accel from what the host offers: the
// host's architecture, and kvm when the host can run it, else tcg. It
// refuses kvm that the host cannot give.
func (s *Spec) Resolve(h spec.Host) error {
	arch, accel, err := spec.ResolveArch(s.Arch, s.Accel, h)
	if err != nil {
		return err
	}
	s.Arch, s.Accel = arch, accel
	return s.Validate()
}

// Workload is the second cluster. Its machines come after the first
// cluster's (node-<n+1>, ...) and take the same role shapes and node
// overrides; it runs the first cluster's Talos and Kubernetes versions.
type Workload struct {
	Name          string `yaml:"name"`
	VIP           string `yaml:"vip"`
	ControlPlanes int    `yaml:"controlPlanes"`
	Workers       int    `yaml:"workers"`
}

// DefaultWorkload is the second cluster PK_LAB_WORKLOAD adds when the spec
// has none: its VIP is the free address below the first cluster's.
var DefaultWorkload = Workload{Name: "work", VIP: "10.77.0.9", ControlPlanes: 1}

// Machines is how many machines the lab runs, both clusters together.
func (s *Spec) Machines() int {
	n := s.ControlPlanes + s.Workers
	if s.Workload != nil {
		n += s.Workload.ControlPlanes + s.Workload.Workers
	}
	return n
}

// Cluster is what the TalosCluster says about the cluster as a whole.
type Cluster struct {
	Name              string `yaml:"name"`
	TalosVersion      string `yaml:"talosVersion"`
	KubernetesVersion string `yaml:"kubernetesVersion"`
	// VIP is the address the Kubernetes API answers on. The control-plane
	// machines share it; with three of them it moves to a survivor when the
	// holder goes down.
	VIP string `yaml:"vip"`
}

// Machine is the shape of one machine. In a node override, zero values keep
// the role's.
type Machine struct {
	// Personality is the BMC dialect the simulator speaks (an embedded
	// fixture name). Empty is generic.
	Personality string `yaml:"personality"`
	MemoryMiB   int    `yaml:"memoryMiB"`
	CPUs        int    `yaml:"cpus"`
}

// Patch is one Talos configuration patch, given inline.
type Patch struct {
	Inline string `yaml:"inline"`
}

var (
	dnsLabel    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	versionForm = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	nodeName    = regexp.MustCompile(`^node-([1-9][0-9]*)$`)
	sizeForm    = regexp.MustCompile(`^([0-9]+)cp\+([0-9]+)w$`)
)

// Load reads and validates a spec file.
func Load(path string) (*Spec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s, err := Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// Parse decodes and validates a spec. Unknown keys are errors: a misspelt
// option must not silently become a default.
func Parse(raw []byte) (*Spec, error) {
	var s Spec
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// ParseSize reads the size knob, <control planes>cp+<workers>w (3cp+2w).
func ParseSize(size string) (controlPlanes, workers int, err error) {
	m := sizeForm.FindStringSubmatch(size)
	if m == nil {
		return 0, 0, fmt.Errorf("size %q is not <control planes>cp+<workers>w, for example 3cp+2w", size)
	}
	controlPlanes, _ = strconv.Atoi(m[1])
	workers, _ = strconv.Atoi(m[2])
	return controlPlanes, workers, nil
}

// Resize sets the machine counts from the size knob and validates the result.
func (s *Spec) Resize(size string) error {
	cp, w, err := ParseSize(size)
	if err != nil {
		return err
	}
	s.ControlPlanes, s.Workers = cp, w
	return s.Validate()
}

// SetWorkload sizes the second cluster from the size knob, adding the
// default one when the spec has none, and validates the result.
func (s *Spec) SetWorkload(size string) error {
	cp, w, err := ParseSize(size)
	if err != nil {
		return err
	}
	if s.Workload == nil {
		wl := DefaultWorkload
		s.Workload = &wl
	}
	s.Workload.ControlPlanes, s.Workload.Workers = cp, w
	return s.Validate()
}

// Validate reports everything that is wrong at once, so that a spec is fixed
// in one pass.
func (s *Spec) Validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if !dnsLabel.MatchString(s.Cluster.Name) {
		bad("cluster.name %q must be lower-case letters, digits and dashes", s.Cluster.Name)
	}
	if !versionForm.MatchString(s.Cluster.TalosVersion) {
		bad("cluster.talosVersion %q is not a version like v1.14.6", s.Cluster.TalosVersion)
	}
	if !versionForm.MatchString(s.Cluster.KubernetesVersion) {
		bad("cluster.kubernetesVersion %q is not a version like v1.36.2", s.Cluster.KubernetesVersion)
	}

	checkSize := func(where string, controlPlanes, workers int) {
		switch {
		case controlPlanes < 1:
			bad("%scontrolPlanes is %d: a cluster needs at least one", where, controlPlanes)
		case controlPlanes%2 == 0:
			// etcd needs a majority of its members. Two members fail when
			// either one does, which is worse than one; four tolerate no more
			// than three.
			bad("%scontrolPlanes is %d: use an odd number (1, 3 or 5), etcd needs a majority", where, controlPlanes)
		}
		if workers < 0 {
			bad("%sworkers is %d: it cannot be negative", where, workers)
		}
	}
	checkSize("", s.ControlPlanes, s.Workers)
	if n := s.Machines(); n > spec.MaxNodes {
		bad("%d machines is more than the lab supports (%d)", n, spec.MaxNodes)
	}

	checkVIP := func(where, value string) {
		if vip, err := netip.ParseAddr(value); err != nil || !spec.Prefix().Contains(vip) {
			bad("%s %q is not an address in the lab network %s", where, value, spec.Prefix())
		} else if vip == spec.Gateway() {
			bad("%s %s is the workstation's address on the lab bridge", where, vip)
		} else if n := s.Machines(); n <= spec.MaxNodes {
			for i := 1; i <= n; i++ {
				if spec.Address(i) == vip {
					bad("%s %s is the address of node-%d; machines take .11 upwards, pick one below", where, vip, i)
				}
			}
		}
	}
	checkVIP("cluster.vip", s.Cluster.VIP)
	if w := s.Workload; w != nil {
		if !dnsLabel.MatchString(w.Name) {
			bad("workload.name %q must be lower-case letters, digits and dashes", w.Name)
		} else if w.Name == s.Cluster.Name {
			bad("workload.name %q is the name of the first cluster; give the second its own", w.Name)
		}
		checkSize("workload.", w.ControlPlanes, w.Workers)
		checkVIP("workload.vip", w.VIP)
		if w.VIP == s.Cluster.VIP {
			bad("workload.vip %s is the first cluster's VIP; each cluster needs its own", w.VIP)
		}
	}

	checkMachine := func(where string, m Machine, override bool) {
		// In a node override, zero keeps the role's value.
		keeps := func(v int) bool { return override && v == 0 }
		if !keeps(m.MemoryMiB) && m.MemoryMiB < 1024 {
			bad("%s.memoryMiB is %d: Talos needs at least 1024 (a control plane wants 2048)", where, m.MemoryMiB)
		}
		if !keeps(m.CPUs) && m.CPUs < 1 {
			bad("%s.cpus is %d: at least 1", where, m.CPUs)
		}
		if m.Personality != "" && !dnsLabel.MatchString(m.Personality) {
			bad("%s.personality %q is not a fixture name like generic or supermicro-x12", where, m.Personality)
		}
	}
	checkMachine("controlPlane", s.ControlPlane, false)
	checkMachine("worker", s.Worker, false)
	for _, name := range slices.Sorted(maps.Keys(s.Nodes)) {
		if !nodeName.MatchString(name) {
			bad("nodes: %q is not a machine name; machines are named node-1, node-2, ...", name)
			continue
		}
		checkMachine("nodes."+name, s.Nodes[name], true)
	}
	for i, p := range s.Patches {
		if p.Inline == "" {
			bad("patches[%d]: inline is empty", i)
		}
	}
	if err := spec.ValidArch(s.Arch, s.Accel); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
