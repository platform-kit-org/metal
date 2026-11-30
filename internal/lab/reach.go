package lab

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/constants"
	yaml "go.yaml.in/yaml/v4"

	"github.com/platform-kit-org/lab/reach"
)

// PublicFactory is the image factory that Sidero operates. The boot media and
// the installer images of the lab come from it.
const PublicFactory = "factory.talos.dev"

// ProbeName is the name a DNS probe resolves.
const ProbeName = PublicFactory

// Probes are the endpoints outside the workstation that the lab needs: what
// the workstation downloads, and what the Talos machines reach through its
// NAT. The machines' DNS and NTP servers, the discovery service and the
// registry mirrors come from the spec's patches, else from Talos' defaults;
// the registries are the ones the Talos and Kubernetes images come from.
func (s *Spec) Probes() ([]reach.Probe, error) {
	t, err := s.talosNetwork()
	if err != nil {
		return nil, err
	}
	workstation := func(kind, target, what string) reach.Probe {
		return reach.Probe{Kind: kind, Target: target, Who: reach.FromWorkstation, For: what}
	}
	machines := func(kind, target, what string, optional bool) reach.Probe {
		return reach.Probe{Kind: kind, Target: target, Who: reach.FromMachines, For: what, Optional: optional}
	}
	probes := []reach.Probe{
		workstation(reach.ProbeHTTPS, "https://"+PublicFactory+"/", "boot media, schematics"),
		workstation(reach.ProbeHTTPS, "https://registry-1.docker.io/v2/", "kind node, registry, image build"),
		workstation(reach.ProbeTLS, "production.cloudflare.docker.com:443", "Docker Hub image layers"),
		workstation(reach.ProbeHTTPS, "https://gcr.io/v2/", "base of the operator image"),
		workstation(reach.ProbeHTTPS, "https://proxy.golang.org/", "Go modules of the image build"),
	}
	for _, ns := range t.nameservers {
		p := machines(reach.ProbeDNS, net.JoinHostPort(ns, "53"), "every name the machines look up", false)
		p.Name = ProbeName
		probes = append(probes, p)
	}
	for _, ts := range t.timeServers {
		probes = append(probes, machines(reach.ProbeNTP, net.JoinHostPort(ts, "123"), "the clock (boot waits, then goes on)", true))
	}
	registries := []struct{ host, what string }{
		{PublicFactory, "installer image"},
		{imageHost(constants.KubeletImage), "kubelet, flannel"},
		{imageHost(constants.KubernetesAPIServerImage), "control plane, etcd, CoreDNS"},
	}
	for _, r := range registries {
		mirrors := t.mirrors[r.host]
		if len(mirrors) == 0 {
			probes = append(probes, machines(reach.ProbeHTTPS, "https://"+r.host+"/v2/", r.what, false))
			continue
		}
		for _, m := range mirrors {
			probes = append(probes, machines(reach.ProbeHTTPS, m, r.what+" (mirror of "+r.host+")", false))
		}
	}
	if len(t.mirrors[imageHost(constants.KubeletImage)]) == 0 {
		// ghcr.io sends its clients to this CDN for the image layers.
		probes = append(probes, machines(reach.ProbeTLS, "pkg-containers.githubusercontent.com:443", "ghcr.io image layers", false))
	}
	if t.discovery != "" {
		probes = append(probes, machines(reach.ProbeTLS, t.discovery, "cluster discovery (talosctl get members)", true))
	}
	for i := range probes {
		if probes[i].Who == reach.FromMachines && (probes[i].Kind == reach.ProbeHTTPS || probes[i].Kind == reach.ProbeTLS) {
			probes[i].Proxy = t.proxy
		}
		probes[i].Fix = fixFor(probes[i])
	}
	return probes, nil
}

// imageHost is the registry of an image reference.
func imageHost(ref string) string {
	host, _, _ := strings.Cut(ref, "/")
	return host
}

// talosNetwork is what the spec's patches say about the machines' way out.
type talosNetwork struct {
	nameservers []string
	timeServers []string
	discovery   string              // host:port; empty when it is off
	proxy       string              // https_proxy of an EnvironmentConfig
	mirrors     map[string][]string // registry host -> endpoint URLs
}

// talosNetwork reads the ResolverConfig, TimeSyncConfig,
// DiscoveryServiceConfig, RegistryMirrorConfig and EnvironmentConfig
// documents of the patches.
// A value no patch sets is Talos' default. The last patch wins, as when
// Talos merges them.
func (s *Spec) talosNetwork() (talosNetwork, error) {
	t := talosNetwork{mirrors: map[string][]string{}}
	discovery := constants.DefaultDiscoveryServiceEndpoint
	var nameservers, timeServers []string
	for i, p := range s.Patches {
		dec := yaml.NewDecoder(strings.NewReader(p.Inline))
		for {
			var doc struct {
				Kind        string `yaml:"kind"`
				Name        string `yaml:"name"`
				Nameservers []struct {
					Address string `yaml:"address"`
				} `yaml:"nameservers"`
				Enabled *bool `yaml:"enabled"`
				NTP     *struct {
					Servers []string `yaml:"servers"`
				} `yaml:"ntp"`
				Variables map[string]string `yaml:"variables"`
				Endpoint  string            `yaml:"endpoint"`
				Endpoints []struct {
					URL string `yaml:"url"`
				} `yaml:"endpoints"`
			}
			err := dec.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return t, fmt.Errorf("patches[%d]: %w", i, err)
			}
			switch doc.Kind {
			case "ResolverConfig":
				nameservers = nameservers[:0]
				for _, ns := range doc.Nameservers {
					nameservers = append(nameservers, ns.Address)
				}
			case "TimeSyncConfig":
				switch {
				case doc.Enabled != nil && !*doc.Enabled:
					timeServers = []string{}
				case doc.NTP != nil && len(doc.NTP.Servers) > 0:
					timeServers = doc.NTP.Servers
				}
			case "DiscoveryServiceConfig":
				if doc.Endpoint != "" {
					discovery = doc.Endpoint
				}
			case "EnvironmentConfig":
				for _, k := range []string{"https_proxy", "HTTPS_PROXY"} {
					if v, ok := doc.Variables[k]; ok {
						t.proxy = v
					}
				}
			case "RegistryMirrorConfig":
				var urls []string
				for _, e := range doc.Endpoints {
					urls = append(urls, e.URL)
				}
				t.mirrors[doc.Name] = urls
			}
		}
	}
	t.nameservers = nameservers
	if len(nameservers) == 0 {
		t.nameservers = []string{constants.DefaultPrimaryResolver, constants.DefaultSecondaryResolver}
	}
	t.timeServers = timeServers
	if timeServers == nil {
		t.timeServers = []string{constants.DefaultNTPServer}
	}
	u, err := url.Parse(discovery)
	if err != nil || u.Host == "" {
		return t, fmt.Errorf("DiscoveryServiceConfig: endpoint %q is not a URL", discovery)
	}
	t.discovery = u.Host
	if u.Port() == "" {
		t.discovery = net.JoinHostPort(u.Hostname(), "443")
	}
	return t, nil
}

// fixFor says what to do about a probe that got no answer.
func fixFor(p reach.Probe) string {
	switch {
	case p.Who == reach.FromWorkstation:
		return "the workstation needs these endpoints. Behind a proxy, set HTTPS_PROXY and NO_PROXY (https://lab.platform-kit.org/reference/network/#behind-a-proxy); without internet, see https://metal.platform-kit.org/operate/day-1/air-gapped-site/"
	case p.Kind == reach.ProbeDNS:
		return "give the machines DNS servers that this network allows, for example the one in /etc/resolv.conf: change the ResolverConfig patch in lab.yaml"
	case p.Kind == reach.ProbeNTP:
		return "give the machines an NTP server that this network allows: add a TimeSyncConfig patch with ntp.servers to lab.yaml. Without one, each boot waits bootTimeout (2m) for the clock, then continues"
	case p.Optional:
		return "Talos finds the other members of its cluster through the discovery service; Kubernetes and etcd work without it. Point a DiscoveryServiceConfig patch in lab.yaml at a service that this network allows, or accept the warning"
	}
	return "the machines pull their images straight through this workstation's NAT, without its proxy. Use a network that allows these registries, a registry mirror (a RegistryMirrorConfig patch in lab.yaml), or give the machines a proxy (https://lab.platform-kit.org/reference/network/#behind-a-proxy)"
}
