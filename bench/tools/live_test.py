"""Run with: python3 -m unittest discover -s bench/tools -p '*_test.py'"""
import http.client, http.server, json, pathlib, sys, tempfile, threading, unittest

sys.path.insert(0, str(pathlib.Path(__file__).parent))
import live


class LiveTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        live.LOGS = pathlib.Path(self.dir.name) / 'logs'
        self.folder = live.LOGS / 'r1/pawbench/T1/attempt-1'
        (self.folder / 'blobs').mkdir(parents=True)
        self.server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), live.Page)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.dir.cleanup()

    def write(self, policy):
        with open(self.folder / 'events.jsonl', 'a') as f:
            f.write(json.dumps({'seq': 1, 'mono_ms': 1, 'read_policy': policy, 'type': 'tool_result', 'data': {
                'name': 'shell', 'duration_ms': 5, 'content': 'SECRET-TEXT', 'changes': [{'path': 'SECRET-PATH', 'diff': {'blob': 'a' * 64, 'bytes': 9, 'preview': 'SECRET-DIFF'}}]}}) + '\n{"cut off')
        (self.folder / 'live.json').write_text(json.dumps({'phase': 'thinking', 'reasoning': 'SECRET-THOUGHT'}))

    def get(self, path, host='127.0.0.1'):
        c = http.client.HTTPConnection('127.0.0.1', self.server.server_port)
        c.request('GET', path, headers={'Host': host})
        r = c.getresponse()
        body = r.read().decode()
        c.close()
        return r.status, body

    def test_score_only_text_needs_the_switch(self):
        self.write('score-only')
        url = '/events?folder=r1/pawbench/T1/attempt-1'
        status, body = self.get(url)
        self.assertEqual(200, status)
        self.assertNotIn('SECRET', body)
        self.assertEqual(('shell', 5), (json.loads(body)['events'][0]['data']['name'], json.loads(body)['events'][0]['data']['duration_ms']))
        self.assertEqual(403, self.get('/blob?folder=r1/pawbench/T1/attempt-1&name=' + 'a' * 64)[0])
        self.assertIn('SECRET-TEXT', self.get(url + '&text=1')[1])

    def test_readable_task_shows_its_text(self):
        self.write('read')
        self.assertIn('SECRET-TEXT', self.get('/events?folder=r1/pawbench/T1/attempt-1')[1])

    def test_overview_leaves_out_a_score_only_title(self):
        self.addCleanup(setattr, live, 'RESULTS', live.RESULTS)
        live.RESULTS = pathlib.Path(self.dir.name)
        d = live.RESULTS / 'pawbench/c1/tasks/T1'
        d.mkdir(parents=True)
        (d / 'result.json').write_text(json.dumps({'title': 'SECRET-TITLE', 'domain': 'Finance'}))
        (self.folder / 'summary.json').write_text(json.dumps({'goh_outcome': 'verified', 'grade': 'SECRET-GRADE'}))
        for n, (policy, title) in enumerate((('score-only', None), ('read', 'SECRET-TITLE'))):
            line = {'benchmark': 'pawbench', 'task': 'T1', 'chunk': 'c1', 'read_policy': policy, 'ended': str(n), 'checks_ok': True, 'log_bytes': 1, 'folder': 'pawbench/T1/attempt-1'}
            (live.LOGS / 'r1/index.jsonl').write_text(json.dumps(line) + '\n')
            logs = live.snapshot()['logs']  # the run has no manifest yet
            a = logs['attempts'][0]
            self.assertEqual((title, 'Finance', 'verified', {'r1': {}}), (a['title'], a['domain'], a['goh_outcome'], logs['runs']))
            self.assertNotIn('SECRET-GRADE', json.dumps(logs))

    def test_time_left_ignores_an_earlier_run(self):
        self.addCleanup(setattr, live, 'RESULTS', live.RESULTS)
        live.RESULTS = pathlib.Path(self.dir.name)
        for run, seconds in (('old', 10), ('new', 100)):
            d = live.RESULTS / 'harness-bench' / run / 'tasks/a'
            d.mkdir(parents=True)
            (d / 'result.json').write_text(json.dumps({'elapsed_sec': seconds, 'outcome_score': 1}))
        (live.RESULTS / 'harness-bench/plan.tsv').write_text('Old\tg\told\ta,b,c,d\nNew\tg\tnew\ta,b\n')
        self.assertEqual(100, live.snapshot()['benchmarks'][0]['left_seconds'])

    def test_only_log_folders_are_served(self):
        self.write('read')
        for folder in ('../logs/r1/pawbench/T1/attempt-1', 'r1/../../etc/attempt-1', '/etc', 'r1/pawbench/T1', ''):
            self.assertEqual(404, self.get('/events?folder=' + folder)[0], folder)
        self.assertEqual(403, self.get('/blob?folder=r1/pawbench/T1/attempt-1&name=../events.jsonl')[0])
        self.assertEqual(403, self.get('/data', host='evil.example')[0])


if __name__ == '__main__':
    unittest.main()
