# ADR 0001: Go as the implementation language

- Status: accepted
- Date: 2026-11-28

## Context

skein is a CLI, a small background sync, harness hooks and an MCP server, shipped as one binary. Hooks run on every session start, prompt and stop, so startup time matters. It needs SQLite with full-text search, git plumbing, JSONL transcript parsing and easy cross-platform releases.

Options considered: Go, Rust, TypeScript on Bun.

| Need | Go | Rust | TypeScript (Bun) |
|---|---|---|---|
| Single static binary, fast start for hooks | yes | yes | bundled binary, larger |
| Cross-compiling releases | trivial (`GOOS`/`GOARCH`), pure Go needs no C toolchain | needs a C toolchain per target for SQLite | per-target builds |
| SQLite + FTS5 | `modernc.org/sqlite` (pure Go) | `rusqlite` (bundled C) | `bun:sqlite` |
| Git plumbing | `go-git` (pure Go) or shelling out to `git` | `gix` / `git2` | `isomorphic-git` |
| MCP server | official Go SDK | official `rmcp` | official TS SDK |
| Iteration speed | high | lower (compile times, borrow checker) | high |

## Decision

Go.

- Pure-Go dependencies (no cgo) make cross-platform releases trivial with GoReleaser.
- Fast startup is enough for hooks.
- The domain is I/O and data plumbing, not tight computation; Rust's extra guarantees would mostly cost iteration speed.

## Consequences

- Vector search via `sqlite-vec` would need cgo. Start with FTS5; data per user is small enough that brute-force cosine similarity in Go is a fine first step for semantic search.
- Git writes may shell out to the user's `git` binary, which also reuses their credentials and SSH config for sync. Revisit `go-git` if that becomes a problem.
