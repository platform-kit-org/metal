#!/usr/bin/env bash
# Writes the install manifest of a release: the base config/default with the
# image of the release by digest in place of the placeholder pk-metal:unset.
# The image job of the release workflow of kit runs it as the task
# release:manifest, after it pushed the image:
#
#   PK_RELEASE_IMAGE   the image by digest: ghcr.io/<owner>/pk-metal@sha256:<64 hex>
#   PK_RELEASE_PREFIX  the prefix of the files of the release, for example pk-metal_0.1.0
#
# The file is dist/<prefix>_install.yaml. Like config/default, it is a base:
# a site overlay adds the ledger, --media-url and the trust of the BMCs. The
# page "Install the operator" of the docs site tells how.
set -euo pipefail

image=${PK_RELEASE_IMAGE:?PK_RELEASE_IMAGE is empty: give the image by digest, <name>@sha256:<digest>}
prefix=${PK_RELEASE_PREFIX:?PK_RELEASE_PREFIX is empty: give the prefix of the release files, for example pk-metal_0.1.0}
[[ $image =~ ^([a-z0-9][a-z0-9./_-]*)@(sha256:[0-9a-f]{64})$ ]] ||
  { echo "release-manifest: '$image' is not <name>@sha256:<64 hex digits>" >&2; exit 1; }
name=${BASH_REMATCH[1]}
digest=${BASH_REMATCH[2]}

cd "$(dirname "$0")/.."
mkdir -p dist
# kustomize takes a base from a folder next to the kustomization, so the
# kustomization is in a folder below dist/. The release takes only the files
# whose name starts with the prefix.
work=$(mktemp -d dist/.manifest.XXXXXX)
trap 'rm -rf "$work"' EXIT
cat >"$work/kustomization.yaml" <<YAML
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../config/default
images:
  - name: pk-metal
    newName: $name
    digest: $digest
YAML

out=dist/${prefix}_install.yaml
{
  echo "# The base manifests of ${prefix/_/ }: the CRDs, the admission policies, RBAC"
  echo "# and the manager, with the image of the release by digest. Apply it through a"
  echo "# site overlay: https://metal.platform-kit.org/operate/day-1/install-operator/"
  kubectl kustomize "$work"
} >"$out"

# The manager names the image of the release, and no placeholder is left.
grep -q "image: $name@$digest\$" "$out" || { echo "release-manifest: $out does not name $image" >&2; exit 1; }
if grep -q 'pk-metal:unset' "$out"; then
  echo "release-manifest: $out still has the placeholder pk-metal:unset" >&2
  exit 1
fi
echo "release-manifest: $out names $image"
