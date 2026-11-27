# Contributing

SwapOS is pre-alpha. The design is in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)
and the decisions are in [docs/adr/](docs/adr/). The best way to help now is to
read those and open an issue with questions or objections, or to pick up a
bug from the issue list.

## Ground rules

- Conventional commits (`feat:`, `fix:`, `docs:`, `chore:` ...).
- One change per pull request. Fill in the pull request template.
- Before you commit, run `make vet test scan` (and `make fmt` for formatting).
- CI must pass. It runs gofmt, `go vet`, `go test -race`, a cgroup integration
  test, the build and gitleaks. Tests must not need root.
- A change that contradicts an accepted ADR needs a new ADR first. Copy the format
  of an existing one in `docs/adr/`.
- Go standard library first. A new dependency needs a reason in the pull request.
- Builds must keep working with `CGO_ENABLED=0`.
- Never commit secrets, tokens or real account data, including in tests.
- Report security issues privately, not in an issue. See [SECURITY.md](SECURITY.md).
- By contributing you agree that your contribution is licensed under Apache-2.0.
