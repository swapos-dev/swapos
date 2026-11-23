# Contributing

SwapOS is in its design phase. The best way to help now is to read
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) and open an issue with questions or
objections.

## Ground rules

- Conventional commits (`feat:`, `fix:`, `docs:`, `chore:` ...).
- One change per pull request; CI (`go vet`, `go test -race`, build, gitleaks)
  must pass.
- Design changes go through an ADR in `docs/adr/` (copy the format of an existing
  one).
- Never commit secrets, tokens or real account data, including in tests.
- By contributing you agree that your contribution is licensed under Apache-2.0.
