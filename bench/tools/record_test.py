"""Run with: python3 -m unittest discover -s bench/tools -p '*_test.py'

A scripted model server and a scripted goh stand in for the real ones, so the
recorder is tested without a model or a container."""
import http.client, http.server, json, os, pathlib, sys, tempfile, threading, time, unittest

sys.path.insert(0, str(pathlib.Path(__file__).parent))
FAKE = 'sk-test' + 'A1b2C3d4' * 4
OWN = 'my-own-private-value-123'
os.environ['TEST_ONLY_API_KEY'] = OWN
os.environ.pop('OLLAMA_LOG', None)
import logcheck, record


def sse(*pieces):
    return [b'data: ' + json.dumps(p).encode() + b'\n\n' for p in pieces] + [b'data: [DONE]\n\n']


def choice(finish=None, **delta):
    return {'model': 'm', 'choices': [{'index': 0, 'delta': delta, 'finish_reason': finish}]}


REPLY = sse(choice(reasoning='Let me '), choice(reasoning='think.'), choice(content='Writing é.'),
            choice(tool_calls=[{'index': 0, 'id': 'call_1', 'function': {'name': 'write_file', 'arguments': '{"path":"a.txt"}'}}]), choice('tool_calls'),
            {'model': 'm', 'choices': [], 'usage': {'prompt_tokens': 100, 'completion_tokens': 20, 'prompt_tokens_details': {'cached_tokens': 40}}})


class Model(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    seen, pause, props = [], 0.0, {}

    def do_POST(self):
        Model.seen.append(self.rfile.read(int(self.headers['Content-Length'])))
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream')
        self.send_header('Transfer-Encoding', 'chunked')
        self.end_headers()
        try:
            for piece in REPLY:
                self.wfile.write(b'%x\r\n%s\r\n' % (len(piece), piece))
                self.wfile.flush()
                time.sleep(Model.pause)
            self.wfile.write(b'0\r\n\r\n')
        except OSError:
            self.close_connection = True

    def do_GET(self):
        body = json.dumps(Model.props if self.path == '/props' else {}).encode()
        self.send_response(200)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *a):
        pass


class RecorderTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.model = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Model)
        threading.Thread(target=cls.model.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.model.shutdown()
        cls.model.server_close()

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.root = pathlib.Path(self.dir.name)
        record.LOGS = self.root / 'logs'
        Model.seen, Model.pause = [], 0.0
        self.r = record.Recorder('pawbench', 'x-read-01', f'http://127.0.0.1:{self.model.server_port}/v1', '127.0.0.1', {'model': 'm'})

    def tearDown(self):
        self.dir.cleanup()

    def begin(self, name='T1'):
        self.work, self.trace = self.root / name / 'work', self.root / name / 'trace'
        (self.trace / 'sessions').mkdir(parents=True, exist_ok=True)
        self.work.mkdir(exist_ok=True)
        (self.work / 'start.txt').write_text('one\ntwo\nthree')
        (self.work / 'old.bin').write_bytes(b'\0\1\2')
        task = self.r.task(name, {'max_agent_turns': 60})
        task.log.began = time.monotonic()  # the time limit below is for real tasks, not for this set-up
        task.agent({'workspace': self.work}, self.trace, 'Do it')
        return task

    def ask(self, connection=None, messages=None, address=None):
        c = connection or http.client.HTTPConnection(address or self.r.url.split('/')[2])
        body = json.dumps({'model': 'm', 'stream': True, 'messages': messages or [{'role': 'system', 'content': 'S'}, {'role': 'user', 'content': 'Do it ' + FAKE + ' ' + OWN}], 'tools': [{'type': 'function'}]}).encode()
        c.request('POST', '/v1/chat/completions', body, {'Authorization': 'Bearer ' + FAKE})
        got = c.getresponse().read()
        if not connection:
            c.close()
        return body, got

    def goh(self, kind, data, file='events.jsonl'):
        line = {'type': kind, 'session_id': 's1', 'timestamp': record.utc(), 'data': data} if file == 'events.jsonl' else {'type': kind, 'time': time.time() * 1000, 'data': data}
        with open(self.trace / file, 'a') as f:
            f.write(json.dumps(line) + '\n')

    def turn(self):
        """One model turn whose tool call rewrites, creates and deletes files."""
        self.goh('run_started', {})
        self.goh('assistant_started', {'turn': 1})
        sent, got = self.ask()
        self.goh('usage', {'prompt_tokens': 100, 'completion_tokens': 20, 'purpose': 'turn'}, 'sessions/s1.jsonl')
        self.goh('assistant_completed', {'message': {'content': 'Writing é.', 'tool_calls': [{'id': 'call_1'}]}, 'usage': {}})
        self.goh('tool_requested', {'id': 'call_1', 'function': {'name': 'write_file', 'arguments': '{"path":"a.txt"}'}})
        self.goh('tool_started', {'id': 'call_1', 'name': 'write_file'})
        time.sleep(0.15)
        (self.work / 'start.txt').write_text('one\n2\nthree\nfour\n')
        (self.work / 'new.txt').write_text('new ' + FAKE)
        (self.work / 'old.bin').unlink()
        self.goh('tool_finished', {'id': 'call_1', 'duration_ms': 150, 'result': {'content': json.dumps({'output': 'done', 'exit_code': 0, 'output_bytes': 4})}})
        self.goh('run_finished', {'status': 'completed', 'outcome': 'verified'})
        return sent, got

    def end(self, task, began):
        task.agent_done(0, began)
        task.grading()
        failed = task.finish('completed', 1.0, True, [{'id': 'c', 'pass': True}])
        return failed, logcheck.events(task.log.folder), json.loads((task.log.folder / 'summary.json').read_text())

    def test_whole_task(self):
        began, task = time.monotonic(), self.begin()
        sent, got = self.turn()
        self.assertEqual(sent, Model.seen[-1], 'the relay changed the request')
        self.assertEqual(b''.join(REPLY), got, 'the relay changed the reply')
        failed, events, s = self.end(task, began)
        self.assertEqual([], failed, s['checks'])
        self.assertEqual({'input_tokens': 100, 'cached_tokens': 40, 'output_tokens': 20, 'reasoning_tokens': 0}, s['tokens'])
        get = lambda kind: [e for e in events if e['type'] == kind]
        reply, call, result, files = get('model_reply')[0], get('tool_call')[0], get('tool_result')[0], get('files')[0]
        self.assertEqual([get('model_request')[0]['id'], reply['id'], call['id'], result['id']], [reply['parent'], call['parent'], result['parent'], files['parent']])
        self.assertEqual(('Let me think.', 'Writing é.', 'tool_calls'), (reply['data']['reasoning'], reply['data']['text'], reply['data']['finish_reason']))
        self.assertEqual({'workspace/start.txt': 'changed', 'workspace/new.txt': 'created', 'workspace/old.bin': 'deleted'}, {c['path']: c['change'] for c in files['data']['changes']})
        self.assertEqual('call_1', files['data']['call_id'])
        self.assertEqual('goh finished', s['ended_by'])
        body = json.loads(logcheck.full(task.log.folder, get('model_request')[0]['data']['body']))
        self.assertEqual('Do it [redacted] [redacted]', body['messages'][1]['content'])

    def test_a_wrong_log_fails(self):
        began, task = time.monotonic(), self.begin()
        self.turn()
        self.end(task, began)
        path = task.log.folder / 'events.jsonl'
        lines = path.read_text().splitlines(True)
        for kind, check in (('model_reply', 'requests_paired'), ('tool_result', 'tool_calls_paired'), ('files', 'files_rebuild'), ('usage', 'sources_agree'), ('task_end', 'ended')):
            path.write_text(''.join(l for l in lines if json.loads(l)['type'] != kind))
            checks = logcheck.summarise(task.log.folder)['checks']
            self.assertFalse(checks[check]['ok'], check)
            self.assertFalse(checks['order']['ok'] and kind != 'task_end')

    def test_a_task_that_ends_before_grading_has_its_final_files(self):
        began, task = time.monotonic(), self.begin()
        self.turn()
        task.agent_done(0, began)
        self.assertEqual([], task.finish('infrastructure_error', None, None, None))
        self.assertEqual(1, sum(e['type'] == 'files_end' for e in logcheck.events(task.log.folder)))

    def test_only_a_reply_ending_after_goh_may_be_missing_from_the_provider_trace(self):
        began, task = time.monotonic(), self.begin()
        self.turn()
        self.end(task, began)
        path = task.log.folder / 'events.jsonl'
        events = logcheck.events(task.log.folder)
        reply = next(e for e in events if e['type'] == 'model_reply')['data']
        events[-1]['data']['provider_trace_usage'] = {'input_tokens': 0, 'cached_tokens': 0, 'output_tokens': 0}
        for goh_end, ok in ((reply['end_ms'] + 1, False), (reply['end_ms'] - 0.1, True)):
            steps = [{**events[0], 'type': 'container_step', 'mono_ms': ms, 'data': {'what': what}} for what, ms in (('goh_start', 0), ('goh_exit', goh_end))]
            path.write_text(''.join(json.dumps(e) + '\n' for e in events[:1] + steps + events[1:]))
            self.assertEqual(ok, logcheck.summarise(task.log.folder)['checks']['tokens']['ok'], goh_end)

    def test_only_a_reply_cut_off_at_the_limit_may_have_an_unrun_call(self):
        began, task = time.monotonic(), self.begin()
        self.turn()
        self.end(task, began)
        path = task.log.folder / 'events.jsonl'
        events = logcheck.events(task.log.folder)
        reply = next(e for e in events if e['type'] == 'model_reply')
        for reason, ok in (('tool_calls', False), ('length', True)):
            reply['data'].update(finish_reason=reason, tool_calls=reply['data']['tool_calls'][:1] + [{'id': 'call_2', 'name': 'shell'}])
            path.write_text(''.join(json.dumps(e) + '\n' for e in events))
            self.assertEqual(ok, logcheck.summarise(task.log.folder)['checks']['sources_agree']['ok'], reason)

    def test_goh_need_not_count_the_graders_requests(self):
        began, task = time.monotonic(), self.begin()
        self.turn()
        self.end(task, began)
        path = task.log.folder / 'events.jsonl'
        events = logcheck.events(task.log.folder)
        request = next(e for e in events if e['type'] == 'model_request')
        events = [e for e in events if e['type'] != 'usage']
        for purpose, ok in (('turn', False), ('grading', True)):
            request['data']['purpose'] = purpose
            path.write_text(''.join(json.dumps(e) + '\n' for e in events))
            self.assertEqual(ok, logcheck.summarise(task.log.folder)['checks']['sources_agree']['ok'], purpose)

    def test_no_secret_reaches_the_log(self):
        began, task = time.monotonic(), self.begin()
        self.turn()
        self.end(task, began)
        for path in record.LOGS.rglob('*'):
            if path.is_file():
                data = logcheck.blob(task.log.folder, path.name[:-3]) if path.suffix == '.gz' else path.read_bytes()
                for secret in (FAKE, OWN):
                    self.assertNotIn(secret.encode(), data, path.name)

    def test_kept_alive_connection_and_notes(self):
        began, task = time.monotonic(), self.begin()
        c = http.client.HTTPConnection(self.r.url.split('/')[2])
        first = [{'role': 'system', 'content': 'S'}, {'role': 'user', 'content': 'P'}, {'role': 'tool', 'tool_call_id': 't', 'content': 'long result'}]
        self.ask(c, first)
        self.ask(c, first[:2] + [{'role': 'tool', 'tool_call_id': 't', 'content': 'cut'}, {'role': 'user', 'content': 'One more check'}])
        c.close()
        _, events, _ = self.end(task, began)
        requests = [e['data'] for e in events if e['type'] == 'model_request']
        self.assertEqual(2, len(requests))
        self.assertEqual(1, len(requests[1]['since_last_request']['changed']))
        self.assertEqual(['One more check'], [e['data']['content'] for e in events if e['type'] == 'injected_message'])

    def test_events_before_a_request_are_logged_before_it(self):
        began, task = time.monotonic(), self.begin()
        self.goh('run_finished', {'status': 'budget_exhausted', 'error': 'model turn limit reached'})
        for n in range(20):
            self.goh('assistant_started', {'turn': n})
            self.ask()
        _, events, s = self.end(task, began)
        self.assertEqual('turn limit', s['ended_by'])
        self.assertEqual(list(range(20)), [e['turn'] for e in events if e['type'] == 'model_request'])

    def test_reply_cut_off_by_goh(self):
        began, task = time.monotonic(), self.begin()
        Model.pause = 0.1
        c = http.client.HTTPConnection(self.r.url.split('/')[2])
        c.request('POST', '/v1/chat/completions', b'{"messages":[{"role":"user","content":"x"}]}')
        r = c.getresponse()
        r.read(1)
        r.close()
        c.close()
        time.sleep(0.5)
        _, events, _ = self.end(task, began)
        reply = next(e['data'] for e in events if e['type'] == 'model_reply')
        self.assertFalse(reply['complete'])
        self.assertEqual('client', reply['closed_by'])

    def test_killed_run_stays_readable_and_the_next_attempt_is_apart(self):
        task = self.begin()
        self.turn()
        time.sleep(0.1)
        task.over.set()  # as a kill would, stop writing without an end
        task.stop.set()
        task.follower.join()
        task.host_watch.join()
        with open(task.log.folder / 'events.jsonl', 'a') as f:
            f.write('{"cut off')
        self.assertEqual('interrupted', logcheck.summarise(task.log.folder)['status'])
        began, again = time.monotonic(), self.begin()
        self.assertEqual('attempt-2', again.log.folder.name)
        self.end(again, began)
        self.assertEqual({2}, {e['attempt'] for e in logcheck.events(again.log.folder)})

    def test_llama_server_is_identified(self):
        Model.props = {'build_info': 'b1', 'model_path': '/m/big.gguf', 'model_ftype': 'Q4'}
        self.addCleanup(setattr, Model, 'props', {})
        r = record.Recorder('pawbench', 'y-read-01', f'http://127.0.0.1:{self.model.server_port}/v1', '127.0.0.1', {'model': 'm'})
        p = json.loads((r.folder / 'manifest.json').read_text())['processes'][-1]
        self.assertEqual(('/m/big.gguf', 'Q4', 'llama-server b1'), (p['model']['file'], p['model']['quantization'], p['model_server']['version']))

    def test_relay_adds_no_delay(self):
        Model.pause = 0.02
        took = []
        for address in (self.r.url.split('/')[2], f'127.0.0.1:{self.model.server_port}'):
            began = time.monotonic()
            for _ in range(10):
                self.ask(address=address)
            took.append(time.monotonic() - began)
        self.assertLess(took[0], took[1] * 1.1)


class PartsTest(unittest.TestCase):
    def test_server_trouble(self):
        for line, trouble in ((b'1.23.526.725 W slot failed', True), (b'level=WARN x', True), (b'input truncated', True),
                              (b'1.23.526.888 I slot release: n_tokens = 4687, truncated = 0', False), (b'1.23.526.722 I slot print_timing', False)):
            self.assertEqual(trouble, bool(record.re.search(record.SERVER_TROUBLE, line)), line)

    def test_diffs_apply(self):
        for a, b in (('', 'x'), ('x', ''), ('a\nb\nc\n', 'a\nB\nc'), ('', '\n\n'), ('1\n2\n3\n4\n5\n6\n7\n8\n9', '0\n1\n2\n4\n5\n6\n7\n8\n9\n10'), ('--- x\n+++ y', '+++ y\n--- z'), ('same', 'same')):
            self.assertEqual(b, logcheck.apply(a, record.unified(a, b)))

    def test_messages_split_at_any_byte(self):
        wire = b'HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n3;x\r\n\r\n!\r\n0\r\n\r\nHTTP/1.1 400 Bad\r\nContent-Length: 2\r\n\r\nno'
        for step in (1, 3, 7, len(wire)):
            m, out, ends = record.Message(True), b'', 0
            for i in range(0, len(wire), step):
                for kind, value in m.feed(wire[i:i + step]):
                    out += value if kind == 'body' else b''
                    ends += kind == 'end'
            self.assertEqual((b'hello\r\n!no', 2), (out, ends))

    def test_time_adds_up(self):
        self.assertEqual({'a': 4, 'b': 2, 'unexplained': 3}, logcheck.split_time({'a': [(0, 2), (3, 5)], 'b': [(1, 6)]}, 9))

    def test_prose_is_not_a_secret(self):
        text = 'Use bearer authentication for risk-assessment-of-everything'
        self.assertEqual((text, 0), record.redact(text))


if __name__ == '__main__':
    unittest.main()
