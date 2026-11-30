package lab

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-kit-org/lab/reach"
)

const reachSpec = `
cluster: { name: lab, talosVersion: v1.14.6, kubernetesVersion: v1.36.2, vip: 10.77.0.10 }
controlPlanes: 1
workers: 0
controlPlane: { memoryMiB: 4096, cpus: 2 }
worker: { memoryMiB: 2048, cpus: 2 }
`

func probesOf(t *testing.T, raw string) []reach.Probe {
	t.Helper()
	s, err := Parse([]byte(raw))
	require.NoError(t, err)
	probes, err := s.Probes()
	require.NoError(t, err)
	return probes
}

func targets(probes []reach.Probe, who string) []string {
	var out []string
	for _, p := range probes {
		if p.Who == who {
			out = append(out, p.String())
		}
	}
	return out
}

// Without patches, the machines use Talos' own defaults.
func TestProbesTalosDefaults(t *testing.T) {
	probes := probesOf(t, reachSpec)
	assert.Equal(t, []string{
		"dns 1.1.1.1:53", "dns 8.8.8.8:53", "ntp time.cloudflare.com:123",
		"https://factory.talos.dev/v2/", "https://ghcr.io/v2/", "https://registry.k8s.io/v2/",
		"tls pkg-containers.githubusercontent.com:443", "tls discovery.talos.dev:443",
	}, targets(probes, reach.FromMachines))
	assert.Contains(t, targets(probes, reach.FromWorkstation), "https://factory.talos.dev/")
	for _, p := range probes {
		assert.Equal(t, p.Kind == reach.ProbeNTP || strings.HasPrefix(p.Target, "discovery."), p.Optional, p.String())
	}
}

// The machines' DNS and NTP servers, the discovery service and the registry
// mirrors come from the patches; the last patch wins.
func TestProbesFollowThePatches(t *testing.T) {
	probes := probesOf(t, reachSpec+`
patches:
  - inline: |
      apiVersion: v1alpha1
      kind: ResolverConfig
      nameservers:
        - address: 1.1.1.1
  - inline: |
      apiVersion: v1alpha1
      kind: ResolverConfig
      nameservers:
        - address: 192.0.2.53
      ---
      apiVersion: v1alpha1
      kind: TimeSyncConfig
      ntp:
        servers: [ntp.example.org]
      ---
      apiVersion: v1alpha1
      kind: DiscoveryServiceConfig
      name: default
      endpoint: https://discovery.example.org:3000/
      ---
      apiVersion: v1alpha1
      kind: RegistryMirrorConfig
      name: ghcr.io
      endpoints:
        - url: https://mirror.example.org/v2/ghcr.io
          overridePath: true
`)
	assert.Equal(t, []string{
		"dns 192.0.2.53:53", "ntp ntp.example.org:123",
		"https://factory.talos.dev/v2/", "https://mirror.example.org/v2/ghcr.io", "https://registry.k8s.io/v2/",
		"tls discovery.example.org:3000",
	}, targets(probes, reach.FromMachines))
}

// Machines with a proxy reach the registries and the discovery service
// through it.
func TestProbesMachineProxy(t *testing.T) {
	probes := probesOf(t, reachSpec+`
patches:
  - inline: |
      apiVersion: v1alpha1
      kind: EnvironmentConfig
      variables:
        https_proxy: http://proxy.example.org:3128
`)
	for _, p := range probes {
		web := p.Kind == reach.ProbeHTTPS || p.Kind == reach.ProbeTLS
		if p.Who == reach.FromMachines && web {
			assert.Equal(t, "http://proxy.example.org:3128", p.Proxy, p.String())
			assert.True(t, strings.HasSuffix(p.String(), " via proxy"), p.String())
		} else {
			assert.Empty(t, p.Proxy, p.String())
		}
	}
}

// A machine without time sync asks no NTP server.
func TestProbesTimeSyncOff(t *testing.T) {
	probes := probesOf(t, reachSpec+`
patches:
  - inline: |
      apiVersion: v1alpha1
      kind: TimeSyncConfig
      enabled: false
`)
	for _, p := range probes {
		assert.NotEqual(t, reach.ProbeNTP, p.Kind, p.String())
	}
}

// The lab's own spec renders its probes: its ResolverConfig and
// TimeSyncConfig patches decode.
func TestProbesOfTheLabSpec(t *testing.T) {
	s, err := Load("../../lab/lab.yaml")
	require.NoError(t, err)
	probes, err := s.Probes()
	require.NoError(t, err)
	assert.Contains(t, targets(probes, reach.FromMachines), "dns 1.1.1.1:53")
	assert.Contains(t, targets(probes, reach.FromMachines), "ntp time.cloudflare.com:123")
}

// Each probe says what to do when its endpoint does not answer, and a DNS
// probe asks for the name of the image factory.
func TestProbesHaveAFix(t *testing.T) {
	fixes := map[string]string{}
	for _, p := range probesOf(t, reachSpec) {
		require.NotEmpty(t, p.Fix, p.String())
		fixes[p.String()] = p.Fix
		if p.Kind == reach.ProbeDNS {
			assert.Equal(t, ProbeName, p.Name, p.String())
		}
	}
	assert.Contains(t, fixes["https://factory.talos.dev/"], "the workstation needs these endpoints")
	assert.Contains(t, fixes["dns 1.1.1.1:53"], "give the machines DNS servers")
	assert.Contains(t, fixes["ntp time.cloudflare.com:123"], "give the machines an NTP server")
	assert.Contains(t, fixes["tls discovery.talos.dev:443"], "discovery service")
	assert.Contains(t, fixes["https://ghcr.io/v2/"], "registry mirror")
}
