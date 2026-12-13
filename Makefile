GO ?= go
GOFLAGS ?= -buildvcs=false
export GOFLAGS

PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin
AGY_PLUGIN_DIR ?= $(HOME)/.gemini/config/plugins/omni
export AGY_PLUGIN_DIR

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

.PHONY: build test check install install-plugin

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

install-plugin:
	@set -eu; \
	unset CDPATH; \
	dest=$$AGY_PLUGIN_DIR; \
	home=$${HOME:-}; \
	case "$$dest" in \
		""|"/"|"."|"..") \
			echo "error: unsafe AGY_PLUGIN_DIR: '$$dest'" >&2; \
			exit 1 ;; \
	esac; \
	if [ -n "$$home" ]; then \
		case "$$dest" in \
			"$$home"|"$$home/") \
				echo "error: unsafe AGY_PLUGIN_DIR: '$$dest'" >&2; \
				exit 1 ;; \
		esac; \
	fi; \
	resolve_path() { \
		p=$$1; \
		suffix=""; \
		while [ ! -d "$$p" ]; do \
			base=$$(basename -- "$$p"); \
			parent=$$(dirname -- "$$p"); \
			if [ "$$parent" = "$$p" ] || [ "$$base" = ".." ]; then \
				return 1; \
			fi; \
			if [ "$$base" != "." ]; then \
				if [ -z "$$suffix" ]; then \
					suffix=$$base; \
				else \
					suffix="$$base/$$suffix"; \
				fi; \
			fi; \
			p=$$parent; \
		done; \
		phys=$$(cd -P -- "$$p" && pwd -P) || return 1; \
		if [ -n "$$suffix" ]; then \
			case "$$phys" in \
				/) printf '%s\n' "/$$suffix" ;; \
				*) printf '%s\n' "$$phys/$$suffix" ;; \
			esac; \
		else \
			printf '%s\n' "$$phys"; \
		fi; \
	}; \
	dest_phys=$$(resolve_path "$$dest") || { \
		echo "error: unsafe AGY_PLUGIN_DIR: '$$dest'" >&2; \
		exit 1; \
	}; \
	if [ "$$dest_phys" = "/" ]; then \
		echo "error: unsafe AGY_PLUGIN_DIR: '$$dest'" >&2; \
		exit 1; \
	fi; \
	if [ -n "$$home" ] && [ -d "$$home" ]; then \
		home_phys=$$(cd -P -- "$$home" && pwd -P); \
		if [ "$$dest_phys" = "$$home_phys" ]; then \
			echo "error: unsafe AGY_PLUGIN_DIR: '$$dest'" >&2; \
			exit 1; \
		fi; \
	fi; \
	src_phys=$$(cd -P -- "plugins/omni" && pwd -P); \
	case "$$dest_phys" in \
		"$$src_phys"|"$$src_phys"/*) \
			echo "error: unsafe AGY_PLUGIN_DIR (inside source bundle): '$$dest'" >&2; \
			exit 1 ;; \
	esac; \
	case "$$src_phys" in \
		"$$dest_phys"/*) \
			echo "error: unsafe AGY_PLUGIN_DIR (ancestor of source bundle): '$$dest'" >&2; \
			exit 1 ;; \
	esac; \
	mkdir -p "$$dest_phys"; \
	rm -rf "$$dest_phys/rules" "$$dest_phys/skills"; \
	cp -R "plugins/omni/." "$$dest_phys/"
