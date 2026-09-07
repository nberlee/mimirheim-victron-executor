# mimirheim-victron-executor
#
# Build targets:
#   linux/amd64  development machines
#   linux/arm64  64-bit Venus OS images
#   linux/arm/v7 32-bit Venus OS images (Cerbo GX, Ekrano GX; check uname -m)

BINARY  := mimirheim-victron-executor
PKG     := ./cmd/$(BINARY)
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

LDFLAGS := -s -w \
	-X github.com/nberlee/mimirheim-victron-executor/internal/version.Version=$(VERSION) \
	-X github.com/nberlee/mimirheim-victron-executor/internal/version.Commit=$(COMMIT) \
	-X github.com/nberlee/mimirheim-victron-executor/internal/version.BuildDate=$(DATE)

GO      := go
GOFLAGS := -trimpath
export CGO_ENABLED := 0


.PHONY: all
all: check build

.PHONY: check
check: fmt-check vet test

# These are deliberately phony. Deciding for ourselves whether a rebuild is
# needed means getting it wrong - a file-list prerequisite misses a deleted
# source, a changed ldflag, or a Go toolchain upgrade, and the result is a
# stale binary shipped to a battery controller. `go build` keeps its own build
# cache, so letting it decide is both correct and fast.
.PHONY: build dist/$(BINARY)-linux-amd64 dist/$(BINARY)-linux-arm64 dist/$(BINARY)-linux-armv7
build: dist/$(BINARY)-linux-amd64 dist/$(BINARY)-linux-arm64 dist/$(BINARY)-linux-armv7

dist/$(BINARY)-linux-amd64:
	GOOS=linux GOARCH=amd64 $(GO) build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $@ $(PKG)

dist/$(BINARY)-linux-arm64:
	GOOS=linux GOARCH=arm64 $(GO) build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $@ $(PKG)

dist/$(BINARY)-linux-armv7:
	GOOS=linux GOARCH=arm GOARM=7 $(GO) build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $@ $(PKG)

.PHONY: native
native:
	$(GO) build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o dist/$(BINARY) $(PKG)

.PHONY: test
test:
	$(GO) test ./...

.PHONY: race
race:
	CGO_ENABLED=1 $(GO) test -race ./...

.PHONY: vet
vet:
	$(GO) vet ./...

.PHONY: fmt
fmt:
	gofmt -w $(shell find . -name '*.go' -not -path './dist/*')

.PHONY: fmt-check
fmt-check:
	@out=$$(gofmt -l $(shell find . -name '*.go' -not -path './dist/*')); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

.PHONY: clean
clean:
	rm -rf dist

.PHONY: install-payload
install-payload: build
	@echo "Use 'just deploy' to copy, install and verify in one step."
	@echo "By hand: copy dist/$(BINARY)-linux-<arch>, deploy/example-config.yaml and"
	@echo "deploy/venus-runit/ to /data/mimirheim-victron-executor/ on the GX, then run"
	@echo "install.sh there. See docs/INSTALL_VENUS.md."
