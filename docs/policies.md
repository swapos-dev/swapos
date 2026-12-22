# Policies

Policies are rules that gate an agent's tool calls. A `PreToolUse` hook
(`swapos hook pretooluse`, ADR-0009) evaluates them and answers `allow`, `ask` or
`deny`, so they hold even if the model ignores a skill (ARCHITECTURE §10).

**Policies are a guard rail, not a boundary.** They catch the common, careless and
obvious cases. A shell command can be written in more ways than any pattern list can
cover. The security boundary is the sandbox the agent runs in (container, user,
network, file system); policies sit on top of it. See [Limits](#limits).

## Files and layers

Policy files are YAML, `*.yaml` or `*.yml`, read from these directories and merged
in this order (later layers come after earlier ones):

| Layer | Directory |
| --- | --- |
| system | `/etc/swapos/policies.d/` |
| user | `$XDG_CONFIG_HOME/swapos/policies.d/` (default `~/.config/swapos/policies.d/`) |
| project | `<hook cwd>/.swapos/policies.d/` |

- Files in one directory are read in lexical order. Missing directories are fine.
- The project layer also covers every parent directory of the hook's working
  directory (and `$CLAUDE_PROJECT_DIR`). The hook's cwd follows `cd`, and without
  this a project's gates would stop applying as soon as the agent entered a
  sub-directory.
- `SWAPOS_POLICY_PATH` (colon-separated directories) replaces the whole search path.
  Tests and operators who want a fixed set use it; every directory then counts as one
  layer, in the order given. It is ignored when the hook runs as a job (below).
- Policies are loaded on every hook call; nothing is cached.

**Hooks running as a job (ADR-0014 §4).** swaposd sets `SWAPOS_JOB_ID` in the
environment of every job's agent processes. A hook is in *job mode* when
`SWAPOS_JOB_ID` is non-empty **or** its effective uid is listed in
`/etc/swapos/job-uids` (one decimal uid per line, `#` comments).

The variable alone is not enough: a job can set environment for its hooks through
a project `.claude/settings.json` `env` key, blank `SWAPOS_JOB_ID` and point
`SWAPOS_POLICY_PATH` at a permissive file. The marker file closes that. It is
written by the image or installer for `job_user` (the image task creates it) and
counts only if it is root-owned, not a symlink, not writable by group or others,
and every parent directory is root-owned and closed to others. (Comparing the euid
with the state dir owner does not work: the job's own state dir is owned by the job
uid.)

**Fail closed.** If the marker cannot be trusted (missing, wrong owner or mode, a
symlink, unreadable) but `/etc/swapos` exists, any non-root euid is treated as a
job, so breaking or deleting the marker cannot switch the gate off. A trusted
marker that does not list the uid, and euid 0, are not job mode. A machine without
`/etc/swapos` (the non-root dev harness) keeps today's behaviour. The daemon
refuses to start with `job_user` unless the marker lists its uid.

In job mode, `~` in a rule's `match.path` means the job's own HOME, as swaposd set
it (`<job_home_root>/<job-id>`), not `$HOME` (a job can set `HOME` for its hooks; a
rule on `~/.ssh/**` must not move with it). The hook finds it without the job's
environment: swaposd records it in `/run/swapos/job-home/<job-id>` (root-owned,
closed to the job user; the directory and the file are checked like the system
policy layer), and the hook takes the job id from its own cgroup, which a job
cannot leave, not from `$SWAPOS_JOB_ID`. When there is no trusted record, `~` is
the passwd home of the euid. Outside job mode `~` is `$HOME` as before.

- `SWAPOS_POLICY_PATH` is **ignored**.
- The system layer `/etc/swapos/policies.d/` is the only trusted layer. It is read
  only if the directory and every file in it are owned by root, are not writable
  by group or others, and are not symlinks, and no parent directory is writable by
  someone else (a sticky directory such as `/tmp` is accepted). Otherwise loading
  fails and the hook answers `ask`. Put operator `allow` rules there; the image
  keeps `/etc/swapos` root-owned.
- The user layer (`$XDG_CONFIG_HOME`, `~/.config`; the job's HOME) and the project
  layer are untrusted, like the project layer today: they can add `ask` and
  `deny` rules, but `allow` is a load error and they cannot redefine another
  layer's rule.

Outside a job (a person's own machine, the dev harness) nothing changes.

**Project policies cannot `allow`.** A repository is untrusted input: if it could
ship `allow` rules, cloning it would pre-approve tool calls. A project rule with
`decision: allow` is a load error. Project rules can only add `ask` and `deny`.

## Format

```yaml
version: 1                       # required, must be 1
rules:
  - id: no-force-push            # required; letters, digits . _ -
    description: "Force-push rewrites shared history."
    tools: [Bash]                # required; tool_name globs; "*" and MCP names work
    match:                       # optional; all given matchers must match (AND)
      command: ['git push * --force*']     # Bash tool_input.command, glob list (OR)
      command_regex: ['^git push (.* )?-f( |$)']  # RE2, list (OR)
      path: ['/etc/**', '**/.env*']        # file_path / path / notebook_path
      field: {url: ['http://*']}           # any top-level string field of tool_input
    decision: deny               # required: allow | ask | deny
    reason: "Force-push needs a human"
    overridable: false           # default false
```

Decoding is strict: an unknown key, a wrong type, a bad regex, a duplicate YAML key or
a second YAML document is an error. A rule with no `match` applies to every call of
its tools.

### Globs

- Tool names, `command` and `field` values: `*` matches any run of characters
  (including `/` and spaces), `?` one character. No classes, no escapes.
- `path` globs are `/`-aware: `*` and `?` stay inside one path segment, `**/` matches
  any number of directories (including none), and a trailing `/**` matches the
  directory and everything below it. `/etc/**` matches `/etc`, `/etc/hosts` and
  `/etc/ssh/sshd_config`, not `/etcetera`. `**/.env*` matches `.env` and
  `/any/where/.env.local`. A leading `~/` is the home directory.
- Paths are cleaned before matching (`/tmp/../etc/x` → `/etc/x`), relative paths are
  also tried against the hook's cwd, and symlinks are resolved on a best-effort basis
  (for a file that does not exist yet, its directory is resolved).

### Matching a Bash command

The `command` and `command_regex` matchers do not look at the raw string only. The
command line is split into simple commands and each is normalized:

- split on `;`, `&&`, `||`, `|`, `|&`, `&`, newlines, and into the bodies of `$( … )`,
  backticks, `<( … )`/`>( … )`;
- quotes and backslashes are removed (`g"i"t push "-f"` → `git push -f`), repeated
  whitespace is collapsed;
- leading `VAR=value`, reserved words (`if`, `then`, `do`, `!`, …) and wrappers
  (`sudo`, `doas`, `env`, `command`, `exec`, `nohup`, `time`, `nice`, `timeout`,
  `xargs`, …) are stripped, with their options;
- the directory part of the binary is dropped (`/usr/bin/git` → `git`);
- `git -C dir -c k=v …` global options before the subcommand are dropped;
- `sh|bash|zsh|dash|ksh|ash -c '<string>'` and `eval <args>` are parsed again.

A `deny` or `ask` rule matches if **any** simple command matches, or a whole pipeline
(`curl … | sudo bash` is tested as `curl … | bash`), or the whole line with collapsed
whitespace. When both `command` and `command_regex` are given, one candidate must
satisfy both.

An `allow` rule is stricter, because a wrong `allow` skips a human check: it matches
only if **every** simple command in the line matches, and never when the tokenizer
flagged the line as complex (redirections, subshells `( … )`, background `&`,
heredocs, compound commands, unbalanced quotes, `$'…'`). `git status; rm -rf x` is
therefore not allowed by `command: ['git status*']`.

An `allow` also refuses any segment where normalization removed something: git global
options (`git -c core.fsmonitor=… status`), leading `VAR=value` (`LD_PRELOAD=… git
status`), a wrapper (`sudo`, `env`, `nohup`, `timeout`, `xargs`, …) or a binary given
with a directory (`./git`, `/tmp/x/git`). Such a segment does not match, whatever
the rule says, so the person is asked. An unknown flag on a known wrapper makes the
line complex. `deny` and `ask` rules, in contrast, see both the normalized and the
as-written form of every segment.

`env -S 'string'` / `--split-string` and `sh -c` style invocations are parsed as
nested commands; if a shell invocation cannot be understood (for example
`bash -oc …`) every later word, and every run of later words, is tried as a command
and the line is complex. Nesting deeper than 8 levels stops the parser but keeps the
remaining text as a candidate for `deny`/`ask` and makes the line complex.

An `allow` rule with `path` matchers matches only if every populated path field
(`file_path`, `path`, `notebook_path`) matches, both as an absolute path and after
symlink resolution. `deny`/`ask` match if any spelling matches. A tool input where a
field a rule inspects (`command`, a path field, a `field` key) is present but not a
string is an evaluation error, so the hook asks.

## Evaluation

Every rule that matches contributes its decision. The strongest wins:
**deny > ask > allow**, the same order Claude Code uses. If no rule matches, the hook
answers `{}` (no decision) and the agent's own permission flow applies. `allow` only
ever comes from an explicit rule. The reason lists the rules at the winning level:
`swapos policy deny: no-force-push (Force-push needs a human)`.

### Ids and overriding

Rule ids are unique across all layers. A later **system, user or
`SWAPOS_POLICY_PATH`** layer may redefine an id from an earlier layer only if the
earlier rule has `overridable: true`; the new rule replaces it (and decides for itself
whether it is overridable). Redefining a non-overridable id, or an id twice inside one
layer, is an error.

**The project layer can never override anything**, whatever `overridable` says: a rule
id that already exists in an earlier layer is a load error (the hook answers `ask`).
`overridable` is a delegation between trusted layers; a repository is untrusted and
could otherwise neutralize a system rule by reusing its id with a pattern that never
matches. A project can only add new ids.

## Failure behaviour

Policies fail safe (ADR-0009 §5). Any of these makes the hook answer **`ask`** with the
problem as the reason, never `allow` and never a crash:

- a policy file or directory that cannot be read, is larger than 1 MiB, or is invalid
  (the message names the file);
- a duplicate or illegally redefined rule id; a project rule that allows;
- a `tool_input` that is not a JSON object;
- a handler timeout (`SWAPOS_HOOK_TIMEOUT`, default 5 s) or panic.

Missing directories and empty files are not errors.

## Commands

```
swapos policy check [--cwd DIR]
    Load and validate every layer; print each effective rule with its layer and file.
    Exit 1 and list every problem if anything is wrong.

swapos policy test --tool Bash --input '{"command":"git push -f"}' [--cwd DIR]
    Dry run. Prints the decision, the reason and the matched rule ids.
```

`packages/policies/default.yaml` is a set of conservative example rules (force-push,
push to main, `rm -rf /`, pipe-to-shell, secrets writes, `git reset --hard`). Nothing
installs it; copy it into one of the directories above and edit it.

## Audit

Every decision of the policy hook is recorded: `allow`, `ask`, `deny`, and `error` (a policy
file or tool_input that could not be loaded or evaluated, where the hook answers `ask`). A call
that no rule matched is not recorded.

**What a record holds** (one JSON line): `time` (UTC), `session_id`, `agent_id`, `tool_use_id`,
`tool`, `cwd`, `decision`, the matched `rules` (id, decision, source file), `reason`,
`input_sha256` (SHA-256 of the raw `tool_input`) and `summary`: the one most telling field,
which is `command` for Bash, `file_path` for Read, Write and Edit, `url` for WebFetch, empty for
other tools, cut to 512 bytes.

**What it does not hold:** the full `tool_input`. File contents, edit bodies and everything
else in it are not stored, only the digest (to match a record to a transcript) and the summary.
A summary can still contain a secret that was typed into a command line, so the files are `0600`
in a `0700` directory and are not meant to be shared as they are.

**Where it goes.** The hook posts the record to the daemon (`POST /v1/audit`, 750 ms timeout),
which appends it to `<state_dir>/audit/policy.jsonl`. If `SWAPOS_SOCKET` is not set, the daemon
is down or slow, or it refuses the record, the hook appends the line to
`<state_dir>/audit/policy-fallback.jsonl` instead. Files are created `0600` in a `0700`
directory, opened append-only, one write per line, and a symlink at the file path is refused. If
even that fails, the hook prints one line to stderr and goes on.

Auditing never changes the decision and never waits longer than the timeout above. A broken
audit log loses records; it does not turn a `deny` into an `allow` or an `ask`.

**Reading it:** `swapos audit [--session ID] [--decision D] [--since 1h] [--limit N] [--json]`
or `GET /v1/audit` (`docs/api.md`). Both files are merged by time; lines that cannot be parsed
are skipped and counted. Nothing rotates or prunes the files yet.

**Fallback import (ADR-0014 §6).** When a job ends, the daemon can import
`<job_state_dir>/<job-id>/audit/policy-fallback.jsonl` with `audit.ImportJobFallback`.
The file is job-written, so it is untrusted: it is opened through an `os.Root` of the job
state dir with `O_NOFOLLOW|O_NONBLOCK` (a symlink or FIFO is refused), must be a regular
file, and is read up to 8 MiB and 20 000 lines, 64 KiB per line. Each valid line becomes a
record with `unverified: true` and `job_id` set by the importer (what the file claimed is
overwritten); invalid lines are counted and skipped.

**Known limit.** Without `job_user` (see `docs/swaposd.md`) jobs run under the same uid as the daemon. An agent that runs shell commands can
therefore read the audit files, and can post forged records to the daemon's socket or append to
the fallback file. The log is evidence of what the hook saw in a normal run, not a tamper-proof
trail. Running each job as its own user is future work.

## Limits

Be honest about what a text-level policy cannot see:

- **Nothing is executed or expanded.** Variables (`$CMD push -f`), globs, aliases,
  shell functions, `$'\x67it'`, brace expansion and anything computed at run time are
  invisible. `git push -f` hidden in a script file (`./deploy.sh`), a Makefile target,
  `find -exec`, `python -c`, `ssh host '…'` or another interpreter is not seen.
- **Wrappers are a list.** Unknown wrappers are not stripped; unknown tools that run a
  command given as an argument are not followed.
- **Rules match the spelling, not the effect.** `git push origin +main`, `git push
  --mirror` or editing `.git/config` to set a refspec all force an update without
  `--force`; write rules for the cases you care about, and expect gaps.
- **Complex lines are matched on a best effort.** Heredoc bodies are parsed as commands
  (this can cause false positives, which only raise a prompt).
- **Paths.** Symlink resolution is best effort and racy; hard links and bind mounts are
  not seen. Only Read/Write/Edit-style tool fields are checked, not paths inside a Bash
  command.
- **Hook delivery decides who can switch the hook off.** On the image the hooks come from a
  root-owned managed settings file with `allowManagedHooksOnly`, so a job cannot disable them with
  a project or local settings file. With `hooks.delivery: flag` (other hosts) they come from
  `claude --settings`: that resists project and local settings, but not a managed policy or a
  process that edits the settings outside the job. A job that runs as root can replace the managed
  file; see `docs/swaposd.md` and ADR-0010.
- **A `deny` can be bypassed by anything that does not go through the hook**: another
  agent, a different tool, or a process the agent starts earlier.

Use policies to stop mistakes and to make risky actions visible. Use the sandbox
(unprivileged user, read-only mounts, no network, no credentials) to contain an agent.
