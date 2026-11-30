package main

import (
	"context"
	"errors"
	"log"
	"net"
	"os"
	"time"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/spf13/cobra"

	"github.com/dennisklein/platform-kit/metal/internal/boot"
	"github.com/dennisklein/platform-kit/metal/internal/relay"
)

// bootCmd climbs the media ladder against one BMC — the CLI's first write verb.
// The config comes from a rendered file (the render verb's output); the asset
// server lives inside this process for the grant's lifetime, either on its own
// BMC-reachable listener or through a relay front.
func bootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "boot --config <rendered.yaml> --node <name> (--listen addr | --relay addr) [flags] <bmc-url>",
		Short:   "mount a config ISO through a BMC and REBOOT the machine into it",
		GroupID: groupChanges,
		Long: `boot works without the operator, for the first machines of a site (day 0).
It packs a rendered machine config (from pk-metal render) into an ISO, serves
it over HTTPS under a one-time user and password, mounts it as virtual media
through the BMC, sets the next boot to that medium, and powers the machine on.

If the machine is already on, boot REBOOTS it with a hard reset: whatever runs
there is killed without a clean shutdown. boot prints its steps first and then
refuses unless you give --yes. With --no-power it only mounts the medium and
sets the next boot; you restart the machine yourself (for example from the
BMC web console) and boot waits until the image has been read.

boot mounts the config only, not the installer. A blank machine must boot
a Talos installer from a second virtual media slot: the factory ISO of your
Talos version with the kernel argument talos.config=metal-iso, which makes
the installer read the config from boot's medium. Mount the installer
yourself on the CD slot (for example from the BMC web console); boot takes
the next slot. A BMC with one slot cannot hold both media: install such a
machine with the operator, which builds an installer with the config in it.

The BMC must reach the address boot serves on: give --listen with an address
on the BMC network, or --relay to serve through pk-metal relay on a host that
the BMCs can reach. With --relay, boot needs the relay's secret, from
$PK_METAL_RELAY_SECRET or --relay-secret-file. The BMC password comes from
$PK_METAL_BMC_PASSWORD only.`,
		Example: `  PK_METAL_BMC_PASSWORD=... pk-metal boot --config clusterconfig/node-1.yaml \
      --node node-1 --listen 10.0.0.2:8443 https://10.0.0.11`,
	}
	fs := cmd.Flags()
	configPath := fs.String("config", "", "rendered machine config file (required)")
	node := fs.String("node", "", "node name; names the served .iso (required)")
	mediaID := fs.String("media", "", "virtual media slot id (default: the slot after the boot slot, where the operator puts the config)")
	system := fs.String("system", "", "system id (default: the BMC's only system)")
	ttl := fs.Duration("ttl", 10*time.Minute, "how long the image is served, and so how long boot waits for the machine to read it")
	listen := fs.String("listen", "", "address to serve the image on; the BMC must reach it (not with --relay)")
	relayAddr := fs.String("relay", "", "address of a pk-metal relay to serve the image through (not with --listen)")
	relaySecretFile := fs.String("relay-secret-file", "", "file with the relay's shared secret (or set $"+relay.SecretEnv+")")
	hold := fs.Bool("hold", false, "keep serving and keep the medium mounted until interrupted (Ctrl-C)")
	yes := fs.Bool("yes", false, "allow a hard reset of a machine that is on")
	noPower := fs.Bool("no-power", false, "mount the medium and set the next boot only; you restart the machine")
	bf := connectFlags(fs)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 || *configPath == "" || *node == "" {
			return cobratree.Usagef("--config, --node and one BMC URL are required")
		}
		if (*listen == "") == (*relayAddr == "") {
			return cobratree.Usagef("give exactly one of --listen or --relay")
		}
		if *relaySecretFile != "" && *relayAddr == "" {
			return cobratree.Usagef("--relay-secret-file goes with --relay")
		}
		if *noPower && *yes {
			return cobratree.Usagef("--no-power does not touch power, so --yes has no meaning with it")
		}

		cfg, err := os.ReadFile(*configPath)
		if err != nil {
			die(err)
		}

		ctx, stop := signalContext()
		defer stop()

		var rc *relay.Client
		var dial func(ctx context.Context, network, addr string) (net.Conn, error)
		if *relayAddr != "" {
			// Read, never created here: boot must hold the secret the relay has.
			secret, err := relaySecret(*relaySecretFile, false)
			if err != nil {
				die(err)
			}
			if rc, err = relay.Dial(ctx, *relayAddr, secret); err != nil {
				die(err)
			}
			log.Printf("boot: registered at relay %s, front %s", *relayAddr, rc.FrontAddr())
			// The Redfish calls go through the relay too: this host may not
			// reach the BMC network.
			dial = func(ctx context.Context, _, addr string) (net.Conn, error) { return rc.DialOnward(ctx, addr) }
		}

		c := mustConnect(ctx, args[0], bf, false, dial) // the ladder mounts, overrides, powers
		defer c.Close()

		res, err := boot.Run(ctx, boot.Options{
			Client:       c,
			NodeName:     *node,
			Config:       cfg,
			MediaID:      *mediaID,
			SystemID:     *system,
			TTL:          *ttl,
			Listen:       *listen,
			Relay:        rc,
			Hold:         *hold,
			AllowRestart: *yes,
			NoPower:      *noPower,
			Logf:         log.Printf,
		})
		if errors.Is(err, boot.ErrMachineOn) {
			dief("%s", machineOnMessage)
		}
		if err != nil {
			dief("boot failed: %v", err)
		}
		if !res.ReadComplete {
			dief("the machine did not read the whole image (%d of %d bytes served before the time given by --ttl ran out)",
				res.ServedBytes, res.Size)
		}
		log.Printf("boot: OK, the machine read the %d byte image (%d bytes served)", res.Size, res.ServedBytes)
		return nil
	}
	return cmd
}

// machineOnMessage is the refusal when boot would reset a running machine.
const machineOnMessage = "the machine is on, and booting it means a hard reset that kills what runs there. " +
	"Nothing on the BMC was changed. Rerun with --yes to allow the reset, or with --no-power " +
	"to mount the medium only and restart the machine yourself"
