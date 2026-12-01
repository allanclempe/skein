# ADR 0003: Releases with GoReleaser, installed by script or `go install`

- Status: accepted
- Date: 2026-12-01

## Context

Users should install skein without building from source, on macOS, Linux and Windows, on `amd64` and `arm64`. ADR 0001 keeps the build free of cgo so every target cross-compiles from one machine.

## Decision

- Version tags (`v*`) run `.github/workflows/release.yml`: a `verify` job (`make lint`, `make test`) gates a `release` job running GoReleaser v2 (`.goreleaser.yaml`).
- GoReleaser builds `./cmd/skein` with `CGO_ENABLED=0`, `-trimpath` and `-s -w -X main.version={{.Version}}` for `darwin`, `linux` and `windows` × `amd64`, `arm64`. It publishes `skein_<os>_<arch>.tar.gz` (`.zip` on Windows), a SHA-256 `checksums.txt` and a grouped changelog. Tags with a pre-release suffix are marked as pre-releases.
- Archive names carry no version, so `releases/latest/download/<archive>` always resolves.
- Launch install paths are `scripts/install.sh` (macOS and Linux; verifies the checksum, installs to `~/.local/bin` or `SKEIN_INSTALL_DIR`) and `go install github.com/allanclempe/skein/cmd/skein@latest`. Builds without `-X main.version` report the module version from the build info.
- CI cross-compiles all six targets on every pull request.
- License: MIT.

## Consequences

- No Homebrew tap yet: it needs a second repository and a token with write access to it. An unsigned Cask would also trigger Gatekeeper prompts. A tap is a later follow-up.
- Binaries are not notarized on macOS. `install.sh` downloads with curl or wget, which do not set the quarantine attribute, so Gatekeeper does not block them.
- Winget, Scoop, apt, RPM and AUR packages are out of scope for now.
