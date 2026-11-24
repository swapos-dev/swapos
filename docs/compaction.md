# Output compaction

`internal/compact` shrinks tool output (test runs, build logs, service logs, JSON)
before it reaches a model. The rules are deterministic and never remove a
signal line (an error, a failing test, a non-zero exit). The design rule is in
`docs/ARCHITECTURE.md` §7: no lossy compression without a path back to the
original, and a compressor that lowers task pass rate is not enabled by default.

## Rules

Applied in this order by `compact.Default()`:

| Rule | What it does |
|---|---|
| `ansi` | Strips ANSI/VT escapes and keeps the text after the last CR (progress bars collapse to their final state). |
| `trailing-space` | Trims trailing whitespace; a run of 3+ blank lines becomes one blank line. |
| `repeat` | Collapses 3+ identical consecutive lines into the first line and a marker. |
| `near-repeat` | Collapses 5+ consecutive lines that are equal after masking numbers, hex and UUIDs. Keeps the first and last line. |
| `stacktrace-dedupe` | Replaces a repeated Go goroutine, Python traceback or Java/JS `at` block with a marker. |
| `passing-tests` | Collapses runs of 3+ passing-test lines (go test, pytest, jest). Lines of failing tests are kept. |

After the rules, `Compact` applies the optional line cap (`Options.MaxLines`).
The cap keeps the head and tail and drops the middle, except signal lines.

Guards:

- A rule that removes a signal line is discarded for that input (not recorded in `Applied`).
- Input that is valid JSON is returned unchanged.
- Compacting the output again changes nothing (idempotence, checked by the unit tests).

## The gate

`internal/compact/bench` replaces task pass rate with an offline proxy, fact
retention. Each corpus case lists facts a model needs to solve the task (a
failing test name, `file:line`, an error message, an exit code, a warning). A
fact is kept when it occurs verbatim in the compacted output. Nothing is sent
to a model and nothing leaves the machine.

`Gate` runs two things with `MaxLines: 200`, the cap the tool-output sandbox uses:

1. the full `compact.Default()` chain;
2. each default rule alone.

A rule set passes when no fact is missing. The test `TestGate` compares the
Markdown report with `internal/compact/bench/testdata/report.golden`, so a
change in reduction appears in review as a diff of that file.

Run the gate from the repo root:

```sh
go test ./internal/compact/bench/                       # gate + golden report
go test ./internal/compact/bench/ -run TestGate -update  # rewrite the golden report
swapos compact bench                                    # Markdown report; exit 1 if the gate fails
swapos compact bench --json                             # same, as JSON
swapos compact bench --corpus DIR                       # another corpus
```

Manual check of one input:

```sh
go test ./... 2>&1 | swapos compact -
swapos compact build.log
```

`swapos compact` prints the compacted text on stdout and a one-line summary
(bytes, lines, applied rules) on stderr.

## Adding a corpus case

1. Add `internal/compact/bench/corpus/<case>.txt` with the raw output, realistic
   and between 50 and 2000 lines. Use `example.org` for every host name. Keep
   IPs, emails, tokens and the maintainer's machines out of it: this repo is public.
2. Add `internal/compact/bench/corpus/<case>.facts`, one fact per line. Each fact
   must be an exact substring of the `.txt` file (tabs included). Lines starting
   with `#` and blank lines are ignored. Prefer facts that a model would need to
   answer the task: the failing test name and its message, the first compiler
   error, the exit status, the one warning that matters. Do not list every line.
3. Run `go test ./internal/compact/bench/ -run TestGate -update` and review the
   diff of `testdata/report.golden`.

A fact that is missing from the output is a finding about the rules, not a reason
to drop the fact. Report it first (see below).

## Gate history

The first run of the gate failed: in case `mixed-service-log` the 200-line cap dropped
a `WARN` line in the middle of the log, because `warn` was not a signal keyword. `warn`
(and so `warning`) is now in `IsSignal`, the cap keeps such lines, and `TestGate` is a
hard failure again.

## Future work

The offline gate does not measure task success. A model-based pass-rate benchmark
(task with and without each compressor, scored by a grader) is future work and needs
its own design, budget and approval. The fact-retention gate is the cheap check that
runs on every change.
