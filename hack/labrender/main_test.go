package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-kit-org/lab/reach"
	"github.com/platform-kit-org/lab/spec"
)

// runAsCLI is set in a child process of the test binary: the child runs as
// labrender, with its own arguments.
const runAsCLI = "PK_METAL_LAB_TEST_RUN_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(runAsCLI) != "" {
		os.Args[0] = "labrender"
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runCLI runs labrender with args in a child process and returns its exit
// code, stdout and stderr.
func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), runAsCLI+"=1")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), out.String(), errOut.String()
	}
	require.NoError(t, err)
	return 0, out.String(), errOut.String()
}

// A wrong command line is an error that names the help. The message is
// escaped: it quotes the command line.
func TestUsageErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"an unknown command":      {[]string{"up"}, "labrender: unknown command"},
		"an unknown flag":         {[]string{"render", "--size", "3"}, "labrender: unknown flag: --size"},
		"render without --out":    {[]string{"render", "--spec", "lab.yaml"}, "labrender: --spec and --out are required"},
		"a hostile flag, escaped": {[]string{"--\x1b]52;c;aGlp\x07"}, `labrender: unknown flag: --\x1b]52;c;aGlp\x07`},
	} {
		t.Run(name, func(t *testing.T) {
			code, _, stderr := runCLI(t, tc.args...)
			assert.Equal(t, 1, code)
			assert.Contains(t, stderr, tc.want)
			assert.Contains(t, stderr, "--help", "the error names the help")
			assert.NotContains(t, stderr, "\x1b")
		})
	}
}

// A file that is not there is an error of the command, not a wrong command
// line: the message does not name the help.
func TestRenderReportsAMissingLabFile(t *testing.T) {
	code, _, stderr := runCLI(t, "render", "--spec", filepath.Join(t.TempDir(), "none.yaml"), "--out", t.TempDir())
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "labrender: ")
	assert.Contains(t, stderr, "none.yaml")
	assert.NotContains(t, stderr, "--help")
}

// labrender render writes the files of the committed lab file. The lab file
// for pk-lab has the size, the accelerator and the kind cluster definition.
func TestRenderWritesTheLab(t *testing.T) {
	out := t.TempDir()
	code, _, stderr := runCLI(t, "render", "--spec", filepath.Join("..", "..", "lab", "lab.yaml"), "--out", out,
		"--nodes", "1cp+1w", "--accel", "tcg", "--source", "lab.yaml", "--kind-config", "/lab/kind.yaml")
	require.Equal(t, 0, code, stderr)
	raw, err := os.ReadFile(filepath.Join(out, "pk-lab.yaml"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(raw), "# Generated from lab.yaml."), "--source names the lab file")
	l, err := spec.Parse(raw)
	require.NoError(t, err)
	assert.Len(t, l.Machines, 2, "--nodes sets the size")
	assert.Equal(t, "tcg", l.Accel)
	require.NotNil(t, l.KindCluster)
	assert.Equal(t, "/lab/kind.yaml", l.KindCluster.Config)
	env, err := os.ReadFile(filepath.Join(out, "lab.env"))
	require.NoError(t, err)
	assert.Contains(t, string(env), "ACCEL=tcg\n")
	probes, err := reach.Load(filepath.Join(out, "probes.yaml"))
	require.NoError(t, err)
	assert.NotEmpty(t, probes)
	_, err = os.Stat(filepath.Join(out, "fleet.yaml"))
	assert.ErrorIs(t, err, os.ErrNotExist, "pk-lab render writes the fleet file")
}
