# Native Apple Silicon build

Run `./scripts/build-darwin.sh` from the repository root. It accepts an optional output path and defaults to `bin/nyanvm-darwin-arm64`. It uses the same Go version and adjacent nyanjit checkout as the Linux build. It produces a native arm64 macOS executable and uses the existing interpreter and nyanjit translation tiers to run Linux guests.

`gvisor.patch` contains the changes against the gVisor version in `go.mod`. The script compares the stock and patched packages selected by Go for `darwin/arm64`. It puts the changed packages and the packages that must import them in the Darwin Sentry module. It also moves `internal` packages where Go's import visibility requires them to travel with the fork. Compatible packages are imported directly from upstream. The regular Linux build uses upstream gVisor directly.

To emit the Darwin Sentry as a standalone Go module for distribution, run `./scripts/build-darwin.sh --prepare DIRECTORY` with a new destination directory. The exported module path is `github.com/nyanjit/gvisor-darwin`. Its manifest pins upstream gVisor as a regular dependency. Script-free installs will need a release of this module, build-tagged integration in the NyanVM module, and a published version of the nyanjit backend dependency.

The Sentry uses native backing files, `kqueue` and `poll`, Darwin signal contexts, and macOS clock and terminal APIs. Host cgroup notifications, external eventfd sharing, GPU passthrough, and the out-of-process file-server channels are unavailable on Darwin. Guest RAM and ELF mappings use 16 KiB pages, matching Apple Silicon's page size.

The command has been cross-built and linked on Linux. On an Apple Silicon Mac with registry access, both commands should print `Darwin guest OK`.

```sh
bin/nyanvm-darwin-arm64 -image alpine:3.22 -- sh -c 'echo Darwin guest OK'
NYANVM_INTERP=0 bin/nyanvm-darwin-arm64 -image alpine:3.22 -- sh -c 'echo Darwin guest OK'
```

`go test ./mm ./hwfault` on Apple Silicon exercises fixed mappings, shared backing-file offsets, signal recovery, and chaining to the Go signal handler.
