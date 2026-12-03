# metal

[![ci](https://github.com/platform-kit-org/metal/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/platform-kit-org/metal/actions/workflows/ci.yml)

pk-metal is a Kubernetes operator that installs Talos Linux on bare-metal
servers through their BMCs (Redfish and virtual media). You write what must be
true. The operator proposes each change to a machine, and a person approves it.

Documentation: **https://metal.platform-kit.org/**

Coming from Metal3, Tinkerbell or Omni? Read
[Compared with other tools](https://metal.platform-kit.org/start/compared-with/).

## Status

pk-metal is experimental.

- The API groups (`metal.platform-kit.org`, `os.platform-kit.org`) are `v1alpha1`. They can change
  without a migration path.
- Each release has the `pk-metal` program for Linux (x86-64 and ARM64), the
  operator image `ghcr.io/platform-kit-org/pk-metal`, and the evidence of the
  build. See [Releases](https://metal.platform-kit.org/project/releases/).
  Before the first release, you build both from this repository.
- The automated tests use simulated BMCs, Talos containers and QEMU machines.
  They do not prove that a given server model works.
- The code is under the Apache License 2.0. See [LICENSE](LICENSE).

The [project status page](https://metal.platform-kit.org/project/status/)
has the details.

## What it does

- **Day 1:** checks a BMC, enrolls the machine, boots the Talos installer from
  virtual media, installs Talos, and forms a cluster. It does not use PXE,
  TFTP or DHCP.
- **Day 2:** reboots, machine-configuration rollouts, Talos and Kubernetes
  upgrades, adding, removing and replacing nodes, etcd backup and restore, and
  BMC credential rotation.
- **Every change to a machine is a HostOperation.** A person reads the plan
  and approves it with `pk-metal approve`.

## Install

- The program `pk-metal`: install the package from
  [platform-kit.org/install](https://platform-kit.org/install/), or the archive
  of a [release](https://github.com/platform-kit-org/metal/releases). See
  [Get pk-metal](https://metal.platform-kit.org/project/releases/#get-pk-metal).
- The operator: [Install the operator](https://metal.platform-kit.org/operate/day-1/install-operator/).

## Try it

The virtual lab builds a three-node cluster on one workstation. It needs Linux
with KVM, Docker Engine (not Docker Desktop, podman or rootless Docker), QEMU
with OVMF, `sudo`, and about 12 GiB of free memory. All other tools come from
[mise](https://mise.jdx.dev/). The machines and their simulated BMCs come from
the lab tool of the repository [lab](https://github.com/platform-kit-org/lab).

```sh
git clone https://github.com/platform-kit-org/metal && cd metal
mise trust && mise install
mise run lab:doctor    # check the prerequisites; changes nothing
mise run lab:up        # start the virtual lab
mise run lab:top       # read the plan of each install (a) and approve it (y)
```

- Lab walkthrough: [Your first cluster in the lab](https://metal.platform-kit.org/learn/lab-first-cluster/)
- One real server: [First real server](https://metal.platform-kit.org/learn/first-real-server/)
- Your own cluster: [Install the operator](https://metal.platform-kit.org/operate/day-1/install-operator/)

## Repository

| Path | Contents |
| --- | --- |
| `api/`, `cmd/`, `internal/`, `config/` | The operator, its API, the `pk-metal` command and the manifests. `config/lab` is the operator as the virtual lab runs it. |
| `lab/` | The virtual lab of the operator: the lab spec, the kind cluster and the script of the lab tasks. The machines and their simulated BMCs come from the lab tool `pk-lab` of the repository [lab](https://github.com/platform-kit-org/lab). |
| `spec/`, `test/`, `hack/` | The TLA+ specifications, the end-to-end tests and the build scripts |
| `docs/` | The documentation site (Astro, Starlight and the docs system of [kit](https://github.com/platform-kit-org/kit)); the pages are in `docs/src/content/docs` |

To change the code or the documentation, read [CONTRIBUTING.md](CONTRIBUTING.md).
To report a vulnerability, read [SECURITY.md](SECURITY.md).
