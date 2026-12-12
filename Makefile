GO ?= go
# Use the version in internal/buildinfo unless the caller specifies one.
LDFLAGS = -s -w $(if $(VERSION),-X github.com/iaia/telegramgw/internal/buildinfo.Version=$(VERSION))

.PHONY: test lint build release
test:
	$(GO) test ./...

lint:
	@test -z "$$(gofmt -l cmd internal migrations)"
	$(GO) vet ./...

build:
	mkdir -p bin
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/codex-gateway ./cmd/codex-gateway
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/codex-worker ./cmd/codex-worker
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/claude-worker ./cmd/claude-worker
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/codex-local ./cmd/codex-local
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/codex-telegramgw ./cmd/codex-telegramgw
	@if [ ! -e bin/twarm ] && [ ! -L bin/twarm ]; then ln -s codex-telegramgw bin/twarm; elif [ "$$(readlink bin/twarm)" != codex-telegramgw ]; then echo "bin/twarm is already occupied; keeping existing command"; fi
	@if [ ! -e bin/mact ] && [ ! -L bin/mact ]; then ln -s codex-telegramgw bin/mact; elif [ "$$(readlink bin/mact)" != codex-telegramgw ]; then echo "bin/mact is already occupied; keeping existing command"; fi

release:
	VERSION='$(VERSION)' ./scripts/release.sh
