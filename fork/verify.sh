#!/usr/bin/env bash
# Run the fork's checks on a backend or frontend checkout.
#
# Usage: fork/verify.sh <repo-dir> [base-ref]
#   base-ref: upstream commit the fork sits on (default: merge-base with upstream/main);
#             only Go files changed since it are gofmt-checked.
set -euo pipefail

REPO=${1:?usage: verify.sh <repo-dir> [base-ref]}
cd "$REPO"
BASE=${2:-$(git merge-base HEAD upstream/main)}

if [[ -f go.mod ]]; then
  mapfile -t changed_go < <(git diff --name-only --diff-filter=d "$BASE" HEAD -- '*.go')
  if ((${#changed_go[@]})); then
    unformatted=$(gofmt -l "${changed_go[@]}")
    [[ -z $unformatted ]] || { echo "gofmt needed: $unformatted" >&2; exit 1; }
  fi
  go vet ./sdk/cliproxy/... ./sdk/api/handlers/openai/ ./internal/api/... ./internal/config/...
  # Every package. Upstream has timing-sensitive tests (PLAYBOOK, Runtime notes), so a
  # failing package is retried once; a build failure fails again.
  test_log=$(mktemp)
  if ! go test -count=1 ./... 2>&1 | tee "$test_log"; then
    mapfile -t failed < <(sed -nE 's/^FAIL[[:space:]]+([^[:space:]]+)([[:space:]].*)?$/\1/p' "$test_log" | sort -u)
    rm -f "$test_log"
    ((${#failed[@]})) || { echo "verify: go test failed" >&2; exit 1; }
    echo "verify: retrying ${failed[*]}" >&2
    go test -count=1 "${failed[@]}"
  fi
  rm -f "$test_log"
  go build -o /tmp/cpa-verify-check ./cmd/server
  rm -f /tmp/cpa-verify-check
else
  bun install --frozen-lockfile
  bun run verify
fi
echo "verify: all checks passed in $REPO"
