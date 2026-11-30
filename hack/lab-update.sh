#!/usr/bin/env bash
# Takes another commit of platform-kit-org/lab: the Go module in go.mod. The
# lab tool pk-lab, the simulator, the conformance checks and the machine
# drivers come from this one line.
#
# Usage: mise run lab:update <commit>
set -euo pipefail

ref=${1:-}
[[ $ref =~ ^[0-9a-f]{40}$ ]] || {
  echo "usage: mise run lab:update <commit>   (a full commit id of platform-kit-org/lab)" >&2
  exit 1
}
cd "$(dirname "$0")/.."

go get "github.com/platform-kit-org/lab@$ref"
go mod tidy
