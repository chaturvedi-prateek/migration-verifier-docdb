#!/bin/sh

set -eu

ROOT=$(git rev-parse --show-toplevel)
cd "$ROOT"

echo "==> Checking formatting"
unformatted=$(git ls-files '*.go' ':!vendor/**' | xargs -r gofmt -l)
if [ -n "$unformatted" ]; then
	echo "The following Go files need gofmt:" >&2
	printf '%s\n' "$unformatted" >&2
	exit 1
fi

echo "==> Checking module and vendor consistency"
go mod verify
if ! go mod tidy -diff -go=1.27; then
	echo "go.mod or go.sum is not tidy." >&2
	exit 1
fi

echo "==> Checking for upstream release URLs"
if git grep -n -E 'api\.github\.com/repos/mongodb-labs/migration-verifier|raw\.githubusercontent\.com/mongodb-labs/migration-verifier' -- ':!vendor'; then
	echo "Fork-specific release URLs must not point to mongodb-labs/migration-verifier." >&2
	exit 1
fi

echo "==> Running golangci-lint"
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run

echo "==> Compiling all packages and tests"
go test ./... -run '^$'

echo "==> Running metrics, partition, utility, UUID, and mmongo tests"
go test ./internal/metrics ./internal/partitions ./internal/util ./internal/uuidutil ./mmongo

echo "==> Running DocumentDB-focused tests"
go test ./internal/verifier -run 'DocumentDB|IdRange|PartitionWalk|Flavor|FetchAndCompareStopsReaders'

echo "==> Building all packages"
go build ./...

if [ -n "${SRC_URI:-}" ] && [ -n "${DST_URI:-}" ]; then
	echo "==> Running live DocumentDB verification suite"
	./docdbtest/run_suite.sh
else
	echo "==> Live DocumentDB suite skipped (SRC_URI and DST_URI are unset)"
fi

echo "==> Local validation passed"
