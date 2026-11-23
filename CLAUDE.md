# SwapOS — notes for AI agents working in this repo

- Public open-source repo (Apache-2.0). Everything committed is public: no secrets,
  no hostnames, IPs, account emails or details of the maintainer's own servers.
- Design source of truth: `docs/ARCHITECTURE.md` and the ADRs in `docs/adr/`.
  A change that contradicts an accepted ADR needs a new ADR first.
- Go, standard library first; new dependencies need a reason in the PR.
  `CGO_ENABLED=0` builds must keep working (static binaries for Alpine/musl).
- Before a commit: `make vet test scan`.
- Conventional commits, `git add` specific paths, feature branches; never push
  to `main` directly.
