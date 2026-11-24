# ADR-0011: Built-in services start by themselves and are bound to the session lifecycle

- Status: proposed
- Date: 2026-11-24
- Amends: ADR-0007 section 1 "Isolation" (one collection per project becomes one collection per
  kind, separated by a mandatory payload filter)

## Context

SwapOS ships tools an operator would otherwise wire by hand: code graph, library docs, task
tracker, agent memory, document store, git hosting, prompt skills, host monitoring and agent
monitoring. ARCHITECTURE section 5 lists the apps and section 10 the package idea, ADR-0007
sketches the memory manager and the driver model, ADR-0009 and ADR-0010 deliver hooks. What is
missing is the rule that ties them together: how a tool is declared, who starts it, and how it is
attached to a session so that nobody has to remember to use it. A rule that lives only in a
prompt ("search memory first") is skipped when the model forgets or the context is compacted.

## Decision

1. **A service is a package that declares what it provides and when it runs.** The package
   manifest (ARCHITECTURE section 10) gains three blocks:
   - `provides`: capability classes, for example `memory`, `docs-store`, `docs-lookup`,
     `code-graph`, `tracker`, `forge`, `metrics`, `logs`, `prompt-skill`. Jobs and policies ask for
     a class, never for a vendor name or a connector id (ADR-0007 driver model).
   - `bindings`: lifecycle events the service hooks into: `session.start`, `job.dispatch`,
     `pre-compact`, `session.end`, `job.done`, `job.failed`, `git.commit`, `git.merge`, `timer`.
   - `needs`: secrets (OpenBao paths), network egress, a health probe, a backup hook.
2. **`swaposd` is the service manager.** On boot it reads the installed packages, starts them in
   dependency order (secrets, then storage, then drivers, then the rest), probes health, and
   restarts or reports. A package marked `core` (memory, secrets, metrics) blocks the daemon's
   ready state when unhealthy. Optional packages degrade: the job runs and the brief says which
   service is down. No operator command is needed to "enable" a service that is installed.
3. **Bindings run in the runtime, not in the prompt.** Every job and every interactive session goes
   through the runtime and the managed hooks (ADR-0009, ADR-0010), so one mechanism covers a
   session the user opens, a task switch, and a delegate:
   - `session.start` and `job.dispatch`: bound services return a context fragment. The memory
     service returns the project's latest decisions, lessons and task-relevant hits; the tracker
     returns the open work item; the code graph returns how to query it. Fragments are capped and
     passed through the token-free layer; the full data stays behind the MCP driver.
   - `pre-compact`, `session.end`, `job.done`, `job.failed`: the memory service writes one
     self-contained record (what, why, where, date). If the agent cannot answer (limit, kill),
     `swaposd` builds the record from the transcript and ledger and flags it for review. A record
     is never silently dropped.
4. **Memory is separated by metadata, enforced by the driver.**
   - Two Qdrant collections: `swapos-memory` (agent memory) and `swapos-docs` (documents and
     files). Every point carries `project`, `type`, `module`, `date`, `tags`; documents add
     `source` and `sha`. `project` and `type` have payload indexes.
   - The memory and docs drivers add `project = <the job's project>` to every read and write.
     The model cannot omit or change it. Cross-project reads exist only as an explicit,
     policy-gated query that the user turns on.
   - Secrets and end-user personal data are rejected by a filter before any write (ADR-0007).
   - Embeddings are local (ARCHITECTURE section 5), so memory costs no API tokens.
5. **Tracker is a capability class with adapters.** Interface: list, get, create, update, comment,
   transition. First adapters: GitHub Issues and Forgejo Issues (no extra stack). Later: Plane,
   Linear, Jira. A project names one tracker and one project id. Two-way sync between trackers
   is out of scope.
6. **Git hosting is built in, GitHub is a peer.** Forgejo is the local forge. A project can mirror
   to GitHub and open pull requests there through a forge adapter. The token lives in OpenBao and
   is injected per job (ARCHITECTURE section 8).
7. **Third-party and external services are opt-in by policy.** A service whose queries leave the
   host (library-docs lookup, a hosted tracker) declares `egress` in its manifest. It stays off
   until a policy allows it for the project, and the audit log records its use.
8. **Monitoring.** Host: VictoriaMetrics and VictoriaLogs with the built-in collector. Agent: the
   usage ledger, job states, signals (`limit.*`, `job.*`, `tool.*`, `approval.*`) and, where the
   agent offers it, its own telemetry export. Alerts: disk, memory, account near limit, session
   or job stalled, failed backup, driver unhealthy.
9. **Third-party skills are packaged, not copied.** Before a skill (for example a prompt-writing
   skill) is bundled, its source repository and license are checked. If the license does not
   allow redistribution in this repository, SwapOS ships its own skill with the same job and
   links to the original.

## Not decided here

- The default tracker (open decisions D4 and D6 in ARCHITECTURE section 16). This ADR needs only
  that the adapter interface exists.
- Whether the library-docs service is on by default. Recommendation: off until a policy allows it.
- Multi-tenant isolation of the memory collections beyond `project`.

## Consequences

- Adding a tool is writing a manifest and a driver, not editing prompts or hook files.
- ADR-0007's "one collection per project" is replaced. Cost: a bug in the driver filter would leak
  across projects, so the filter has its own test suite and a second-project negative test in
  CI. Gain: one collection to back up, size and migrate, and no collection explosion.
- The daemon becomes a service manager, so it needs dependency ordering, health probes and a
  documented degraded mode before any service package can rely on it.
- A write-back that comes from the transcript is lower quality than one the agent writes; the
  review flag keeps that visible.
