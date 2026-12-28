"""Records everything that happens in one benchmark task as one event log.

The format is bench/LOG_FORMAT.md. The adapters (harness_bench/run.py and
pawbench/run.py) create one Recorder and call task(), agent(), agent_done(),
grading() and finish(). It watches goh from outside: a relay in front of the model server
sees every request and reply, the shared folders show every file change, and
entrypoint.py reports the container's processes. goh's own event stream and
journal are a second source, marked `goh`.

Standard library only.
"""
import contextlib, datetime, difflib, gzip, hashlib, json, os, pathlib, platform, queue, re, socket, stat, subprocess, threading, time, urllib.parse, urllib.request

import logcheck

ROOT = pathlib.Path(__file__).resolve().parents[2]
LOGS = pathlib.Path(os.environ.get('BENCH_LOGS', ROOT / 'bench/results/logs'))
FORMAT = 1
INLINE = 2000               # longer texts become blobs
MAX_FILE = 32 << 20         # larger workspace files are hashed, not stored
MAX_DIFF_LINES = 6000       # difflib is quadratic; the full text is stored anyway
SECRET = re.compile(
    r'(?i:\bbearer\s+)(?=\S*\d)[A-Za-z0-9._~+/=-]{12,}|\bsk-[A-Za-z0-9_-]{16,}|\bgh[pousr]_[A-Za-z0-9]{20,}|\bgithub_pat_[A-Za-z0-9_]{20,}'
    r'|\bAKIA[0-9A-Z]{16}\b|\bxox[abprs]-[A-Za-z0-9-]{10,}|\bAIza[0-9A-Za-z_-]{30,}|\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,}')
SECRET_NAME = re.compile(r'(?i)(key|token|secret|password|credential)')
# Secrets this machine really has, whatever they look like.
OWN = sorted({v for k, v in os.environ.items() if SECRET_NAME.search(k) and len(v) >= 12 and '/' not in v[:1]}, key=len, reverse=True)
STREAMED = {'assistant_updated', 'reasoning_updated', 'tool_progress'}  # goh repeating text recorded elsewhere: counted only
NAMED = {'provider_retry': 'retry', 'stream_retry': 'retry', 'assistant_reset': 'retry', 'provider_failover': 'retry', 'completion_check': 'completion_check',
         'context_compaction_skipped': 'compaction_skipped', 'run_phases': 'run_phases', 'run_finished': 'agent_end', 'run_started': 'agent_start',
         'verification': 'verification', 'verification_started': 'verification', 'todos_updated': 'todos', 'permission_requested': 'permission',
         'permission_resolved': 'permission', 'tool_updated': 'tool_update', 'context_compacted': 'compaction',
         'subagent_started': 'subagent', 'subagent_finished': 'subagent'}
FROM_JOURNAL = {'usage': 'usage', 'context_compacted': 'compaction_detail', 'permission': 'permission_detail', 'tool_observation': 'tool_observation',
                'run_finished': 'outcome_detail', 'subagent_request': 'subagent'}


def redact(text):
    """The text without secrets, and how many were replaced."""
    text, n = SECRET.subn('[redacted]', text)
    for value in OWN:
        n += text.count(value)
        text = text.replace(value, '[redacted]')
    return text, n


def digest(data):
    return hashlib.sha256(data).hexdigest()


def utc(t=None):
    return datetime.datetime.fromtimestamp(time.time() if t is None else t, datetime.timezone.utc).isoformat(timespec='milliseconds').replace('+00:00', 'Z')


class Log:
    """One attempt at one task: events.jsonl and blobs/. Thread-safe."""

    def __init__(self, folder, fields):
        self.folder, self.fields, self.seq, self.last = folder, fields, 0, 0
        (folder / 'blobs').mkdir(parents=True)
        self.file = open(folder / 'events.jsonl', 'w', encoding='utf-8', buffering=1)
        self.lock, self.began, self.stored, self.redacted = threading.RLock(), time.monotonic(), set(), 0

    def ms(self, mono=None):
        return round(((time.monotonic() if mono is None else mono) - self.began) * 1000, 1)

    def clean(self, text):
        text, n = redact(text)
        self.redacted += n
        return text

    def blob(self, data):
        if isinstance(data, str):
            data = data.encode('utf-8', 'surrogatepass')
        try:
            data = self.clean(data.decode('utf-8')).encode()
        except UnicodeDecodeError:  # binary: secrets are looked for byte by byte
            data = self.clean(data.decode('latin-1')).encode('latin-1')
        name = digest(data)
        with self.lock:
            if name not in self.stored:
                path = self.folder / 'blobs' / (name + '.gz')
                part = path.with_suffix('.part')
                part.write_bytes(gzip.compress(data, 6, mtime=0))
                part.rename(path)
                self.stored.add(name)
        return name

    def text(self, text):
        """Short text as it is, long text as a reference to a blob."""
        if len(text) <= INLINE:
            return self.clean(text)
        return {'blob': self.blob(text), 'bytes': len(text.encode('utf-8', 'surrogatepass')), 'preview': self.clean(text)[:300]}

    def tidy(self, value):
        if isinstance(value, str):
            return self.text(value)
        if isinstance(value, dict):
            return {self.clean(str(k)): self.tidy(v) for k, v in value.items()}
        if isinstance(value, (list, tuple)):
            return [self.tidy(v) for v in value]
        return value

    def emit(self, source, kind, data, parent=None, session=None, parent_session=None, turn=None):
        data = self.tidy(data)
        with self.lock:
            if self.file.closed:
                return None
            self.seq += 1
            self.last = max(self.last, self.ms())
            event = {'v': FORMAT, 'seq': self.seq, 'ts': utc(), 'mono_ms': self.last, **self.fields, 'session': session, 'parent_session': parent_session,
                     'turn': turn, 'id': f'e{self.seq}', 'parent': parent, 'source': source, 'type': kind, 'data': data}
            self.file.write(json.dumps(event, ensure_ascii=False, separators=(',', ':')).encode('utf-8', 'replace').decode() + '\n')
            return event['id']


class Tail:
    """The complete new lines of a growing file."""

    def __init__(self, path, at_end=False):
        self.path, self.rest = path, b''
        self.at = path.stat().st_size if at_end and path.exists() else 0

    def lines(self):
        try:
            with open(self.path, 'rb') as f:
                f.seek(self.at)
                data = f.read()
        except OSError:
            return []
        self.at += len(data)
        *lines, self.rest = (self.rest + data).split(b'\n')
        return lines


# ---- model traffic ---------------------------------------------------------

class Message:
    """Splits one direction of an HTTP/1.1 connection into messages."""

    def __init__(self, reply):
        self.reply, self.buffer = reply, b''
        self.reset()

    def reset(self):
        self.head, self.left, self.mode, self.ended = None, 0, None, False

    def feed(self, data):
        """Yields ('head', (first line, headers)), ('body', bytes) and ('end', None)."""
        self.buffer += data
        while True:
            if self.head is None:
                if b'\r\n\r\n' not in self.buffer:
                    return
                head, self.buffer = self.buffer.split(b'\r\n\r\n', 1)
                first, *rest = head.decode('latin-1').split('\r\n')
                self.head = first, {k.strip().lower(): v.strip() for k, v in (l.split(':', 1) for l in rest if ':' in l)}
                headers = self.head[1]
                if 'chunked' in headers.get('transfer-encoding', '').lower():
                    self.mode = 'chunked'
                elif 'content-length' in headers:
                    self.mode, self.left = 'length', int(headers['content-length'])
                else:
                    self.mode = 'close' if self.reply else 'length'
                yield 'head', self.head
            if self.mode == 'close':
                if self.buffer:
                    yield 'body', self.buffer
                    self.buffer = b''
                return
            if self.mode == 'chunked' and self.left == 0:
                if b'\r\n' not in self.buffer:
                    return
                size, rest = self.buffer.split(b'\r\n', 1)
                size = int(size.split(b';')[0], 16)
                if size == 0:
                    if b'\r\n' not in rest:
                        return
                    self.buffer = rest.split(b'\r\n', 1)[1]  # no trailers from a model server
                    self.reset()
                    yield 'end', None
                    continue
                self.buffer, self.left = rest, size + 2
            if self.mode == 'chunked':
                data, self.buffer = self.buffer[:self.left], self.buffer[self.left:]
                body = data[:max(0, self.left - 2)]
                self.left -= len(data)
                if body:
                    yield 'body', body
                if self.left:
                    return
                continue
            data, self.buffer = self.buffer[:self.left], self.buffer[self.left:]
            self.left -= len(data)
            if data:
                yield 'body', data
            if self.left:
                return
            self.reset()
            yield 'end', None


class Exchange:
    """One model request and what came back for it."""

    def __init__(self, line, headers, at):
        self.method, self.path = (line.split(' ') + ['', ''])[:2]
        self.headers, self.sent, self.body = headers, at, b''
        self.status, self.raw, self.lines, self.first, self.marks, self.chunks, self.gap = None, b'', b'', None, {}, 0, 0
        self.text, self.reasoning, self.calls, self.finish, self.usage, self.model, self.errors, self.last = '', '', {}, None, None, None, [], at
        self.id = None

    def receive(self, data, at):
        self.raw += data
        *lines, self.lines = (self.lines + data).split(b'\n')
        for line in lines:
            if line.startswith(b'data:') and line[5:].strip() != b'[DONE]':
                self.piece(line[5:], at)

    def piece(self, text, at):
        try:
            d = json.loads(text)
        except ValueError:
            self.errors.append('unreadable stream line')
            return
        self.chunks += 1
        self.gap, self.last = max(self.gap, at - self.last) if self.chunks > 1 else 0, at
        self.usage, self.model = d.get('usage') or self.usage, d.get('model') or self.model
        if d.get('error'):
            self.errors.append(json.dumps(d['error']))
        for choice in d.get('choices') or []:
            delta = choice.get('delta') or choice.get('message') or {}
            reasoning = delta.get('reasoning') or delta.get('reasoning_content') or ''
            for name, value in (('reasoning', reasoning), ('text', delta.get('content')), ('tool_call', delta.get('tool_calls'))):
                if value:
                    self.marks.setdefault(name, at)
            self.reasoning += reasoning
            self.text += delta.get('content') or ''
            for n, c in enumerate(delta.get('tool_calls') or []):
                call = self.calls.setdefault(c.get('index', n), {'id': '', 'name': '', 'arguments': ''})
                call['id'] = c.get('id') or call['id']
                call['name'] += (c.get('function') or {}).get('name') or ''
                call['arguments'] += (c.get('function') or {}).get('arguments') or ''
            self.finish = choice.get('finish_reason') or self.finish


class Relay:
    """Passes bytes to the model server and back unchanged and at once, and
    reads a copy of them in another thread."""

    def __init__(self, upstream, host, sink):
        url = urllib.parse.urlsplit(upstream)
        self.target, self.sink = (url.hostname, url.port or 80), sink
        self.server = socket.create_server((host, 0), backlog=64)
        self.url = f'http://{host}:{self.server.getsockname()[1]}{url.path}'
        threading.Thread(target=self.accept, daemon=True).start()

    def accept(self):
        while True:
            client, _ = self.server.accept()
            threading.Thread(target=self.connect, args=(client,), daemon=True).start()

    def connect(self, client):
        try:
            upstream = socket.create_connection(self.target, timeout=30)
        except OSError as e:
            self.sink.server_unreachable(str(e))
            client.close()
            return
        upstream.settimeout(None)
        copy = queue.SimpleQueue()
        for s in (client, upstream):
            s.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        for side, a, b in (('request', client, upstream), ('reply', upstream, client)):
            threading.Thread(target=self.pump, args=(side, a, b, copy), daemon=True).start()
        self.read(copy)
        client.close()
        upstream.close()

    @staticmethod
    def pump(side, a, b, copy):
        try:
            while data := a.recv(65536):
                copy.put((side, data, time.monotonic()))
                b.sendall(data)
            b.shutdown(socket.SHUT_WR)
        except OSError:
            for s in (a, b):
                with contextlib.suppress(OSError):
                    s.shutdown(socket.SHUT_RDWR)
        copy.put((side, None, time.monotonic()))

    def read(self, copy):
        parsers = {'request': Message(False), 'reply': Message(True)}
        exchange, closed_by, open_sides = None, None, 2
        while open_sides:
            side, data, at = copy.get()
            if data is None:
                open_sides -= 1
                closed_by = closed_by or ('client' if side == 'request' else 'server')
                if exchange and side == 'reply':
                    whole = parsers['reply'].mode == 'close' and closed_by == 'server'
                    self.sink.reply(exchange, at, None if whole else closed_by)
                    exchange = None
                continue
            try:
                for kind, value in parsers[side].feed(data):
                    if side == 'request' and kind == 'head':
                        exchange = Exchange(*value, at)
                    elif side == 'request' and kind == 'body':
                        exchange.body += value
                    elif side == 'request':
                        self.sink.request(exchange)
                    elif exchange and kind == 'head':
                        exchange.status, exchange.first = int(value[0].split(' ')[1]), at
                    elif exchange and kind == 'body':
                        exchange.receive(value, at)
                    elif exchange:
                        self.sink.reply(exchange, at, None)
                        exchange = None
            except Exception as e:  # never the traffic's problem: the bytes went through
                self.sink.lost('model traffic', repr(e))


def size(value):
    return len(value.encode('utf-8', 'surrogatepass')) if isinstance(value, str) else len(json.dumps(value, ensure_ascii=False).encode('utf-8', 'surrogatepass')) if value else 0


def parts(body):
    """How many bytes of a request each kind of content takes."""
    p = dict(system=0, tools=size(body.get('tools')), user=0, assistant=0, tool_calls=0, reasoning=0, tool_results=0)
    for m in body.get('messages') or []:
        role = m.get('role')
        p['system' if role in ('system', 'developer') else 'tool_results' if role == 'tool' else 'assistant' if role == 'assistant' else 'user'] += size(m.get('content'))
        p['tool_calls'] += size(m.get('tool_calls'))
        p['reasoning'] += size(m.get('reasoning') or m.get('reasoning_content'))
    return p


def delta(before, after):
    """What changed in the conversation since the request before."""
    key = lambda m: (m.get('role'), m.get('tool_call_id'))
    kept, changed = 0, []
    for i, (a, b) in enumerate(zip(before, after)):
        if a == b:
            kept += 1
        elif key(a) == key(b):
            changed.append({'index': i, 'role': a.get('role'), 'tool_call_id': a.get('tool_call_id'), 'bytes_before': size(a), 'bytes_after': size(b)})
        else:
            break
    else:
        i = min(len(before), len(after))
    row = lambda n, m: {'index': n, 'role': m.get('role'), 'tool_call_id': m.get('tool_call_id'), 'bytes': size(m)}
    return {'kept': kept, 'changed': changed, 'removed': [row(n, m) for n, m in enumerate(before[i:], i)], 'added': [row(n, m) for n, m in enumerate(after[i:], i)]}


# ---- files -----------------------------------------------------------------

def unified(before, after):
    out = []
    for line in difflib.unified_diff(before.split('\n'), after.split('\n'), lineterm='', n=2):
        out.append(line)
    return '\n'.join(out[2:])


class Files:
    """The shared folders as they were at the last look."""

    def __init__(self, roots, log):
        self.roots, self.log, self.known, self.text = roots, log, {}, {}

    def look(self):
        """What changed since the last look: a list of changes."""
        found, changes = {}, []
        for label, root in self.roots.items():
            for folder, folders, names in os.walk(root):
                for name in names + [d for d in folders if os.path.islink(os.path.join(folder, d))]:
                    path = os.path.join(folder, name)
                    try:
                        s = os.lstat(path)
                    except OSError:
                        continue
                    found[f'{label}/{os.path.relpath(path, root)}'] = path, s
        for name, (path, s) in found.items():
            old, mark = self.known.get(name), (s.st_ino, s.st_size, s.st_mtime_ns, s.st_ctime_ns)
            if old and old['mark'] == mark:
                continue
            try:
                new = {**self.read(path, s), 'mark': mark}
            except OSError:
                continue  # gone again: the next look sees that
            if not old or old['sha256'] != new['sha256']:
                changes.append(self.change(name, old, new, s.st_mtime))
            self.known[name] = new
        for name in self.known.keys() - found.keys():
            changes.append(self.change(name, self.known.pop(name), None, None))
        return sorted(changes, key=lambda c: c['path'])

    def read(self, path, s):
        if stat.S_ISLNK(s.st_mode):
            data = os.readlink(path).encode()
            return {'sha256': digest(b'link:' + data), 'bytes': 0, 'link': data.decode(errors='replace')}
        if not stat.S_ISREG(s.st_mode):
            return {'sha256': 'special', 'bytes': 0}
        if s.st_size > MAX_FILE:
            h = hashlib.sha256()
            with open(path, 'rb') as f:
                while piece := f.read(1 << 20):
                    h.update(piece)
            return {'sha256': h.hexdigest(), 'bytes': s.st_size, 'not_stored': 'too large'}
        with open(path, 'rb') as f:
            data = f.read()
        return {'sha256': digest(data), 'bytes': len(data), 'blob': self.log.blob(data)}

    def stored(self, entry):
        if not entry or 'blob' not in entry:
            return '' if not entry else None
        data = logcheck.blob(self.log.folder, entry['blob'])
        try:
            return None if b'\0' in data else data.decode('utf-8')
        except UnicodeDecodeError:
            return None

    def change(self, name, old, new, mtime):
        c = {'path': name, 'change': 'created' if not old else 'deleted' if not new else 'changed', 'before': self.entry(old), 'after': self.entry(new), 'mtime': mtime}
        a, b = self.stored(old), self.stored(new)
        if a is None or b is None:
            return {**c, 'diff': None, 'no_diff': 'not text'}
        la, lb = a.split('\n'), b.split('\n')
        if max(len(la), len(lb)) > MAX_DIFF_LINES:
            return {**c, 'diff': None, 'no_diff': 'too long'}
        c['diff'] = unified(a, b)
        if old and new:
            same = sum(m.size for m in difflib.SequenceMatcher(None, la, lb).get_matching_blocks())
            c['unchanged_share'] = round(same / max(1, len(lb)), 4)
        return c

    @staticmethod
    def entry(e):
        return {k: v for k, v in e.items() if k != 'mark'} if e else None

    def manifest(self):
        return [{'path': n, **self.entry(e)} for n, e in sorted(self.known.items())]


# ---- one task --------------------------------------------------------------

class Task:
    def __init__(self, recorder, log, limits):
        self.r, self.log, self.limits = recorder, log, limits
        self.lock, self.reading = threading.Condition(threading.RLock()), threading.RLock()
        self.open, self.requests, self.previous, self.replied_calls, self.last_reply = {}, 0, {}, {}, None
        self.session = self.turn = None
        self.phase, self.children, self.round, self.goh_end = 'setup', 0, 0, {}
        self.calls, self.repeats, self.changes, self.finished, self.streamed = {}, {}, 0, [], {}
        self.files, self.tails, self.trace, self.stop, self.follower, self.lost, self.spent = None, {}, None, threading.Event(), None, 0, 0.0
        self.artifacts, self.span_open = set(), {}
        self.over = threading.Event()
        self.host_watch = threading.Thread(target=self.watch_host, daemon=True)
        self.host_watch.start()

    def emit(self, source, kind, data, **kw):
        kw.setdefault('session', self.session)
        kw.setdefault('turn', self.turn)
        return self.log.emit(source, kind, data, **kw)

    def problem(self, where, detail):
        self.lost += 1
        self.emit('runner', 'logger_error', {'where': where, 'detail': detail})

    def span(self, name, began, source='runner', **data):
        """A stretch of time the task spent on one thing."""
        self.emit(source, 'span', {'name': name, 'start_ms': self.log.ms(began), 'end_ms': self.log.ms(), **data})

    # -- model traffic, called by the relay's reading threads

    def request(self, x):
        t = time.thread_time()
        if self.phase == 'agent':
            self.catch_up()  # goh wrote down what led to this request before sending it
        try:
            body = json.loads(x.body) if x.body else {}
        except ValueError:
            body = {}
        messages = body.get('messages') or []
        first = str((messages or [{}])[0].get('content', ''))
        with self.lock:
            purpose = ('grading' if self.phase == 'grading' else 'compaction' if first.startswith('Summarize this coding session') else
                       'other' if not messages else 'subagent' if self.children else 'turn' if body.get('tools') else 'title_or_other')
            before = self.previous.get(purpose)
            self.requests += 1
            change = delta(before, messages) if before is not None else None
            x.id = self.emit('proxy', 'model_request', {
                'n': self.requests, 'purpose': purpose, 'method': x.method, 'path': re.sub(r'/_harnessbench/[^/]+', '', x.path),
                'parameters': {k: v for k, v in body.items() if k not in ('messages', 'tools')}, 'tools': len(body.get('tools') or []), 'messages': len(messages),
                'body': {'blob': self.log.blob(x.body), 'bytes': len(x.body)}, 'part_bytes': parts(body), 'estimated_tokens_bytes_over_4': len(x.body) // 4,
                'context': self.limits, 'since_last_request': change, 'start_ms': self.log.ms(x.sent)}, parent=self.last_reply)
            for row in (change or {}).get('added', []):
                if row['role'] in ('user', 'system'):  # goh speaking to the model, not the task
                    self.emit('proxy', 'injected_message', {'index': row['index'], 'role': row['role'], 'content': messages[row['index']].get('content')}, parent=x.id)
            self.previous[purpose] = messages
            self.open[x.id] = x
        self.spent += time.thread_time() - t

    def reply(self, x, at, closed_by):
        t = time.thread_time()
        if x.id is None:
            return  # sent while no task was running
        if x.lines.strip() and not x.chunks:
            x.piece(x.raw, at)  # one JSON object instead of a stream
        u, ms = x.usage or {}, self.log.ms
        calls = [x.calls[k] for k in sorted(x.calls)]
        begun = min(x.marks.values(), default=None)
        out = u.get('completion_tokens')
        bad = []
        for c in calls:
            try:
                bad += [c['id']] * (not isinstance(json.loads(c['arguments'] or '{}'), dict))
            except ValueError:
                bad.append(c['id'])
        with self.lock:
            self.open.pop(x.id, None)
            self.last_reply = self.emit('proxy', 'model_reply', {
                'http_status': x.status, 'complete': closed_by is None, 'closed_by': closed_by, 'finish_reason': x.finish, 'model': x.model,
                'start_ms': ms(x.sent), 'first_byte_ms': x.first and ms(x.first), 'first_reasoning_ms': 'reasoning' in x.marks and ms(x.marks['reasoning']) or None,
                'first_text_ms': 'text' in x.marks and ms(x.marks['text']) or None, 'first_tool_call_ms': 'tool_call' in x.marks and ms(x.marks['tool_call']) or None,
                'end_ms': ms(at), 'longest_pause_ms': round(x.gap * 1000, 1), 'stream_pieces': x.chunks,
                'output_tokens_per_second': round(out / (at - begun), 2) if out and begun and at > begun else None,
                'usage': {'input_tokens': u.get('prompt_tokens'), 'output_tokens': out, 'cached_tokens': (u.get('prompt_tokens_details') or {}).get('cached_tokens'),
                          'reasoning_tokens': (u.get('completion_tokens_details') or {}).get('reasoning_tokens')} if x.usage else None,
                'text': x.text, 'reasoning': x.reasoning, 'tool_calls': calls, 'malformed_tool_calls': bad, 'errors': x.errors,
                'raw': {'blob': self.log.blob(x.raw), 'bytes': len(x.raw)}}, parent=x.id)
            for c in calls:
                self.replied_calls[c['id']] = self.last_reply
            self.lock.notify_all()
        self.spent += time.thread_time() - t

    # -- goh, its journal and the container, read from the shared trace folder

    def agent(self, roots, trace, prompt):
        """The container is about to start."""
        self.round += 1
        self.trace, self.phase, self.stop = pathlib.Path(trace), 'agent', threading.Event()
        if self.files is None:
            self.files = Files(roots, self.log)
            self.files.look()
            self.emit('host', 'files_start', {'files': self.files.manifest()})
        else:
            self.look('before round')
        self.emit('runner', 'round_start', {'round': self.round, 'prompt': prompt})
        self.tails, self.previous = {}, {}
        self.follower = threading.Thread(target=self.follow, args=(self.stop,), daemon=True)
        self.follower.start()

    def follow(self, stop):
        while True:
            last = stop.is_set()
            t = time.thread_time()
            self.catch_up()
            self.spent += time.thread_time() - t
            if last:
                return
            stop.wait(0.02)

    def catch_up(self):
        with self.reading:
            for path, read in ((self.trace / 'container.jsonl', self.container), (self.trace / 'events.jsonl', self.goh)):
                self.drain(path, read)
            for path in sorted(self.trace.glob('sessions/*.jsonl')):
                self.drain(path, lambda e, p=path: self.journal(e, p.stem))

    def drain(self, path, read):
        for line in self.tails.setdefault(path, Tail(path)).lines():
            try:
                read(json.loads(line))
            except Exception as e:
                self.problem(path.name, repr(e))

    def container(self, e):
        kind = e.pop('kind')
        self.emit('container', {'sample': 'resources', 'process_seen': 'process', 'process_gone': 'process'}.get(kind, 'container_step'), {'what': kind, **e})

    def goh(self, e, parent_session=None):
        kind, d, session = e['type'], e.get('data'), e.get('session_id')
        if kind == 'subagent_event':
            return self.goh(d['event'], parent_session=session)
        if parent_session is None:
            self.session = session
        where = dict(session=session, parent_session=parent_session, turn=self.turn if parent_session is None else None)
        if kind in STREAMED:
            self.streamed[kind] = self.streamed.get(kind, 0) + 1
        elif kind == 'assistant_started':
            if parent_session is None:
                self.turn = where['turn'] = d['turn']
            self.emit('goh', 'turn_start', {'turn': d['turn'], 'turn_limit': self.limits['max_agent_turns'], 'at': e['timestamp']}, **where)
        elif kind == 'assistant_completed':
            m = d['message']
            self.emit('goh', 'reply_accepted', {'at': e['timestamp'], 'usage': d.get('usage'), 'model': d.get('model'), 'text_sha256': digest((m.get('content') or '').encode()),
                                               'tool_call_ids': [c['id'] for c in m.get('tool_calls') or []]}, parent=self.last_reply, **where)
        elif kind == 'tool_requested':
            self.tool_call(d['id'], d['function']['name'], d['function']['arguments'], e, where)
        elif kind == 'tool_started':
            call = self.calls.get(d['id']) or self.tool_call(d['id'], d.get('name'), json.dumps(d.get('arguments')), e, where)
            call['start'] = time.monotonic()
            self.emit('goh', 'tool_start', {'call_id': d['id'], 'name': call['name'], 'at': e['timestamp'], 'start_ms': self.log.ms(call['start'])}, parent=call['event'], **where)
        elif kind == 'tool_finished':
            self.tool_result(d, e, where)
        else:
            if kind == 'run_finished' and parent_session is None:
                self.goh_end = d
            self.children += {'subagent_started': 1, 'subagent_finished': -1}.get(kind, 0)
            self.emit('goh', NAMED.get(kind, 'goh_event'), {'name': kind, 'at': e['timestamp'], 'data': d}, **where)

    def tool_call(self, call_id, name, arguments, e, where):
        with self.lock:  # the reply that asked for it is read by another thread
            self.lock.wait_for(lambda: call_id in self.replied_calls, 2)
            parent = self.replied_calls.get(call_id)
        try:
            key = name, json.dumps(json.loads(arguments), sort_keys=True)
        except ValueError:
            key = name, arguments
        before = self.repeats.setdefault(key, [])
        event = self.emit('goh', 'tool_call', {'call_id': call_id, 'name': name, 'arguments': arguments, 'at': e['timestamp'], 'same_call_before': len(before),
                          'files_changed_since_same_call': self.changes != before[-1] if before else None}, parent=parent, **where)
        before.append(self.changes)
        self.calls[call_id] = {'event': event, 'name': name, 'start': None, 'done': False}
        return self.calls[call_id]

    def tool_result(self, d, e, where):
        now, call = time.monotonic(), self.calls.get(d['id']) or {'event': None, 'name': d.get('name'), 'start': None}
        call['done'], result = True, d.get('result') or {}
        if call['start']:  # calls shorter than one look at the file seem to take no time
            call['start'] = min(call['start'], now - (d.get('duration_ms') or 0) / 1000)
        content = str(result.get('content', ''))
        try:
            inner = json.loads(content)
        except ValueError:
            inner = None
        inner = inner if isinstance(inner, dict) else {}
        event = self.emit('goh', 'tool_result', {
            'call_id': d['id'], 'name': call['name'], 'at': e['timestamp'], 'start_ms': call['start'] and self.log.ms(call['start']), 'end_ms': self.log.ms(now),
            'duration_ms': d.get('duration_ms'), 'error': bool(result.get('error')), 'exit_code': inner.get('exit_code'), 'status': inner.get('status'),
            'timed_out': 'timed out' in str(inner.get('error', '')) or inner.get('status') == 'timeout', 'error_text': str(inner.get('error') or content[:500] * bool(result.get('error'))),
            'bytes_to_model': len(content.encode()), 'bytes_produced': inner.get('output_bytes'), 'truncated': inner.get('truncated') or inner.get('preview_truncated') or False,
            'content': content, 'full_output': self.artifact(inner.get('artifact'))}, parent=call['event'], **where)
        self.finished.append((call.get('start') or now, now, d['id'], event))
        self.look('after tool call')

    def artifact(self, inside):
        path = inside and self.trace / os.path.relpath(inside, '/trace')
        if not path or not path.is_file() or '..' in pathlib.PurePath(os.path.relpath(inside, '/trace')).parts:
            return None
        self.artifacts.add(path)
        data = path.read_bytes()[:MAX_FILE]
        return {'blob': self.log.blob(data), 'bytes': path.stat().st_size}

    def journal(self, e, session):
        if kind := FROM_JOURNAL.get(e['type']):
            self.emit('goh', kind, {'at': utc(e['time'] / 1000), 'journal': e['type'], 'data': e['data']}, session=session)

    def look(self, why):
        """Logs file changes since the last look, each with the call that made it."""
        changes = self.files.look()
        if not changes:
            return
        self.changes += 1
        wall = time.time() - time.monotonic()
        groups = {}
        for c in changes:
            # The change belongs to the call that was running when the file was last written.
            at = (c['mtime'] or time.time()) - wall
            during = [f for f in self.finished if f[0] - 0.05 <= at <= f[1] + 0.05]
            running = [(v['start'], k, v['event']) for k, v in self.calls.items() if v['start'] and not v['done'] and v['start'] - 0.05 <= at]
            owner = ('time', during[-1][2], during[-1][3]) if during else ('time', running[-1][1], running[-1][2]) if running else \
                ('last call', self.finished[-1][2], self.finished[-1][3]) if why == 'after tool call' and self.finished else ('none', None, None)
            groups.setdefault(owner, []).append(c)
        for (how, call, parent), rows in groups.items():
            self.emit('host', 'files', {'when': why, 'attributed_by': how, 'call_id': call, 'changes': rows}, parent=parent)

    def agent_done(self, code, began, timed_out=False):
        """The container has ended."""
        self.span('container', began, exit_code=code, timed_out=timed_out, round=self.round)
        began = time.monotonic()
        deadline = time.monotonic() + 5
        while self.open and time.monotonic() < deadline:
            time.sleep(0.02)
        self.stop.set()
        self.follower.join(60)
        if self.follower.is_alive():
            self.problem('trace folder', 'still being read after 60 s')
        self.look('after round')
        for path in sorted(set(self.trace.glob('sessions/*-artifacts/*')) - self.artifacts):
            if path.is_file():
                self.emit('goh', 'artifact', {'file': path.name, 'content': {'blob': self.log.blob(path.read_bytes()[:MAX_FILE]), 'bytes': path.stat().st_size}})
        errors = self.trace / 'stderr.log'
        if errors.exists() and errors.stat().st_size:
            self.emit('goh', 'stderr', {'text': errors.read_text(errors='replace')})
        self.phase, self.children = 'between', 0
        self.span('recorder', began)

    def grading(self):
        self.phase = 'grading'
        if self.files:
            self.look('before grading')
            self.emit('host', 'files_end', {'files': self.files.manifest()})

    def ended_by(self):
        """Which limit ended goh's last run, from the reason goh gives."""
        error = str(self.goh_end.get('error') or '')
        for words, name in (('turn limit', 'turn limit'), ('max_run_seconds', 'time limit'), ('identical tool call', 'stuck loop'), ('context budget', 'context limit'),
                            ('context compaction', 'compaction failed'), ('provider', 'model error')):
            if words in error:
                return name
        return 'goh finished' if self.goh_end.get('status') == 'completed' else 'goh stopped: ' + str(self.goh_end.get('status')) if self.goh_end else 'no end from goh'

    def finish(self, status, score, passed, checks, **more):
        """The task is over. Writes summary.json; returns the failed checks."""
        with self.lock:
            for x in list(self.open.values()):
                self.reply(x, time.monotonic(), 'unfinished at the end')
        if self.phase != 'grading':  # the runner gave up before it graded
            self.grading()
        self.phase = 'over'
        self.over.set()
        self.host_watch.join(10)
        self.emit('grader', 'grade', {'score': score, 'passed': passed, 'checks': checks, 'errors': more.pop('grader_errors', None), 'notes': more.pop('notes', None)})
        self.emit('runner', 'streamed_by_goh', {'counts': self.streamed})
        self.emit('runner', 'logger', {'errors': self.lost, 'redacted': self.log.redacted, 'cpu_ms': round(self.spent * 1000), 'events': self.log.seq + 2})
        self.emit('runner', 'task_end', {'status': status, 'unfinished_calls': [k for k, c in self.calls.items() if not c['done']], **more,
                                          'ended_by': more.get('ended_by') or self.ended_by()})
        self.log.file.close()
        with contextlib.suppress(OSError):
            (self.log.folder / 'live.json').unlink()
        return logcheck.finish(self.log.folder)

    # -- machine

    def watch_host(self):
        server_log = os.environ.get('OLLAMA_LOG')
        tail = Tail(pathlib.Path(server_log), at_end=True) if server_log else None
        turn = 0
        while not self.over.is_set():
            t = time.thread_time()
            try:
                if turn % 10 == 0:
                    self.emit('host', 'resources', machine())
                    if not self.r.llama:  # llama-server has no such state
                        self.emit('model_server', 'model_state', self.r.server('/api/ps'))
                for line in tail.lines() if tail else []:
                    if re.search(SERVER_TROUBLE, line):
                        self.emit('model_server', 'server_log', {'line': line.decode(errors='replace')})
                self.live()
            except Exception as e:
                self.problem('host sampler', repr(e))
            self.spent += time.thread_time() - t
            turn += 1
            self.over.wait(0.5)

    def live(self):
        """The reply being generated now, for the live page. Rewritten, not kept."""
        x = next(iter(self.open.values()), None)
        now = {'request': x.id, 'since_ms': self.log.ms(x.sent), 'now_ms': self.log.ms(), 'phase': 'writing' if x.text or x.calls else 'thinking' if x.reasoning else 'waiting',
               'pieces': x.chunks, 'reasoning': redact(x.reasoning[-1500:])[0], 'text': redact(x.text[-1500:])[0]} if x else {'request': None, 'now_ms': self.log.ms()}
        part = self.log.folder / 'live.part'
        part.write_text(json.dumps(now))
        part.rename(self.log.folder / 'live.json')


# Ollama's and llama-server's warnings; the latter ends every reply with "truncated = 0".
SERVER_TROUBLE = rb'level=(WARN|ERROR)|^[\d.:]+ [WE] |truncat(?!ed = 0)|panic'


def machine():
    pages = {k: int(v.strip(' .')) for k, v in (l.split(':') for l in run('vm_stat').splitlines()[1:] if ':' in l) if v.strip(' .').isdigit()} if platform.system() == 'Darwin' else {}
    servers = [l.split(None, 3) for l in run('ps', '-axo', 'pid=,rss=,%cpu=,comm=').splitlines() if 'ollama' in l.lower() or 'llama' in l.lower()]
    page = os.sysconf('SC_PAGE_SIZE')
    return {'load': os.getloadavg(), 'memory_free_bytes': (pages.get('Pages free', 0) + pages.get('Pages inactive', 0)) * page, 'memory_wired_bytes': pages.get('Pages wired down', 0) * page,
            'disk_free_bytes': os.statvfs(LOGS).f_bavail * os.statvfs(LOGS).f_frsize,
            'model_server': [{'pid': int(p), 'rss_bytes': int(r) * 1024, 'cpu_percent': float(c), 'command': pathlib.Path(n).name} for p, r, c, n in servers]}


def run(*command):
    return subprocess.run(command, capture_output=True, text=True).stdout.strip()


class Recorder:
    """One benchmark process. `url` is the model server's address for goh."""

    def __init__(self, benchmark, name, upstream, host, settings):
        self.benchmark, self.current, self.upstream = benchmark, None, upstream
        self.run = os.environ.get('LOG_RUN') or name
        self.policy = 'score-only' if re.search(r'-score(-|$)', name) else 'read'
        self.name, self.unreachable = name, 0
        self.folder = LOGS / self.run
        self.folder.mkdir(parents=True, exist_ok=True)
        self.relay = Relay(upstream, host, self)
        self.url = self.relay.url
        self.manifest(settings)

    def server(self, path, body=None):
        url = urllib.parse.urlsplit(self.upstream)
        try:
            with urllib.request.urlopen(urllib.request.Request(f'{url.scheme}://{url.netloc}{path}', json.dumps(body).encode() if body else None), timeout=5) as r:
                return json.load(r)
        except (OSError, ValueError) as e:
            return {'error': str(e)}

    def manifest(self, settings):
        """manifest.json: what never changes in a run, and one entry per started process."""
        path = self.folder / 'manifest.json'
        m = json.loads(path.read_text()) if path.exists() else {'v': FORMAT, 'run': self.run, 'created': utc(), 'processes': []}
        git = lambda repo, *a: run('git', '-C', str(repo), *a)
        model = settings.get('model')
        props = self.server('/props')  # llama-server; Ollama has no such page
        self.llama = 'build_info' in props
        show = {} if self.llama else self.server('/api/show', {'model': model})
        config = ''
        if log := os.environ.get('OLLAMA_LOG'):
            config = next((l.strip() for l in open(log, errors='replace') if 'server config' in l), '')
        if self.llama:
            port = str(urllib.parse.urlsplit(self.upstream).port)
            config = next((l for l in run('ps', '-axo', 'command=').splitlines() if 'llama-server' in l and '--port ' + port in l), '')
        m['processes'].append({
            'started': utc(), 'benchmark': self.benchmark, 'chunk': self.name, 'read_policy': self.policy, 'settings': settings,
            'goh_commit': git(ROOT, 'rev-parse', 'HEAD'), 'goh_source_changes': git(ROOT, 'status', '--porcelain', '--', 'cmd', 'internal', 'go.mod', 'go.sum'),
            'recorder_changes': git(ROOT, 'status', '--porcelain', '--', 'bench'),
            'benchmark_commit': git(ROOT / 'research' / self.benchmark, 'rev-parse', 'HEAD'),
            'model': {'name': model, 'digest': next((x.get('digest') for x in self.server('/api/tags').get('models', []) if x['name'] == model), None),
                      'details': show.get('details'), 'parameters': show.get('parameters'), 'capabilities': show.get('capabilities'),
                      **({'file': props.get('model_path'), 'quantization': props.get('model_ftype')} if self.llama else {})},
            'model_server': {'version': 'llama-server ' + props['build_info'] if self.llama else self.server('/api/version').get('version'), 'config': redact(config)[0]},
            'machine': {'os': platform.platform(), 'cpu': run('sysctl', '-n', 'machdep.cpu.brand_string'), 'cores': os.cpu_count(),
                        'memory_bytes': int(run('sysctl', '-n', 'hw.memsize') or 0), 'container_engine': run('container', '--version')},
            'pid': os.getpid()})
        part = path.with_suffix('.part')
        part.write_text(json.dumps(m, indent=1))
        part.rename(path)

    def task(self, task, limits, **meta):
        folder = self.folder / self.benchmark / task
        attempt = 1 + max([int(p.name.split('-')[1]) for p in folder.glob('attempt-*')], default=0)
        log = Log(folder / f'attempt-{attempt}', {'run': self.run, 'benchmark': self.benchmark, 'task': task, 'attempt': attempt, 'read_policy': self.policy})
        self.current = Task(self, log, limits)
        self.current.emit('runner', 'task_start', {'chunk': self.name, 'limits': limits, **meta})
        return self.current

    # The relay reports here, whatever task is running.
    def request(self, x):
        if self.current and self.current.phase != 'over':
            x.task = self.current
            x.task.request(x)

    def reply(self, x, at, closed_by):
        if x.id:
            x.task.reply(x, at, closed_by)

    def lost(self, where, detail):
        if self.current:
            self.current.problem(where, detail)

    def server_unreachable(self, detail):
        if self.current:
            self.current.emit('model_server', 'server_unreachable', {'detail': detail})
