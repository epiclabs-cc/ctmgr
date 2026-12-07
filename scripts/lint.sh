#!/usr/bin/env bash
# Run the same lint CI runs. The pre-push gate is:
#   gofmt -l . && go build ./... && go vet ./... && go test ./... -count=1 && scripts/lint.sh
set -euo pipefail

cd "$(dirname "$0")/.."

VERSION="v2.15.0"

# go install puts binaries in GOPATH/bin (or GOBIN); make sure they are found.
GOBIN_DIR="$(go env GOBIN 2>/dev/null)"
if [ -z "$GOBIN_DIR" ]; then
    GOBIN_DIR="$(go env GOPATH)/bin"
fi
export PATH="$GOBIN_DIR:$PATH"

if ! command -v golangci-lint >/dev/null 2>&1; then
    echo "golangci-lint not on PATH; installing $VERSION via go install..." >&2
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@"$VERSION"
fi

exec golangci-lint run ./...
