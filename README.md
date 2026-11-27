# SwapOS

SwapOS runs AI coding agents on your own server. It schedules their jobs, keeps
them running, and enforces rules around them.

> **Status: pre-alpha. Not for production.** Interfaces, file formats and the
> image layout will change without notice. Read [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)
> for the design. The
> list below says what is built.

## What exists today

- **`swaposd`**, the daemon: a job scheduler and supervisor for agent jobs
  ([ADR-0006](docs/adr/0006-job-scheduler-and-supervisor.md)). It adopts running
  agents after a restart.
- **Account pool**: tracks usage per account and picks one for each job start or
  resume ([accounts](docs/accounts.md)).
- **Policy hook**: YAML rules that allow, ask or deny agent tool calls
  ([policies](docs/policies.md), [hook protocol](docs/adr/0009-hook-protocol.md)).
- **Tool-output sandbox and compaction**: large command output is stored in full and
  shrunk for the model ([output sandbox](docs/output-sandbox.md),
  [compaction](docs/compaction.md)).
- **Skills**: a skill format and a layered lookup ([skills](docs/skills.md)).
  Claude Code is the only agent adapter so far.
- **MCP job tools**: job operations as a stdio MCP server ([MCP](docs/mcp.md)).
- **Alpine VM image**: a CI job builds the image and boots it in QEMU as a smoke
  test. SSH login works with a key you pass as NoCloud user-data. See
  [image/README.md](image/README.md).
- **First-boot wizard**, first version: `swapos init` formats a blank data disk and
  saves an admin user with SSH keys that is set up again at every boot
  ([first boot](docs/first-boot.md)).

## What does not exist yet

- The rest of the first-boot wizard: agent account login and joining a private
  network.
- A secrets store. [ADR-0002](docs/adr/0002-openbao-for-secrets.md) chose OpenBao;
  it is not integrated yet.
- Built-in apps such as a git forge, CI runner, metrics, logs or a private network.
- A TUI or a web UI. The CLI is the only interface.
- Releases. There are no tagged versions and no binary downloads.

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

## Security

Report vulnerabilities privately. See [SECURITY.md](SECURITY.md).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).
