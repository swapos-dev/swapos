# ADR-0001: Go for the control plane, CLI and TUI

- Status: accepted
- Date: 2026-11-23

## Context

SwapOS needs a long-running daemon (`swaposd`), a CLI and a TUI that run on an
Alpine (musl) image, start fast and use little memory. The daemon talks to
containerd/Docker, Tailscale, OpenBao, Forgejo, VictoriaMetrics and Qdrant.

## Decision

Write `swaposd`, `swapos` and the TUI in Go. Build with `CGO_ENABLED=0` into
static binaries. TUI with Bubble Tea; CLI with Cobra once the command surface grows.
Rust is allowed later only for a measured hot path, behind a stable interface.

## Consequences

- Native client libraries for most managed components (many are written in Go;
  Tailscale's `tsnet` can be embedded).
- One toolchain for contributors; cross-compiling for amd64/arm64 is trivial.
- Prompt-compression or tokenizer code may be slower than a Rust version; revisit
  with profiles, not guesses.
