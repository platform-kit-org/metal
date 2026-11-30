package main

import (
	"fmt"
	"os"
	"slices"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/spf13/cobra"

	"github.com/platform-kit-org/lab/machine/qemu"
	"github.com/platform-kit-org/lab/sim"
	"github.com/platform-kit-org/lab/spec"
	"github.com/platform-kit-org/metal/internal/lab"
)

// renderCmd renders the lab of metal from its one lab file into a directory:
// the lab file and the probe file for pk-lab, the manifests, the ledger of the
// operator and lab.env for the lab script, which runs it on each lab:up and
// lab:doctor.
func renderCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "render --spec <lab.yaml> --out <dir>",
		Short: "write the files of the lab from the lab file",
		Long: "The files are the lab file and the probe file for pk-lab, the manifests, the ledger and\n" +
			"lab.env. pk-lab render writes the fleet file, the tap list and the inventory from the\n" +
			"lab file for pk-lab.",
		Args: cobra.NoArgs,
	}
	fs := cmd.Flags()
	specPath := fs.String("spec", "", "the lab file (lab.yaml)")
	out := fs.String("out", "", "directory to write the rendered files into")
	nodes := fs.String("nodes", "", "override the size of the lab file: <control planes>cp+<workers>w, for example 3cp+2w")
	workload := fs.String("workload", "", "add or size the second cluster of the pivot round: <control planes>cp+<workers>w")
	accel := fs.String("accel", "", "override the accel of the lab file: kvm or tcg")
	source := fs.String("source", "", "how the generated headers name the lab file (default: the value of --spec)")
	kindConfig := fs.String("kind-config", "", "the kind cluster definition of the operator, as an absolute path (default: a lab without a kind cluster)")
	_ = cmd.MarkFlagDirname("out")
	_ = cmd.RegisterFlagCompletionFunc("accel", cobra.FixedCompletions([]string{"kvm", "tcg"}, cobra.ShellCompDirectiveNoFileComp))
	cmd.RunE = func(*cobra.Command, []string) error {
		if *specPath == "" || *out == "" {
			return cobratree.Usagef("--spec and --out are required")
		}
		if *source == "" {
			*source = *specPath
		}
		return render(*specPath, *out, *nodes, *workload, *accel, *source, *kindConfig)
	}
	return cmd
}

func render(specPath, out, nodes, workload, accel, source, kindConfig string) error {
	s, err := lab.Load(specPath)
	if err != nil {
		return err
	}
	s.KindConfig = kindConfig
	if nodes != "" {
		if err := s.Resize(nodes); err != nil {
			return fmt.Errorf("PK_LAB_NODES: %w", err)
		}
	}
	if workload != "" {
		if err := s.SetWorkload(workload); err != nil {
			return fmt.Errorf("PK_LAB_WORKLOAD: %w", err)
		}
	}
	if accel != "" {
		s.Accel = accel
		if err := s.Validate(); err != nil {
			return fmt.Errorf("PK_LAB_ACCEL: %w", err)
		}
	}
	// The machines' architecture and accelerator: what the spec says, else
	// the workstation's own architecture, with KVM where it is usable.
	if err := s.Resolve(spec.Host{Arch: qemu.HostArch(), KVM: kvmUsable()}); err != nil {
		return fmt.Errorf("%s: %w", specPath, err)
	}
	// A personality that names no fixture would only fail once the fleet
	// starts, after the network and the kind cluster are up.
	known := sim.Fixtures()
	for _, n := range s.Plan() {
		if !slices.Contains(known, n.Personality) {
			return fmt.Errorf("%s: %s: personality %q is not one of %v", specPath, n.Name, n.Personality, known)
		}
	}
	files, err := lab.Render(s, source)
	if err != nil {
		return err
	}
	if files[lab.FileProbes], err = lab.RenderProbes(s, source); err != nil {
		return fmt.Errorf("%s: %w", specPath, err)
	}
	return spec.Write(out, files)
}

// kvmUsable tells that this user can open /dev/kvm for reading and writing,
// which is what QEMU needs for -accel kvm.
func kvmUsable() bool {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}
