GO ?= go
GOFLAGS ?= -buildvcs=false
export GOFLAGS

PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

.PHONY: build test check install

build:
	$(GO) build ./...
	$(GO) build -ldflags "$(LDFLAGS)" -o bin/omni ./cmd/omni
	$(GO) build -o bin/omni-eval ./cmd/omni-eval
	chmod 0755 bin/omni bin/omni-eval

test:
	$(GO) test -v ./...

check: test
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then echo "unformatted files:"; echo "$$unformatted"; exit 1; fi
	$(GO) vet ./...
	$(GO) test -race ./...

install: build
	mkdir -p "$(BINDIR)"
	install -m 0755 bin/omni bin/omni-eval "$(BINDIR)"
	"$(BINDIR)/omni" --version
	"$(BINDIR)/omni" --help
	"$(BINDIR)/omni" run --help
