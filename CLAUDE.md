# skein

Go CLI that bundles AI harness threads into tasks. Read `docs/concept.md` for the product, `docs/adr/` for decisions, and `docs/spec/events.md` for the data model before changing behaviour.

## Rules

- The event log is the source of truth; SQLite is a derived index and is never synced. Any new kind of data is a new event type documented in `docs/spec/events.md`.
- Keep the build free of cgo (`CGO_ENABLED=0`); prefer pure-Go dependencies.
- Record significant decisions as a new ADR in `docs/adr/`.

## Commands

- `make build` builds `bin/skein`
- `make test` runs tests with the race detector
- `make lint` runs `go vet` and checks `gofmt`
