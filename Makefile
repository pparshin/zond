.PHONY: build build-release build-windows test lint fmt clean check

BINARY := zond
BUILD_DIR := bin
UNAME_S := $(shell uname -s)
BUILDINFO_PKG := github.com/zond-app/zond/internal/buildinfo
UPDATER_PKG := github.com/zond-app/zond/internal/updater
VERSION ?= $(shell git describe --tags --exact-match 2>/dev/null || git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || true)
BUILD_DATE ?= $(shell TZ=UTC git show -s --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ HEAD 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)
VERSION_LDFLAGS := -X '$(BUILDINFO_PKG).version=$(VERSION)' -X '$(BUILDINFO_PKG).commit=$(COMMIT)' -X '$(BUILDINFO_PKG).date=$(BUILD_DATE)'
ifneq ($(strip $(UPDATE_SIGNING_PUBLIC_KEY)),)
VERSION_LDFLAGS += -X '$(UPDATER_PKG).signingPublicKey=$(UPDATE_SIGNING_PUBLIC_KEY)'
endif
ifneq ($(strip $(UPDATE_REPO)),)
VERSION_LDFLAGS += -X '$(UPDATER_PKG).releaseRepo=$(UPDATE_REPO)'
endif

ifeq ($(UNAME_S),Darwin)
MACOS_MIN_VERSION ?= 13.0
DARWIN_ENV := CGO_CFLAGS="-mmacosx-version-min=$(MACOS_MIN_VERSION)"
DARWIN_LDFLAGS := -extldflags=-mmacosx-version-min=$(MACOS_MIN_VERSION)
endif

build:
	$(DARWIN_ENV) go build -ldflags="$(VERSION_LDFLAGS) $(DARWIN_LDFLAGS)" -o $(BUILD_DIR)/$(BINARY) ./cmd/zond

build-release:
	$(DARWIN_ENV) CGO_ENABLED=1 go build -trimpath -ldflags="-s -w $(VERSION_LDFLAGS) $(DARWIN_LDFLAGS)" -o $(BUILD_DIR)/$(BINARY) ./cmd/zond

build-windows:
	CGO_ENABLED=0 GOOS=windows GOARCH=$${ARCH:-amd64} go build -trimpath -ldflags="-s -w -H=windowsgui $(VERSION_LDFLAGS)" -o $(BUILD_DIR)/$(BINARY).exe ./cmd/zond

test:
	go test -race -count=1 ./...

lint:
	golangci-lint run ./...

fmt:
	gofmt -s -w .

clean:
	rm -rf $(BUILD_DIR) dist

check: fmt lint test
