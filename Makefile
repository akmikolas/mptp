BIN     := mptp
VERSION := $(shell grep -oP 'Version\s*=\s*"\K[^"]+' internal/version/version.go)
LDFLAGS := -s -w
GOFLAGS := -trimpath

.PHONY: all build vet test fmt release clean

all: build

build:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o bin/$(BIN) ./cmd/mptp

vet:
	go vet ./...

test:
	go test ./...

fmt:
	gofmt -w cmd internal

release:
	@mkdir -p dist
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/$(BIN)-linux-amd64 ./cmd/mptp
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/$(BIN)-linux-arm64 ./cmd/mptp
	@cd dist && tar czf $(BIN)-$(VERSION)-linux-amd64.tar.gz $(BIN)-linux-amd64 && tar czf $(BIN)-$(VERSION)-linux-arm64.tar.gz $(BIN)-linux-arm64

clean:
	rm -rf bin dist
