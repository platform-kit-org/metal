// pk-metal is the operator's terminal twin: the day-0 executor and the typed
// command line for the BMC and the cluster. The verbs are listed in cli.go's command table.
package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"time"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/GSI-HPC/go-clikit/termtext"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/platform-kit-org/kit/bmc"
	gofishclient "github.com/platform-kit-org/metal/internal/bmc/gofish"
	"github.com/platform-kit-org/metal/internal/boot"
	"github.com/platform-kit-org/metal/internal/inventory"
)

// Stamped at build time with -ldflags "-X main.version=<tag>": by the release
// build (.goreleaser.yaml) and the image of a release with the tag of the
// release, for example v0.1.0, and by `mise run build` and `mise run image`
// with the commit.
var version = "dev"

// A log line can hold text from a BMC, a cluster or a relay peer: a media
// id, a system id, an error. The log escapes each line, so that no such text
// acts on the terminal.
func init() { log.SetOutput(termtext.NewEscapeWriter(os.Stderr)) }

// bmcFlags are the shared endpoint, auth and trust flags of the verbs that
// talk to a BMC. The password comes ONLY from PK_METAL_BMC_PASSWORD (never
// argv, which other users of the machine can read).
type bmcFlags struct {
	user     *string
	insecure *bool
	caFile   *string
}

func connectFlags(fs *pflag.FlagSet) bmcFlags {
	return bmcFlags{
		user:     fs.String("user", "admin", "BMC username (password via PK_METAL_BMC_PASSWORD)"),
		insecure: fs.Bool("insecure", false, "skip TLS verification of the BMC (prefer --bmc-ca)"),
		caFile:   fs.String("bmc-ca", "", "PEM file with the CA certificates that the BMC's TLS certificate must chain to"),
	}
}

// insecureWarning is printed whenever --insecure is in use.
const insecureWarning = "warning: --insecure turns off the check of the BMC's TLS certificate. " +
	"Anyone on the network path can read the BMC password. Give --bmc-ca <file> instead."

// config builds the client configuration. It reads the CA file of
// --bmc-ca, and it writes insecureWarning to warn when --insecure is set.
func (f bmcFlags) config(endpoint, password string, readOnly bool, warn io.Writer) (gofishclient.Config, error) {
	cfg := gofishclient.Config{
		Endpoint: endpoint,
		Username: *f.user,
		Password: password,
		Insecure: *f.insecure,
		ReadOnly: readOnly,
	}
	if *f.caFile != "" {
		if *f.insecure {
			return cfg, errors.New("give --bmc-ca or --insecure, not both")
		}
		pem, err := os.ReadFile(*f.caFile)
		if err != nil {
			return cfg, fmt.Errorf("--bmc-ca: %w", err)
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return cfg, fmt.Errorf("--bmc-ca: %s holds no PEM certificate", *f.caFile)
		}
	}
	// The BMC would count a login with an empty password as a failure.
	if *f.user != "" && password == "" {
		return cfg, fmt.Errorf("PK_METAL_BMC_PASSWORD is empty: set it to the password of BMC user %s "+
			"(read -rs PK_METAL_BMC_PASSWORD && export PK_METAL_BMC_PASSWORD), "+
			`or give --user "" for a BMC without accounts`, *f.user)
	}
	if *f.insecure {
		fmt.Fprintln(warn, insecureWarning)
	}
	return cfg, nil
}

// mustConnect opens the BMC session. ctx ends every request of the session
// when it is cancelled (Ctrl-C); each request is also bounded on its own.
// dial, when set, opens the connections to the BMC (boot --relay).
func mustConnect(ctx context.Context, endpoint string, f bmcFlags, readOnly bool,
	dial func(ctx context.Context, network, addr string) (net.Conn, error),
) bmc.Client {
	cfg, err := f.config(endpoint, os.Getenv("PK_METAL_BMC_PASSWORD"), readOnly, os.Stderr)
	if err != nil {
		die(err)
	}
	cfg.Dial = dial
	c, err := gofishclient.Connect(ctx, cfg)
	if err != nil {
		die(err)
	}
	return c
}

func inventoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "inventory [flags] <bmc-url>",
		Short:   "read the hardware inventory of a BMC and print it as YAML",
		GroupID: groupReads,
	}
	fs := cmd.Flags()
	address := fs.String("address", "", "address label for the fact file (default: endpoint host)")
	system := fs.String("system", "", "system id to describe (default: the BMC's only system)")
	bf := connectFlags(fs)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return cobratree.Usagef("give exactly one BMC URL, for example https://10.0.0.5")
		}
		endpoint := args[0]
		if *address == "" {
			*address = endpointHost(endpoint)
		}

		ctx, stop := signalContext()
		defer stop()
		c := mustConnect(ctx, endpoint, bf, true, nil) // inventory is read-only by construction
		defer c.Close()
		facts, err := inventory.Gather(ctx, c)
		if err != nil {
			die(err)
		}
		if facts, err = facts.Pick(*system); err != nil {
			die(err)
		}
		inventory.Write(os.Stdout, *address, time.Now(), facts)
		return nil
	}
	return cmd
}

func checkCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "check [flags] <bmc-url>",
		Short:   "test that a BMC answers; list its virtual media and systems",
		GroupID: groupReads,
	}
	fs := cmd.Flags()
	bf := connectFlags(fs)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return cobratree.Usagef("give exactly one BMC URL, for example https://10.0.0.5")
		}
		ctx, stop := signalContext()
		defer stop()
		c := mustConnect(ctx, args[0], bf, true, nil) // check is read-only by construction
		why, err := check(ctx, c, os.Stdout)
		_ = c.Close() // ends the session before an exit, which runs no defers
		if err != nil {
			dief("check failed: %v", err)
		}
		if why != "" {
			dief("not installable: %s", why)
		}
		fmt.Println("check:    OK (read-only)")
		return nil
	}
	return cmd
}

// check reads a BMC and writes the facts that an install of the operator
// depends on: the manager, the dialect of each media slot, the slots that an
// install takes (bmc.MediaSlots, the rule of the operator) and the boot target
// of each system (boot.PickTarget). why is not empty when no install can work.
// The BMC chooses each of these strings, so each is escaped.
func check(ctx context.Context, c bmc.Client, w io.Writer) (why string, err error) {
	esc := termtext.Escape
	m, err := c.Manager(ctx)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(w, "manager:  %s fw %s\n", esc(orDash(m.Vendor)), esc(orDash(m.FirmwareVersion)))
	media, err := c.Media(ctx)
	if err != nil {
		return "", err
	}
	for _, vm := range media {
		fmt.Fprintf(w, "media:    %-14s dialect=%s\n", esc(vm.ID), vm.Dialect)
	}
	insertable, bootSlot, configSlot := bmc.MediaSlots(media)
	fmt.Fprintf(w, "slots:    boot=%s config=%s\n", esc(orDash(bootSlot)), esc(orDash(configSlot)))
	systems, err := c.Systems(ctx)
	if err != nil {
		return "", err
	}
	bootable := false
	for _, s := range systems {
		target, err := boot.PickTarget(s.BootTargets)
		bootable = bootable || err == nil
		fmt.Fprintf(w, "system:   %s serial=%s power=%s boot=%s\n", esc(s.ID), esc(orDash(s.SerialNumber)),
			esc(string(s.PowerState)), esc(orDash(target)))
	}
	switch {
	case len(insertable) == 0:
		return "no slot can mount an image", nil
	case !bootable:
		return "no system offers Cd or UsbCd as a boot target", nil
	}
	return "", nil
}

func endpointHost(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return endpoint
	}
	return u.Hostname()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
