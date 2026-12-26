# Benchmark log format, version 1

One append-only log per attempt at one task. `bench/tools/record.py` writes it while the benchmark runs; both adapters (`harness_bench/run.py`, `pawbench/run.py`) use it. goh is only observed: its source and its requests are untouched.

```
bench/results/logs/<run>/manifest.json      what the run used: one entry per started benchmark process
bench/results/logs/<run>/index.jsonl        one line per finished attempt
bench/results/logs/<run>/<benchmark>/<task>/attempt-<n>/
    events.jsonl                            one event per line
    summary.json                            totals and checks, computed from events.jsonl alone
    blobs/<sha256>.gz                       long texts and files, each stored once per attempt
    live.json                               only while running: the reply being generated now
```

An attempt with no `task_end` was interrupted. A rerun gets the next number, so attempts never mix; use the highest one.

```sh
python3 bench/tools/logcheck.py bench/results/logs/log1     # check every task's latest attempt
python3 bench/tools/live.py                                 # http://127.0.0.1:4330
```

`logcheck.events(folder)` loads a log, `logcheck.full(folder, value)` returns the whole text of a field, `logcheck.blob(folder, name)` returns a blob's bytes.

## Fields on every event

| Field | Meaning |
|---|---|
| `v`, `seq` | Format version; position in the log from 1, no gaps |
| `ts`, `mono_ms` | When the line was written: UTC, and milliseconds since the task began, never going back |
| `run`, `benchmark`, `task`, `attempt`, `read_policy` | `score-only` tasks are kept to test later changes on unseen work: nobody improving goh may open them |
| `session`, `parent_session`, `turn` | goh's session, the parent's for a subagent, goh's turn number **from 0** |
| `id`, `parent` | This event, and the one that caused it: request → reply → tool call → tool result → file change |
| `source` | Who saw it: `proxy`, `host`, `container`, `runner`, `grader`, `model_server`, or `goh` for what only goh says |
| `type`, `data` | Below |

A text over 2,000 characters is `{"blob", "bytes", "preview"}`. `*_ms` fields named start, end or first are on the `mono_ms` scale. `at` is goh's own clock inside the container, which can differ from the host's by some tenths of a second: do not subtract one from the other.

Secrets (bearer tokens, common API key shapes, secret-looking environment values of this machine) become `[redacted]` before anything is written. HTTP headers are not logged. A file's `sha256` is of the real file; `blob` differs from it only if something was redacted.

## Where it is recorded

- **Model traffic: on the host, next to the model server**, not in the container. Harness-Bench's own proxy passes replies on in blocks of 64 KB, so times taken inside the container are wrong. The relay forwards bytes first and parses a copy. For Harness-Bench the body is therefore what the model received, after the benchmark set temperature, reasoning and token limits.
- **Files:** the shared folders are compared after every tool call, before and after each round, and before grading. A change belongs to the call that was running when the file was last written (`attributed_by: time`).
- **Processes:** `entrypoint.py` lists the container's processes every second.
- **goh:** its `--format json` stream and session journal, read every 20 ms and always before a model request is logged.

## Events

Each has one real example, shortened, from the trial runs of 26 December 2026.

<!-- examples -->

## summary.json

`time_ms` splits the whole task. Where two things overlap, the first of this list counts: model generating, model waiting (request sent to first byte), tools, goh (its process ran and none of the others did), container, grading, recorder, setup, and `unexplained`. `cost_usd` is what the tokens would cost on Claude Haiku 5.5.

`checks` are the consistency checks:

| Check | Passes when |
|---|---|
| `ended`, `order` | The log has an end; `seq` has no gap and `mono_ms` never goes back |
| `requests_paired`, `tool_calls_paired` | Every request has a reply or a recorded cut-off; every call a result, unless `task_end` lists it as unfinished |
| `tokens` | Totals equal Harness-Bench's own `provider_trace` |
| `sources_agree` | goh's token records and tool calls match the traffic. Known harmless kinds are listed in `mismatches` with `explained: true` |
| `time_explained` | At most 5% of the time is unexplained |
| `files_rebuild` | The starting files plus every logged diff give the final files |
| `blobs`, `requests_rebuild` | No blob is missing or damaged; every request body can be read back |
| `recorder` | The recorder had no errors |

## Not recorded

- **goh's own token estimate for each request.** goh reports it only when it compacts (`compaction.before`). Requests carry the real prompt tokens, bytes per part, and the thresholds worked out from goh's configuration.
- **Exit codes and commands of processes shorter than a second,** beyond the shell calls goh reports. Only a parent process can see an exit code.
- **What a file looked like between two writes in quick succession.** If a second call overwrites a file before the first was looked at, only the second version is stored; the first is in the call's arguments.
- **Reasoning tokens as a number.** The model server does not report them. The reasoning text is complete.
- **goh's waits inside a tool,** such as time to the first output line. Only start, end and output are known.
