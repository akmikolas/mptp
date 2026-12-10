BIN     := mptp
MODULE  := github.com/akmikolas/mptp

# 源码里写死的版本号（internal/version/version.go）。
# 注意：version.go 里的 Version 必须是 var 而不是 const，否则链接期没法用 -X 覆盖它。
VERSION := $(shell grep -oP 'Version\s*=\s*"\K[^"]+' internal/version/version.go)

# 注入到二进制的版本号：优先用 git describe（打完 tag 就是 v0.3.0 这种），
# 取不到时（比如没有 .git 目录的源码包、或者不是 git 仓库）回退到源码里的常量。
# 去掉开头的 v 是为了跟 GoReleaser 保持一致（goreleaser 也把 v0.3.0 写成 0.3.0）。
GIT_VERSION := $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//')
ifeq ($(strip $(GIT_VERSION)),)
BUILD_VERSION := $(VERSION)
else
BUILD_VERSION := $(GIT_VERSION)
endif

# -s -w 去符号表；-X 注入版本号（路径必须是「模块路径/包路径.变量名」，
# 版本常量在 internal/version 包里，不是 main）。
LDFLAGS := -s -w -X '$(MODULE)/internal/version.Version=$(BUILD_VERSION)'
GOFLAGS := -trimpath

# GoReleaser 可执行文件路径，允许用 GORELEASER=/path/to/goreleaser 覆盖。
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

# 保留原有的手工打包目标：只出 linux 两个架构的 tar.gz，不发 Release。
# 压缩包名字仍用源码里的 $(VERSION)；里面的二进制则带 $(BUILD_VERSION)（git describe）。
release:
	@mkdir -p dist
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/$(BIN)-linux-amd64 ./cmd/mptp
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/$(BIN)-linux-arm64 ./cmd/mptp
	@cd dist && tar czf $(BIN)-$(VERSION)-linux-amd64.tar.gz $(BIN)-linux-amd64 && tar czf $(BIN)-$(VERSION)-linux-arm64.tar.gz $(BIN)-linux-arm64

# 正式发布：多架构产物 + checksum + 自动发到 GitLab Release。
# 必须在打了 tag 的提交上跑（goreleaser 靠 tag 推导版本号）。
release-goreleaser:
	$(GORELEASER) release --clean

# 本地预演：只出产物，不上传、不发 Release。
release-snapshot:
	$(GORELEASER) release --snapshot --clean

# 只校验 .goreleaser.yaml 配置是否合法。
release-check:
	$(GORELEASER) check

clean:
	rm -rf bin dist
