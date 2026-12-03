# Security policy

## Report a vulnerability

Do not open a public issue, discussion or pull request for a vulnerability.

Use GitHub private vulnerability reporting for this repository:

1. Open <https://github.com/platform-kit-org/metal/security/advisories/new>.
   You can also go to the **Security** tab and select **Report a vulnerability**.
2. Describe the problem, the affected commit, and the steps to reproduce it.
3. Say what an attacker needs: for example, access to the BMC network, a
   Kubernetes role, or a place on the path between the operator and a BMC.

Only the maintainers can read the report. The discussion and the fix stay
private until an advisory is published.

Do not include real BMC addresses, passwords, serial numbers or other site
data. Use example values.

## What to expect

This project is experimental and has no guaranteed response time. The
maintainers answer in the private report.

## Supported versions

Before v1.0.0, only the newest release gets fixes. A fix goes to the `main`
branch and comes in a new patch release. The notes of that release have a
Security section.

## Verify a release

Each release has checksums with an OpenPGP signature by the release subkey of
the platform-kit key, the SLSA provenance and SBOM attestations. The page
[Releases](https://metal.platform-kit.org/project/releases/#verify-a-release)
gives the commands. The .deb and .rpm packages of pk-metal on platform-kit.org
have signatures by the package subkey of the same key.

Get the key from <https://platform-kit.org/packages/platform-kit.asc>. The
fingerprint of its primary key must be:

```text
3CB92C5CCBC97B6B6A2613D409723B587AF9A7E8
```

## Scope

pk-metal holds BMC credentials and Talos secrets, and it can power off and
wipe machines. Reports on these subjects are in scope:

- A way around the approval of a HostOperation.
- A leak of BMC credentials, Talos secrets, or media grant tokens.
- A fault in the admission policies or the RBAC that the manifests ship.
- A fault in the media server or the relay.

The [threat model](https://metal.platform-kit.org/reference/security/threat-model/)
states what the design protects and what it trusts. A risk that the threat
model already accepts is not a vulnerability, but a report that the threat
model is wrong is welcome.

The virtual lab uses a fixed example password for its simulated BMCs on
purpose. This is not a vulnerability.
