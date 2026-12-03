#!/usr/bin/env bash
# Writes the files that each archive of a release has next to the program:
# the shell completions and a man page for each command. GoReleaser runs it
# once before the builds (.goreleaser.yaml, before.hooks). The files are the
# same for each architecture, so a build for this machine makes them.
#
#   hack/release-files.sh <dir> [<version>]
#
# <dir>/completions/  pk-metal.bash, pk-metal.zsh, pk-metal.fish
# <dir>/manpages/     pk-metal.1, pk-metal-status.1, ... (section 1)
#
# The man pages get the date of SOURCE_DATE_EPOCH. Without it, the script
# sets the time of the commit, so the same commit gives the same files.
set -euo pipefail

dir=${1:?usage: hack/release-files.sh <dir> [<version>]}
version=${2:-dev}
cd "$(dirname "$0")/.."

export SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct)}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$work/pk-metal" ./cmd/pk-metal

rm -rf "$dir"
mkdir -p "$dir/completions"
for shell in bash zsh fish; do
  "$work/pk-metal" completion "$shell" >"$dir/completions/pk-metal.$shell"
done
"$work/pk-metal" __man "$dir/manpages"
echo "release-files: $(find "$dir" -type f | wc -l) files in $dir"
