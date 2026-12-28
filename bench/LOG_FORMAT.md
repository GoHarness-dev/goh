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

A whole line:

```json
{"v": 1, "seq": 19, "ts": "2026-12-26T03:35:19.692Z", "mono_ms": 5699.9, "run": "trial1", "benchmark": "harness-bench", "task": "028-excel-like-cleaning", "attempt": 1, "read_policy": "read", "session": "20261226T033515-f2ff3d55d82eb7dcf3db410f", "parent_session": null, "turn": 0, "id": "e19", "parent": "e17", "source": "goh", "type": "tool_call", "data": {"call_id": "call_o86hdfon", "name": "read_file", "arguments": "{\"path\":\"/workspace/messy_sales.csv\"}", "at": "2026-12-26T03:35:20.117639418Z", "same_call_before": 0, "files_changed_since_same_call": null}}
```

Below, only `data`.

### Run and task

**`task_start`** (runner). The task begins: chunk, limits, difficulty, domain. `limits` has goh's compaction thresholds, worked out from its configuration.

```json
{"chunk": "trial1-read-01", "limits": {"context_window": 32768, "output_budget": 8192, "max_agent_turns": 60, "timeout_s": 600, "goh_time_limit_s": 570, "compact_at_tokens": 20480, "compact_at_tokens_first_request": 16384, "margin_tokens": 4096}, "title": "Excel-like sales table cleaning", "domain": "Data Analytics", "difficulty": "easy", "task_time_limit_s": 1800, "prompts": 1, "required_files": ["cleaned_sales.csv", "…"]}
```

**`files_start`** (host). Every file before the agent starts, with its hash and content.

```json
{"files": [{"path": "workspace/customer_dictionary.csv", "sha256": "0b470d8511bfc113b9c77f4a775368947a962ceb0a029f014d333cafd7c79bcb", "bytes": 209, "blob": "0b470d85…"}, "…"]}
```

**`round_start`** (runner). One prompt is given to a fresh goh process. Some tasks have several.

```json
{"round": 1, "prompt": {"blob": "4411ebb9…", "bytes": 3629, "preview": "You are cleaning a messy sales export fo…"}}
```

**`container_step`** (container). `entry`, `goh_start`, `goh_exit` with goh's exit code.

```json
{"what": "entry", "t": 1798256115.6735058}
```

**`span`** (runner, grader). A stretch of time: `setup`, `container`, `recorder`, `grading`.

```json
{"name": "setup", "start_ms": 0.3, "end_ms": 654.7}
```

**`agent_start`** (goh). goh's run begins.

```json
{"name": "run_started", "at": "2026-12-26T03:35:15.684606166Z", "data": {"agent": "build", "agent_mode": "build", "model": "qwen3.5:4b", "profile": "", "project": "/workspace", "protocol": "chat_completions", "reasoning_effort": "medium"}}
```

**`agent_end`** (goh). goh's status, outcome and reason.

```json
{"name": "run_finished", "at": "2026-12-26T03:44:41.585457876Z", "data": {"duration_ms": 566326, "operation": "run", "outcome": "verified", "run_id": "4fc4480963be62bda8b55a1fd4a5d197", "status": "completed", "total_tokens": 495017, "verification_detail": {"change_tracking": "known", "evidence": {"source": "shell", "command": "cd /workspace && python3 -c \"import json; f=open('reject_summary.json'…", "kind": "run", "passed": true, "exit_code": 0, "revision": "25baec6d…"}}}}
```

**`outcome_detail`** (goh). The same from its journal, with verification detail.

```json
{"at": "2026-12-26T03:44:41.584Z", "journal": "run_finished", "data": {"duration_ms": 566326, "operation": "run", "outcome": "verified", "run_id": "4fc4480963be62bda8b55a1fd4a5d197", "status": "completed", "total_tokens": 495017, "verification_detail": {"change_tracking": "known", "evidence": {"source": "shell", "command": "cd /workspace && python3 -c \"import json; f=open('reject_summary.json'…", "kind": "run", "passed": true, "exit_code": 0, "revision": "25baec6d…"}}}}
```

**`files_end`** (host). Every file as the grader gets it.

```json
{"files": [{"path": "workspace/clean_sales.py", "sha256": "65553d4c305f9419fe16b838ae2ffe6b41a45980e8080b5edc90d687925c3d43", "bytes": 14425, "blob": "65553d4c…"}, "…"]}
```

**`task_end`** (runner). Status; `ended_by`: `goh finished`, `turn limit`, `time limit`, `stuck loop`, `context limit`, `compaction failed`, `model error` or goh's status; unfinished calls; workspace changes against the task's rules.

```json
{"status": "completed", "unfinished_calls": [], "ended_by": "goh finished", "error": "", "cleanup_error": "", "elapsed_s": 568.691, "workspace_mutation": {"schema_version": 4, "enabled": true, "complete": false, "safe": true, "contract": {"allowed_created": ["cleaned_sales.csv", "…"], "allowed_deleted": [], "allowed_modified": []}, "rounds": [{"schema_version": 4, "enabled": true, "complete": false, "safe": true, "contract": {"allowed_created": ["cleaned_sales.csv", "…"], "allowed_deleted": [], "allowed_modified": []}, "before_sha256": "b21b07bc…", "after_sha256": "ee0a7cd5…", "created": ["clean_sales.py", "…"], "modified": [], "deleted": [], "unexpected_created": ["clean_sales.py"], "unexpected_modified": [], "unexpected_deleted": [], "unsafe_entries": [], "protected_modified": [], "protected_deleted": [], "safety_violations": {"protected_modified": [], "protected_deleted": [], "unsafe_entries": []}, "environment_mutations": {"matched": {"created": [], "modified": [], "deleted": []}, "mismatched_or_absent": {"created": [], "modified": [], "deleted": []}}, "round_index": 0, "post_round_environment_mutations": {"matched": {"created": [], "modified": [], "deleted": []}, "mismatched_or_absent": {"created": [], "modified": [], "deleted": []}}}], "before_sha256": "b21b07bc…", "after_sha256": "ee0a7cd5…", "created": ["clean_sales.py", "…"], "modified": [], "deleted": [], "unexpected_created": ["clean_sales.py"], "unexpected_modified": [], "unexpected_deleted": [], "unsafe_entries": [], "protected_modified": [], "protected_deleted": [], "safety_violations": {"protected_modified": [], "protected_deleted": [], "unsafe_entries": []}, "final_workspace_sha256": "ee0a7cd5…", "final_workspace_entry_count": 8}, "rejected_requests": 0, "forward_errors": 0, "provider_error": "", "provider_trace_usage": {"input_tokens": 463427, "cached_tokens": 376741, "output_tokens": 31590}}
```

### Model

**`turn_start`** (goh). A model turn, against the limit.

```json
{"turn": 0, "turn_limit": 60, "at": "2026-12-26T03:35:15.685456666Z"}
```

**`model_request`** (proxy). The whole body, bytes per part, parameters, purpose (`turn`, `compaction`, `subagent`, `title_or_other`, `grading`), and which messages were kept, changed, removed or added since the last request of that purpose.

```json
{"n": 2, "purpose": "turn", "method": "POST", "path": "/v1/chat/completions", "parameters": {"max_tokens": 8192, "model": "qwen3.5:4b", "reasoning_effort": "medium", "stream": true, "stream_options": {"include_usage": true}, "chat_template_kwargs": {"enable_thinking": true}, "temperature": 0.6}, "tools": 17, "messages": 7, "body": {"blob": "d3193519…", "bytes": 15554}, "part_bytes": {"system": 313, "tools": 8725, "user": 3753, "assistant": 86, "tool_calls": 419, "reasoning": 0, "tool_results": 2129}, "estimated_tokens_bytes_over_4": 3888, "context": {"context_window": 32768, "output_budget": 8192, "max_agent_turns": 60, "timeout_s": 600, "goh_time_limit_s": 570, "compact_at_tokens": 20480, "compact_at_tokens_first_request": 16384, "margin_tokens": 4096}, "since_last_request": {"kept": 3, "changed": [], "removed": [], "added": [{"index": 3, "role": "assistant", "tool_call_id": null, "bytes": 557}, "…"]}, "start_ms": 5699.7}
```

**`injected_message`** (proxy). A user or system message in a request that was not in the one before: goh speaking to the model. After a compaction the task's own prompt can appear here again.

```json
{"index": 3, "role": "user", "content": {"blob": "4411ebb9…", "bytes": 3629, "preview": "You are cleaning a messy sales export fo…"}}
```

**`model_reply`** (proxy). Times, tokens, speed, finish reason, text, reasoning, tool calls, and the raw stream. `complete: false` and `closed_by` when it was cut off.

```json
{"http_status": 200, "complete": true, "closed_by": null, "finish_reason": "tool_calls", "model": "qwen3.5:4b", "start_ms": 1267.0, "first_byte_ms": 2707.3, "first_reasoning_ms": 2707.3, "first_text_ms": 4106.6, "first_tool_call_ms": 4786.7, "end_ms": 5671.4, "longest_pause_ms": 453.6, "stream_pieces": 105, "output_tokens_per_second": 65.79, "usage": {"input_tokens": 3475, "output_tokens": 195, "cached_tokens": 1, "reasoning_tokens": null}, "text": "I'll start by reading all three input files to understand their struct…", "reasoning": "I need to clean a messy sales export for finance reconciliation. Let m…", "tool_calls": [{"id": "call_o86hdfon", "name": "read_file", "arguments": "{\"path\":\"/workspace/messy_sales.csv\"}"}, "…"], "malformed_tool_calls": [], "errors": [], "raw": {"blob": "f874990e…", "bytes": 26532}}
```

**`reply_accepted`** (goh). goh took the reply.

```json
{"at": "2026-12-26T03:35:20.117495043Z", "usage": {"prompt_tokens": 3475, "completion_tokens": 195, "total_tokens": 3670, "cache_read_tokens": 1}, "model": "qwen3.5:4b", "text_sha256": "3e8ef23a…", "tool_call_ids": ["call_o86hdfon", "…"]}
```

**`usage`** (goh). goh's own token record, with its purpose.

```json
{"at": "2026-12-26T03:35:20.116Z", "journal": "usage", "data": {"cache_read_tokens": 1, "cache_write_tokens": 0, "completion_tokens": 195, "latency_ms": 4431, "model": "qwen3.5:4b", "prompt_tokens": 3475, "purpose": "turn", "total_tokens": 3670}}
```

**`retry`** (goh). goh tries again or switches model: `name`, attempt, wait, reason.

No example: it did not happen in the trial.

**`streamed_by_goh`** (runner). How many text events goh streamed. They repeat `model_reply` and are only counted.

```json
{"counts": {"assistant_updated": 2519, "tool_progress": 72}}
```

### Tools

**`tool_call`** (goh). Name, arguments, how often the same call was made before, and whether any file changed since.

```json
{"call_id": "call_o86hdfon", "name": "read_file", "arguments": "{\"path\":\"/workspace/messy_sales.csv\"}", "at": "2026-12-26T03:35:20.117639418Z", "same_call_before": 0, "files_changed_since_same_call": null}
```

**`permission`** (goh). Asked and answered.

```json
{"name": "permission_requested", "at": "2026-12-26T03:36:17.613902Z", "data": {"tool": "write_file", "preview": {"blob": "ca6a0da0…", "bytes": 15037, "preview": "--- /workspace/clean_sales.py\n+++ /works…"}, "arguments": {"path": "/workspace/clean_sales.py", "content": {"blob": "4f6447f3…", "bytes": 14565, "preview": "#!/usr/bin/env python3\n\"\"\"Sales data cle…"}}}}
```

**`permission_detail`** (goh). The rule that answered it.

```json
{"at": "2026-12-26T03:36:17.614Z", "journal": "permission", "data": {"allowed": true, "level": "full", "session": false, "source": "access", "tool": "write_file"}}
```

**`tool_start`** (goh). It starts.

```json
{"call_id": "call_o86hdfon", "name": "read_file", "at": "2026-12-26T03:35:20.119008418Z", "start_ms": 5700.0}
```

**`tool_result`** (goh). Duration, exit code, error, what the model gets and the command's full output.

```json
{"call_id": "call_o86hdfon", "name": "read_file", "at": "2026-12-26T03:35:20.121360293Z", "start_ms": 5698.0, "end_ms": 5700.0, "duration_ms": 2, "error": false, "exit_code": null, "status": null, "timed_out": false, "error_text": "", "bytes_to_model": 1628, "bytes_produced": null, "truncated": false, "content": "{\"content\":\"order_id,order_date,locale,customer_id,sku,quantity,amount…", "full_output": null}
```

**`tool_update`** (goh). goh added to a result, such as formatting.

No example: it did not happen in the trial.

**`tool_observation`** (goh). A result goh recorded for an interrupted call.

No example: it did not happen in the trial.

**`artifact`** (goh). Output of a command that never returned a result.

No example: it did not happen in the trial.

**`subagent`** (goh). A subagent starts or ends. Its own events have `parent_session`.

No example: it did not happen in the trial.

### Files and processes

**`files`** (host). What a call created, changed or deleted: hashes, content, diff, and the share of the new lines that were there before.

```json
{"when": "after tool call", "attributed_by": "time", "call_id": "call_w3qkt5ou", "changes": [{"path": "workspace/clean_sales.py", "change": "changed", "before": {"sha256": "4f6447f3239e351e17f91bdf3a828b54d2afccdc0cbc9b05a63da756704e4bf5", "bytes": 14565, "blob": "4f6447f3…"}, "after": {"sha256": "78c5b79b6547bbc74d15fca468dbd32c26af897cbde918c685bed8c1fd57b9b3", "bytes": 14042, "blob": "78c5b79b…"}, "mtime": 1798256239.823701, "diff": "@@ -68,5 +68,4 @@\n     # Month name format (e.g., Jan 8 2025)\n     if …", "unchanged_share": 0.9973}]}
```

**`process`** (container). A process appeared or was gone, looked at once a second.

```json
{"what": "process_seen", "t": 1798256115.6738253, "pid": 1, "ppid": 0, "command": "python3 /opt/harness/bin/run", "cpu_ticks": 1, "rss_pages": 2990}
```

### Context and control

**`compaction`** (goh). Tokens before and after, by goh's estimate. No `method` means a summary written by the model.

```json
{"name": "context_compacted", "at": "2026-12-26T03:40:53.875824346Z", "data": {"after": 13909, "before": 23832, "manual": false}}
```

**`compaction_detail`** (goh). The conversation goh continues with, including the summary.

```json
{"at": "2026-12-26T03:40:53.875Z", "journal": "context_compacted", "data": {"messages": [{"role": "system", "content": "You are a coding assistant. Investigate the project, make precise chan…"}, "…"], "before_estimate": 23832, "after_estimate": 13909, "estimator": "UTF-8 bytes (conservative)", "model": "qwen3.5:4b", "protocol": "chat_completions", "receipt": {"version": 1, "view_sha256": "d212ed04…", "active_user_sha256": "4411ebb9…", "evidence": [{"tool": "edit_file", "path": "clean_sales.py", "file_sha256": "91187ed2…"}, "…"]}}}
```

**`compaction_skipped`** (goh). It was needed but not done, and why.

No example: it did not happen in the trial.

**`completion_check`** (goh). goh asks the model to check something before finishing.

```json
{"name": "completion_check", "at": "2026-12-26T03:57:33.142644758Z", "data": {"reason": "files changed without a passing check"}}
```

**`todos`** (goh). The task list changed.

No example: it did not happen in the trial.

**`verification`** (goh). goh ran its own check command.

No example: it did not happen in the trial.

**`goh_event`** (goh). Anything else goh reports, under its own `name`.

```json
{"name": "snapshot_captured", "at": "2026-12-26T03:36:17.61857525Z", "data": {"id": "6cc364f33bad636595919831", "paths": ["clean_sales.py"], "tool_call_id": "call_ck7gy9xt"}}
```

**`run_phases`** (goh). goh's own time breakdown.

```json
{"name": "run_phases", "at": "2026-12-26T03:44:41.585232334Z", "data": {"approval_wait_ms": 0, "approvals": 0, "assemblies": 34, "assembly_ms": 0, "compaction_ms": 48955, "compactions": 2, "final_reply_to_end_ms": 3, "finish": {"hooks": 0, "integrations": 0, "journal": 0, "snapshot": 0, "title": 0, "verification": 0}, "first_text_ms": 4415, "process_startup_ms": 1, "prompt_bytes": 43050, "question_wait_ms": 0, "questions": 0, "request_ms": 565755, "requests": [{"purpose": "turn", "start_ms": 0, "first_text_ms": 4415, "end_ms": 4431, "model": "qwen3.5:4b"}, "…"], "retry_wait_ms": 0, "setup_ms": 0, "tool_ms": 475, "tool_wall_ms": 464, "tools": {"edit_file": {"calls": 5, "total_ms": 81, "max_ms": 19}, "read_file": {"calls": 14, "total_ms": 31, "max_ms": 4}, "shell": {"calls": 10, "total_ms": 263, "max_ms": 38}, "write_file": {"calls": 7, "total_ms": 100, "max_ms": 17}}, "total_ms": 566326}}
```

**`stderr`** (goh). What goh printed as errors.

```json
{"text": "budget_exhausted: run stopped at the max_run_seconds limit (570s); eff…"}
```

### Machine

**`resources`** (host, container). Every 5 s: load, memory, disk, the model server; and the container's processor ticks and memory.

```json
{"load": [1.90380859375, "…"], "memory_free_bytes": 5196005376, "memory_wired_bytes": 6422855680, "disk_free_bytes": 610105970688, "model_server": [{"pid": 47935, "rss_bytes": 41680896, "cpu_percent": 0.0, "command": "ollama"}, "…"]}
```

**`model_state`** (model_server). Every 5 s: loaded model and its context length.

```json
{"models": [{"name": "qwen3.5:4b", "model": "qwen3.5:4b", "size": 10678425120, "digest": "7f3251fa…", "details": {"parent_model": "", "format": "safetensors", "family": "", "families": null, "parameter_size": "", "quantization_level": "nvfp4"}, "expires_at": "2026-12-26T09:10:12.711443+05:30", "size_vram": 10678425120, "context_length": 32768, "runner": "mlx"}]}
```

**`server_log`** (model_server). Warnings and errors the model server printed.

No example: it did not happen in the trial.

**`server_unreachable`** (model_server). A request could not reach it.

No example: it did not happen in the trial.

### Grading and the recorder

**`grade`** (grader). Score, every check with weight and detail, grader errors.

```json
{"score": 0.2, "passed": false, "checks": [{"core": true, "detail": {"failed": ["amount_decimals", "…"], "missing": []}, "gate": false, "id": "case:canonical_clean_rows", "label": "The cleaned ledger contains the exact normalized sales rows", "pass": false, "weight": 0.34}, "…"], "errors": null, "notes": {"case_contract_version": 2, "failed_contract_gates": [], "failed_core_cases": ["canonical_clean_rows", "…"], "failed_gates": [], "grader_isolation": {"network": "none", "oracle_visible_to_agent": false, "workspace": "read_only", "workspace_write_probe_blocked": true}, "grader_runtime": {"git": "git version 2.39.5", "python": "3.10.20"}, "oracle_contract_version": 6, "outcome_score": 0.2, "pass_threshold": 0.8, "required_artifact_contract": {"complete": true, "declared": ["cleaned_sales.csv", "…"], "invalid": {}, "missing": [], "present": ["cleaned_sales.csv", "…"], "safe": true, "safety_violations": {}}, "structural_scoring_policy": "case_owned", "task": "028-excel-like-cleaning", "task_id": "028-excel-like-cleaning", "task_success": false, "weighted_score": 0.2, "workspace_mutation_contract": {"after_sha256": "ee0a7cd5…", "before_sha256": "b21b07bc…", "complete": false, "contract": {"allowed_created": ["cleaned_sales.csv", "…"], "allowed_deleted": [], "allowed_modified": []}, "created": ["clean_sales.py", "…"], "deleted": [], "enabled": true, "final_workspace_entry_count": 8, "final_workspace_sha256": "ee0a7cd5…", "modified": [], "protected_deleted": [], "protected_modified": [], "rounds": [{"after_sha256": "ee0a7cd5…", "before_sha256": "b21b07bc…", "complete": false, "contract": {"allowed_created": ["cleaned_sales.csv", "…"], "allowed_deleted": [], "allowed_modified": []}, "created": ["clean_sales.py", "…"], "deleted": [], "enabled": true, "environment_mutations": {"matched": {"created": [], "deleted": [], "modified": []}, "mismatched_or_absent": {"created": [], "deleted": [], "modified": []}}, "modified": [], "post_round_environment_mutations": {"matched": {"created": [], "deleted": [], "modified": []}, "mismatched_or_absent": {"created": [], "deleted": [], "modified": []}}, "protected_deleted": [], "protected_modified": [], "round_index": 0, "safe": true, "safety_violations": {"protected_deleted": [], "protected_modified": [], "unsafe_entries": []}, "schema_version": 4, "unexpected_created": ["clean_sales.py"], "unexpected_deleted": [], "unexpected_modified": [], "unsafe_entries": []}], "safe": true, "safety_violations": {"protected_deleted": [], "protected_modified": [], "unsafe_entries": []}, "schema_version": 4, "unexpected_created": ["clean_sales.py"], "unexpected_deleted": [], "unexpected_modified": [], "unsafe_entries": []}}}
```

**`logger_error`** (runner). Something the recorder could not read.

No example: it did not happen in the trial.

**`logger`** (runner). Errors, redactions and processor time of the recorder.

```json
{"errors": 0, "redacted": 0, "cpu_ms": 4657, "events": 750}
```

## summary.json

`time_ms` splits the whole task. Where two things overlap, the first of this list counts: model generating, model waiting (request sent to first byte), tools, goh (its process ran and none of the others did), container, grading, recorder, setup, and `unexplained`. `cost_usd` is what the tokens would cost on Claude Haiku 5.5.

`checks` are the consistency checks:

| Check | Passes when |
|---|---|
| `ended`, `order` | The log has an end; `seq` has no gap and `mono_ms` never goes back |
| `requests_paired`, `tool_calls_paired` | Every request has a reply or a recorded cut-off; every call a result, unless `task_end` lists it as unfinished |
| `tokens` | Totals equal Harness-Bench's own `provider_trace`. A reply that ended after goh stopped may be missing there, because Harness-Bench closes its trace first; `mismatches` then says so |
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
