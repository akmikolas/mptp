BIN     := mptp
MODULE  := github.com/akmikolas/mptp

# Version string hardcoded in the source (internal/version/version.go).
# Note: Version in version.go must be a var, not a const, or -X cannot override it at link time.
VERSION := $(shell grep -oP 'Version\s*=\s*"\K[^"]+' internal/version/version.go)

# Version injected into the binary: prefer git describe (after tagging it yields v0.3.0),
# falling back to the source constant when unavailable (e.g. source tarball with no .git, or not a git repo).
# The leading v is stripped to stay consistent with GoReleaser (it also writes v0.3.0 as 0.3.0).
GIT_VERSION := $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//')
ifeq ($(strip $(GIT_VERSION)),)
BUILD_VERSION := $(VERSION)
else
BUILD_VERSION := $(GIT_VERSION)
endif

# -s -w strips the symbol table; -X injects the version (the path must be "module path/package path.var name",
# the version constant lives in the internal/version package, not main).
LDFLAGS := -s -w -X '$(MODULE)/internal/version.Version=$(BUILD_VERSION)'
GOFLAGS := -trimpath

# GoReleaser executable path; override with GORELEASER=/path/to/goreleaser.
GORELEASER ?= goreleaser

.PHONY: all build vet test fmt release release-goreleaser release-snapshot release-check clean

all: build

build:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o bin/$(BIN) ./cmd/mptp

vet:
	go vet ./...

test:
	go test ./...

fmt:
	gofmt -w cmd internal

# Keep the original manual packaging target: only tar.gz for the two linux architectures, no Release.
# Archive names still use $(VERSION) from source; the binaries inside carry $(BUILD_VERSION) (git describe).
release:
	@mkdir -p dist
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/$(BIN)-linux-amd64 ./cmd/mptp
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/$(BIN)-linux-arm64 ./cmd/mptp
	@cd dist && tar czf $(BIN)-$(VERSION)-linux-amd64.tar.gz $(BIN)-linux-amd64 && tar czf $(BIN)-$(VERSION)-linux-arm64.tar.gz $(BIN)-linux-arm64

# Official release: multi-arch artifacts + checksum + automatic publishing to a GitHub Release.
# Must run on a tagged commit (goreleaser derives the version from the tag).
release-goreleaser:
	$(GORELEASER) release --clean

# Local dry run: build artifacts only; no upload, no Release.
release-snapshot:
	$(GORELEASER) release --snapshot --clean

# Only validates that the .goreleaser.yaml config is well-formed.
release-check:
	$(GORELEASER) check

clean:
	rm -rf bin dist
