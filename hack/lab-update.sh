#!/usr/bin/env bash
# Takes another commit of platform-kit-org/lab: the Go module in go.mod, and
# the lab-e2e workflow of lab that .github/workflows/lab-e2e.yml calls.
# TestLabCommit (test/lab) holds the three places equal.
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
sed -i -E "s|(platform-kit-org/lab/[^@ ]*@)[0-9a-f]{40}|\1$ref|g; s|(lab-ref: )[0-9a-f]{40}|\1$ref|" .github/workflows/lab-e2e.yml
