#!/usr/bin/env python3
"""Live page for benchmark runs, on this machine only.

  python3 bench/tools/live.py [PORT]     then open http://127.0.0.1:4330

The overview reads bench/results/<benchmark>/plan.tsv (stage, group, run,
comma-separated tasks) and each run's tasks/<task>/result.json. The timeline of
a task reads its event log (bench/LOG_FORMAT.md). It only reads files.

Tasks marked score-only are for testing later changes on unseen work: the server
leaves their text out unless the page's switch asks for it.
"""
import collections, http.server, json, pathlib, re, sys, threading, time, urllib.parse

import logcheck

RESULTS = pathlib.Path(__file__).resolve().parents[1] / 'results'
BENCHMARKS = [('harness-bench', 'Harness-Bench'), ('pawbench', 'PawBench')]
PRICES = 0.10, 0.01, 0.50  # Claude Haiku 5.5, USD per million: input, cached, output
LOGS = RESULTS / 'logs'
# Text fields that say what happened, not what a task contains.
PLAIN = {'v', 'ts', 'run', 'benchmark', 'task', 'read_policy', 'session', 'parent_session', 'id', 'parent', 'source', 'type', 'name', 'purpose', 'status', 'outcome', 'finish_reason',
         'method', 'closed_by', 'ended_by', 'phase', 'role', 'change', 'what', 'when', 'attributed_by', 'model', 'call_id', 'no_diff', 'kind', 'started', 'ended', 'chunk', 'difficulty', 'request'}
EXTRA = 'goh_outcome', 'time_ms', 'requests_by_purpose', 'replies_cut_off', 'retries', 'peak_input_tokens', 'tool_calls', 'files_changed', 'grade_checks', 'grade_checks_failed'  # numbers and kinds only
parsed, parsing = collections.OrderedDict(), threading.Lock()  # events.jsonl -> [bytes read, events], for the last few files looked at
done = {}  # result.json path -> (mtime, summary); finished results are read once
extras = {}  # log folder -> what the page adds to its line in index.jsonl


def finished(path):
    stamp = path.stat().st_mtime
    if done.get(path, (0,))[0] != stamp:
        r = json.loads(path.read_text())
        u = (r.get('provider_trace') or {}).get('token_usage') or {}
        fresh, cached, out = u.get('input_tokens', 0) - u.get('cached_input_tokens', 0), u.get('cached_input_tokens', 0), u.get('output_tokens', 0)
        done[path] = stamp, {
            'score': r.get('outcome_score'), 'passed': bool(r.get('task_success')), 'status': r.get('status'),
            'seconds': r.get('elapsed_sec') or 0, 'at': stamp, 'tokens_in': fresh + cached, 'tokens_out': out,
            'title': r.get('title'), 'domain': r.get('domain'), 'difficulty': r.get('difficulty'),
            'cost': (fresh * PRICES[0] + cached * PRICES[1] + out * PRICES[2]) / 1e6}
    return done[path][1]


def activity(folder):
    """What the running task is doing: tool names and counts, never its text."""
    calls, last, stamp, began = 0, 'starting', 0, folder.stat().st_mtime
    for f in sorted(folder.glob('trace/round-*/sessions/*.jsonl')):
        stamp = max(stamp, f.stat().st_mtime)
        for line in f.read_text(errors='replace').splitlines():
            try:
                e = json.loads(line)
            except ValueError:
                continue  # the line being written now
            if e.get('type') == 'session_start':
                began = e.get('time', 0) / 1000 or began
            elif e.get('type') == 'tool_start':
                calls, last = calls + 1, e['data'].get('name')
    return {'calls': calls, 'last': last, 'began': began, 'quiet': time.time() - stamp if stamp else None}


def snapshot():
    out = []
    for folder, title in BENCHMARKS:
        plan, groups, running, recent = RESULTS / folder / 'plan.tsv', {}, None, []
        for line in plan.read_text().splitlines() if plan.exists() else []:
            stage, group, run, tasks = line.split('\t')
            g = groups.setdefault((stage, group), {'stage': stage, 'group': group, 'total': 0, 'runs': [], 'results': []})
            g['runs'].append(run)
            for task in tasks.split(','):
                g['total'] += 1
                d = RESULTS / folder / run / 'tasks' / task
                if (d / 'result.json').exists():
                    r = {**finished(d / 'result.json'), 'task': task, 'group': group, 'stage': stage}
                    g['results'].append(r)
                    recent.append(r)
                elif d.exists() and (running is None or d.stat().st_mtime > running['seen']):
                    running = {'task': task, 'group': group, 'stage': stage, 'seen': d.stat().st_mtime, **activity(d)}
        rows = []
        for g in groups.values():
            rs = g.pop('results')
            scored = [r['score'] for r in rs if r['score'] is not None]
            mean = lambda k: sum(r[k] for r in rs) / len(rs) if rs else None
            rows.append({**g, 'done': len(rs), 'score': sum(scored) / len(scored) if scored else None,
                         'passed': sum(r['passed'] for r in rs), 'seconds': mean('seconds'), 'cost': mean('cost'),
                         'tokens_in': mean('tokens_in'), 'tokens_out': mean('tokens_out')})
        recent.sort(key=lambda r: -r['at'])
        if running and min(running['quiet'] or 1e9, time.time() - running['seen']) > 900:  # left by a stopped run
            running = None
        current = rows[-1]['stage'] if rows else None  # an earlier, stopped run says nothing about this one
        pace = [r['seconds'] for r in recent if r['stage'] == current][:40]
        left = sum(r['total'] - r['done'] for r in rows if r['stage'] == current)
        out.append({'title': title, 'rows': rows, 'running': running, 'recent': recent[:12],
                    'left_seconds': left * sum(pace) / len(pace) if pace else None})
    return {'now': time.time(), 'benchmarks': out, 'logs': logged()}


def hide(value, key=''):
    """The value with its text left out: numbers, times and names of kinds stay."""
    if isinstance(value, dict):
        if 'blob' in value:
            return {'bytes': value.get('bytes'), 'hidden': True}
        return {k: hide(v, k) for k, v in value.items()}
    if isinstance(value, list):
        return [hide(v, key) for v in value]
    return value if not isinstance(value, str) or key in PLAIN else {'bytes': len(value), 'hidden': True}


def attempt(q):
    """The folder a request names, or None if it is not an attempt's folder."""
    name = q.get('folder', '')
    if not re.fullmatch(r'[\w-][\w.-]*(/[\w-][\w.-]*){2}/attempt-\d+', name):
        return None
    folder = (LOGS / name).resolve()
    return folder if LOGS.resolve() in folder.parents and (folder / 'events.jsonl').is_file() else None


def read_events(folder):
    """All events so far; only what was added since the last call is read."""
    path = folder / 'events.jsonl'
    with parsing:
        entry = parsed.setdefault(path, [0, []])
        parsed.move_to_end(path)
        while len(parsed) > 4:
            parsed.popitem(last=False)
        with open(path, 'rb') as f:
            f.seek(entry[0])
            data = f.read()
        whole = data[:data.rfind(b'\n') + 1]
        entry[0] += len(whole)
        for line in whole.splitlines():
            try:
                entry[1].append(json.loads(line))
            except ValueError:
                pass
        return entry[1]


def timeline(folder, q):
    events, after = read_events(folder), int(q.get('after', 0))
    closed = bool(events) and events[0]['read_policy'] == 'score-only'
    masked = closed and q.get('text') != '1'
    new = events[after:after + 1500]
    now = None
    if (folder / 'live.json').exists():
        try:
            now = json.loads((folder / 'live.json').read_text())
        except (OSError, ValueError):
            pass
    summary = folder / 'summary.json'
    out = {'events': new, 'next': after + len(new), 'more': after + len(new) < len(events), 'live': now, 'summary': json.loads(summary.read_text()) if summary.exists() else None,
           'score_only': closed, 'hidden': masked, 'age': time.time() - (folder / 'events.jsonl').stat().st_mtime,
           'per_second': sum(e['mono_ms'] > events[-1]['mono_ms'] - 60000 for e in events) / min(60, max(1, events[-1]['mono_ms'] / 1000)) if events else 0}
    return {**out, 'events': hide(new), 'live': hide(now), 'summary': hide(out['summary'])} if masked else out


def extra(r):
    """A finished attempt's kind of task and where its time went. A score-only task's title stays out."""
    key = r['folder'], r['ended']
    if key not in extras:
        try:
            s = json.loads((LOGS / r['folder'] / 'summary.json').read_text())
        except (OSError, ValueError):
            return {}  # being written; asked again next time
        try:
            about = finished(RESULTS / r['benchmark'] / r['chunk'] / 'tasks' / r['task'] / 'result.json')
        except (OSError, ValueError, TypeError):
            about = {}
        extras[key] = {**{k: s.get(k) for k in EXTRA}, 'domain': about.get('domain'), 'difficulty': about.get('difficulty'),
                       'title': about.get('title') if r['read_policy'] == 'read' else None}
    return extras[key]


def settings(run):
    """The model and limits a run used, from the last process in its manifest."""
    try:
        p = json.loads((LOGS / run / 'manifest.json').read_text())['processes'][-1]
        argv = p['settings']['argv']
        option = lambda name: argv[argv.index(name) + 1] if name in argv else None
        return {'model': p['model'].get('name'), 'quantization': p['model'].get('quantization'), 'server': (p.get('model_server') or {}).get('version'),
                'image': p['settings'].get('image'), 'thinking': option('--thinking'), 'context': option('--context-window'),
                'turns': option('--max-agent-turns'), 'timeout': option('--timeout')}
    except (OSError, ValueError, KeyError, IndexError, TypeError):
        return {}


def logged():
    """Every attempt in the logs, newest first, and the state of the logs."""
    rows, running, bad = {}, None, 0
    for index in LOGS.glob('*/index.jsonl'):
        for line in index.read_text().splitlines():
            r = json.loads(line)
            r['folder'] = index.parent.name + '/' + r['folder']
            rows[r['folder']] = r
    newest = max(LOGS.glob('*/*/*/attempt-*/live.json'), key=lambda p: p.stat().st_mtime, default=None)
    if newest and time.time() - newest.stat().st_mtime < 60:
        running = str(newest.parent.relative_to(LOGS))
    rows = [{**r, **extra(r)} for r in sorted(rows.values(), key=lambda r: r['ended'], reverse=True)]
    names = {r['folder'].split('/')[0] for r in rows} | ({running.split('/')[0]} if running else set())
    return {'running': running, 'runs': {n: settings(n) for n in names}, 'attempts': rows, 'failed': sum(not r['checks_ok'] for r in rows), 'bytes': sum(r['log_bytes'] for r in rows)}


PAGE = pathlib.Path(__file__).with_name('live.html')


class Page(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        # Another site must not read this through a name that points here.
        if (self.headers.get('Host') or '').rsplit(':', 1)[0] not in ('127.0.0.1', 'localhost'):
            return self.send_error(403)
        url = urllib.parse.urlsplit(self.path)
        q = dict(urllib.parse.parse_qsl(url.query))
        kind = 'application/json'
        try:
            if url.path == '/':
                body, kind = PAGE.read_bytes(), 'text/html; charset=utf-8'
            elif url.path == '/data':
                body = json.dumps(snapshot()).encode()
            elif url.path in ('/events', '/blob') and (folder := attempt(q)):
                if url.path == '/events':
                    body = json.dumps(timeline(folder, q)).encode()
                elif not re.fullmatch('[0-9a-f]{64}', q.get('name', '')) or read_events(folder)[0]['read_policy'] == 'score-only' and q.get('text') != '1':
                    return self.send_error(403)
                else:
                    body, kind = logcheck.blob(folder, q['name']), 'text/plain; charset=utf-8'
            else:
                return self.send_error(404)
        except (OSError, ValueError, IndexError) as e:
            return self.send_error(500, type(e).__name__)
        self.send_response(200)
        self.send_header('Content-Type', kind)
        self.send_header('Content-Length', str(len(body)))
        self.send_header('Cache-Control', 'no-store')
        self.send_header('X-Content-Type-Options', 'nosniff')
        self.send_header('Content-Security-Policy', "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; frame-ancestors 'none'")
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


if __name__ == '__main__':
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 4330
    print(f'http://127.0.0.1:{port}', flush=True)
    http.server.ThreadingHTTPServer(('127.0.0.1', port), Page).serve_forever()
