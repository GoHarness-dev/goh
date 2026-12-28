#!/usr/bin/env python3
"""Totals and consistency checks for benchmark logs (bench/LOG_FORMAT.md).

  python3 bench/tools/logcheck.py bench/results/logs/log1             every task's latest attempt
  python3 bench/tools/logcheck.py bench/results/logs/log1 --chunk log1-read-01
  python3 bench/tools/logcheck.py ATTEMPT_FOLDER --write              rebuild its summary.json

Prints counts and check names only, never the text of a task, so it is safe on
score-only tasks. Exits 1 if a check failed. Standard library only.
"""
import argparse, collections, datetime, gzip, hashlib, itertools, json, pathlib, sys, time

PRICES = 0.10, 0.01, 0.50  # Claude Haiku 5.5, USD per million: input, cached, output


def blob(folder, name):
    return gzip.decompress((pathlib.Path(folder) / 'blobs' / (name + '.gz')).read_bytes())


def full(folder, value):
    """The whole text of a field that may be a reference to a blob."""
    return blob(folder, value['blob']).decode('utf-8', 'replace') if isinstance(value, dict) and 'blob' in value else value


def events(folder):
    """The log's events; a last line cut off by a kill is left out."""
    out = []
    with open(pathlib.Path(folder) / 'events.jsonl', encoding='utf-8') as f:
        for line in f:
            try:
                out.append(json.loads(line))
            except ValueError:
                break
    return out


def split_time(spans, total):
    """Milliseconds per kind. Where spans overlap the first kind listed counts."""
    marks = sorted({0, total, *(min(max(t, 0), total) for s in spans.values() for pair in s for t in pair)})
    out = collections.Counter()
    for a, b in zip(marks, marks[1:]):
        out[next((k for k, s in spans.items() if any(x <= a and b <= y for x, y in s)), 'unexplained')] += b - a
    return {k: round(out[k], 1) for k in [*spans, 'unexplained']}


def apply(before, diff):
    """The text after a diff written by record.unified."""
    source, out, at = before.split('\n'), [], 0
    if not diff:
        return before
    for line in diff.split('\n'):
        if line.startswith('@@'):
            start, _, count = line.split(' ')[1][1:].partition(',')
            start = int(start) - (count != '0')  # an empty range names the line before it
            out += source[at:start]
            at = start
        elif line[:1] == '+':
            out.append(line[1:])
        else:
            if source[at] != line[1:]:
                raise ValueError('the diff does not fit')
            if line[:1] == ' ':
                out.append(source[at])
            at += 1
    return '\n'.join(out + source[at:])


def rebuild(folder, es):
    """Applies every logged change to the starting files; what does not add up."""
    start = next((e['data']['files'] for e in es if e['type'] == 'files_start'), None)
    end = next((e['data']['files'] for e in es if e['type'] == 'files_end'), None)
    if start is None or end is None:
        return ['no list of starting or final files']
    files, wrong = {f['path']: f for f in start}, []
    for e in es:
        for c in e['data']['changes'] if e['type'] == 'files' else []:
            old = files.pop(c['path'], None)
            if (old or {}).get('sha256') != (c['before'] or {}).get('sha256'):
                wrong.append(f"event {e['seq']}: a file did not have the content it was changed from")
            if c.get('diff') is not None and (c['after'] is None or 'blob' in c['after']):
                before = blob(folder, old['blob']).decode() if old else ''
                after = blob(folder, c['after']['blob']).decode() if c['after'] else ''
                try:
                    fits = apply(before, full(folder, c['diff'])) == after
                except (ValueError, IndexError):
                    fits = False
                if not fits:
                    wrong.append(f"event {e['seq']}: a diff does not give the logged file")
            if c['after']:
                files[c['path']] = {'path': c['path'], **c['after']}
    have, want = ({p: f['sha256'] for p, f in v.items()} for v in (files, {f['path']: f for f in end}))
    wrong += [f'{len(have.items() ^ want.items())} differences between the rebuilt and the final files'] * (have != want)
    return wrong


def summarise(folder):
    folder = pathlib.Path(folder)
    es = events(folder)
    by = collections.defaultdict(list)
    for e in es:
        by[e['type']].append(e)
    data = lambda kind: [e['data'] for e in by[kind]]
    start, end = es[0], data('task_end')[-1] if by['task_end'] else None
    replies, results, total = data('model_reply'), data('tool_result'), es[-1]['mono_ms']
    used = [r['usage'] or {} for r in replies]
    tokens = {k: sum(u.get(k) or 0 for u in used) for k in ('input_tokens', 'cached_tokens', 'output_tokens', 'reasoning_tokens')}
    steps = {}
    for e in by['container_step']:
        steps.setdefault(e['data']['what'], []).append(e['mono_ms'])
    span = lambda *names: [(s['start_ms'], s['end_ms']) for s in data('span') if s['name'] in names]
    containers = span('container')
    goh = [(a, next((b for b in steps.get('goh_exit', []) if b >= a), next((y for x, y in containers if x <= a <= y), total))) for a in steps.get('goh_start', [])]
    time = split_time({
        'model_generating': [(r['first_byte_ms'], r['end_ms']) for r in replies if r['first_byte_ms']],
        'model_waiting': [(r['start_ms'], r['first_byte_ms'] or r['end_ms']) for r in replies],
        'tools': [(r['start_ms'], r['end_ms']) for r in results if r['start_ms']],
        'goh': goh, 'container': containers, 'grading': span('grading'), 'recorder': span('recorder'), 'setup': span('setup')}, total)
    grade = (data('grade') or [{}])[-1]
    ends = [d['data'] for d in data('agent_end')]
    compactions, seqs = data('compaction'), [e['seq'] for e in es]
    file_events = by['files']
    shells = [e for e in by['tool_result'] if e['data']['exit_code'] is not None]
    fresh = tokens['input_tokens'] - tokens['cached_tokens']
    failed_checks = {}

    def check(name, bad, note=''):
        failed_checks[name] = {'ok': not bad, **({'detail': bad if isinstance(bad, (str, list)) else note} if bad else {})}

    check('ended', '' if end else 'the log stops before the end of the task')
    check('order', '' if seqs == list(range(1, len(es) + 1)) and all(a['mono_ms'] <= b['mono_ms'] for a, b in zip(es, es[1:])) else 'seq has a gap or time goes back')
    asked, answered = {e['id'] for e in by['model_request']}, {e['parent'] for e in by['model_reply']}
    check('requests_paired', f'{len(asked ^ answered)} requests without a reply or replies without a request' if asked != answered else '')
    called = collections.Counter(d['call_id'] for d in data('tool_call'))
    returned = collections.Counter(d['call_id'] for d in results)
    open_calls = set(end['unfinished_calls']) if end else set()
    check('tool_calls_paired', f'{sum((called - returned).values())} calls without a result, {sum((returned - called).values())} results without a call'
          if set((called - returned)) - open_calls or returned - called else '')

    # The two sources against each other.
    pair = lambda p, c: (p or 0, c or 0)
    graders = {e['id'] for e in by['model_request'] if e['data']['purpose'] == 'grading'}  # the grader's requests, not goh's
    outside = collections.Counter(pair(u.get('input_tokens'), u.get('output_tokens')) for u in (e['data']['usage'] for e in by['model_reply'] if e['parent'] not in graders) if u)
    inside = collections.Counter(pair(d['data'].get('prompt_tokens'), d['data'].get('completion_tokens')) for d in data('usage'))
    missing, extra = outside - inside, inside - outside
    discarded = len(by['retry']) + len(by['compaction_skipped']) + sum(e['type'] == 'agent_end' and e['data']['data'].get('status') != 'completed' for e in es) + (not ends)
    mismatches = []
    if extra:
        mismatches.append({'kind': 'goh counted a reply the relay did not see', 'count': sum(extra.values()), 'explained': False})
    if missing:
        mismatches.append({'kind': 'a reply goh did not count', 'count': sum(missing.values()), 'explained': sum(missing.values()) <= discarded})
    offered = {c['id'] for r in replies for c in r['tool_calls']}
    accepted = {i for d in data('reply_accepted') for i in d['tool_call_ids']}
    if called.keys() - offered:
        mismatches.append({'kind': 'goh ran a call the model did not make', 'count': len(called.keys() - offered), 'explained': False})
    if accepted - offered:
        mismatches.append({'kind': 'goh accepted a call the model did not make', 'count': len(accepted - offered), 'explained': False})
    if left := offered - called.keys():
        # goh discards a reply cut off at the output limit, with the half-written call in it.
        cut = {c['id'] for r in replies if r['finish_reason'] == 'length' for c in r['tool_calls']}
        mismatches.append({'kind': 'a call the model made that goh did not run', 'count': len(left), 'explained': not left - accepted - cut or discarded > 0})
    trace = (end or {}).get('provider_trace_usage')
    seen = {k: tokens[k] for k in ('input_tokens', 'cached_tokens', 'output_tokens')}
    if trace and trace != seen:
        # Harness-Bench closes its trace soon after goh stops, so it can lack a reply still being written then.
        late = [r['usage'] or {} for r in replies if goh and not any(a <= r['start_ms'] and r['end_ms'] <= b for a, b in goh)]
        short = next((n for n in range(1, len(late) + 1) for some in itertools.combinations(late, n)
                      if trace == {k: v - sum(u.get(k) or 0 for u in some) for k, v in seen.items()}), 0)
        if short:
            mismatches.append({'kind': 'a reply that ended after goh and is not in the provider trace', 'count': short, 'explained': True})
        check('tokens', '' if short else f'relay {seen}, provider trace {trace}')
    else:
        check('tokens', '')
    check('sources_agree', [f"{m['count']} x {m['kind']}" for m in mismatches if not m['explained']])
    check('time_explained', f"{time['unexplained']:.0f} of {total:.0f} ms unexplained" if time['unexplained'] > 0.05 * total else '')
    check('files_rebuild', rebuild(folder, es) if by['files_start'] else '')

    broken, names = 0, {p.name[:-3] for p in (folder / 'blobs').glob('*.gz')}
    for name in names:
        try:
            broken += hashlib.sha256(blob(folder, name)).hexdigest() != name
        except (OSError, EOFError):
            broken += 1
    wanted = set()

    def references(v):
        if isinstance(v, dict):
            if isinstance(v.get('blob'), str):
                wanted.add(v['blob'])
            for x in v.values():
                references(x)
        elif isinstance(v, list):
            for x in v:
                references(x)
    references([e['data'] for e in es])
    check('blobs', f'{broken} damaged, {len(wanted - names)} missing' if broken or wanted - names else '')
    unreadable = 0
    for d in data('model_request'):
        try:
            unreadable += len(json.loads(full(folder, d['body']) or '{}').get('messages') or []) != d['messages']
        except (ValueError, OSError):
            unreadable += 1
    check('requests_rebuild', f'{unreadable} request bodies cannot be read back' if unreadable else '')
    errors = len(by['logger_error'])
    check('recorder', f'{errors} recorder errors' if errors else '')

    return {
        'v': 1, **{k: start[k] for k in ('run', 'benchmark', 'task', 'attempt', 'read_policy')}, 'chunk': start['data'].get('chunk'),
        'started': start['ts'], 'ended': es[-1]['ts'], 'status': end['status'] if end else 'interrupted', 'ended_by': (end or {}).get('ended_by'),
        'score': grade.get('score'), 'passed': grade.get('passed'), 'grade_checks': len(grade.get('checks') or []), 'grade_checks_failed': sum(not c.get('pass') for c in grade.get('checks') or []),
        'goh_status': ends[-1].get('status') if ends else None, 'goh_outcome': ends[-1].get('outcome') if ends else None,
        'total_ms': total, 'time_ms': time,
        # Harness-Bench's proxy lets a reply finish after goh has stopped waiting for it.
        'model_ms_after_goh_ended': round(sum(max(0, r['end_ms'] - max(r['start_ms'], goh[-1][1])) for r in replies), 1) if goh else None, 'tokens': tokens, 'cost_usd': round((fresh * PRICES[0] + tokens['cached_tokens'] * PRICES[1] + tokens['output_tokens'] * PRICES[2]) / 1e6, 6),
        'requests': len(replies), 'requests_by_purpose': collections.Counter(d['purpose'] for d in data('model_request')), 'finish_reasons': collections.Counter(str(r['finish_reason']) for r in replies),
        'replies_cut_off': sum(not r['complete'] for r in replies), 'malformed_tool_calls': sum(len(r['malformed_tool_calls']) for r in replies), 'retries': len(by['retry']),
        'peak_input_tokens': max([u.get('input_tokens') or 0 for u in used], default=0), 'turns': max([d['turn'] for d in data('turn_start')], default=None), 'rounds': len(by['round_start']),
        'tool_calls': collections.Counter(d['name'] for d in data('tool_call')), 'tool_errors': sum(d['error'] for d in results), 'same_calls_repeated': sum(d['same_call_before'] > 0 for d in data('tool_call')),
        'unfinished_calls': len(open_calls), 'compactions': len(compactions), 'compactions_skipped': len(by['compaction_skipped']), 'completion_checks': len(by['completion_check']), 'injected_messages': len(by['injected_message']),
        'files_changed': len({c['path'] for e in file_events for c in e['data']['changes']}), 'file_changes_without_a_call': sum(len(e['data']['changes']) for e in file_events if e['data']['call_id'] is None),
        'files_changed_after_last_command': any(e['seq'] > shells[-1]['seq'] + 1 for e in file_events) if shells else None,
        'mismatches': mismatches, 'recorder': (data('logger') or [None])[-1], 'events': len(es), 'log_bytes': sum(p.stat().st_size for p in folder.rglob('*') if p.is_file()),
        'checks': failed_checks, 'checks_ok': all(c['ok'] for c in failed_checks.values())}


def finish(folder):
    """Writes summary.json and the task's line in index.jsonl; the names of failed checks."""
    folder = pathlib.Path(folder)
    s = summarise(folder)
    (folder / 'summary.json').write_text(json.dumps(s, indent=1))
    row = {k: s[k] for k in ('benchmark', 'task', 'attempt', 'read_policy', 'chunk', 'ended', 'status', 'ended_by', 'score', 'passed', 'goh_outcome', 'total_ms', 'tokens', 'cost_usd', 'requests',
                             'turns', 'compactions', 'tool_errors', 'events', 'log_bytes', 'checks_ok')}
    run = folder.parents[2]
    with open(run / 'index.jsonl', 'a') as f:
        f.write(json.dumps({**row, 'folder': str(folder.relative_to(run)), 'checks_failed': [k for k, c in s['checks'].items() if not c['ok']]}) + '\n')
    return [k for k, c in s['checks'].items() if not c['ok']]


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('folder', type=pathlib.Path, help='a run folder, or one attempt folder')
    ap.add_argument('--chunk', help='only the tasks of this chunk')
    ap.add_argument('--write', action='store_true', help='rewrite summary.json')
    a = ap.parse_args()
    attempts = [a.folder] if (a.folder / 'events.jsonl').exists() else list({p.parents[1]: p.parent for p in sorted(
        a.folder.glob('*/*/attempt-*/events.jsonl'), key=lambda p: (p.parents[1], int(p.parent.name.split('-')[1])))}.values())  # the latest attempt at each task
    attempts.sort(key=lambda p: (p / 'events.jsonl').stat().st_mtime)
    failed = checked = unfinished = row = 0
    for folder in attempts:
        with open(folder / 'events.jsonl') as f:
            first = json.loads(f.readline() or '{}')
        if a.chunk and first.get('data', {}).get('chunk') != a.chunk:
            continue
        s = summarise(folder)
        if a.write:
            (folder / 'summary.json').write_text(json.dumps(s, indent=1))
        name = f"{s['benchmark']}/{s['task']}/attempt-{s['attempt']}"
        if s['status'] == 'interrupted':
            unfinished += 1
            limit = first['data'].get('limits', {}).get('timeout_s') or 0
            began = datetime.datetime.fromisoformat(first['ts'].replace('Z', '+00:00')).timestamp()
            running = time.time() - (folder / 'events.jsonl').stat().st_mtime < 60
            overdue = running and time.time() - began > limit + 420  # a controller's minute, the last reply, grading
            print(f"{'OVERDUE' if overdue else 'running' if running else 'interrupted'}  {name}  {s['events']} events, {(time.time() - began) / 60:.0f} min since it began, limit {limit / 60:.0f} min")
            continue
        checked += 1
        row = row + 1 if s['status'] == 'infrastructure_error' else 0
        if row == 3:
            failed += 1
            print('FAILED: three infrastructure errors in a row')
        bad = [k for k, c in s['checks'].items() if not c['ok']]
        failed += bool(bad)
        gap = 100 * s['time_ms']['unexplained'] / max(1, s['total_ms'])
        print(f"{'FAILED ' + ','.join(bad) if bad else 'ok'}  {name}  {s['requests']} requests  {s['events']} events  {s['log_bytes'] / 1e6:.1f} MB  {gap:.1f}% time unexplained"
              + ''.join(f"\n    {k}: {s['checks'][k]['detail']}" for k in bad))
    print(f'{checked} finished attempts checked, {failed} failed, {unfinished} not finished')
    sys.exit(1 if failed or not checked else 0)


if __name__ == '__main__':
    main()
