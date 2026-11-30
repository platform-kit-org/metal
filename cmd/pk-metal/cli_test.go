package main

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GSI-HPC/go-clikit/cobratree/cobratreetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUsageHasNoInternalJargon keeps the top-level help readable for someone
// who has not read the design documents.
func TestUsageHasNoInternalJargon(t *testing.T) {
	root := newRoot(noCluster)
	out, _, err := cobratreetest.Run(t, root, "--help")
	require.NoError(t, err)
	for _, word := range []string{"VAP", "ladder", "grant-serve", "L4", "reverse tunnel", "ADR"} {
		assert.NotContains(t, out, word)
	}
	for _, c := range root.Commands() {
		if c.IsAvailableCommand() {
			assert.Contains(t, out, "  "+c.Name()+" ", "every command is listed")
		}
	}
	assert.Contains(t, out, "REBOOT", "the boot line says it reboots the machine")
	assert.Contains(t, out, "exit status:")
	assert.Contains(t, out, "--kubeconfig string   kubeconfig file (default:", "the text of the flag itself")
}

// The line of each command in the list of its parent fits in 80 columns.
func TestSummariesFitTheLine(t *testing.T) {
	for path, c := range commandPaths(newRoot(noCluster)) {
		if path != "" && c.IsAvailableCommand() {
			assert.LessOrEqual(t, len(c.Short), 67, "%s: the line of the command fits in 80 columns", path)
		}
	}
}

// TestParseFlagsAfterArguments: every verb takes its flags before or after
// its arguments, as the lab and the docs write them. pk-metal scale and
// replace refused "scale lab --control-planes 1": the flags after the
// cluster were taken for arguments.
func TestParseFlagsAfterArguments(t *testing.T) {
	for _, args := range [][]string{
		{"lab", "--control-planes", "1", "--workers", "2", "--apply", "--ack-etcd-risk", "lab scale round"},
		{"--control-planes=1", "lab", "--workers", "2", "--apply", "--ack-etcd-risk", "lab scale round"},
		{"--control-planes", "1", "--workers", "2", "--apply", "--ack-etcd-risk", "lab scale round", "lab"},
	} {
		cmd := scaleCmd()
		require.NoError(t, cmd.ParseFlags(args), args)
		fs := cmd.Flags()
		assert.Equal(t, []string{"lab"}, fs.Args(), args)
		cps, _ := fs.GetInt("control-planes")
		workers, _ := fs.GetInt("workers")
		apply, _ := fs.GetBool("apply")
		ack, _ := fs.GetString("ack-etcd-risk")
		assert.Equal(t, 1, cps, args)
		assert.Equal(t, 2, workers, args)
		assert.True(t, apply, args)
		assert.Equal(t, "lab scale round", ack, args)
	}
	cmd := replaceCmd()
	require.NoError(t, cmd.ParseFlags([]string{"node-2", "--host", "pklab0005", "--", "--not-a-flag"}))
	host, _ := cmd.Flags().GetString("host")
	assert.Equal(t, "pklab0005", host)
	assert.Equal(t, []string{"node-2", "--not-a-flag"}, cmd.Flags().Args(), "after -- everything is an argument")
}

// TestSignalContext: Ctrl-C (SIGINT) ends a verb's context instead of the
// process, so that a wait on the cluster or on an answer ends cleanly.
func TestSignalContext(t *testing.T) {
	ctx, stop := signalContext()
	defer stop()
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGINT did not cancel the context")
	}
}

// A wrong command line exits 1, says what is wrong, and names the help of
// the command it reached. pflag reads a long flag with one dash as
// shorthand flags: -yes is -y -e -s.
func TestWrongCommandLines(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
		help string
	}{
		{[]string{"aprove"}, `unknown command "aprove" for "pk-metal" (did you mean "approve"?)`, "pk-metal"},
		{[]string{"rollout", "lsit"}, `unknown command "lsit" for "pk-metal rollout"`, "pk-metal rollout"},
		{[]string{"approve", "--bogus"}, "unknown flag: --bogus", "pk-metal approve"},
		{[]string{"approve", "-yes", "x"}, "unknown shorthand flag: 'y' in -yes", "pk-metal approve"},
		{[]string{"status", "-o", "yaml"}, `invalid --output value "yaml": want table or json`, "pk-metal status"},
		{[]string{"reboot", "--drain-timeout", "x", "n"}, `invalid --drain-timeout value "x"`, "pk-metal reboot"},
		{[]string{"version", "x"}, `unknown command "x" for "pk-metal version"`, "pk-metal version"},
		{[]string{"backup", "nwo"}, `unknown command "nwo" for "pk-metal backup" (did you mean "now"?)`, "pk-metal backup"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			code, _, stderr := runCLI(t, tc.args...)
			assert.Equal(t, 1, code, stderr)
			assert.Contains(t, stderr, "pk-metal: "+tc.want)
			assert.Contains(t, stderr, "run: "+tc.help+" --help")
		})
	}
}

// Each verb that drives a machine or a cluster refuses a missing argument,
// says what is missing, and names the help that shows the rest.
func TestVerbsNameWhatIsMissing(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"boot"}, "--config, --node and one BMC URL are required"},
		{[]string{"boot", "--config=c.yaml", "--node=n"}, "--config, --node and one BMC URL are required"},
		{[]string{"bootstrap"}, "--dir and --secrets are required"},
		{[]string{"bootstrap", "--dir=d", "--secrets=s", "--endpoint=192.0.2.1"}, "--endpoint needs --node"},
		{[]string{"render"}, "--dir and --secrets are required"},
		{[]string{"render", "--dir=d", "--secrets=s", "extra"}, "render takes no other arguments"},
		{[]string{"render", "--dir=d", "--secrets=s", "--credentials-ttl=721h"}, "--credentials-ttl must be more than 0 and at most 720h"},
		{[]string{"render", "--dir=d", "--secrets=s", "--credentials-ttl=0s"}, "--credentials-ttl must be more than 0 and at most 720h"},
		{[]string{"relay", "extra"}, "relay takes no arguments"},
		{[]string{"scale", "lab", "--workers", "1"}, "give one cluster, --control-planes and --workers"},
		// An argument reaches the verb as it is: with its space, and empty.
		{[]string{"render", "--dir=d", "--secrets=s", ""}, "render takes no other arguments"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			code, _, stderr := runCLI(t, tc.args...)
			assert.Equal(t, 1, code, stderr)
			assert.Contains(t, stderr, tc.want)
			assert.Contains(t, stderr, "run: pk-metal "+tc.args[0]+" --help")
		})
	}
}

// The help of a command with subcommands lists them, also without a
// subcommand, and help <verb> <subcommand> shows the flags of the
// subcommand.
func TestHelpOfSubcommands(t *testing.T) {
	code, stdout, _ := runCLI(t, "upgrade", "-h")
	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "\n  talos ")
	assert.Contains(t, stdout, "\n  kubernetes ")
	code, stdout, _ = runCLI(t, "backup")
	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "\n  decrypt ")
	code, stdout, _ = runCLI(t, "help", "backup", "get")
	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "--to-file", "the flags of backup get, not of backup")
}

// The flags block names the value of a flag with one word, and shows no
// default that a required flag does not have.
func TestHelpOfFlags(t *testing.T) {
	_, stdout, _ := runCLI(t, "render", "-h")
	assert.Contains(t, stdout, "\n      --secrets file ")
	_, stdout, _ = runCLI(t, "scale", "-h")
	assert.NotContains(t, stdout, "(default -1)")
}
