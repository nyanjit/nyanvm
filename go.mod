module github.com/nyanjit/nyanvm

go 1.27.4

require (
	github.com/google/go-containerregistry v0.21.7
	github.com/nyanjit/nyanjit v0.0.0
	github.com/nyanjit/nyanjit/backend v0.0.0
	golang.org/x/arch v0.32.0
	golang.org/x/sys v0.50.0
	gvisor.dev/gvisor v0.0.0-20261209223726-07146f5c39c0
)

require (
	github.com/docker/cli v29.5.3+incompatible // indirect
	github.com/docker/docker-credential-helpers v0.9.3 // indirect
	github.com/ebitengine/purego v0.12.0-alpha.2 // indirect
	github.com/google/btree v1.1.2 // indirect
	github.com/klauspost/compress v1.18.6 // indirect
	github.com/opencontainers/go-digest v1.0.0 // indirect
	github.com/opencontainers/image-spec v1.1.1 // indirect
	github.com/sirupsen/logrus v1.9.4 // indirect
	golang.org/x/exp v0.0.0-20250711185948-6ae5c78190dc // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/time v0.15.0 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
	gotest.tools/v3 v3.5.2 // indirect
)

replace github.com/nyanjit/nyanjit => ../nyanjit

replace github.com/nyanjit/nyanjit/backend => ../nyanjit/backend
