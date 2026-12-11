#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
root=$PWD
mkdir -p .agents-workspace/tmp bin
build_dir=$(mktemp -d "$root/.agents-workspace/tmp/darwin-build.XXXXXXXX")
trap 'rm -rf -- "$build_dir"' EXIT
trap 'exit 1' HUP INT TERM

go mod download gvisor.dev/gvisor
sentry=$(go list -m -f '{{.Dir}}' gvisor.dev/gvisor)
cp -R "$sentry" "$build_dir/gvisor"
chmod -R u+w "$build_dir/gvisor"
patch -s -d "$build_dir/gvisor" -p1 < darwin/gvisor.patch

cp go.mod "$build_dir/darwin.mod"
cp go.sum "$build_dir/darwin.sum"
go mod edit -modfile="$build_dir/darwin.mod" -replace "gvisor.dev/gvisor=$build_dir/gvisor"

TMPDIR="$build_dir" GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 \
	go build -modfile="$build_dir/darwin.mod" -o "${1:-bin/nyanvm-darwin-arm64}" ./cmd/nyanvm
