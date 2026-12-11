#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
root=$PWD
export GOWORK=off

case ${1:-} in
	--prepare)
		if [ "$#" -ne 2 ]; then
			printf '%s\n' 'usage: build-darwin.sh [OUTPUT] or build-darwin.sh --prepare DIRECTORY' >&2
			exit 2
		fi
		;;
esac

mkdir -p .agents-workspace/tmp bin
build_dir=$(mktemp -d "$root/.agents-workspace/tmp/darwin-build.XXXXXXXX")
trap 'rm -rf -- "$build_dir"' EXIT
trap 'exit 1' HUP INT TERM

go mod download gvisor.dev/gvisor
sentry=$(go list -m -f '{{.Dir}}' gvisor.dev/gvisor)
cp -R "$sentry" "$build_dir/gvisor"
chmod -R u+w "$build_dir/gvisor"
patch -s -d "$build_dir/gvisor" -p1 < darwin/gvisor.patch

cp go.mod "$build_dir/graph.mod"
cp go.sum "$build_dir/graph.sum"
go mod edit -modfile="$build_dir/graph.mod" -replace "gvisor.dev/gvisor=$build_dir/gvisor"

TMPDIR="$build_dir" GOOS=$(go env GOHOSTOS) GOARCH=$(go env GOHOSTARCH) CGO_ENABLED=0 \
	go run -mod=readonly ./internal/cmd/sentryfork "$build_dir" "$sentry"

if [ "${1:-}" = --prepare ]; then
	mkdir -- "$2"
	cp -R -- "$build_dir/sentry/." "$2"
	exit 0
fi

frontend=$(go list -m -f '{{.Dir}}' github.com/nyanjit/nyanjit)
backend=$(go list -m -f '{{.Dir}}' github.com/nyanjit/nyanjit/backend)
go mod edit -modfile="$build_dir/nyanvm/go.mod" \
	-require=github.com/nyanjit/gvisor-darwin@v0.0.0 \
	-replace="github.com/nyanjit/gvisor-darwin=$build_dir/sentry" \
	-replace="github.com/nyanjit/nyanjit=$frontend" \
	-replace="github.com/nyanjit/nyanjit/backend=$backend"

output=${1:-bin/nyanvm-darwin-arm64}
case $output in
	/*) ;;
	*) output="$root/$output" ;;
esac

TMPDIR="$build_dir" GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 \
	go -C "$build_dir/nyanvm" build -mod=readonly -o "$output" ./cmd/nyanvm
