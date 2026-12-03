VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin

.PHONY: build install test lint prices clean

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/skein ./cmd/skein

# Copy to a temporary name beside the target, then rename it over the old
# binary: a running skein (an MCP server, say) keeps its old inode, so the
# install never fails with "Text file busy".
install: build
	mkdir -p "$(BINDIR)"
	tmp="$(BINDIR)/.skein.tmp.$$$$"; \
	cp bin/skein "$$tmp" && chmod 0755 "$$tmp" && mv -f "$$tmp" "$(BINDIR)/skein" || { rm -f "$$tmp"; exit 1; }
	@printf 'installed %s: ' "$(BINDIR)/skein"; "$(BINDIR)/skein" version

test:
	go test -race ./...

lint:
	go vet ./...
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo "run gofmt -w ." && exit 1)

prices:
	go generate ./internal/pricing

clean:
	rm -rf bin
