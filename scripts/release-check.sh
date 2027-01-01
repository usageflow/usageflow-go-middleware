#!/bin/sh
# Run before tagging or building a release. It fails if either CLI no longer
# reports tool activity, including when the regression test itself is gone.
set -eu
cd "$(dirname "$0")/.."

for cli in usageflow-claude usageflow-codex; do
	if ! out=$(go test -count=1 -v -run '^TestToolActivityIsReported$' "./cmd/$cli" 2>&1) ||
		! printf '%s\n' "$out" | grep -q -e '^--- PASS: TestToolActivityIsReported'; then
		printf '%s\n' "$out"
		echo "RELEASE BLOCKED: $cli does not report tool activity." >&2
		exit 1
	fi
done

go test -count=1 ./...
echo "Release check passed."
