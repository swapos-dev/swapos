# Tool-output sandbox

Implements the "tool-output sandboxing" row of ARCHITECTURE §7 on top of the hook
protocol of ADR-0009. Large `Bash` output is stored in full; the model gets a
compacted version (`internal/compact`) plus a handle it can read from. Nothing is
lost: compaction always has a retrieval path to the original.

## What is stored

For a `Bash` call whose `stdout` + `stderr` is larger than the threshold (8192 bytes,
`SWAPOS_OUT_THRESHOLD`), each non-empty stream becomes one record: handle
(`out_` + 12 hex), time, session id, tool-use id, command, stream, size, line count
and the full text. The text is also split into chunks of about 40 lines and indexed
with SQLite FTS5.

Not handled in v1: other tools, images (`isImage`), and failed calls (the tool
response is then a plain string). These pass through unchanged.

## Where, and who can read it

`$SWAPOS_STATE_DIR/outputs.db`, else `$XDG_STATE_HOME/swapos/outputs.db`, else
`~/.local/state/swapos/outputs.db`. The directory is created with mode 0700 and the
file with 0600.

**Treat the database as sensitive.** It holds whatever commands printed, which can
include tokens, passwords and personal data. It never leaves the machine and is not
scrubbed. Do not back it up to shared places.

## Retention

Pruned on every write: records older than 7 days (`SWAPOS_OUT_MAX_AGE`, a Go
duration such as `72h`) are deleted, then the oldest records until the total is at
most 512 MiB (`SWAPOS_OUT_MAX_BYTES`). The record just written is never pruned.

## What the model sees

The `stdout` and `stderr` fields are replaced by the compacted text (cap 200 lines,
error and failing-test lines are always kept) and a footer:

```
[swapos: full stdout stored as out_1a2b3c4d5e6f (5280 lines, 301442 bytes); read with: swapos out show out_1a2b3c4d5e6f --lines A:B | swapos out search out_1a2b3c4d5e6f "<words>"]
```

`interrupted` and `isImage` are copied unchanged. If compaction would not make the
output at least 20% smaller, the output is left as is and only a note with the
handle is added. If storing fails, the output is left as is and a short error note is
added (ADR-0009 §5). Output is never replaced before it is safely stored.

## Reading it back

```
swapos out list [-n 20]
swapos out show <handle> [--lines A:B]      # 1-based, inclusive, clamped
swapos out search [<handle>] <query> [-n 10]
```

Search treats the query as plain words (all must match, any FTS syntax is quoted),
and prints the line range of each matching chunk with a snippet. Without a handle it
searches all stored outputs. An unknown handle exits with status 1.

## Claude Code hook entry

```json
{
  "hooks": {
    "PostToolUse": [
      {
        "matcher": "Bash",
        "hooks": [{ "type": "command", "command": "swapos hook posttooluse" }]
      }
    ]
  }
}
```
