// Package lab_test holds what this repository promises to the virtual lab
// (platform-kit-org/lab). The lab writes manifests and a ledger for the
// operator, and it cannot import the API types. So the check is here.
package lab_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/platform-kit-org/lab"
	"github.com/platform-kit-org/lab/spec"
	osv1 "github.com/platform-kit-org/metal/api/os/v1alpha1"
	metalv1 "github.com/platform-kit-org/metal/api/v1alpha1"
	"github.com/platform-kit-org/metal/internal/ledger"
)

// repo is the root of the repository, seen from this package.
const repo = "../.."

// labSpec is the lab file of the lab commit in go.mod, at a size. The size
// "pivot" is the lab of the pivot round: a first cluster of one control
// plane, and a second cluster that the operator installs from there.
func labSpec(t *testing.T, size string) *spec.Spec {
	t.Helper()
	s, err := spec.Parse(lab.SpecFile)
	require.NoError(t, err)
	switch size {
	case "":
	case "pivot":
		require.NoError(t, s.Resize("1cp+0w"))
	default:
		require.NoError(t, s.Resize(size))
	}
	require.NoError(t, s.Resolve(spec.Host{Arch: "amd64", KVM: true}))
	if size == "pivot" {
		require.NoError(t, s.SetWorkload("1cp+1w"))
	}
	return s
}

// The manifests that the lab applies have only fields that the API types
// have, and the ledger is one that the manager reads. A field that the lab
// writes and the API does not have fails here, before a lab run.
func TestTheOperatorReadsTheFilesOfTheLab(t *testing.T) {
	for _, size := range []string{"", "1cp+0w", "3cp+2w", "5cp+10w", "pivot"} {
		t.Run(size, func(t *testing.T) {
			s := labSpec(t, size)
			files, err := spec.Render(s, "lab.yaml")
			require.NoError(t, err)
			nodes := s.Plan()

			kinds := map[string]int{}
			for _, path := range []string{spec.FileMachines, spec.FileTalos, spec.FileClaims, spec.FileWorkloadTalos, spec.FileWorkloadClaims} {
				if files[path] == nil {
					continue
				}
				for _, doc := range strings.Split(string(files[path]), "\n---\n") {
					var meta struct{ Kind string }
					require.NoError(t, yaml.Unmarshal([]byte(doc), &meta))
					var obj any
					switch meta.Kind {
					case "Secret":
						obj = &corev1.Secret{}
					case "Asset":
						obj = &metalv1.Asset{}
					case "HostClaim":
						obj = &metalv1.HostClaim{}
					case "TalosCluster":
						obj = &osv1.TalosCluster{}
					case "TalosNode":
						obj = &osv1.TalosNode{}
					default:
						t.Fatalf("%s: unexpected kind %q", path, meta.Kind)
					}
					require.NoError(t, yaml.UnmarshalStrict([]byte(doc), obj), "%s: %s", path, meta.Kind)
					kinds[meta.Kind]++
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

			l, err := ledger.Parse(files[spec.FileLedger])
			require.NoError(t, err)
			assert.Empty(t, l.Problems())
			for _, n := range nodes {
				url, ok := l.Lookup(n.BMCMAC)
				require.True(t, ok, n.Name)
				assert.Equal(t, "https://"+n.Listen, url)
			}
		})
	}
}

// The commit of lab is in go.mod, and two times in the workflow that calls
// the lab-e2e workflow of lab. mise run lab:update changes them together. A
// workflow at another commit runs a lab that the tests here did not read.
func TestLabCommit(t *testing.T) {
	read := func(path string) string {
		b, err := os.ReadFile(filepath.Join(repo, path))
		require.NoError(t, err)
		return string(b)
	}
	inModule := regexp.MustCompile(`(?m)^(?:require)?\s+github\.com/platform-kit-org/lab v[0-9.]+-\d{14}-([0-9a-f]{12})$`).FindStringSubmatch(read("go.mod"))
	require.NotNil(t, inModule, "go.mod names a commit of github.com/platform-kit-org/lab")

	workflow := read(".github/workflows/lab-e2e.yml")
	uses := regexp.MustCompile(`platform-kit-org/lab/\.github/workflows/lab-e2e\.yml@([0-9a-f]{40})\n`).FindStringSubmatch(workflow)
	require.NotNil(t, uses, "the workflow calls lab-e2e.yml of lab at a full commit id")
	labRef := regexp.MustCompile(`(?m)^\s*lab-ref: ([0-9a-f]{40})$`).FindStringSubmatch(workflow)
	require.NotNil(t, labRef, "the workflow gives lab-ref a full commit id")

	assert.Equal(t, uses[1], labRef[1], "the uses line and lab-ref name the same commit")
	assert.Equal(t, inModule[1], uses[1][:12], "go.mod and the workflow name the same commit")
}
