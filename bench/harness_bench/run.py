#!/usr/bin/env python3
"""Run Harness-Bench (github.com/Qihoo360/harness-bench) with goh.

  uv run --project research/harness-bench python bench/harness_bench/run.py \\
    --base-url http://127.0.0.1:18080/v1 --model qwen4-27b-a3b-coder --thinking high \\
    --context-window 32768 --max-tokens 4096 --workers 1 --tasks 028-excel-like-cleaning

Every option goes to the benchmark's own tools/run_benchmark.py, which is used
unmodified from a checkout (HARNESS_BENCH_DIR, default research/harness-bench).
This file only adds goh to its harness list, records each task (bench/LOG_FORMAT.md)
and, where Docker is not installed, runs its Docker commands with Apple's `container`.
"""
import hashlib, json, os, pathlib, platform, re, shutil, subprocess, sys, tempfile, time

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parents[1]
BENCH = pathlib.Path(os.environ.get('HARNESS_BENCH_DIR', ROOT / 'research/harness-bench')).resolve()
sys.path[:0] = [str(BENCH / 'tools'), str(BENCH / 'src'), str(ROOT / 'bench/tools')]
import container_runtime
import record

APPLE = shutil.which('docker') is None
GATEWAY = 'host.docker.internal'
# Docker options without an Apple counterpart. Each Apple container is its own
# virtual machine, which already gives the isolation these ask for.
DROP_VALUE = {'--security-opt', '--pids-limit', '--add-host'}
DROP_FLAG = {'--pull=false', '--provenance=false', '--no-healthcheck'}
KEEP_FLAG = {'--rm', '--read-only'}


def apple_args(args):
    """The `container` arguments for a docker command line."""
    if args[:1] == ('volume',):
        return [a for a in args if a != '--force']
    if args[:1] == ('pull',):
        return ['image', 'pull', '--platform', 'linux/' + arch(), *args[1:]]
    if args[:1] not in (('run',), ('build',)):
        return list(args)
    out, i = [args[0], '--progress', 'none' if args[0] == 'run' else 'plain'], 1
    while i < len(args):
        a = args[i]
        if not a.startswith('-'):  # the image: the rest is its command
            return out + list(args[i:])
        if a in DROP_FLAG | KEEP_FLAG:
            out += [a] * (a in KEEP_FLAG)
            i += 1
            continue
        value = args[i + 1]
        i += 2
        if a in DROP_VALUE or (a, value) == ('--network', 'bridge'):
            continue
        if a == '--tmpfs':
            value = value.split(':')[0]
        out += [a, value]
    return out


def arch():
    return 'arm64' if platform.machine() in ('arm64', 'aarch64') else 'amd64'


def force_remove(name, wait=60):
    """Removes a container even when it no longer answers. `container rm --force`
    waits for ever on one whose program used up all its memory, so then its own
    virtual machine is ended."""
    remove = ['container', 'rm', '--force', name]
    try:
        return subprocess.run(remove, capture_output=True, text=True, timeout=wait)
    except subprocess.TimeoutExpired:
        subprocess.run(['pkill', '-9', '-f', f'container-runtime-linux start .*{re.escape(name)}( |$)'])
        return subprocess.run(remove, capture_output=True, text=True, timeout=wait)


def apple(*args, **kw):
    if args[:2] == ('rm', '--force'):
        return force_remove(args[2])
    if args[:2] == ('image', 'inspect'):
        done = container_runtime.run(['container', 'image', 'inspect', args[2]], check=kw.get('check', True))
        if done.returncode == 0 and '--format' in args:
            image = json.loads(done.stdout)[0]
            config = next(v['config'] for v in image['variants'] if v['platform']['architecture'] == arch())
            label = args[4].split('"')[1] if 'Labels' in args[4] else ''
            done.stdout = (config['config'].get('Labels') or {}).get(label, '') if label else 'sha256:' + image['id']
        return done
    return container_runtime.run(['container', *apple_args(args)], **kw)


def normalize_paths(*, workspace, runtime, labels, writable_by_controller):
    """The runner's permission step between agent and grader, done on the host:
    Apple's shared folders belong to this user, and a container may not change
    the mode of the mounted folder itself. Links and special files are refused."""
    paths = [pathlib.Path(p) for top in (workspace, runtime) for p in (top, *pathlib.Path(top).rglob('*'))]
    for p in paths:
        if p.is_symlink() or not (p.is_dir() or p.is_file()):
            raise RuntimeError(f'unsafe agent-owned path: {p}')
    for p in paths:
        mode = p.stat().st_mode & 0o777
        execute = 0o111 if p.is_dir() or mode & 0o111 else 0
        p.chmod(mode | 0o666 | execute if writable_by_controller else (mode | 0o444 | execute) & ~0o022)


def build_image():
    """Builds the goh image for this checkout and returns its name. GOH_IMAGE
    names one built earlier, to run another version again."""
    if image := os.environ.get('GOH_IMAGE'):
        return image, image.rsplit(':', 1)[-1]
    go = os.environ.get('GO') or shutil.which('go') or str(ROOT / 'research/tooling/go/bin/go')
    version = subprocess.run(['git', '-C', str(ROOT), 'describe', '--tags', '--always', '--dirty'],
                             capture_output=True, text=True, check=True).stdout.strip()
    with tempfile.TemporaryDirectory(dir=ROOT / 'bin') as d:
        d = pathlib.Path(d)
        subprocess.run([go, 'build', '-trimpath', '-ldflags', f'-s -w -X main.version={version}', '-o', d / 'goh', './cmd/harness'],
                       cwd=ROOT, check=True, env={**os.environ, 'GOOS': 'linux', 'GOARCH': arch(), 'CGO_ENABLED': '0'})
        for f in (HERE / 'Dockerfile', HERE / 'entrypoint.py', BENCH / 'docker/openclaw/requirements.lock', BENCH / 'docker/openclaw/verify_toolchain.py'):
            shutil.copy(f, d)
        tag = hashlib.sha256(b''.join(p.read_bytes() for p in sorted(d.iterdir()))).hexdigest()[:12]
        image = f'goh/harness-bench:{tag}'
        if container_runtime.docker('image', 'inspect', image, check=False).returncode:
            container_runtime.docker('build', '--tag', image, '--file', str(d / 'Dockerfile'), str(d), capture=False)
    return image, version


def goh_config(base_url, model, max_tokens, temperature, thinking, context_window, max_agent_turns, seconds=None):
    # The benchmark's proxy sets the temperature. goh is told the limits the
    # benchmark enforces, so it can plan for them; 30 s are left to finish.
    return json.dumps({'base_url': base_url, 'goh': {
        'protocol': 'chat_completions', 'model': model, 'context_window': context_window, 'output_budget': max_tokens,
        'max_turns': max_agent_turns, **({'max_run_seconds': seconds - 30} if seconds else {}),
        'output_parameter': 'max_tokens', 'reasoning_effort': 'none' if thinking == 'off' else thinking,
        # GOH_EXPERIMENTS=a,b measures goh with those experiments on.
        'experiments': [e for e in os.environ.get('GOH_EXPERIMENTS', '').split(',') if e]}})


def ended_by(r):
    if r['turn_limit_reached'] or r['provider_rejected_request_count']:
        return 'turn limit'
    return 'time limit' if r['status'] == 'timeout' else None  # else goh says why it stopped


def recorded(run_benchmark, options):
    """Wraps the runner's steps so that each task is recorded from outside."""
    run_one, run_round, run_grader = run_benchmark.run_one, run_benchmark.run_contract_round, run_benchmark.run_grader
    recorder = None

    def one(task, *, base_url, **kw):
        nonlocal recorder
        recorder = recorder or record.Recorder('harness-bench', kw['state'].run_root.name, base_url, '127.0.0.1', {
            **options, 'model': kw['model'], 'image': kw['image'], 'thinking': kw['thinking'], 'temperature': kw['temperature'], 'max_tokens': kw['max_tokens'],
            'experiments': os.environ.get('GOH_EXPERIMENTS', '')})
        limits = context_limits(kw['context_window'], kw['max_tokens'], kw['max_agent_turns'], kw['timeout_override'] or task.timeout_sec)
        log = recorder.task(task.task_id, limits, title=task.title, domain=task.domain, difficulty=task.difficulty,
                            task_time_limit_s=task.timeout_sec, prompts=len(task.prompt_files), required_files=task.metadata.get('required_artifacts'))
        log.setup = time.monotonic()
        r = {'status': 'infrastructure_error', 'error': 'the runner crashed'}
        try:
            r = run_one(task, base_url=recorder.url, **kw)
            return r
        finally:
            u = (r.get('provider_trace') or {}).get('token_usage')
            oracle = r.get('oracle') or {}
            failed = log.finish(
                r['status'], r.get('outcome_score'), r.get('task_success'), oracle.get('checks'), ended_by=ended_by(r) if 'round_count' in r else None, error=r.get('error'),
                cleanup_error=r.get('cleanup_error'), grader_errors=oracle.get('error'), notes={k: v for k, v in oracle.items() if k != 'checks'},
                elapsed_s=r.get('elapsed_sec'), workspace_mutation=r.get('workspace_mutation'), rejected_requests=r.get('provider_rejected_request_count'),
                forward_errors=r.get('provider_forward_error_count'), provider_error=r.get('provider_last_error'),
                provider_trace_usage=u and {'input_tokens': u['input_tokens'], 'cached_tokens': u['cached_input_tokens'], 'output_tokens': u['output_tokens']})
            print(f'[{task.task_id}] log ' + (f"error: failed {','.join(failed)}" if failed else 'ok'), flush=True)

    def round_(**kw):
        log = recorder.current
        log.span('setup', log.setup)
        log.agent({'workspace': kw['workspace'], 'runtime': kw['runtime']}, kw['trace_dir'], (kw['controller_dir'] / 'prompt.txt').read_text())
        began, done = time.monotonic(), None
        try:
            done = run_round(**kw)
            return done
        finally:
            log.agent_done(done and done.returncode, began, timed_out=bool(done) and done.returncode == 124)
            log.setup = time.monotonic()  # what the runner does between rounds

    def grader(**kw):
        log = recorder.current
        log.span('setup', log.setup)
        log.grading()
        began = time.monotonic()
        try:
            return run_grader(**kw)
        finally:
            log.span('grading', began, source='grader')

    run_benchmark.run_one, run_benchmark.run_contract_round, run_benchmark.run_grader = one, round_, grader


def context_limits(window, output, turns, seconds):
    """The limits a run works under, with goh's compaction thresholds worked out
    as internal/runtime does: they are not in its events."""
    ceiling = lambda part: window - output - min(16384, window // part)
    return {'context_window': window, 'output_budget': output, 'max_agent_turns': turns, 'timeout_s': seconds, 'goh_time_limit_s': seconds - 30,
            'compact_at_tokens': min(ceiling(8), window * 75 // 100), 'compact_at_tokens_first_request': min(ceiling(4), window * 75 // 100), 'margin_tokens': min(16384, window // 8)}


def main():
    host = GATEWAY
    if APPLE:
        container_runtime.docker = apple
        container_runtime.require_docker = lambda: apple('system', 'status')
        container_runtime.docker_security_identity = lambda: {
            'schema_version': 1, 'level': 'transitional', 'engine': 'apple-container',
            'network_policy': 'direct-no-secret-model-endpoint-over-bridge'}
        network = json.loads(apple('network', 'inspect', 'default').stdout)[0]
        host = network['status']['ipv4Gateway']
    import harness_runtime, run_benchmark

    image, version = build_image()
    harness_runtime.SPECS['goh'] = harness_runtime.HarnessSpec(
        harness_id='goh', version=version, image=image, protocol='chat_completions',
        config_name='config.json', docker_context=None, trace_complete=True)
    if APPLE:
        run_benchmark.normalize_agent_owned_paths = normalize_paths
    render, context = run_benchmark.render_harness_config, run_benchmark.hook_context

    def render_config(spec, *, base_url, **kw):
        base_url = base_url.replace(GATEWAY, host)
        seconds = int(sys.argv[sys.argv.index('--timeout') + 1]) if '--timeout' in sys.argv else None
        return goh_config(base_url, **kw, seconds=seconds) if spec.harness_id == 'goh' else render(spec, base_url=base_url, **kw)

    run_benchmark.render_harness_config = render_config
    run_benchmark.hook_context = lambda *a, **kw: {**context(*a, **kw), 'service_public_host': host}
    prepare = run_benchmark.prepare_hook

    def prepare_task(hooks, ctx):
        # The benchmark runs a task's preparation script only with its
        # experimental environments on. Without it, 005 has no Git history.
        task_dir = pathlib.Path(ctx['task'].task_dir)
        metadata = run_benchmark.yaml.safe_load((task_dir / 'task.yaml').read_text())
        if script := (metadata.get('environment') or {}).get('prepare'):
            ctx['run_trusted_helper'](['python3', '-c', (task_dir / 'environment' / pathlib.Path(script).name).read_text()], workdir='/workspace')
        return prepare(hooks, ctx)

    run_benchmark.prepare_hook = prepare_task
    recorded(run_benchmark, {'argv': sys.argv[1:]})
    sys.argv += ['--harness', 'goh', '--harness-image', image]
    run_benchmark.main()


if __name__ == '__main__':
    main()
