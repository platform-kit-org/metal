#!/usr/bin/env bash
# PreToolUse hook: refuse an edit of a file that a tool writes. A check in CI
# fails on a hand edit of such a file. Exit code 2 refuses the tool call and
# gives the agent the message.
#
# Two lists name the files, one glob on each line, from the repository root:
#   .claude/generated-files   the generated files of this repository. A line
#                             "message: <text>" says what to do instead.
#   .claude/kit-files         the files that come from platform-kit-org/kit.
#                             mise run kit:sync writes the list.
set -euo pipefail

command -v jq >/dev/null || exit 0
file=$(jq -r '.tool_input.file_path // empty')
[ -n "$file" ] || exit 0
root=${CLAUDE_PROJECT_DIR:-$(git -C "$(dirname "$file")" rev-parse --show-toplevel 2>/dev/null || pwd)}
case "$file" in
  "$root"/*) rel=${file#"$root"/} ;;
  /*) exit 0 ;;
  *) rel=$file ;;
esac

# matches <list>: is $rel on the list? Sets $message to the message line of the list.
matches() {
  local line hit=1
  message=
  [ -f "$1" ] || return 1
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in
      '' | '#'*) continue ;;
      'message: '*) message=${line#message: } ;;
      *)
        # shellcheck disable=SC2053 # the line is a glob
        if [[ $rel == $line ]]; then hit=0; fi
        ;;
    esac
  done <"$1"
  return $hit
}

if matches "$root/.claude/generated-files"; then
  echo "$rel is generated: ${message:-change its source and generate it again.}" >&2
  exit 2
fi
if matches "$root/.claude/kit-files"; then
  if [ -x "$root/harness/sync.sh" ]; then
    echo "$rel is a copy: change the file below harness/ and run 'mise run kit:sync'." >&2
  else
    echo "$rel comes from platform-kit-org/kit: change it there (harness/), then run 'mise run kit:update <commit>' here." >&2
  fi
  exit 2
fi
exit 0
