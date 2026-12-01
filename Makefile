VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test lint prices clean

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/skein ./cmd/skein

test:
	go test -race ./...

lint:
	go vet ./...
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo "run gofmt -w ." && exit 1)

prices:
	go generate ./internal/pricing

clean:
	rm -rf bin
