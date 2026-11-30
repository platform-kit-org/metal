// labrender is the Go part of the lab of metal: it renders the files of the
// scenario from the lab file. The lab script runs it, and gives the lab file
// that it writes for pk-lab to pk-lab.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/GSI-HPC/go-clikit/termtext"
	"github.com/spf13/cobra"
)

// newRoot builds the command tree. Cobra keeps the values of the flags from
// one Execute to the next, so a test builds a new tree for each command line.
func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:   "labrender",
		Short: "run the Go part of the lab of metal: render its files",
		Long: `exit status:
  0  success
  1  error; the message is on stderr, as "labrender: <message>"`,
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	// The help of a command starts with its line in the list of commands.
	root.SetHelpTemplate("{{.Short}}\n\n{{with .Long}}{{. | trimTrailingWhitespaces}}\n\n{{end}}" +
		"{{if or .Runnable .HasSubCommands}}{{.UsageString}}{{end}}")
	cobra.EnableCommandSorting = false
	root.AddCommand(renderCmd())
	cobratree.Strict(root)
	root.SetFlagErrorFunc(cobratree.FlagError)
	return root
}

func main() {
	os.Exit(run(newRoot(), os.Args[1:], os.Stderr))
}

// run executes one command line and returns its exit status. An error is
// written to stderr as "labrender: <message>", and a wrong command line also
// names the help of the command. The message is escaped: an error can hold
// text from a file.
func run(root *cobra.Command, args []string, stderr io.Writer) int {
	root.SetArgs(args)
	cmd, err := root.ExecuteC()
	if err == nil {
		return 0
	}
	fmt.Fprintf(stderr, "labrender: %s\n", termtext.EscapeLines(err.Error()))
	if cobratree.IsUsage(err) {
		fmt.Fprintf(stderr, "run: %s --help\n", cmd.CommandPath())
	}
	return 1
}
