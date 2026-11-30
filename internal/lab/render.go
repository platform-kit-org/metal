package lab

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v4"

	"github.com/dennisklein/platform-kit/metal/internal/machine/qemu"
)

// Node is one machine of the lab with everything derived for it.
type Node struct {
	Index       int    // 1-based; every synthetic identity below derives from it
	Name        string // node-<index>
	Role        string // controlplane or worker, as the TalosNode spells it
	Personality string
	MemoryMiB   int
	CPUs        int

	Serial     string     // PKLAB0001
	CID        string     // PKLAB-0001
	UUID       string     // 9b1c0001-0000-4000-8000-000000000001
	BMCMAC     string     // 02:77:00:00:01:01
	NICMAC     string     // 52:54:00:77:00:11 (0x10 + index)
	DiskSerial string     // pklab-disk-1
	Tap        string     // pktap1
	Listen     string     // 10.77.0.1:8441, the BMC
	Address    netip.Addr // 10.77.0.11, the machine
}

// The roles, as the TalosNode and the HostClaim's labels spell them.
const (
	RoleControlPlane = "controlplane"
	RoleWorker       = "worker"
)

// Constants every machine shares. The credentials open nothing but a
// simulator; the disk is sparse, so its size costs nothing until written.
const (
	bmcUsername = "admin"
	bmcPassword = "admin-pass"
	diskGiB     = 20
	bmcPortBase = 8440
)

func nodeAddress(index int) netip.Addr {
	a := labGateway.As4()
	a[3] = byte(10 + index)
	return netip.AddrFrom4(a)
}

// Plan lists the machines: the control planes first, then the workers, each
// with its role's shape and its own override applied. The second cluster's
// machines, if the spec has one, follow in the same order.
func (s *Spec) Plan() []Node {
	n := s.Machines()
	first := s.ControlPlanes + s.Workers
	nodes := make([]Node, 0, n)
	for i := 1; i <= n; i++ {
		role, shape := RoleControlPlane, s.ControlPlane
		switch {
		case i <= first && i > s.ControlPlanes:
			role, shape = RoleWorker, s.Worker
		case i > first && i-first > s.Workload.ControlPlanes:
			role, shape = RoleWorker, s.Worker
		}
		name := fmt.Sprintf("node-%d", i)
		if o, ok := s.Nodes[name]; ok {
			if o.Personality != "" {
				shape.Personality = o.Personality
			}
			if o.MemoryMiB != 0 {
				shape.MemoryMiB = o.MemoryMiB
			}
			if o.CPUs != 0 {
				shape.CPUs = o.CPUs
			}
		}
		if shape.Personality == "" {
			shape.Personality = "generic"
		}
		nodes = append(nodes, Node{
			Index:       i,
			Name:        name,
			Role:        role,
			Personality: shape.Personality,
			MemoryMiB:   shape.MemoryMiB,
			CPUs:        shape.CPUs,
			Serial:      fmt.Sprintf("PKLAB%04d", i),
			CID:         fmt.Sprintf("PKLAB-%04d", i),
			UUID:        fmt.Sprintf("9b1c%04x-0000-4000-8000-%012x", i, i),
			BMCMAC:      fmt.Sprintf("02:77:00:00:01:%02x", i),
			NICMAC:      fmt.Sprintf("52:54:00:77:00:%02x", 0x10+i),
			DiskSerial:  fmt.Sprintf("pklab-disk-%d", i),
			Tap:         fmt.Sprintf("pktap%d", i),
			Listen:      fmt.Sprintf("%s:%d", labGateway, bmcPortBase+i),
			Address:     nodeAddress(i),
		})
	}
	return nodes
}

// The files Render produces, relative to the output directory.
const (
	FileFleet    = "fleet.yaml"
	FileMachines = "manifests/10-machines.yaml"
	FileTalos    = "manifests/20-talos.yaml"
	FileClaims   = "manifests/30-claims.yaml"
	FileTaps     = "taps"
	FileLedger   = "ledger.yaml"
	FileEnv      = "lab.env"
	// The second cluster's files, only with a workload section. They are
	// outside manifests/: lab:up applies that directory to kind, and these go
	// to the first cluster once the operator has moved there.
	FileWorkloadTalos  = "workload/20-talos.yaml"
	FileWorkloadClaims = "workload/30-claims.yaml"
)

// Registry is where the pivot round serves the operator image from: a
// registry on the workstation's lab bridge address. The first cluster pulls
// from it over plain HTTP, through a registry mirror.
const Registry = "10.77.0.1:5000"

// mirror is one registry mirror of a rendered TalosCluster.
type mirror struct{ Registry, Endpoint string }

// clusterData is what the TalosCluster, TalosNode and HostClaim templates
// read about one cluster.
type clusterData struct {
	Cluster       Cluster
	BundleSecret  string
	Nodes         []Node
	ControlPlanes []Node
	Workers       []Node
	Mirrors       []mirror
}

// Files are rendered file contents by path relative to the output directory.
type Files map[string][]byte

// Render produces every file of the lab from a valid, resolved spec. source
// names the spec in the generated headers.
func Render(s *Spec, source string) (Files, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if s.Arch == "" || s.Accel == "" {
		return nil, errors.New("the spec's arch and accel are not resolved: call Resolve first")
	}
	patches, err := renderPatches(s.Patches)
	if err != nil {
		return nil, err
	}
	machines := s.Plan()
	memory := 0
	for _, n := range machines {
		memory += n.MemoryMiB
	}
	first := s.ControlPlanes + s.Workers
	management := clusterData{
		Cluster:       s.Cluster,
		BundleSecret:  s.Cluster.Name + "-talos-secrets",
		Nodes:         machines[:first],
		ControlPlanes: machines[:s.ControlPlanes],
		Workers:       machines[s.ControlPlanes:first],
	}
	var workload *clusterData
	if w := s.Workload; w != nil {
		// The operator moves onto the first cluster, and its image comes
		// from the workstation's registry.
		management.Mirrors = []mirror{{Registry: Registry, Endpoint: "http://" + Registry}}
		c := s.Cluster
		c.Name, c.VIP = w.Name, w.VIP
		workload = &clusterData{
			Cluster:       c,
			BundleSecret:  w.Name + "-talos-secrets",
			Nodes:         machines[first:],
			ControlPlanes: machines[first : first+w.ControlPlanes],
			Workers:       machines[first+w.ControlPlanes:],
		}
	}
	type data struct {
		clusterData
		Source     string
		Machines   []Node
		Workload   *clusterData
		Gateway    netip.Addr
		PrefixBits int
		Patches    string
		Arch       string
		Accel      string
		Console    string
		Username   string
		Password   string
		DiskGiB    int
		MemoryMiB  int
	}
	base := data{
		clusterData: management,
		Source:      source,
		Machines:    machines,
		Workload:    workload,
		Gateway:     labGateway,
		PrefixBits:  labPrefix.Bits(),
		Patches:     patches,
		Arch:        s.Arch,
		Accel:       s.Accel,
		Console:     qemu.Console(s.Arch),
		Username:    bmcUsername,
		Password:    bmcPassword,
		DiskGiB:     diskGiB,
		MemoryMiB:   memory,
	}

	files := Files{}
	execute := func(path string, tmpl *template.Template, d data) error {
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, d); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		files[path] = buf.Bytes()
		return nil
	}
	for path, tmpl := range templates {
		if err := execute(path, tmpl, base); err != nil {
			return nil, err
		}
	}
	if workload != nil {
		second := base
		second.clusterData = *workload
		if err := execute(FileWorkloadTalos, templates[FileTalos], second); err != nil {
			return nil, err
		}
		if err := execute(FileWorkloadClaims, templates[FileClaims], second); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// renderPatches writes the patch list as the TalosCluster's patches: block,
// through the YAML encoder, so that any inline text (leading spaces, a
// missing final newline) comes out as the same string it went in as.
func renderPatches(patches []Patch) (string, error) {
	if len(patches) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(map[string][]Patch{"patches": patches}); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return indent(2, buf.String()), nil
}

// indent prefixes every non-empty line with n spaces and drops the final
// newline, for a block placed by the template.
func indent(n int, s string) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = pad + l
		}
	}
	return strings.Join(lines, "\n")
}

// Write puts the files into dir. Each file is written to a temporary name and
// renamed, so that a reader never sees half a manifest.
func Write(dir string, files Files) error {
	for _, path := range slices.Sorted(maps.Keys(files)) {
		target := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		tmp := target + ".tmp"
		if err := os.WriteFile(tmp, files[path], 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, target); err != nil {
			return err
		}
	}
	return nil
}

var templates = map[string]*template.Template{
	FileFleet:    parse(FileFleet, fleetTemplate),
	FileMachines: parse(FileMachines, machinesTemplate),
	FileTalos:    parse(FileTalos, talosTemplate),
	FileClaims:   parse(FileClaims, claimsTemplate),
	FileTaps:     parse(FileTaps, tapsTemplate),
	FileLedger:   parse(FileLedger, ledgerTemplate),
	FileEnv:      parse(FileEnv, envTemplate),
}

func parse(name, text string) *template.Template {
	return template.Must(template.New(name).Option("missingkey=error").Parse(text))
}

const fleetTemplate = `# Generated from {{.Source}}. Do not edit: change the spec and run mise run lab:up.
#
# The machines of the virtual lab, as ` + "`pk-metal sim fleet --config`" + ` serves them:
# one simulated BMC per entry, each driving one QEMU machine. All values are
# synthetic and derived from the machine's index: the MACs are locally
# administered, the addresses are the lab bridge's, and the credentials open
# nothing but a simulator.
#
# Relative paths are relative to the repository root.
stateDir: .lab/state # per machine: disk, UEFI variables, console log
mediaCache: .lab/cache # downloaded installer images, kept across lab:down
machines:
{{- range .Machines}}
  - name: {{.Name}} # {{.Role}}
    listen: {{.Listen}}
    personality: {{.Personality}}
    credentials: { username: {{$.Username}}, password: {{$.Password}} }
    identity:
      serial: {{.Serial}}
      uuid: {{.UUID}}
      bmcMAC: "{{.BMCMAC}}"
      nicMACs: ["{{.NICMAC}}"]
    backend: qemu
    qemu: { tap: {{.Tap}}, memoryMiB: {{.MemoryMiB}}, cpus: {{.CPUs}}, diskGiB: {{$.DiskGiB}}, diskSerial: {{.DiskSerial}}, arch: {{$.Arch}}, accel: {{$.Accel}} }
{{- end}}
`

const machinesTemplate = `# Generated from {{.Source}}. Do not edit: change the spec and run mise run lab:up.
#
# What the organization asserts about the lab machines, and the credentials
# that open their management controllers. In a real site these are the files a
# person commits when a machine is racked.
#
# The operator joins each Asset's bmcMac against its ledger to find the
# controller, logs in with the referenced Secret, and compares the serial the
# machine reports with the one asserted here before it trusts the machine.
apiVersion: v1
kind: Secret
metadata:
  name: lab-bmc
  namespace: pk-metal
type: Opaque
stringData:
  # The simulators' credentials. They open nothing else.
  username: {{.Username}}
  password: {{.Password}}
{{- range .Machines}}
---
apiVersion: metal.platform-kit.org/v1alpha1
kind: Asset
metadata:
  name: {{.Name}}
spec:
  cid: {{.CID}}
  serial: {{.Serial}}
  bmcMac: "{{.BMCMAC}}"
  credentialsRef:
    name: lab-bmc
{{- end}}
`

const talosTemplate = `# Generated from {{.Source}}. Do not edit: change the spec and run mise run lab:up.
#
# The workload cluster the lab installs, on the lab bridge, the Kubernetes API
# on a virtual IP the control planes hold{{if gt (len .ControlPlanes) 1}} (it moves to another control
# plane when its holder goes down){{end}}.
#
#   VIP     {{.Cluster.VIP}}
{{- range .Nodes}}
#   {{printf "%-7s" .Name}} {{printf "%-11s" .Address.String}} {{if eq .Role "controlplane"}}control plane{{else}}worker{{end}}
{{- end}}
#
# Links and install disks are selected by what the fleet gives each machine
# (NIC MAC, disk serial), never by a device name that depends on probe order.
# The gateway is the workstation's end of the bridge, which NATs.
#
# The secrets bundle is not here and the operator never makes one. ` + "`mise run\n# lab:up`" + ` generates it once on the workstation with ` + "`talosctl gen secrets`" + ` and
# creates the Secret the cluster names below (key secrets.yaml).
#
# The TalosCluster holds what every node shares (think group_vars, or the
# %include part of a kickstart); each TalosNode holds what is per machine
# (address, install disk, role). The operator renders one Talos machine
# configuration per node from the two. A change reaches a machine that is
# installed through a rollout: the operator proposes it, and a person approves
# it (pk-metal rollout list). Do not patch a machine with talosctl: the
# operator sees the drift, and its next Config rollout undoes the patch.
apiVersion: os.platform-kit.org/v1alpha1
kind: TalosCluster
metadata:
  name: {{.Cluster.Name}}
  # lab.sh applies this as lab-admin: the requester (metal.platform-kit.org/requested-by).
  annotations:
    metal.platform-kit.org/requested-by: lab-admin
spec:
  talosVersion: {{.Cluster.TalosVersion}}
  kubernetesVersion: {{.Cluster.KubernetesVersion}}
  endpoint: https://{{.Cluster.VIP}}:6443
  controlPlane:
    vip: {{.Cluster.VIP}}
{{- if eq (len .Workers) 0}}
    # No workers: ordinary workloads run on the control planes.
    allowScheduling: true
{{- end}}
  network:
    cni:
      name: flannel
{{- if .Mirrors}}
  # The workstation's registry, over plain HTTP: pk-metal pivot runs the
  # operator here with an image pushed there.
  registryMirrors:
{{- range .Mirrors}}
    - registry: "{{.Registry}}"
      endpoints:
        - {{.Endpoint}}
{{- end}}
{{- end}}
  secretsRef:
    namespace: pk-metal
    name: {{.BundleSecret}}
  schematic:
    customization:
      extraKernelArgs:
        # The simulated BMC records the machine's serial console ({{.Console}} on
        # an {{.Arch}} machine); without this the boot is invisible in
        # .lab/state/<machine>/console.log.
        - console={{.Console}}
{{- if .Patches}}
  # Talos machine configuration documents from the spec, merged into every
  # node's configuration. The operator adds nothing here on its own.
{{.Patches}}
{{- end}}
{{- range .Nodes}}
---
apiVersion: os.platform-kit.org/v1alpha1
kind: TalosNode
metadata:
  name: {{.Name}}
  # lab.sh applies this as lab-admin: the requester (metal.platform-kit.org/requested-by).
  annotations:
    metal.platform-kit.org/requested-by: lab-admin
spec:
  clusterRef:
    name: {{$.Cluster.Name}}
  role: {{.Role}}
  # The disk Talos installs onto; it is repartitioned and overwritten.
  installDiskSelector:
    serial: {{.DiskSerial}}
  network:
    links:
      - name: lan
        hardwareAddr: "{{.NICMAC}}"
        addresses:
          - {{.Address}}/{{$.PrefixBits}}
        routes:
          - gateway: {{$.Gateway}}
{{- end}}
`

const claimsTemplate = `# Generated from {{.Source}}. Do not edit: change the spec and run mise run lab:up.
#
# The decisions: each claim binds one machine, through its Asset, and says what
# it is to run. This is what starts provisioning.
#
#   - A claim WITH spec.os proposes installing that OS onto the machine. Once a
#     person approves (` + "`mise run lab:approve`" + `), the machine boots the
#     installer and its install disk is overwritten.
#   - Deleting a claim POWERS THE MACHINE OFF (if a boot of this claim ran on
#     it). When the machine runs its node, that power-off waits for approval.
#
# The labels select BIOS and firmware profiles; the node's role in the cluster
# comes from its TalosNode. Both come from the same role here.
{{- range $i, $n := .Nodes}}
{{- if $i}}
---
{{- end}}
apiVersion: metal.platform-kit.org/v1alpha1
kind: HostClaim
metadata:
  name: {{.Name}}
  namespace: default
  # lab.sh applies this as lab-admin: the requester (metal.platform-kit.org/requested-by).
  annotations:
    metal.platform-kit.org/requested-by: lab-admin
spec:
  assetRef:
    name: {{.Name}}
  labels:
    role: {{.Role}}
  os:
    nodeRef:
      name: {{.Name}}
{{- end}}
`

// One tap per line, for lab/net.sh up.
const tapsTemplate = `{{range .Machines}}{{.Tap}}
{{end}}`

// The ledger the operator joins Assets against: BMC MAC -> the URL its
// simulator listens on.
const ledgerTemplate = `# Generated from {{.Source}}. Do not edit.
{{- range .Machines}}
"{{.BMCMAC}}": https://{{.Listen}}
{{- end}}
`

// What lab/lab.sh needs to know, as KEY=value lines. The values are names and
// numbers the spec validates, so a reader may split on the first '='.
//
// ARCH and ACCEL are the machines' architecture and accelerator, resolved
// against the workstation. NODES counts the first cluster's machines, which
// lab:wait waits for. With
// a workload section, the WORKLOAD_ keys describe the second cluster, and
// MEMORY_MIB covers the machines of both.
const envTemplate = `TALOS_CLUSTER={{.Cluster.Name}}
ARCH={{.Arch}}
ACCEL={{.Accel}}
BUNDLE_SECRET={{.BundleSecret}}
CONTROL_PLANES={{len .ControlPlanes}}
WORKERS={{len .Workers}}
NODES={{len .Nodes}}
MEMORY_MIB={{.MemoryMiB}}
{{- with .Workload}}
WORKLOAD_CLUSTER={{.Cluster.Name}}
WORKLOAD_BUNDLE_SECRET={{.BundleSecret}}
WORKLOAD_NODES={{len .Nodes}}
REGISTRY=` + Registry + `
{{- end}}
`
