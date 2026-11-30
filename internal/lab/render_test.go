package lab_test

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"

	"github.com/platform-kit-org/lab/sim"
	"github.com/platform-kit-org/lab/sim/fleet"
	"github.com/platform-kit-org/lab/spec"
	"github.com/platform-kit-org/metal/internal/lab"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata/golden")

// The committed spec, the one lab:up and the lab-e2e workflow render.
var specPath = filepath.Join("..", "..", "lab", "lab.yaml")

// The workstations the tests render for: the x86-64 host with KVM the
// lab-e2e workflow runs on, and an arm64 VM without nested virtualization
// (an Apple M1 or M2 under UTM).
var (
	x86Host = spec.Host{Arch: "amd64", KVM: true}
	armHost = spec.Host{Arch: "arm64", KVM: false}
)

func loadSpec(t *testing.T, size string) *lab.Spec {
	t.Helper()
	return loadSpecOn(t, size, x86Host)
}

func loadSpecOn(t *testing.T, size string, host spec.Host) *lab.Spec {
	t.Helper()
	s, err := lab.Load(specPath)
	require.NoError(t, err)
	if size != "" {
		require.NoError(t, s.Resize(size))
	}
	require.NoError(t, s.Resolve(host))
	return s
}

func render(t *testing.T, size string) spec.Files {
	t.Helper()
	return renderLab(t, loadSpec(t, size))
}

// The kind cluster definition that the tests give, and the name in it.
const (
	kindConfig = "kind.yaml"
	kindName   = "pk-metal"
)

// renderLab renders the files of the scenario, and then the files that
// pk-lab render writes from the lab file for pk-lab. Together they are the
// directory that the lab script renders.
func renderLab(t *testing.T, s *lab.Spec) spec.Files {
	t.Helper()
	s.KindConfig = kindConfig
	files, err := lab.Render(s, "lab.yaml")
	require.NoError(t, err)
	files[lab.FileProbes], err = lab.RenderProbes(s, "lab.yaml")
	require.NoError(t, err)
	l, err := spec.Parse(files[lab.FileLab])
	require.NoError(t, err)
	tool, err := spec.Render(l, spec.Options{Source: "lab.yaml", Dir: ".lab", KindName: kindName})
	require.NoError(t, err)
	maps.Copy(files, tool)
	return files
}

// yamlDocs decodes every document of a multi-document YAML file into plain
// maps and lists, which compare by content: key order, quoting, flow or block
// style and comments do not count.
func yamlDocs(t *testing.T, raw []byte) []any {
	t.Helper()
	var docs []any
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var doc any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return docs
		}
		require.NoError(t, err)
		if doc != nil {
			docs = append(docs, doc)
		}
	}
}

// The default render is the lab the lab-e2e workflow has proven: one control
// plane on generic, two workers, node-3 on supermicro-x12, the same
// addresses, memory and MACs. The hand-written fleet file and manifests under
// testdata/handwritten are that lab, frozen as the reference: a change of the
// default lab has to change this test on purpose.
func TestDefaultRenderMatchesHandWrittenLab(t *testing.T) {
	files := render(t, "")
	reference := filepath.Join("testdata", "handwritten")
	for _, path := range []string{spec.FileFleet, lab.FileMachines, lab.FileTalos, lab.FileClaims} {
		t.Run(path, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join(reference, path))
			require.NoError(t, err)
			assert.Equal(t, yamlDocs(t, want), yamlDocs(t, files[path]))
		})
	}
}

// pivotSpec is the lab of the pivot round: a first cluster of one control
// plane the operator moves onto, and a second it installs from there.
func pivotSpec(t *testing.T, size, workload string) *lab.Spec {
	t.Helper()
	s := loadSpec(t, size)
	require.NoError(t, s.SetWorkload(workload))
	return s
}

func TestGolden(t *testing.T) {
	for name, load := range map[string]func() *lab.Spec{
		"default": func() *lab.Spec { return loadSpec(t, "") },
		"3cp+2w":  func() *lab.Spec { return loadSpec(t, "3cp+2w") },
		"1cp+0w":  func() *lab.Spec { return loadSpec(t, "1cp+0w") },
		"pivot":   func() *lab.Spec { return pivotSpec(t, "1cp+0w", "1cp+0w") },
		"arm64":   func() *lab.Spec { return loadSpecOn(t, "", armHost) },
	} {
		t.Run(name, func(t *testing.T) {
			files := renderLab(t, load())
			dir := filepath.Join("testdata", "golden", name)
			if *update {
				require.NoError(t, os.RemoveAll(dir))
				require.NoError(t, spec.Write(dir, files))
			}
			for path, got := range files {
				want, err := os.ReadFile(filepath.Join(dir, path))
				require.NoError(t, err, "run go test ./internal/lab -update to write the golden files")
				assert.Equal(t, string(want), string(got), path)
			}
			var stored []string
			require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, err := filepath.Rel(dir, path)
				stored = append(stored, filepath.ToSlash(rel))
				return err
			}))
			assert.ElementsMatch(t, slices.Collect(maps.Keys(files)), stored,
				"a golden file that Render no longer writes; run go test ./internal/lab -update")
		})
	}
}

// Every size renders files the consumers accept: the fleet loads, every
// personality names a fixture, the manifests have one object of the right
// kind for each machine, and the ledger has one entry for each machine. The
// operator repository checks the manifests against its API types.
func TestRenderedFilesAreValid(t *testing.T) {
	for _, size := range []string{"", "1cp+0w", "3cp+2w", "5cp+10w", "pivot"} {
		t.Run(size, func(t *testing.T) {
			var s *lab.Spec
			if size == "pivot" {
				s = pivotSpec(t, "1cp+0w", "1cp+1w")
			} else {
				s = loadSpec(t, size)
			}
			files := renderLab(t, s)
			nodes := s.Plan()

			cfg, err := fleet.Parse(files[spec.FileFleet])
			require.NoError(t, err)
			require.Len(t, cfg.Machines, len(nodes))
			for _, m := range cfg.Machines {
				_, err := sim.LoadFixture(m.Personality)
				require.NoError(t, err, "machine %s", m.Name)
				assert.Equal(t, fleet.BackendQemu, m.Backend, "machine %s", m.Name)
			}

			kinds := map[string]int{}
			for _, path := range []string{lab.FileMachines, lab.FileTalos, lab.FileClaims, lab.FileWorkloadTalos, lab.FileWorkloadClaims} {
				if files[path] == nil {
					continue
				}
				for _, doc := range yamlDocs(t, files[path]) {
					kind, _ := doc.(map[string]any)["kind"].(string)
					require.Contains(t, []string{"Secret", "Asset", "HostClaim", "TalosCluster", "TalosNode"}, kind, path)
					require.NotEmpty(t, field(t, doc, "metadata", "name"), "%s: %s", path, kind)
					kinds[kind]++
				}
			}
			clusters := 1
			if s.Workload != nil {
				clusters = 2
			}
			assert.Equal(t, map[string]int{
				"Secret": 1, "Asset": len(nodes), "HostClaim": len(nodes),
				"TalosCluster": clusters, "TalosNode": len(nodes),
			}, kinds)

			var ledger map[string]string
			require.NoError(t, yaml.Unmarshal(files[lab.FileLedger], &ledger))
			require.Len(t, ledger, len(nodes))
			for _, n := range nodes {
				assert.Equal(t, "https://"+n.Listen, ledger[n.BMCMAC], n.Name)
			}

			assert.Len(t, strings.Fields(string(files[spec.FileTaps])), len(nodes))
		})
	}
}

// Three control planes share the VIP, which the TalosCluster names as its
// endpoint; without workers the control planes take ordinary workloads.
func TestControlPlaneShapes(t *testing.T) {
	cluster := func(files spec.Files) any {
		c, _ := talosDocs(t, files[lab.FileTalos])
		return c
	}

	ha := cluster(render(t, "3cp+2w"))
	assert.Equal(t, "https://10.77.0.10:6443", field(t, ha, "spec", "endpoint"))
	assert.Equal(t, "10.77.0.10", field(t, ha, "spec", "controlPlane", "vip"))
	assert.Nil(t, field(t, ha, "spec", "controlPlane", "allowScheduling"))

	alone := cluster(render(t, "1cp+0w"))
	assert.Equal(t, true, field(t, alone, "spec", "controlPlane", "allowScheduling"))

	var roles []string
	for _, n := range loadSpec(t, "3cp+2w").Plan() {
		roles = append(roles, n.Role)
	}
	assert.Equal(t, []string{"controlplane", "controlplane", "controlplane", "worker", "worker"}, roles)
}

// talosDocs decodes a rendered Talos file: the TalosCluster, then its nodes.
func talosDocs(t *testing.T, raw []byte) (cluster any, nodes []any) {
	t.Helper()
	docs := yamlDocs(t, raw)
	require.NotEmpty(t, docs)
	require.Equal(t, "TalosCluster", field(t, docs[0], "kind"))
	for _, doc := range docs[1:] {
		require.Equal(t, "TalosNode", field(t, doc, "kind"))
	}
	return docs[0], docs[1:]
}

// field is the value at a path of keys and list indexes in a decoded
// document, or nil when the path is not there.
func field(t *testing.T, doc any, path ...any) any {
	t.Helper()
	for _, step := range path {
		switch key := step.(type) {
		case string:
			m, ok := doc.(map[string]any)
			if !ok {
				return nil
			}
			doc = m[key]
		case int:
			l, ok := doc.([]any)
			if !ok || key >= len(l) {
				return nil
			}
			doc = l[key]
		default:
			t.Fatalf("field: a step is a key or an index, not %T", step)
		}
	}
	return doc
}

// The pivot round's lab: the default lab file renders no second cluster;
// with one, its machines follow the first cluster's, its manifests stay out
// of the directory lab:up applies to kind, and the first cluster pulls from
// the workstation's registry.
func TestWorkload(t *testing.T) {
	plain := render(t, "")
	assert.NotContains(t, plain, lab.FileWorkloadTalos)
	assert.NotContains(t, string(plain[lab.FileEnv]), "WORKLOAD")
	mgmt, _ := talosDocs(t, plain[lab.FileTalos])
	assert.Nil(t, field(t, mgmt, "spec", "registryMirrors"), "the default lab pulls nothing from the workstation")

	s := pivotSpec(t, "1cp+0w", "1cp+1w")
	files := renderLab(t, s)

	var names, roles []string
	for _, n := range s.Plan() {
		names = append(names, n.Name)
		roles = append(roles, n.Role)
	}
	assert.Equal(t, []string{"node-1", "node-2", "node-3"}, names)
	assert.Equal(t, []string{"controlplane", "controlplane", "worker"}, roles)
	assert.Equal(t, "supermicro-x12", s.Plan()[2].Personality, "the node overrides go by name")

	mgmt, mgmtNodes := talosDocs(t, files[lab.FileTalos])
	assert.Equal(t, "lab", field(t, mgmt, "metadata", "name"))
	require.Len(t, mgmtNodes, 1)
	assert.Equal(t, "node-1", field(t, mgmtNodes[0], "metadata", "name"))
	assert.Equal(t, []any{map[string]any{"registry": lab.Registry, "endpoints": []any{"http://" + lab.Registry}}},
		field(t, mgmt, "spec", "registryMirrors"))
	assert.Equal(t, true, field(t, mgmt, "spec", "controlPlane", "allowScheduling"))

	work, workNodes := talosDocs(t, files[lab.FileWorkloadTalos])
	assert.Equal(t, "work", field(t, work, "metadata", "name"))
	assert.Equal(t, "https://10.77.0.9:6443", field(t, work, "spec", "endpoint"))
	assert.Equal(t, "work-talos-secrets", field(t, work, "spec", "secretsRef", "name"))
	assert.Nil(t, field(t, work, "spec", "registryMirrors"))
	assert.Nil(t, field(t, work, "spec", "controlPlane", "allowScheduling"))
	require.Len(t, workNodes, 2)
	for _, n := range workNodes {
		assert.Equal(t, "work", field(t, n, "spec", "clusterRef", "name"))
	}
	assert.Equal(t, []any{"10.77.0.12/24"}, field(t, workNodes[0], "spec", "network", "links", 0, "addresses"))

	assert.Equal(t, 3, strings.Count(string(files[lab.FileMachines]), "kind: Asset"),
		"every machine is enrolled from the start, on kind")
	assert.Equal(t, 1, strings.Count(string(files[lab.FileClaims]), "kind: HostClaim"))
	assert.Equal(t, 2, strings.Count(string(files[lab.FileWorkloadClaims]), "kind: HostClaim"))
	assert.Len(t, strings.Fields(string(files[spec.FileTaps])), 3)

	env := string(files[lab.FileEnv])
	assert.Contains(t, env, "NODES=1\n", "lab:wait waits for the first cluster")
	assert.Contains(t, env, "MEMORY_MIB=10240\n", "doctor counts every machine")
	assert.Contains(t, env, "WORKLOAD_CLUSTER=work\n")
	assert.Contains(t, env, "WORKLOAD_BUNDLE_SECRET=work-talos-secrets\n")
	assert.Contains(t, env, "WORKLOAD_NODES=2\n")
	assert.Contains(t, env, "REGISTRY=10.77.0.1:5000\n")
}

// On an arm64 workstation without KVM the machines are arm64 machines under
// tcg, and the kernel's serial console is the virt board's PL011 UART.
func TestArm64Lab(t *testing.T) {
	s := loadSpecOn(t, "", armHost)
	files := renderLab(t, s)

	cfg, err := fleet.Parse(files[spec.FileFleet])
	require.NoError(t, err)
	for _, m := range cfg.Machines {
		require.NotNil(t, m.Qemu, m.Name)
		assert.Equal(t, "arm64", m.Qemu.Arch, m.Name)
		assert.Equal(t, "tcg", m.Qemu.Accel, m.Name)
	}
	cluster, _ := talosDocs(t, files[lab.FileTalos])
	assert.Equal(t, []any{"console=ttyAMA0"}, field(t, cluster, "spec", "schematic", "customization", "extraKernelArgs"))
	assert.Contains(t, string(files[lab.FileEnv]), "ARCH=arm64\nACCEL=tcg\n")

	x86 := render(t, "")
	cluster, _ = talosDocs(t, x86[lab.FileTalos])
	assert.Equal(t, []any{"console=ttyS0"}, field(t, cluster, "spec", "schematic", "customization", "extraKernelArgs"))
	assert.Contains(t, string(x86[lab.FileEnv]), "ARCH=amd64\nACCEL=kvm\n")

	_, err = lab.Render(&lab.Spec{}, "lab.yaml")
	require.Error(t, err)
	unresolved, err := lab.Load(specPath)
	require.NoError(t, err)
	_, err = lab.Render(unresolved, "lab.yaml")
	assert.ErrorContains(t, err, "call Resolve first")
}
