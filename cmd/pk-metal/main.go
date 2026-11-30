// pk-metal is the operator's terminal twin: the day-0 executor and the typed
// command line for the BMC and the cluster. The verbs are listed in cli.go's command table.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/GSI-HPC/go-clikit/termtext"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/dennisklein/platform-kit/metal/internal/asset"
	"github.com/dennisklein/platform-kit/metal/internal/bmc"
	gofishclient "github.com/dennisklein/platform-kit/metal/internal/bmc/gofish"
	"github.com/dennisklein/platform-kit/metal/internal/bmc/sim"
	"github.com/dennisklein/platform-kit/metal/internal/boot"
	"github.com/dennisklein/platform-kit/metal/internal/inventory"
)

// Stamped at build time with -ldflags "-X main.version=<tag>", by `mise run build`
// and by the image build.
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

func simCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sim",
		Short:   "run simulated BMCs: serve one, or a fleet with a VM behind each",
		GroupID: groupReads,
	}
	serve := &cobra.Command{Use: "serve [flags]", Short: "serve one simulated BMC (Redfish) for tests and demos", Args: cobra.NoArgs}
	fs := serve.Flags()
	fixture := fs.String("fixture", "generic",
		"embedded fixture name ("+strings.Join(sim.Fixtures(), ", ")+") or a path to a fixture YAML")
	listen := fs.String("listen", "127.0.0.1:8000", "listen address")
	serveTLS := fs.Bool("tls", false, "serve HTTPS with an ephemeral self-signed certificate (what spec.address requires)")
	verbose := fs.Bool("verbose", false, "log every request (default: only state-changing ones)")
	serve.RunE = func(*cobra.Command, []string) error {
		f, err := sim.LoadFixture(*fixture)
		if err != nil {
			die(err)
		}
		st := sim.NewState(f)
		// Bind BEFORE logging, so the "serving" line means the listener is really up.
		ln, err := simListen(*listen, st, *serveTLS)
		if err != nil {
			die(err)
		}
		scheme := "http"
		if *serveTLS {
			scheme = "https"
		}
		account := "no accounts, open"
		if len(f.Accounts) > 0 {
			// A fixture value, not a secret: the factory account is how anybody
			// gets in at all.
			account = "account " + f.Accounts[0].Username + " / " + f.Accounts[0].Password
		}
		log.Printf("sim: serving %s (%s) on %s://%s/redfish/v1 (%s)", f.Name, f.Vendor, scheme, ln.Addr(), account)
		return http.Serve(ln, logRequests(sim.NewServer(st), "sim", *verbose))
	}
	cmd.AddCommand(serve, simFleetCmd())
	return cmd
}

// simListen binds addr. With serveTLS the listener presents the certificate
// of st, which starts as a new self-signed one. So the Certificate resources
// show it, and a replaced identity reaches the wire, as in the fleet.
func simListen(addr string, st *sim.State, serveTLS bool) (net.Listener, error) {
	if !serveTLS {
		return net.Listen("tcp", addr)
	}
	cert, err := asset.EphemeralCert()
	if err != nil {
		return nil, err
	}
	st.SetServedCertificate(cert)
	return tls.Listen("tcp", addr, &tls.Config{GetCertificate: st.TLSCertificate, MinVersion: tls.VersionTLS12})
}

// logRequests is the sim's console: state-changing requests — power, media, boot,
// the events a demo or a debugging session watches for — always log, with their
// (tiny, Redfish-action) JSON bodies; read-only poll traffic only with verbose.
// A body that is not JSON — a firmware image, a certificate upload — is not
// read here at all, and what is logged has its secrets blanked.
func logRequests(next http.Handler, prefix string, verbose bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		if r.Method != http.MethodGet && r.Body != nil &&
			strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			body = loggable(b)
		}
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.Method == http.MethodGet && !verbose {
			return
		}
		line := fmt.Sprintf("%s: %s %s -> %d", prefix, r.Method, r.URL.Path, rec.code)
		if body != "" {
			line += " " + body
		}
		log.Print(line)
	})
}

// Secrets a Redfish request body can carry: a Password property (session
// login, account PATCH, media credentials) and userinfo in an image URL.
var (
	passwordValue = regexp.MustCompile(`("Password"\s*:\s*)"(?:[^"\\]|\\.)*"`)
	urlUserinfo   = regexp.MustCompile(`://[^/@\s"]+@`)
)

// loggable renders a request body for the console: secrets blanked, one line,
// cut to a readable length.
func loggable(body []byte) string {
	s := strings.Join(strings.Fields(string(body)), " ")
	s = passwordValue.ReplaceAllString(s, `${1}"***"`)
	s = urlUserinfo.ReplaceAllString(s, "://***@")
	if len(s) > 512 {
		s = s[:512] + "…"
	}
	return s
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}
