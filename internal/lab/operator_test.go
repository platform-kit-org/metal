package lab_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	osv1 "github.com/platform-kit-org/metal/api/os/v1alpha1"
	metalv1 "github.com/platform-kit-org/metal/api/v1alpha1"
	"github.com/platform-kit-org/metal/internal/lab"
	"github.com/platform-kit-org/metal/internal/ledger"
)

// The manifests that the lab applies have only fields that the API types
// have, and the ledger is one that the manager reads. The render writes the
// manifests as text, with comments for the person who reads them. So a field
// that the render writes and the API does not have fails here, before a lab
// run.
func TestTheOperatorReadsTheFilesOfTheLab(t *testing.T) {
	for name, load := range map[string]func() *lab.Spec{
		"default": func() *lab.Spec { return loadSpec(t, "") },
		"1cp+0w":  func() *lab.Spec { return loadSpec(t, "1cp+0w") },
		"3cp+2w":  func() *lab.Spec { return loadSpec(t, "3cp+2w") },
		"5cp+10w": func() *lab.Spec { return loadSpec(t, "5cp+10w") },
		"pivot":   func() *lab.Spec { return pivotSpec(t, "1cp+0w", "1cp+1w") },
	} {
		t.Run(name, func(t *testing.T) {
			s := load()
			files, err := lab.Render(s, "lab.yaml")
			require.NoError(t, err)
			nodes := s.Plan()

			kinds := map[string]int{}
			for _, path := range []string{lab.FileMachines, lab.FileTalos, lab.FileClaims, lab.FileWorkloadTalos, lab.FileWorkloadClaims} {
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

			l, err := ledger.Parse(files[lab.FileLedger])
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
