# SwapOS

> [!WARNING]
> **Early public preview (pre-alpha).** This repository is public before its first
> release so that the design and the work in progress can be read. It is not ready
> for use: interfaces, file formats and the image layout will change without notice,
> and there are no releases yet. Do not run it in production.

SwapOS runs AI coding agents on your own server. It schedules their jobs, keeps
them running, and enforces rules around them.

Read [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the design. The list below
says what is built.

## What exists today

- **`swaposd`**, the daemon: a job scheduler and supervisor for agent jobs
  ([ADR-0006](docs/adr/0006-job-scheduler-and-supervisor.md)). It adopts running
  agents after a restart.
- **Policy hook**: YAML rules that allow, ask or deny agent tool calls
  ([policies](docs/policies.md), [hook protocol](docs/adr/0009-hook-protocol.md)).
- **Tool-output sandbox and compaction**: large command output is stored in full and
  shrunk for the model ([output sandbox](docs/output-sandbox.md),
  [compaction](docs/compaction.md)).
- **Skills**: a skill format and a layered lookup ([skills](docs/skills.md)).
  Claude Code is the only agent adapter so far.
- **MCP job tools**: job operations as a stdio MCP server ([MCP](docs/mcp.md)).
- **Usage limits**: tracks usage per account. When the account hits a limit, the job
  waits for the reset and resumes instead of failing. Using more than one account is
  off by default ([accounts](docs/accounts.md), and see the notice below).
- **Alpine VM image**: a CI job builds the image and boots it in QEMU as a smoke
  test. SSH login works with a key you pass as NoCloud user-data. See
  [image/README.md](image/README.md).
- **First-boot wizard**: `swapos init` formats a blank data disk, saves an admin user
  with SSH keys that is set up again at every boot, and can store an existing Claude
  Code login for an agent account and join a Tailscale or headscale network
  ([first boot](docs/first-boot.md)). A persistent `accounts.yaml` is missing, so
  the account pool still needs that file written again after each reboot.

## What does not exist yet

- A persistent `accounts.yaml`: `/etc` is rebuilt at every boot and the daemon reads
  the file only from there. Also missing from the wizard: a headscale server and
  GitHub login.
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

## Using several accounts

SwapOS uses one account unless you turn pooling on. API keys and team plans are the
supported way to run work on more than one account. Switching between several
personal subscriptions of one person may break your AI provider's terms; do not turn
pooling on for that.

## Security

Report vulnerabilities privately. See [SECURITY.md](SECURITY.md).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).
