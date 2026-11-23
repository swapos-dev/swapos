# SwapOS

A self-hosted appliance for running AI coding agents on your own server.

> **Status: pre-alpha.** Nothing works yet. This repository holds the design and
> the first skeleton. Follow [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the plan.

## What it is for

You boot an Alpine-based VM image, add your AI accounts and your GitHub login,
and get a server that keeps agent work going:

- **Sessions that outlive an account.** When one account hits its usage limit,
  SwapOS picks the next one by a strategy you choose, resumes the session where it
  stopped and restarts any sub-agents that were waiting.
- **Context guard.** A session near its context limit is handed off to a fresh one
  with a summary and a task ledger.
- **Rules as code.** Safety gates (deploys, migrations, secrets) are enforced by the
  daemon through hooks, not left to a prompt.
- **Less token spend.** Tool output is filtered, indexed and summarised by code
  before a model sees it, and the full output stays retrievable.
- **Built in:** Forgejo with CI and security scanners, OpenBao for secrets,
  headscale/Tailscale for a private network, VictoriaMetrics and VictoriaLogs,
  Qdrant as shared memory and document index.
- **Interfaces:** `swapos` CLI, a TUI, a web UI, an MCP server and a REST API.
- **Skills belong to SwapOS**, not to one agent CLI, and are rendered for each
  agent (Claude Code first).

## Build

Requires Go 1.26 or newer.

```bash
make build    # bin/swaposd and bin/swapos
make test
```

## Account pooling notice

Switching between several consumer subscription accounts of one person may conflict
with your AI provider's terms. That mode will be opt-in and off by default. API keys
and team plans are the supported path.

## License

Apache License 2.0. See [LICENSE](LICENSE).
