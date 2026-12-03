#!/usr/bin/env bash
# Runs the harness of platform-kit-org/kit on this repository: kit.sh sync,
# kit.sh check, kit.sh update <commit>, and the release steps with kit.sh
# release <step>. The common tasks call it.
#
# kit.ref names the commit of kit. The script gets that commit into a cache
# folder and runs its harness/sync.sh. PK_KIT_DIR names a work tree of kit to
# use instead, for a change of kit that is not pushed.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

# The script of the harness: sync.sh, or release.sh for "release <step>".
script=sync.sh
if [ "${1:-}" = release ]; then
  script=release.sh
  shift
fi

# kit takes the harness from its own tree.
if [ -x harness/sync.sh ]; then exec "harness/$script" "$@"; fi

kit=${PK_KIT_DIR:-}
if [ -z "$kit" ]; then
  [ -f kit.ref ] || { echo "kit: kit.ref is missing. It holds the commit of platform-kit-org/kit." >&2; exit 1; }
  ref=$(grep -v '^#' kit.ref | head -n 1 | tr -d '[:space:]')
  [[ $ref =~ ^[0-9a-f]{40}$ ]] || { echo "kit: kit.ref must hold a full commit id (40 hex digits), not '$ref'." >&2; exit 1; }
  kit=${XDG_CACHE_HOME:-$HOME/.cache}/platform-kit/kit-$ref
  if [ ! -x "$kit/harness/sync.sh" ]; then
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    curl -fsSL --retry 3 "https://codeload.github.com/platform-kit-org/kit/tar.gz/$ref" | tar -xz -C "$tmp" --strip-components=1
    mkdir -p "$(dirname "$kit")"
    rm -rf "$kit"
    mv "$tmp" "$kit"
  fi
fi
exec "$kit/harness/$script" "$@"
