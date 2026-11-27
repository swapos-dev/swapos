# SwapOS — Architecture (draft v0.1, 2026-11-23)

Name: **SwapOS** (decided 2026-11-23). CLI `swapos` (short alias `swp`), daemon `swaposd`. GitHub org candidate `swapos-dev` (the `SwapOS` user handle is an empty 2026-07 account).
Status: living design document. See the README for what is built today. Public open-source project.

## 1. Vision

A bootable Alpine-based appliance image that turns one server into a ready
workplace for AI-driven software projects. The user boots it, adds AI accounts
and a GitHub login, and gets: managed agent sessions, a shared memory, git
hosting, CI with security scanning, monitoring, logs, token accounting and a
private network — without writing config or a CLAUDE.md by hand.

Design principles:
1. **Rules are code, not prompts.** Safety gates, account switching, context
   limits and handoffs are enforced by the daemon and by hooks, never left to the
   model's memory of an instruction.
2. **Do it without a model when code can do it equally well.** Deterministic
   pre-processing first; tokens only for judgment. Never trade accuracy for
   tokens (§7).
3. **Provider-neutral core.** Claude Code is the first agent adapter; skills,
   policies, memory and sessions belong to SwapOS, not to one vendor's CLI.
4. **Everything updatable, everything pinned.** Each component has a version,
   a signed manifest and a rollback path.
5. **One static binary for the control plane.** Fast boot, small image, no
   runtime to patch.

Non-goals (v1): a new kernel or init system; multi-node clustering; a hosted SaaS.

## 2. Layers

```
┌───────────────────────────────────────────────────────────────┐
│ Interfaces:  SwapOS CLI · SwapOS TUI · Web UI · MCP server · REST │
├───────────────────────────────────────────────────────────────┤
│ swaposd (Go, single binary)                                     │
│  account pool · session fabric · context guard · scheduler    │
│  preprocessor · skill/policy engine · usage ledger · updater  │
│  event bus · audit log                                        │
├───────────────────────────────────────────────────────────────┤
│ Agent adapters: claude-code (v1) · codex · gemini-cli (later) │
├───────────────────────────────────────────────────────────────┤
│ Built-in apps (containers, managed by swaposd)                  │
│  Forgejo + Actions runner · Qdrant + memory/docs MCP          │
│  VictoriaMetrics + vmagent · VictoriaLogs · headscale         │
│  OpenBao (secrets)                                            │
├───────────────────────────────────────────────────────────────┤
│ Base image (ADR-0008): Alpine/OpenRC or Debian/systemd,       │
│  containerd/Docker, tailscaled, A/B-ready, cloud-init         │
└───────────────────────────────────────────────────────────────┘
```

## 3. Language and stack

| Part | Choice | Why |
| --- | --- | --- |
| Daemon, CLI, TUI | **Go** | Static binaries for musl/Alpine; the infra it manages is Go (Forgejo, VictoriaMetrics, headscale, Tailscale `tsnet`, containerd, OpenBao), so client libraries are native; fast enough for a control plane. |
| Hot paths (optional, later) | Rust, behind a stable interface | Only if profiling shows the preprocessor (tokenizing, diffing, large-log compression) is the bottleneck. |
| TUI | Bubble Tea + Lip Gloss | Mature Go TUI stack. |
| CLI | Cobra | Shell completion, man pages. |
| Web UI | SvelteKit static build, embedded with `go:embed` | No Node at runtime; served by swaposd over the tailnet only. |
| State | SQLite (WAL) for swaposd state; Qdrant for vectors | No separate DB server for the control plane. |
| Wire | gRPC between CLI/TUI and swaposd (unix socket); REST+SSE for Web UI; MCP for agents: stdio per agent session ([ADR-0015](adr/0015-mcp-job-tools-over-stdio.md)); streamable HTTP later for remote clients | |

Node.js is in the image only because the Claude Code CLI needs it; it runs inside
the agent sandbox, not in the control plane.

## 4. Base image

- Two variants of the same system (ADR-0008): `swapos-alpine` (default, CPU-only,
  built with `alpine-make-vm-image` / mkimage) and `swapos-debian` (Debian 13,
  systemd, NVIDIA GPU support, built with `mkosi` or `debos` after a spike).
  Both output qcow2, raw, VMDK/OVA, plus cloud images (cloud-init).
- Agent sandboxes are glibc (Debian slim) on both variants.
- Read-only root, writable `/var/lib/swapos` for state, separate data volume.
- First boot: `swapos init` wizard (TUI on console, Web UI on the tailnet) — admin
  user, tailnet join or new headscale, OpenBao init, accounts, GitHub.
- OS updates: v1 via a pinned package snapshot (`apk` repo or `snapshot.debian.org`) + reboot; A/B root partitions are
  backlog (needed for the bare-metal installer).
- **Backlog:** bare-metal installer ISO (standalone OS install).

## 5. Built-in apps

| App | Role | Notes |
| --- | --- | --- |
| Forgejo + forgejo-runner | Git hosting, mirrors of GitHub repos, CI | Security pipeline (§9) runs here. |
| headscale + tailscale | Private network; all UIs and the API are tailnet-only by default | swaposd embeds `tsnet`. Joining uses short-lived single-use preauth keys. |
| VictoriaMetrics + vmagent | Host, container and swaposd metrics | node-exporter-style collector built into swaposd. |
| VictoriaLogs | Central logs (host, containers, agent transcripts metadata) | Same vendor as metrics; one query UI. |
| Qdrant | Agent memory + document index | Exposed via SwapOS memory MCP and docs MCP. Local embeddings (ONNX, fastembed) so no API cost. |
| OpenBao | Secrets | §8. |
| Plane | **Optional add-on**, not default | Heavy (many containers, several GB RAM). Open decision D4. |

Each app is an SwapOS **package** (§10): OCI image digest + manifest + health check
+ backup hook + migration notes.

## 6. Accounts and the session fabric (core feature)

### 6.1 Account pool
- An account = a credential set + provider + plan + limits. Types: Claude
  subscription (OAuth), Anthropic API key, Bedrock/Vertex, other providers later.
- Credentials live in OpenBao, never on disk in clear. swaposd materialises a
  per-account `CLAUDE_CONFIG_DIR` in tmpfs for each run.
- Usage per account: 5-hour, weekly and per-model windows, read from the
  provider's usage endpoint where available and from limit messages otherwise.

### 6.2 Unified sessions
- **Sessions belong to SwapOS, not to an account.** Transcripts live in one store
  (`/var/lib/swapos/sessions/<project>/<session>.jsonl`); every per-account config
  dir links its `projects/` to that store (the same idea as claude-swap's
  `run.shareHistory`). So any account can `--resume` any session.
- Each session has a **task ledger** maintained by swaposd from tool events
  (hooks): steps done, files changed, commits, open step. This is the source
  of truth for "where it stopped", independent of the model.

### 6.3 Limit handling and auto-switch
Full policy (triggers, filters, strategies, guards, config): **ADR-0005**.

1. Detect: soft `threshold` (global or per account, per window) stops new work on
   the account; `hard_threshold`, a limit message / HTTP 429 or a per-model limit
   moves running sessions too. Switches happen only at a turn boundary.
2. Checkpoint: flush ledger, mark the session `suspended(limit)`.
3. Pick the next account: filters (quota, model, expiry, schedule, concurrency,
   project pin) then a chain of strategies as tie-breakers — `best`,
   `reset-soonest` (5h / weekly / any), `expiring-first`, `fill-first`,
   `next-available`, `round-robin`, `cost-aware`. Guards: hysteresis, cooldown,
   reserve, dry run (`swapos policy test`).
4. Resume: `--resume <id>` under the new account with a generated continuation
   prompt built from the ledger ("done: …; next: …; do not redo").
5. **Sub-agents:** every suspended sub-agent/delegate is re-queued and resumed
   automatically, respecting a per-account concurrency cap (default 3).
6. No account available: wait for the earliest reset, probing periodically;
   notify the user.

Generalises the common "sleep until reset, then resume the same session id" wrapper
into a scheduler.

### 6.4 Context guard
- Tracks context size per session from the stream's usage fields.
- At a soft threshold (default 70 % of the model window): ask the agent for a
  handoff summary; at a hard threshold or on failure: swaposd builds the handoff
  from the ledger + memory itself.
- Starts a fresh session with: handoff, ledger, relevant memory hits, active
  skills. The old session is linked as parent.

### 6.5 Orchestration
- Commander / sub-agent / sub-session patterns are **playbooks**: declarative
  YAML workflows (intake → plan → approve → dispatch → review → merge → deploy),
  run by swaposd. Approval steps are real gates in the UI/CLI, not prompt text.
- Each sub-task gets its own git worktree and sandbox container.
- **Scheduling is owned by swaposd (ADR-0006):** every task, delegate, sub-agent
  and routine is a supervised job with its own cgroup and timers (stall, expected
  duration, max runtime, limit-reset wake-up, parent watchdog). Events go to the
  parent job, so a parent always learns that a child finished, stalled or overran.

### 6.6 Terms of service
Pooling several *consumer subscription* accounts of one person to get around usage
limits may conflict with the provider's terms. SwapOS ships the account pool for API
keys and team/enterprise plans as the supported path; multi-subscription switching is
opt-in, off by default, documented with this warning. Responsibility stays with the
user.

## 7. Token-free layer (preprocessor)

Runs inside swaposd before anything reaches a model, and as hooks around tool calls.

| Function | How | Accuracy guard |
| --- | --- | --- |
| Tool-output sandboxing | Large outputs (tests, logs, diffs, JSON) stored and FTS-indexed; the model gets a summary + handle and can query sections | Lossless: full output kept, retrievable |
| Deterministic compaction | Strip ANSI, collapse repeated lines, dedupe stack traces, keep failing tests verbatim | Rules have golden tests; failures/errors are never removed |
| Code context | Symbol graph (tree-sitter) answers "where / who calls" without reading files | Exact |
| Memory pre-fetch | Qdrant search for the task before the first turn; inject only top hits | Hits are cited, model can fetch more |
| Prompt cache awareness | Stable prefix ordering (system, skills, policies) to maximise provider cache hits | No content change |
| Script-able tasks | Routine ops (status, logs, usage, deploy steps from a playbook) run as code, no model | Exact |
| Optional local model | Small local model for classification/summaries | Off by default; never on the critical path |

Rule: **no lossy compression without a retrieval path to the original.** A
benchmark suite (task pass rate with and without each compressor) gates every
compressor; a compressor that lowers pass rate is not enabled by default.

## 8. Secrets — OpenBao

- **OpenBao** (Linux Foundation fork of Vault, MPL-2.0; Vault itself moved to the
  non-open BSL). KV v2 for credentials, transit engine for encrypting SwapOS state,
  short-lived tokens for agents and packages.
- Unseal: passphrase at first boot; TPM2-sealed key or remote KMS as options
  (design in ADR-003).
- Backups encrypted with **age**; git-stored config encrypted with **SOPS + age**.
- Agents never see raw secrets: swaposd injects them into the process env of the
  one tool that needs them, and redacts them from transcripts, logs and memory
  writes (pattern + exact-value redaction).
- Audit log of every secret read.

## 9. Built-in security skills and pipeline

Two layers, both on by default:
1. **Scanners (no tokens):** gitleaks (secrets), Semgrep CE (SAST), Trivy
   (images, IaC, dependencies), osv-scanner (dependency CVEs), language linters
   (gosec, bandit, …). Run as a pre-commit hook in agent worktrees and as a
   Forgejo Actions workflow on every PR. Results go to the PR and the UI.
2. **AI review skill:** runs on diffs that touch triggers (authn/authz, SQL,
   uploads, PII, money, crypto, network exposure), reads scanner output first, and
   reports findings as review comments.
Merge gate: a PR with unresolved high findings cannot be merged by an agent.
Offensive testing skills are **not** built in; possibly a separate opt-in package
with scope/consent gates.

## 10. Skills, policies and packages

- **SwapOS skill format** = the open Agent Skills layout (`SKILL.md` + files) plus an
  `swapos.yaml` with: id, version, source, provider compatibility, required tools,
  permissions, triggers.
- **Layers:** system → org → user → project. Merged by swaposd; the **adapter
  renders** them into what each agent understands (Claude Code: `.claude/skills`,
  generated CLAUDE.md fragments, hooks; Codex: AGENTS.md; …). So a rule lives in
  SwapOS once, even if a project's own CLAUDE.md lacks it.
- **Policies** (gates) are separate from skills: enforced by a `PreToolUse` hook
  that calls swaposd (`allow / deny / ask`), so they hold even if the model ignores
  a skill.
- **Packages and updates:** every skill, MCP server, built-in app and tool is a
  package with a manifest: source (GitHub repo + tag/commit or OCI digest),
  checksum, signature (cosign/minisign), license. `swapos update` shows a diff of
  versions, permissions and hooks before applying; every update can be rolled
  back. Third-party hooks and scripts are shown to the user before first enable.

## 11. Interfaces

- `swapos` CLI: `swapos project add`, `swapos session ls|attach|resume`, `swapos account
  add|ls|switch --strategy`, `swapos usage`, `swapos skill add <github-url>`,
  `swapos update`, `swapos logs`, `swapos doctor`.
- `swapos tui`: live dashboard — sessions, accounts and quota, resources, alerts.
- Web UI: same plus approvals, PR/scan results, playbook runs, usage charts.
- MCP server: lets claude.ai or any MCP client drive SwapOS (start sessions, query
  memory/docs, read usage). Auth via OAuth/token, tailnet-only by default.
- REST API: same functions for scripts. Public exposure on a server IP is
  possible but off by default and requires TLS + auth.

## 12. Observability and usage ledger

- Usage ledger per request: provider, account, model, project, session, input /
  output / cache-read / cache-write tokens, cost estimate. Source: the stream-JSON
  usage fields of each run (no proxy needed for Claude Code subscriptions); a
  proxy adapter for API-key providers.
- Metrics into VictoriaMetrics; logs into VictoriaLogs; dashboards in the Web UI.
- Alerts: disk > 90 %, memory pressure, account near limit, session stuck, failed
  backup.

## 13. Repository layout (proposal)

```
cmd/swaposd  cmd/swapos
internal/{accounts,sessions,ledger,context,scheduler,preproc,policy,skills,
          packages,secrets,metrics,mcp,api}
adapters/{claudecode,...}
web/                 # SvelteKit UI
image/               # Alpine image build (mkimage profiles, overlays)
packages/            # manifests for built-in apps and default skills
skills/              # default skills (security review, commander, ...)
docs/                # architecture, ADRs
```

## 14. Roadmap

| Phase | Scope |
| --- | --- |
| P0 | Repo, license, CI, ADRs 001–005, image build skeleton boots in QEMU |
| P1 (MVP) | swaposd + CLI; Claude Code adapter; unified sessions; account pool with auto-switch and sub-agent resume; usage ledger; Qdrant memory MCP |
| P2 | Context guard + handoff; preprocessor v1; policy hook; skills layers + `swapos skill add` |
| P3 | Built-in apps: OpenBao, headscale/tailscale, Forgejo + security pipeline, VictoriaMetrics/Logs |
| P4 | TUI and Web UI; MCP server; playbooks (commander mode) |
| P5 | Package updater with signatures/rollback; more adapters |
| Backlog | Bare-metal installer ISO, A/B updates, Plane add-on, GitLab add-on, local model |

## 15. Prior art (GitHub scan, 2026-11-23)

Stars/licence from the GitHub API on 2026-11-23. Features from READMEs, not tested.

| Project | Stars | What it is | Overlap with SwapOS | Missing vs SwapOS |
| --- | --: | --- | --- | --- |
| autonomous-ai/openharness ("Harness", Harness OS) | 1.5k, MIT, TS | Desktop/mobile command center for 14+ coding agents across machines (WebRTC relay, E2EE) + **Harness OS**: Fedora-based installable workstation OS booting into the `hn` TUI; needs a Harness account; open-hardware ESP32 device | Multi-agent, multi-machine, worktree per agent, OS image, updater | Laptop/workstation focus, not a headless server appliance; no account pool/limit switching, no secrets vault, no built-in git/CI security gate, metrics or shared memory found |
| affaan-m/ECC (Everything Claude Code) | 309k, MIT, JS | "Agent harness" bundle: 72 agents, 328 skills, hooks, memory, AgentShield scanning, adapters for Codex/Cursor/OpenCode/Gemini | Skills, memory, security scanning, multi-agent adapters | Not a runtime or OS: no session fabric, accounts, infra, monitoring |
| builderz-labs/mission-control | 6.5k, MIT, TS | Self-hosted control plane: dispatch tasks, review runs, track spend for Claude Code/Codex/OpenClaw | Dispatch, spend tracking, web UI | No OS image, account pool, secrets, git/CI |
| realiti4/claude-swap | 4.9k, MIT, Python | Multi-account switcher, auto-switch strategies, shared history | Account pool (§6) | Single machine, no session resume orchestration |
| kaitranntt/ccs · KarpelesLab/teamclaude | 2.9k · 0.5k, MIT | Account failover CLI · proxy rotating Max/API accounts | Account pool | Same |
| HKUDS/OpenHarness | 16k, MIT | Open agent harness with a personal agent | Agent runtime | Different scope (agent itself) |
| OpenSource03/harnss, saadnvd1/agent-os, lonetis/agentor, AgentHydra | ≤0.4k, MIT | Desktop/web UIs for many agents; agentor = Docker workers + GitHub/GitLab; AgentHydra = cost analytics per account | UI, sandboxes, usage analytics | No OS, no account pool resume |

Positioning: a **headless, self-hosted server appliance for running agent fleets
continuously** (account pool + resumable sessions + enforced gates + built-in
git/CI/secrets/monitoring/memory). No project found combines these; the space moves
fast, re-check before P1. Reuse instead of rebuild: ECC/Agent Skills as importable
packages; claude-swap and teamclaude as references for usage probes. The name must
avoid "harness" (taken by Harness OS, and Harness Inc. in CI/CD).

## 16. Open decisions

- D1 Name: **SwapOS** (decided). Free on 2026-11-23: swapos.dev, swapos.cloud, npm, PyPI, crates, Docker Hub, GitHub org `swapos-dev`. Not reserved yet.
- D2 License: Apache-2.0 (recommended; patent grant, permissive) vs AGPL-3.0.
- D3 Go confirmed as the main language.
- D4 Plane: optional add-on (recommended) or default.
- D5 Multi-subscription switching: opt-in with warning (recommended).
- D6 Where tasks are tracked: a new Plane project for SwapOS, or GitHub Issues
  (public project → GitHub Issues recommended).
