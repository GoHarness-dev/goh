#!/usr/bin/env python3
"""One goh turn inside a Harness-Bench container (its OCI harness contract)."""
import json, os, pathlib, socket, subprocess, sys, threading, time, urllib.parse

env = os.environ
config = json.loads(pathlib.Path(env['HARNESSBENCH_CONFIG']).read_text())
trace = pathlib.Path(env['HARNESSBENCH_TRACE'])
home = pathlib.Path(env['HARNESSBENCH_STATE'], 'home')
home.mkdir(parents=True, exist_ok=True)

# goh speaks plain HTTP only to this machine, and the benchmark's model proxy is
# on the host: relay a loopback port to it.
proxy = urllib.parse.urlsplit(config['base_url'])


def pipe(a, b):
    try:
        while data := a.recv(65536):
            b.sendall(data)
        b.shutdown(socket.SHUT_WR)
    except OSError:
        for s in (a, b):
            try:
                s.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass


def relay(server):
    while True:
        client, _ = server.accept()
        try:
            upstream = socket.create_connection((proxy.hostname, proxy.port), timeout=30)
        except OSError as e:
            print('model proxy unreachable:', e, file=sys.stderr)
            client.close()
            continue
        upstream.settimeout(None)
        for pair in ((client, upstream), (upstream, client)):
            threading.Thread(target=pipe, args=pair, daemon=True).start()


server = socket.create_server(('127.0.0.1', 0))
threading.Thread(target=relay, args=(server,), daemon=True).start()


# What the container does, for the benchmark log (bench/LOG_FORMAT.md): the host
# cannot see these processes. Beside goh's own files, not in sessions/, which
# PawBench's grader reads as the transcript.
watch = open(trace / 'container.jsonl', 'a', buffering=1)


def note(kind, **data):
    watch.write(json.dumps({'t': time.time(), 'kind': kind, **data}) + '\n')


def processes():
    found = {}
    for p in pathlib.Path('/proc').iterdir():
        if p.name.isdigit():
            try:
                stat = (p / 'stat').read_text().rsplit(')', 1)[1].split()
                command = (p / 'cmdline').read_bytes().replace(b'\0', b' ').decode(errors='replace').strip()
            except OSError:
                continue  # it ended meanwhile
            if command:
                found[int(p.name), stat[19]] = {'pid': int(p.name), 'ppid': int(stat[1]), 'command': command[:4000],
                                                'cpu_ticks': int(stat[11]) + int(stat[12]), 'rss_pages': int(stat[21])}
    return found


def sample():
    known, turn = {}, 0
    while True:
        now = processes()
        for key in now.keys() - known.keys():
            note('process_seen', **now[key])
        for key in known.keys() - now.keys():
            note('process_gone', pid=key[0], cpu_ticks=known[key]['cpu_ticks'])
        if turn % 5 == 0:
            memory = dict(l.split(':') for l in open('/proc/meminfo'))
            note('sample', cpu_ticks=[int(v) for v in open('/proc/stat').readline().split()[1:9]], processes=len(now),
                 memory_total_kb=int(memory['MemTotal'].split()[0]), memory_available_kb=int(memory['MemAvailable'].split()[0]))
        known, turn = now, turn + 1
        time.sleep(1)


note('entry')
threading.Thread(target=sample, daemon=True).start()

settings = home / 'goh.json'
settings.write_text(json.dumps({**config['goh'], 'base_url': f"http://127.0.0.1:{server.getsockname()[1]}{proxy.path}"}))
with open(trace / 'events.jsonl', 'wb') as out, open(trace / 'stderr.log', 'wb') as err:
    note('goh_start')
    code = subprocess.run(
        ['goh', 'run', '--project', env['HARNESSBENCH_WORKSPACE'], '--config', str(settings),
         '--prompt', pathlib.Path(env['HARNESSBENCH_PROMPT']).read_text(), '--format', 'json',
         '--access', 'full', '--allow', 'all', '--session-dir', str(trace / 'sessions')],
        env={**env, 'HOME': str(home), 'GOH_PHASES': '1'}, stdout=out, stderr=err).returncode
note('goh_exit', code=code)
sys.stderr.write((trace / 'stderr.log').read_text(errors='replace')[-4000:])
subprocess.run(['chmod', '-R', 'a+rX', env['HARNESSBENCH_WORKSPACE'], str(trace)], stderr=subprocess.DEVNULL)
# A run that ended itself (unverified, out of turns, ...) is graded on what it
# left; only one that never got a model reply is an error.
finished = [json.loads(l) for l in open(trace / 'events.jsonl') if '"run_finished"' in l]
sys.exit(code if not finished or finished[-1].get('status') == 'failed' else 0)
