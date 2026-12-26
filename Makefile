# uptime-risu build targets. No external tools: the Go toolchain for the
# binaries and the panel's locally installed Vite (panel/node_modules).
# Prefer the Go on PATH; fall back to the conventional local install so
# `make build` works on a host that has the toolchain but has not exported it.
GO ?= $(shell command -v go 2>/dev/null || printf '%s' /usr/local/go/bin/go)
BIN ?= bin
BINARIES := risud risu risuc

# Build metadata stamped into internal/cli at link time. Update version.txt
# with scripts/bump_version.py before promoting a release; release.yml verifies
# it matches the other version files and publishes the tag.
VERSION := $(strip $(file <version.txt))
ifeq ($(strip $(VERSION)),)
$(error version.txt is missing or empty)
endif
COMMIT  := $(strip $(shell git rev-parse --short HEAD 2>/dev/null))
DIRTY   := $(strip $(shell test -n "$$(git status --porcelain 2>/dev/null)" && echo 1))
NIGHTLY := $(strip $(if $(filter 1,$(NIGHTLY_BUILD)),1))

LDFLAGS_VERSION = \
	-X github.com/sodawithoutsparkles/uptime-risu/internal/cli.Version=$(VERSION) \
	-X github.com/sodawithoutsparkles/uptime-risu/internal/cli.Commit=$(COMMIT) \
	-X github.com/sodawithoutsparkles/uptime-risu/internal/cli.Dirty=$(DIRTY) \
	-X github.com/sodawithoutsparkles/uptime-risu/internal/cli.Nightly=$(NIGHTLY)

.PHONY: all build test race panel cross backup-check clean nightly

all: build

# The three executables, statically linked and stripped (§19, packaging).
# Run make panel before building or testing from a fresh checkout.
build:
	@mkdir -p $(BIN)
	@for name in $(BINARIES); do \
		echo "  build $(BIN)/$$name"; \
		CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w $(LDFLAGS_VERSION)" -o $(BIN)/$$name ./cmd/$$name || exit 1; \
	done

test:
	$(GO) test ./...

# The race detector is slow; run it on the packages with shared state and
# concurrent code rather than the entire tree.
race:
	$(GO) test -race ./internal/api ./internal/authz ./internal/config ./internal/engine ./internal/cli ./internal/store ./internal/notify

# Rebuild the static panel into panel/dist, which panel/embed.go embeds in risud.
panel:
	bun run --bun --cwd panel build

# Cross-compiled release binaries. CGO is disabled so modernc.org/sqlite is
# pure Go and the result is a static binary on both architectures.
cross:
	@mkdir -p $(BIN)
	@for arch in amd64 arm64; do \
		for name in $(BINARIES); do \
			echo "  build $(BIN)/$$name-linux-$$arch"; \
			CGO_ENABLED=0 GOOS=linux GOARCH=$$arch $(GO) build -trimpath -ldflags "-s -w $(LDFLAGS_VERSION)" -o $(BIN)/$$name-linux-$$arch ./cmd/$$name || exit 1; \
		done; \
	done

# The backup suite (D-BKP): VACUUM INTO against a live WAL database.
backup-check:
	$(GO) test ./internal/cli -run Backup

# A build marked [nightly] in its version stamp.
nightly:
	$(MAKE) build NIGHTLY_BUILD=1

clean:
	rm -rf $(BIN)
