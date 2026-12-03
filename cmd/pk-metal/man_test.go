package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GSI-HPC/go-clikit/cobratree/cobratreetest"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// manPages runs pk-metal __man into a new folder and returns the folder and
// the root of the tree that ran.
func manPages(t *testing.T) (string, *cobra.Command) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "man1")
	root := newRoot(noCluster)
	_, _, err := cobratreetest.Run(t, root, "__man", dir)
	require.NoError(t, err)
	return dir, root
}

// Each command that help lists has a page, and no hidden command has one:
// Debian Policy asks for a page for each program, and the packages install
// what this command writes.
func TestManPageForEachCommand(t *testing.T) {
	dir, root := manPages(t)
	var want []string
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c != root && (!c.IsAvailableCommand() || c.IsAdditionalHelpTopicCommand()) {
			return
		}
		want = append(want, strings.ReplaceAll(c.CommandPath(), " ", "-")+".1")
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	slices.Sort(want)
	assert.Equal(t, want, got)
	for _, name := range []string{"pk-metal.1", "pk-metal-status.1", "pk-metal-backup-get.1", "pk-metal-completion-bash.1"} {
		assert.Contains(t, got, name)
	}
	for _, hidden := range []string{"pk-metal-__docs.1", "pk-metal-__man.1", "pk-metal-__complete.1"} {
		assert.NotContains(t, got, hidden)
	}
}

// A page names the program and its version, and has the flags of its
// command.
func TestManPageContent(t *testing.T) {
	old := version
	version = "v9.8.7"
	t.Cleanup(func() { version = old })
	dir, _ := manPages(t)
	page, err := os.ReadFile(filepath.Join(dir, "pk-metal-status.1"))
	require.NoError(t, err)
	text := string(page)
	assert.Contains(t, text, `.TH "PK-METAL-STATUS" "1"`)
	assert.Contains(t, text, `"pk-metal v9.8.7" "pk-metal manual"`)
	assert.Contains(t, text, "kubeconfig", "the global flags are on each page")
	assert.NotContains(t, text, "Auto generated", "a page has no date of the build")
}

// The same commit gives the same pages: the release build sets
// SOURCE_DATE_EPOCH to the time of the commit.
func TestManPagesAreReproducible(t *testing.T) {
	t.Setenv("SOURCE_DATE_EPOCH", "1767225600") // 1 January 2026
	first, _ := manPages(t)
	second, _ := manPages(t)
	entries, err := os.ReadDir(first)
	require.NoError(t, err)
	for _, e := range entries {
		a, err := os.ReadFile(filepath.Join(first, e.Name()))
		require.NoError(t, err)
		b, err := os.ReadFile(filepath.Join(second, e.Name()))
		require.NoError(t, err)
		require.Equal(t, string(a), string(b), e.Name())
		assert.Contains(t, string(a), `"Jan 2026"`, e.Name())
	}
}

// A placeholder such as <operation> stays in the page. Markdown read it as
// an HTML tag and dropped it, and a usage had a backslash two times.
func TestManPageKeepsPlaceholders(t *testing.T) {
	dir, _ := manPages(t)
	page, err := os.ReadFile(filepath.Join(dir, "pk-metal-approve.1"))
	require.NoError(t, err)
	assert.Contains(t, string(page), `<operation> | <namespace>/<operation>`)
	root, err := os.ReadFile(filepath.Join(dir, "pk-metal.1"))
	require.NoError(t, err)
	assert.Contains(t, string(root), `as "pk-metal: <message>"`)
	assert.Contains(t, string(root), `$KUBECONFIG, then ~/.kube/config`)
	assert.NotContains(t, string(root), `\\<`)
}
