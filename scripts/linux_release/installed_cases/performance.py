"""Measure the selected installed app against the declared launch, idle and resource ceilings."""
from __future__ import annotations

import json
import math
import os
from pathlib import Path
import platform
import shutil
import stat
import statistics
import subprocess
import tempfile
import time

from .app import InstalledApp, process_identity, session_environment
from .desktop_workflow_latency_gui import _invocation_succeeded, _open_turn, workflow_samples_gui
from .parallel_gui import parallel_samples_gui
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable, retain
from .workflow import wait_settled

SAMPLES = 20
TIME_BUDGET_SECONDS = 1500  # ten-minute soak plus two idle windows and launch
BUDGET_PATH = Path(__file__).resolve().parents[3] / 'lycaon/cmd/lycaon-perf/budgets.json'
SOFTWARE_RENDERER_TOKENS = ('llvmpipe', 'softpipe', 'swrast', 'swiftshader', 'lavapipe')
GPU_DEVICE_PREFIXES = ('/dev/dri/renderD', '/dev/dri/card', '/dev/nvidia')


def distribution(values: list[float]) -> dict:
    if not values or any(type(value) not in (int, float) or not math.isfinite(value) or value < 0 for value in values):
        raise ValueError('performance samples must be finite nonnegative measurements')
    ordered = sorted(values)
    result = {'samples': len(values), 'p50': statistics.median(ordered), 'maximum': ordered[-1]}
    for name, quantile, minimum in [('p95', 0.95, 20), ('p99', 0.99, 100)]:
        if len(values) >= minimum:
            result[name] = ordered[math.ceil(len(values) * quantile) - 1]
    return result


def _declared(section: str, names: tuple[str, ...]) -> dict:
    declared = json.loads(BUDGET_PATH.read_text()).get(section, {})
    selected = {name: declared.get(name) for name in names}
    if any(type(value) not in (int, float) or not math.isfinite(value) or value <= 0 for value in selected.values()):
        raise ValueError(f'declared {section} budget is missing or invalid')
    return selected


def limits() -> dict:
    return _declared('resources', ('peak_rss_bytes', 'rss_growth_bytes'))


def launch_limits() -> dict:
    """Ceilings for launch to an interactive window, cold (first after boot) and warm (restart).

    They match the slowest first and later healthy launches of the shipped macOS release on the
    macOS 15 reference seat, rounded up; Linux observations never set them.
    """
    return _declared('launch', ('cold_interactive_ms', 'warm_interactive_ms'))


def resources(identity: dict) -> dict:
    pid = identity['pid']
    if process_identity(pid) != identity:
        raise ValueError('resource observation lost its captured engine identity')
    raw_stat = Path(f'/proc/{pid}/stat').read_text().rpartition(') ')[2].split()
    status = Path(f'/proc/{pid}/status').read_text()
    if process_identity(pid) != identity or len(raw_stat) < 22:
        raise ValueError('resource observation changed engine identity')
    fields = {}
    for line in status.splitlines():
        key, separator, value = line.partition(':')
        if separator and key in {'VmRSS', 'voluntary_ctxt_switches', 'nonvoluntary_ctxt_switches'}:
            if key in fields:
                raise ValueError('resource observation has duplicate fields')
            fields[key] = value.strip()
    rss = fields.get('VmRSS', '').split()
    if len(rss) != 2 or rss[1] != 'kB' or not rss[0].isdecimal() or int(rss[0]) <= 0:
        raise ValueError('engine RSS observation is missing or invalid')
    switches = [fields.get(key, '') for key in ('voluntary_ctxt_switches', 'nonvoluntary_ctxt_switches')]
    if any(not value.isdecimal() for value in switches):
        raise ValueError('engine context-switch observation is missing or invalid')
    if any(not raw_stat[index].isdecimal() for index in (11, 12)):
        raise ValueError('engine CPU observation is invalid')
    return {'at_monotonic': time.monotonic(), 'rss_bytes': int(rss[0]) * 1024,
            'cpu_ticks': int(raw_stat[11]) + int(raw_stat[12]),
            'context_switches': sum(map(int, switches)), 'identity': identity}


def _descendant_pids(root_pid: int) -> list[int]:
    """Return root_pid and all live descendant PIDs by scanning /proc/<pid>/stat."""
    children: dict[int, list[int]] = {}
    proc = Path('/proc')
    if proc.is_dir():
        for entry in proc.iterdir():
            if not entry.name.isdecimal():
                continue
            pid = int(entry.name)
            try:
                raw = (entry / 'stat').read_text(encoding='utf-8', errors='replace')
            except OSError:
                continue
            after = raw.rpartition(') ')[2].split()
            if len(after) >= 2 and after[1].lstrip('-').isdecimal():
                children.setdefault(int(after[1]), []).append(pid)
    seen: list[int] = []
    visited: set[int] = set()
    queue = [root_pid]
    while queue:
        current = queue.pop(0)
        if current in visited:
            continue
        visited.add(current)
        seen.append(current)
        queue.extend(children.get(current, ()))
    return seen


def _read_pid_metrics(pid: int) -> dict | None:
    try:
        raw_stat = Path(f'/proc/{pid}/stat').read_text().rpartition(') ')[2].split()
        status = Path(f'/proc/{pid}/status').read_text()
    except OSError:
        return None
    if len(raw_stat) < 22 or any(not raw_stat[i].isdecimal() for i in (11, 12)):
        return None
    fields: dict[str, str] = {}
    for line in status.splitlines():
        key, sep, value = line.partition(':')
        if sep and key in {'VmRSS', 'voluntary_ctxt_switches', 'nonvoluntary_ctxt_switches'}:
            fields[key] = value.strip()
    rss = fields.get('VmRSS', '').split()
    rss_bytes = int(rss[0]) * 1024 if len(rss) == 2 and rss[1] == 'kB' and rss[0].isdecimal() else 0
    switches = [fields.get(k, '') for k in ('voluntary_ctxt_switches', 'nonvoluntary_ctxt_switches')]
    ctx = sum(int(v) for v in switches if v.isdecimal())
    return {'pid': pid, 'rss_bytes': rss_bytes, 'cpu_ticks': int(raw_stat[11]) + int(raw_stat[12]),
            'context_switches': ctx}


def tree_resources(root_pid: int, engine_identity: dict) -> dict:
    """Capture both identity-bound engine resources and total desktop process-tree resources."""
    engine = resources(engine_identity)
    pids = _descendant_pids(root_pid)
    if engine_identity['pid'] not in pids:
        pids.append(engine_identity['pid'])
    total_rss = 0
    total_cpu = 0
    total_ctx = 0
    counted = 0
    for pid in pids:
        row = _read_pid_metrics(pid)
        if row is None:
            continue
        total_rss += row['rss_bytes']
        total_cpu += row['cpu_ticks']
        total_ctx += row['context_switches']
        counted += 1
    return {
        **engine,
        'desktop_tree_rss_bytes': max(total_rss, engine['rss_bytes']),
        'desktop_tree_cpu_ticks': max(total_cpu, engine['cpu_ticks']),
        'desktop_tree_context_switches': max(total_ctx, engine['context_switches']),
        'desktop_tree_process_count': max(counted, 1),
    }


def _run_probe_command(command: list[str], *, timeout: int = 10, env: dict | None = None) -> str | None:
    if not shutil.which(command[0], path=None if env is None else env.get('PATH')):
        return None
    try:
        completed = subprocess.run(
            command,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            timeout=timeout,
            check=False,
            env=env,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    return completed.stdout.strip() if completed.returncode == 0 and completed.stdout else None


def _probe_graphical_session(env: dict | None = None) -> dict:
    """Verify an active graphical systemd-logind session (X11 or Wayland)."""
    environment = os.environ if env is None else env
    display = environment.get('DISPLAY', '')
    wayland = environment.get('WAYLAND_DISPLAY', '')
    session_id = environment.get('XDG_SESSION_ID', '')
    session_type = environment.get('XDG_SESSION_TYPE', '').strip().lower()
    session_state = None
    remote = None
    if session_id:
        output = _run_probe_command(
            ['loginctl', 'show-session', session_id, '-p', 'Type', '-p', 'State', '-p', 'Remote'],
            timeout=5, env=env,
        )
        if output:
            props: dict[str, str] = {}
            for line in output.splitlines():
                key, sep, value = line.partition('=')
                if sep:
                    props[key.strip().lower()] = value.strip().lower()
            session_type = props.get('type', session_type)
            session_state = props.get('state', session_state)
            remote = props.get('remote', remote)
    active = (
        session_type in {'x11', 'wayland'}
        and bool(display or wayland)
        and session_state == 'active'
        and remote == 'no'
    )
    return {
        'graphical_session_active': active,
        'session_id': session_id or None,
        'session_type': session_type or None,
        'session_state': session_state,
        'remote': remote,
        'display': display or None,
        'wayland_display': wayland or None,
    }


def _probe_graphics_renderer(env: dict | None = None) -> dict:
    """Query host graphics stack (glxinfo/eglinfo/vulkaninfo/nvidia-smi) and distinguish hardware vs software renderers."""
    probes: dict[str, str] = {}
    for name, cmd in [
        ('glxinfo', ['glxinfo', '-B']),
        ('eglinfo', ['eglinfo']),
        ('vulkaninfo', ['vulkaninfo', '--summary']),
        ('nvidia_smi', ['nvidia-smi', '--query-gpu=name,driver_version', '--format=csv,noheader']),
    ]:
        out = _run_probe_command(cmd, timeout=10, env=env)
        if out:
            probes[name] = out

    active_renderer_lines: list[str] = []
    hardware_devices: list[str] = []
    software_devices: list[str] = []

    for name, text in probes.items():
        if name == 'nvidia_smi':
            for line in text.splitlines():
                stripped = line.strip()
                if stripped:
                    hardware_devices.append(stripped)
            continue
        for line in text.splitlines():
            stripped = line.strip()
            low = stripped.lower()
            if name in {'glxinfo', 'eglinfo'} and any(m in low for m in ('opengl renderer', 'opengl es profile renderer')):
                active_renderer_lines.append(stripped)
                if any(tok in low for tok in SOFTWARE_RENDERER_TOKENS):
                    software_devices.append(stripped)
                else:
                    hardware_devices.append(stripped)
            elif name == 'vulkaninfo' and ('devicename' in low or 'device name' in low):
                if any(tok in low for tok in SOFTWARE_RENDERER_TOKENS):
                    software_devices.append(stripped)
                else:
                    hardware_devices.append(stripped)

    active_sw = [
        tok for tok in SOFTWARE_RENDERER_TOKENS
        if any(tok in line.lower() for line in active_renderer_lines)
    ]
    if active_sw:
        software_matches = active_sw
    elif software_devices and not hardware_devices:
        software_matches = [
            tok for tok in SOFTWARE_RENDERER_TOKENS
            if any(tok in line.lower() for line in software_devices)
        ]
    else:
        software_matches = []

    return {
        'probes_present': sorted(probes.keys()),
        'renderer_lines': (active_renderer_lines + hardware_devices + software_devices)[:16],
        'hardware_devices': hardware_devices[:8],
        'software_devices': software_devices[:8],
        'software_renderer_matches': software_matches,
        'hardware_renderer_detected': bool(hardware_devices) and not software_matches,
    }


def _inspect_process_tree_gpu_fds(root_pid: int) -> dict:
    """Inspect /proc/<pid>/fd of the running installed desktop process tree for open hardware GPU device nodes."""
    pids = _descendant_pids(root_pid)
    gpu_fds: list[dict] = []
    fd_permission_denied_pids: list[int] = []
    for pid in pids:
        fd_dir = Path(f'/proc/{pid}/fd')
        if not fd_dir.is_dir():
            continue
        try:
            comm = Path(f'/proc/{pid}/comm').read_text(encoding='utf-8', errors='replace').strip()
        except OSError:
            comm = ''
        try:
            entries = list(fd_dir.iterdir())
        except PermissionError:
            fd_permission_denied_pids.append(pid)
            continue
        except OSError:
            continue
        seen_devices: set[str] = set()
        for entry in entries:
            try:
                target = os.readlink(entry)
            except PermissionError:
                fd_permission_denied_pids.append(pid)
                continue
            except OSError:
                continue
            if target.startswith(GPU_DEVICE_PREFIXES) and target not in seen_devices:
                seen_devices.add(target)
                gpu_fds.append({'pid': pid, 'comm': comm, 'device': target})
    denied = sorted(set(fd_permission_denied_pids))
    return {
        'tree_pids': pids,
        'gpu_device_fds': gpu_fds,
        'hardware_gpu_fd_open': bool(gpu_fds),
        'fd_permission_denied_pids': denied,
        'gpu_fd_inspection_blocked_by_non_dumpable': bool(denied),
    }


def _require_hardware_gpu(binding: dict) -> bool:
    profile = binding.get('hardware_profile')
    if isinstance(profile, dict) and 'require_hardware_gpu' in profile:
        return bool(profile['require_hardware_gpu'])
    return os.environ.get('PW_REQUIRE_HARDWARE_GPU', '').strip() == '1'


_APP_SOFTWARE_RENDERER_ENV_FLAGS = (
    ('LIBGL_ALWAYS_SOFTWARE', {'1', 'true', 'yes'}),
    ('WEBKIT_DISABLE_DMABUF_RENDERER', {'1', 'true', 'yes'}),
    ('WEBKIT_DISABLE_COMPOSITING_MODE', {'1', 'true', 'yes'}),
    ('GALLIUM_DRIVER', {'llvmpipe', 'softpipe', 'swrast'}),
)


def _detect_app_software_env(env: dict[str, str] | None = None) -> list[str]:
    """Detect explicit software-rendering environment overrides affecting the installed app."""
    source = os.environ if env is None else env
    matches: list[str] = []
    for key, values in _APP_SOFTWARE_RENDERER_ENV_FLAGS:
        raw = source.get(key, '').strip().lower()
        if raw in values:
            matches.append(f'{key}={raw}')
    return matches


def probe_gpu_and_session(
    root_pid: int,
    *,
    require_hardware_gpu: bool = False,
    app_software_rendering: bool = False,
    app_gpu_evidence: dict | None = None,
    app_session: dict | None = None,
) -> dict:
    """Measure host GPU availability and app-specific GPU usage as distinct facts (Decision 098)."""
    environment = session_environment(app_session) if app_session is not None else None
    session = _probe_graphical_session(environment)
    renderer = _probe_graphics_renderer(environment)
    fds = _inspect_process_tree_gpu_fds(root_pid)
    fd_blocked = bool(fds.get('gpu_fd_inspection_blocked_by_non_dumpable'))
    app_sw_env = _detect_app_software_env(environment)
    app_sw_detected = bool(app_software_rendering or app_sw_env)

    if renderer['software_renderer_matches']:
        host_hardware_gpu_available = 'software_only'
    elif renderer['hardware_renderer_detected']:
        host_hardware_gpu_available = 'observed'
    else:
        host_hardware_gpu_available = 'unobserved'

    if app_sw_detected:
        app_hardware_gpu_usage = 'software'
        app_gpu_usage_reason = 'app-software-rendering-detected'
    elif fds['hardware_gpu_fd_open'] or bool(app_gpu_evidence):
        app_hardware_gpu_usage = 'observed'
        app_gpu_usage_reason = 'observed_open'
    elif fd_blocked:
        app_hardware_gpu_usage = 'unverified'
        app_gpu_usage_reason = 'unobservable_non_dumpable_eaccess'
    else:
        app_hardware_gpu_usage = 'not_observed'
        app_gpu_usage_reason = 'none_open'

    # Decision 098: confirmed hardware acceleration requires BOTH host hardware availability
    # AND a positive product-specific app GPU usage observation (never inferred from unreadable FDs).
    hardware_gpu_confirmed = (
        host_hardware_gpu_available == 'observed'
        and app_hardware_gpu_usage == 'observed'
    )
    if hardware_gpu_confirmed:
        graphics_mode = 'hardware-accelerated'
    elif renderer['software_renderer_matches'] or app_hardware_gpu_usage == 'software':
        graphics_mode = 'software-rendered'
    elif host_hardware_gpu_available == 'observed' and app_hardware_gpu_usage == 'unverified':
        graphics_mode = 'host-hardware-app-unverified'
    else:
        graphics_mode = 'cpu-only-or-unconfirmed'

    result = {
        'graphical_session_active': session['graphical_session_active'],
        'hardware_gpu_required': require_hardware_gpu,
        'host_hardware_gpu_available': host_hardware_gpu_available,
        'app_hardware_gpu_usage': app_hardware_gpu_usage,
        'app_gpu_usage_reason': app_gpu_usage_reason,
        'app_software_env_matches': app_sw_env,
        'gpu_available': hardware_gpu_confirmed,
        'graphics_mode': graphics_mode,
        'gpu_fd_observation': app_gpu_usage_reason,
        'session': session,
        'renderer': renderer,
        'process_tree_gpu': fds,
        'hardware_gpu_confirmed': hardware_gpu_confirmed,
    }
    if require_hardware_gpu:
        if renderer['software_renderer_matches'] or app_hardware_gpu_usage == 'software':
            failure = CaseFailed('software-renderer-detected')
            failure.observations = {'gpu_probe': result}
            raise failure
        if host_hardware_gpu_available != 'observed':
            failure = CaseFailed('hardware-renderer-not-detected')
            failure.observations = {'gpu_probe': result}
            raise failure
        if app_hardware_gpu_usage == 'not_observed':
            failure = CaseFailed('desktop-process-tree-no-hardware-gpu-fd')
            failure.observations = {'gpu_probe': result}
            raise failure
    return result


def _evaluate_status(observations: dict) -> str:
    """Honest PASS/FAIL/UNVERIFIED gate: fail on regressions, pass only when all requirements + session/GPU contract hold."""
    if observations.get('failures'):
        return 'failed'
    gpu = observations.get('gpu_probe') or {}
    remaining = observations.get('remaining_requirements')
    if not isinstance(remaining, list) or len(remaining) != 0:
        return 'unverified'
    if gpu.get('graphical_session_active') is not True:
        return 'unverified'
    if gpu.get('hardware_gpu_required') is True and (
        gpu.get('hardware_gpu_confirmed') is not True
        or gpu.get('app_hardware_gpu_usage') != 'observed'
    ):
        return 'unverified'
    return 'passed'


def start_samples(binding: dict) -> tuple[dict, dict]:
    from .desktop_ui import interactive_window
    timings, windows, engine_ids = [], [], []
    streams = {'app-stdout': bytearray(), 'app-stderr': bytearray()}
    for _ in range(SAMPLES):
        app = InstalledApp(binding, timeout=60)
        started = time.monotonic()
        try:
            with app:
                window = interactive_window(app)
                timings.append((time.monotonic() - started) * 1000)
                windows.append(window)
                engine_ids.append(app.observations['engine_identity'])
        finally:
            app.stop()
            if not app.observations.get('capture_complete') or app.observations.get('output_limit'):
                raise ValueError('performance launch lost its bounded process capture')
            for name, raw in app.streams().items():
                if len(streams[name]) + len(raw) > 8 << 20:
                    raise ValueError('performance launch evidence exceeds its aggregate bound')
                streams[name].extend(raw)
    ceiling = launch_limits()['warm_interactive_ms']
    failures = [{'metric': 'restart.ready', 'sample_index': index, 'measured': value, 'absolute_limit': ceiling}
                for index, value in enumerate(timings) if value > ceiling]
    # A hosted runner cannot reboot; the boot-bound cold launch is judged on a disposable guest.
    return {'measurements_ms': {'restart.ready': distribution(timings)}, 'samples_ms': timings, 'windows': windows,
            'engine_identities': engine_ids, 'cache_state': 'uncontrolled', 'failures': failures,
            'launch_limits': launch_limits(), 'remaining_requirements': ['boot-bound-cold-launch']}, \
           {key: bytes(value) for key, value in streams.items()}


IDLE_SAMPLES = 31
SOAK_SECONDS = 600
SOAK_COMMANDS = ('printf installed-performance-soak', 'ls -la', 'grep -rc fixture .', 'wc -c fixture.txt')
SOAK_CHURN_FILES = 64


def idle_limits() -> dict:
    """Declared idle rates, recorded as evidence; the soak gates idle work by counts."""
    return _declared('idle', ('engine_cpu_percent', 'engine_wakeups_per_second'))


# Work is judged in counts, never in time. Each limit is either structural or
# a stated design choice.
# Structural:
#   - Idle work is zero. Counted work advances the engine's sequence, and
#     periodic loop wakes do not, so an idle window advances it by nothing.
#     Store statements and commits advance the sequence too, so counted work
#     excludes them and they are judged against declared heartbeats: a loop
#     that reads the store when it finds no work declares its fixed statements
#     per wake. Idle and the recovery's second half run no store statement
#     outside declared loops, and each declared loop stays within its
#     statements per wake for its wakes plus one edge wake per instance, so the
#     work per wake does not grow across the soak.
#   - One burst of deletions is one batch.
#   - A structural bound, not a rate limit: each periodic loop wakes at most its peak instances times (the reference
#     loop's wakes plus one, scaled by the two declared periods, plus one). The
#     reference is the WAL checkpointer, which runs for the engine's lifetime.
#     Both counts are read in the same snapshot.
# Design choices:
#   - The soak repeats identical turns. Per-turn work that grows with the turn
#     count exceeds twice the first turns' work well before the seventh turn,
#     while repeated identical turns stay within it.
# CPU percent and wakeup rates are evidence only.
SOAK_WORK_LIMITS = {
    'idle.counted_work': 0, 'idle.undeclared_store_statements': 0,
    'idle.declared_store_statements_over_allowed': 1.0,
    'recovery.second_half.counted_work': 0, 'recovery.second_half.undeclared_store_statements': 0,
    'recovery.second_half.declared_store_statements_over_allowed': 1.0,
    'run.periodic_wakes_over_declared': 1.0,
    'soak.process_launches_turn_growth': 2.0, 'soak.store_statements_turn_growth': 2.0,
    'soak.engine_wakeups_turn_growth': 2.0, 'soak.engine_cpu_ticks_turn_growth': 2.0,
    'recovery.process_launches': 0, 'recovery.source_change_flushes': 1,
    'recovery.engine_wakeups_excess_over_turn': 0.25, 'recovery.engine_wakeups_second_half_over_idle': 2.0,
    'recovery.engine_cpu_ticks_over_turn': 1.0,
}
PERIODIC_REFERENCE = 'db.RunWALCheckpointer'


def periodic_wakes_over_declared(first: dict, last: dict) -> tuple[float, dict]:
    """Largest ratio of a periodic loop's wakes to the wakes its declared period allows."""
    periods, peaks = last['periodic_period_ms'], last['periodic_peak_instances']
    wakes = {name: last['periodic_wakes'].get(name, 0) - first['periodic_wakes'].get(name, 0) for name in last['periodic_wakes']}
    if PERIODIC_REFERENCE not in wakes or periods.get(PERIODIC_REFERENCE, 0) <= 0:
        raise ValueError('engine snapshot lacks its reference periodic loop')
    reference = wakes[PERIODIC_REFERENCE]
    ratios = {}
    for name, count in wakes.items():
        period, peak = periods.get(name, 0), peaks.get(name, 0)
        if period <= 0 or peak <= 0:
            raise ValueError(f'periodic loop {name} has no declared period')
        allowed = peak * ((reference + 1) * periods[PERIODIC_REFERENCE] / period + 1)
        ratios[name] = {'wakes': count, 'allowed': allowed, 'ratio': count / allowed}
    return max(entry['ratio'] for entry in ratios.values()), ratios


def soak_work_analogs(idle: dict, soak: dict, recovery: dict) -> dict:
    wakeups, ticks = soak['engine_wakeups_per_turn'], soak['engine_cpu_ticks_per_turn']
    statements = [turn['store_statements'] for turn in soak['engine_work_per_turn']]
    launches = [turn['process_launches'] for turn in soak['engine_work_per_turn']]
    if len(wakeups) < 3:
        raise ValueError('performance soak needs three turns to judge per-turn work growth')
    if min(wakeups[:2]) <= 0 or min(ticks[:2]) <= 0 or min(statements[:2]) <= 0 or idle['engine_wakeups'] <= 0:
        raise ValueError('performance soak observed no engine work to compare')
    recovery_ticks = recovery['samples'][-1]['cpu_ticks'] - recovery['samples'][0]['cpu_ticks']

    def second_half(window: dict) -> int:
        rows = window['samples']
        return rows[-1]['engine_thread_wakeups'] - rows[len(rows) // 2]['engine_thread_wakeups']

    periodic, _ = periodic_wakes_over_declared(idle['engine_work_reads'][0], recovery['engine_work_reads'][-1])
    analogs = {'idle.counted_work': idle['engine_work']['counted_work'],
               'idle.undeclared_store_statements': idle['engine_work']['undeclared_store_statements'],
               'idle.declared_store_statements_over_allowed':
                   idle['engine_work']['declared_store_statements_over_allowed'],
               'recovery.second_half.undeclared_store_statements':
                   recovery['engine_work_second_half']['undeclared_store_statements'],
               'recovery.second_half.declared_store_statements_over_allowed':
                   recovery['engine_work_second_half']['declared_store_statements_over_allowed'],
               'recovery.second_half.counted_work': recovery['engine_work_second_half']['counted_work'],
               'run.periodic_wakes_over_declared': periodic}
    analogs.update({
        'soak.process_launches_turn_growth': launches[-1] / max(1, min(launches[:2])),
        'soak.store_statements_turn_growth': statements[-1] / min(statements[:2]),
        'soak.engine_wakeups_turn_growth': wakeups[-1] / min(wakeups[:2]),
        'soak.engine_cpu_ticks_turn_growth': ticks[-1] / min(ticks[:2]),
        'recovery.process_launches': recovery['engine_work']['process_launches'],
        'recovery.source_change_flushes': recovery['engine_work']['source_change_flushes'],
        'recovery.engine_wakeups_excess_over_turn':
            max(0, recovery['engine_wakeups'] - idle['engine_wakeups']) / statistics.median(wakeups),
        'recovery.engine_wakeups_second_half_over_idle': second_half(recovery) / max(1, second_half(idle)),
        'recovery.engine_cpu_ticks_over_turn': recovery_ticks / statistics.median(ticks),
    })
    return analogs


# Flat soak names for the engine's counter families; a family the engine has
# not yet counted in reads as zero.
ENGINE_WORK_COUNTERS = {
    'goroutines_created': ('runtime', 'goroutines_created'),
    'gc_cycles': ('runtime', 'gc_cycles'),
    'process_launches': ('process', 'launches'),
    'store_statements': ('store', 'statements'),
    'store_transactions': ('store', 'transactions'),
    'source_change_flushes': ('source_feed', 'change_flushes'),
    'source_changes_flushed': ('source_feed', 'changes_flushed'),
    'scan_dispatches': ('scan', 'root_dispatches'),
}
ENGINE_WORK_COUNTS = tuple(ENGINE_WORK_COUNTERS)
ENGINE_WORK_FORMAT = 1


WORK_SNAPSHOT_SETTINGS = 'diagnostics:\n  work_snapshot: true\n'
WORK_SNAPSHOT_LIMIT = 1 << 20


def _profile_dir() -> Path:
    return Path.home() / '.config' / 'paintedwolf'


def enable_work_snapshot() -> Path | None:
    """Opt the scratch profile into the engine work snapshot; returns the settings file to remove afterwards."""
    settings = _profile_dir() / 'settings.yaml'
    if settings.exists():
        if settings.read_text() != WORK_SNAPSHOT_SETTINGS:
            raise CaseUnavailable('scratch profile already has device settings; preserving them')
        return None
    settings.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    descriptor = os.open(settings, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(descriptor, 'w') as stream:
        stream.write(WORK_SNAPSHOT_SETTINGS)
    return settings


def engine_work(app) -> dict:
    """The engine's own counts of work it started, from its profile snapshot (engine-work.json)."""
    path = _profile_dir() / 'engine-work.json'
    try:
        descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except FileNotFoundError as error:
        raise CaseUnavailable('installed engine does not keep its work snapshot') from error
    with os.fdopen(descriptor, 'rb') as stream:
        info = os.fstat(stream.fileno())
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != 0o600
                or info.st_size > WORK_SNAPSHOT_LIMIT):
            raise ValueError('engine work snapshot is not a private owned regular file')
        body = json.loads(stream.read(WORK_SNAPSHOT_LIMIT + 1))
    if not isinstance(body, dict) or body.get('format') != ENGINE_WORK_FORMAT or type(body.get('sequence')) is not int:
        raise CaseUnavailable('installed engine does not report its work counts')
    counters, gauges = body.get('counters'), body.get('gauges')
    if not isinstance(counters, dict) or not isinstance(gauges, dict) or 'runtime' not in counters:
        raise CaseUnavailable('installed engine does not report its work counts')
    if any(not isinstance(family, dict) or any(type(value) is not int or value < 0 for value in family.values())
           for family in counters.values()):
        raise CaseUnavailable('installed engine reported an invalid work count')
    work = {'sequence': body['sequence'], 'counters': counters}
    periodic = {'periodic_wakes': counters.get('periodic_wakes') or {},
                'periodic_period_ms': gauges.get('periodic_period_ms') or {},
                'periodic_peak_instances': gauges.get('periodic_peak_instances') or {},
                'periodic_statements_per_wake': gauges.get('periodic_statements_per_wake') or {}}
    if any(type(value) is not int or value < 0 for family in periodic.values() for value in family.values()):
        raise CaseUnavailable('installed engine reported an invalid periodic loop count')
    work.update(periodic)
    for key, (family, name) in ENGINE_WORK_COUNTERS.items():
        value = (counters.get(family) or {}).get(name, 0)
        if type(value) is not int or value < 0:
            raise CaseUnavailable('installed engine reported an invalid work count')
        work[key] = value
    goroutines = (gauges.get('runtime') or {}).get('goroutines')
    if type(goroutines) is not int or goroutines <= 0:
        raise CaseUnavailable('installed engine does not report its goroutines')
    work['goroutines'] = goroutines
    return work


def work_between(before: dict, after: dict) -> dict:
    counts = {key: after[key] - before[key] for key in ENGINE_WORK_COUNTS}
    if any(value < 0 for value in counts.values()):
        raise ValueError('engine work count fell within its captured lifetime')
    counts['goroutines_added'] = after['goroutines'] - before['goroutines']
    # The sequence advances once per store statement and commit; counted work
    # is everything else, and store work is judged against declarations.
    counts['counted_work'] = (after['sequence'] - before['sequence']
                              - counts['store_statements'] - counts['store_transactions'])
    counts.update(declared_store_work(before, after, counts['store_statements']))
    # Every changed counter is evidence naming the work; the periodic wakes are
    # judged separately and the runtime and store families are counted above.
    changed = {}
    for family, values in after['counters'].items():
        if family in ('periodic_wakes', 'runtime', 'store'):
            continue
        earlier = before['counters'].get(family) or {}
        deltas = {name: value - earlier.get(name, 0) for name, value in values.items() if value != earlier.get(name, 0)}
        if deltas:
            changed[family] = deltas
    counts['changed'] = changed
    if counts['counted_work'] < 0:
        raise ValueError('engine work sequence fell within its captured lifetime')
    return counts


def declared_store_work(before: dict, after: dict, statements: int) -> dict:
    """Store statements outside declared idle loops, and the declared loops' largest share of their allowance.

    A loop declares the fixed statements one wake runs when it finds no work.
    Its allowance is that count times its wakes in the window plus one wake per
    instance that straddles a window edge.
    """
    declared = after['periodic_statements_per_wake']
    peaks = after['periodic_peak_instances']
    by_loop_before = before['counters'].get('store_statements_by_loop') or {}
    by_loop = {name: value - by_loop_before.get(name, 0)
               for name, value in (after['counters'].get('store_statements_by_loop') or {}).items()}
    loops = {}
    for name, per_wake in declared.items():
        if per_wake <= 0:
            continue
        wakes = after['periodic_wakes'].get(name, 0) - before['periodic_wakes'].get(name, 0)
        allowed = per_wake * (wakes + max(1, peaks.get(name, 1)))
        loops[name] = {'statements': by_loop.get(name, 0), 'wakes': wakes, 'per_wake': per_wake,
                       'ratio': by_loop.get(name, 0) / allowed}
    return {'undeclared_store_statements': statements - sum(loop['statements'] for loop in loops.values()),
            'declared_store_statements_over_allowed': max((loop['ratio'] for loop in loops.values()), default=0.0),
            'declared_store_loops': loops}


def thread_wakeups(pid: int) -> int:
    """Sum voluntary and involuntary context switches over every thread of one process."""
    total = 0
    for status in Path(f'/proc/{pid}/task').glob('*/status'):
        try:
            text = status.read_text()
        except OSError:
            continue
        for line in text.splitlines():
            key, separator, value = line.partition(':')
            if separator and key in {'voluntary_ctxt_switches', 'nonvoluntary_ctxt_switches'} and value.strip().isdecimal():
                total += int(value.strip())
    return total


def tree_wakeups(root_pid: int, engine_pid: int) -> int:
    pids = _descendant_pids(root_pid)
    if engine_pid not in pids:
        pids.append(engine_pid)
    return sum(thread_wakeups(pid) for pid in pids)


REQUESTS_ANSWERED_READS = 240


def requests_answered(work: dict) -> bool:
    """Every request the engine started has returned; event streams are counted apart."""
    started = work['counters'].get('api_requests') or {}
    completed = work['counters'].get('api_requests_completed') or {}
    return all(completed.get(operation, 0) == count for operation, count in started.items())


def _quiescent_work(app) -> dict:
    """The first engine read with every started request answered, so a window never opens on one in flight."""
    for _ in range(REQUESTS_ANSWERED_READS):
        work = engine_work(app)
        if requests_answered(work):
            return work
        time.sleep(0.25)
    raise ValueError('engine requests did not all complete before the window')


def _idle_window(app, root_pid: int, identity: dict) -> dict:
    """One identity-bound idle window: RSS/CPU rows, thread-summed wakeups and engine work counts.

    The window opens once every started request has completed.
    """
    rows = []
    work = [_quiescent_work(app)]
    wakeups = [(thread_wakeups(identity['pid']), tree_wakeups(root_pid, identity['pid']))]
    for index in range(IDLE_SAMPLES):
        rows.append(tree_resources(root_pid, identity))
        rows[-1]['engine_thread_wakeups'] = thread_wakeups(identity['pid'])
        if index == IDLE_SAMPLES // 2:
            work.append(engine_work(app))
        if index < IDLE_SAMPLES - 1:
            time.sleep(1)
    wakeups.append((thread_wakeups(identity['pid']), tree_wakeups(root_pid, identity['pid'])))
    work.append(engine_work(app))
    if any(after[key] < before[key] for before, after in zip(rows, rows[1:])
           for key in ('at_monotonic', 'cpu_ticks', 'context_switches')):
        raise ValueError('engine resource counter regressed within its captured lifetime')
    elapsed = rows[-1]['at_monotonic'] - rows[0]['at_monotonic']
    if elapsed <= 0:
        raise ValueError('performance resource sample interval is empty')
    ticks = os.sysconf('SC_CLK_TCK')
    return {'samples': rows, 'elapsed_seconds': elapsed,
            'engine_work': work_between(work[0], work[2]), 'engine_work_second_half': work_between(work[1], work[2]),
            'engine_work_reads': [work[0], work[2]],
            'engine_cpu_percent': 100 * (rows[-1]['cpu_ticks'] - rows[0]['cpu_ticks']) / ticks / elapsed,
            'desktop_tree_cpu_percent': 100 * (rows[-1]['desktop_tree_cpu_ticks'] - rows[0]['desktop_tree_cpu_ticks']) / ticks / elapsed
            if 'desktop_tree_cpu_ticks' in rows[0] else None,
            'engine_wakeups': max(0, wakeups[1][0] - wakeups[0][0]),
            'engine_wakeups_per_second': max(0, wakeups[1][0] - wakeups[0][0]) / elapsed,
            'desktop_tree_wakeups_per_second': max(0, wakeups[1][1] - wakeups[0][1]) / elapsed,
            'main_thread_context_switches_per_second': (rows[-1]['context_switches'] - rows[0]['context_switches']) / elapsed}


def _mixed_soak(app, root_pid: int, identity: dict, project: Path) -> dict:
    """Run deterministic tool turns with project file churn for SOAK_SECONDS, sampling between turns."""
    rows, settle_ms, witnesses = [tree_resources(root_pid, identity)], [], []
    turn_wakeups, turn_ticks, turn_work = [], [], []
    started = time.monotonic()
    index = 0
    while time.monotonic() - started < SOAK_SECONDS:
        before_wakeups, before_ticks, before_work = thread_wakeups(identity['pid']), rows[-1]['cpu_ticks'], engine_work(app)
        turn_project = project / f'soak-{index}'
        turn_project.mkdir()
        (turn_project / 'fixture.txt').write_text('Installed performance soak fixture.\n')
        for churn in range(SOAK_CHURN_FILES):
            (turn_project / f'churn-{churn}.txt').write_text(f'fixture {index} {churn}\n' * 32)
        command = SOAK_COMMANDS[index % len(SOAK_COMMANDS)]
        with ProviderFixture([{'name': 'command', 'arguments': {'command': command}}]) as provider:
            turn, via_gui = _open_turn(app, provider, turn_project)
            with turn:
                turn_started = time.monotonic()
                turn.submit()
                results = turn.wait(timeout=60)
                if not via_gui:
                    wait_settled(app, turn.session_id)
                settle_ms.append((time.monotonic() - turn_started) * 1000)
                if not _invocation_succeeded(results, via_gui=via_gui):
                    raise ValueError('performance soak command did not actually complete')
                witnesses.append({'index': index, 'command': command, 'via_gui': via_gui,
                                  'session': getattr(turn, 'session_id', None)})
        for churn in range(0, SOAK_CHURN_FILES, 2):
            (turn_project / f'churn-{churn}.txt').unlink()
        rows.append(tree_resources(root_pid, identity))
        turn_wakeups.append(thread_wakeups(identity['pid']) - before_wakeups)
        turn_work.append(work_between(before_work, engine_work(app)))
        turn_ticks.append(rows[-1]['cpu_ticks'] - before_ticks)
        index += 1
    if index == 0:
        raise ValueError('performance soak completed no turns')
    return {'samples': rows, 'turns': index, 'elapsed_seconds': time.monotonic() - started,
            'workload': 'deterministic-local-provider-commands-with-project-file-churn',
            'measurements_ms': {'prompt.settle': distribution(settle_ms)}, 'samples_ms': settle_ms,
            'engine_wakeups_per_turn': turn_wakeups, 'engine_cpu_ticks_per_turn': turn_ticks,
            'engine_work_per_turn': turn_work,
            'witnesses': witnesses[:8] + witnesses[-8:] if len(witnesses) > 16 else witnesses}


def resource_samples(binding: dict) -> tuple[dict, dict]:
    app = InstalledApp(binding)
    gpu_probe = None
    snapshot_settings = enable_work_snapshot()
    with tempfile.TemporaryDirectory(prefix='paintedwolf-installed-soak-') as directory:
        try:
            with app:
                identity = app.observations['engine_identity']
                root_pid = (app.observations.get('launch_identity') or {}).get('pid', identity['pid'])
                gpu_probe = probe_gpu_and_session(root_pid, require_hardware_gpu=_require_hardware_gpu(binding),
                                                 app_session=app.observations['session'])
                idle = _idle_window(app, root_pid, identity)
                soak = _mixed_soak(app, root_pid, identity, Path(directory))
                recovery = _idle_window(app, root_pid, identity)
        except CaseFailed as error:
            app.stop()
            error.streams = app.streams()
            raise
        finally:
            app.stop()
            if snapshot_settings is not None:
                snapshot_settings.unlink(missing_ok=True)
                (_profile_dir() / 'engine-work.json').unlink(missing_ok=True)
    if not app.observations.get('capture_complete') or app.observations.get('output_limit'):
        raise ValueError('performance resource probe lost its bounded process capture')
    samples = idle['samples']
    every = samples + soak['samples'] + recovery['samples']
    peak = max(row['rss_bytes'] for row in every)
    idle_growth = statistics.median(row['rss_bytes'] for row in samples[-10:]) - statistics.median(row['rss_bytes'] for row in samples[:10])
    sustained_growth = (statistics.median(row['rss_bytes'] for row in recovery['samples'][-10:])
                        - statistics.median(row['rss_bytes'] for row in samples[:10]))
    tree_peak = max(row['desktop_tree_rss_bytes'] for row in every)
    tree_growth = (
        statistics.median(row['desktop_tree_rss_bytes'] for row in recovery['samples'][-10:])
        - statistics.median(row['desktop_tree_rss_bytes'] for row in samples[:10])
    )
    absolute = limits()
    failures = [{'metric': key, 'measured': value, 'absolute_limit': absolute[key]}
                for key, value in [('peak_rss_bytes', peak), ('rss_growth_bytes', max(0, idle_growth, sustained_growth))]
                if value > absolute[key]]
    analogs = soak_work_analogs(idle, soak, recovery)
    _, periodic_loops = periodic_wakes_over_declared(idle['engine_work_reads'][0], recovery['engine_work_reads'][-1])
    failures.extend({'metric': key, 'measured': analogs[key], 'absolute_limit': limit}
                    for key, limit in SOAK_WORK_LIMITS.items() if analogs[key] > limit)
    remaining_reqs = []
    if isinstance(gpu_probe, dict) and gpu_probe.get('hardware_gpu_required') and gpu_probe.get('app_hardware_gpu_usage') != 'observed':
        remaining_reqs.append('app-hardware-gpu-usage-unverified')
    return {'samples': samples, 'scope': 'captured-installed-engine', 'desktop_tree_scope': 'captured-installed-desktop-tree',
            'peak_rss_bytes': peak, 'rss_growth_bytes': idle_growth, 'sustained_rss_growth_bytes': sustained_growth,
            'desktop_tree_peak_rss_bytes': tree_peak, 'desktop_tree_rss_growth_bytes': tree_growth,
            'elapsed_seconds': idle['elapsed_seconds'], 'failures': failures, 'gpu_probe': gpu_probe,
            'idle_cpu_percent': idle['engine_cpu_percent'],
            'main_thread_context_switches_per_second': idle['main_thread_context_switches_per_second'],
            'idle': {key: value for key, value in idle.items() if key != 'samples'},
            'soak': soak, 'recovery': recovery,
            'absolute_limits': absolute, 'work_analogs': analogs, 'periodic_loops': periodic_loops,
            'work_analog_limits': SOAK_WORK_LIMITS,
            'reference_comparison': 'recorded in release evidence; Linux absolute budgets judge this case (Decision 090)',
            'remaining_requirements': remaining_reqs}, app.streams()


def parallel_limits() -> dict:
    """Ceilings for the shared desktop workload: index count shown, each path search rendered, full scan finished.

    They are the slowest signed macOS 1.0.3-rc2 reference runs of the same GUI workload, rounded up
    to the next second; Linux observations never set them.
    """
    return _declared('parallel', ('index_ready_ms', 'search_result_ms', 'scan_complete_ms'))


def workflow_and_parallel_samples(binding: dict) -> tuple[dict, dict]:
    """Workflow turn latency, then the parallel index, search and scan workload in a fresh app."""
    observations, streams = workflow_samples_gui(binding)
    ceilings = parallel_limits()
    try:
        parallel = parallel_samples_gui(binding)
    except CaseUnavailable as error:
        observations['parallel_index_search_scan'] = {
            'unavailable': str(error), 'observations': getattr(error, 'observations', None)}
        return observations, streams
    measured = parallel['summary']
    failures = [{'metric': f'parallel.{key}', 'measured': value, 'absolute_limit': ceilings[key]}
                for key, value in measured.items() if value is None or value > ceilings[key]]
    if parallel['errors']:
        failures.append({'metric': 'parallel.completion', 'errors': parallel['errors']})
    observations['parallel_index_search_scan'] = {**parallel, 'parallel_limits': ceilings, 'failures': failures}
    observations['failures'] = [*(observations.get('failures') or []), *failures]
    observations['remaining_requirements'] = [item for item in observations['remaining_requirements']
                                              if item != 'parallel-index-search-scan']
    return observations, streams


def architecture_thresholds(native: str) -> dict:
    """The declared ceilings that judge this architecture; no regression budget before a qualified baseline."""
    return {'architecture': native, 'absolute_limits': limits(), 'launch_limits': launch_limits(),
            'idle_limits': idle_limits(), 'parallel_limits': parallel_limits(), 'architecture_specific_differences': [],
            'baseline_qualified': False, 'regression_budget': None, 'failures': [],
            'hardware': {'logical_cpus': os.cpu_count(), 'machine': platform.machine(), 'kernel': platform.release()},
            'remaining_requirements': ['complete-installed-measurement-table']}


def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    if capability != 'performance' or binding.get('case_inputs', {}).get('performance', {}) != {}:
        raise ValueError('installed performance driver refuses arbitrary workload or limit overrides')
    native = {'x86_64': 'amd64', 'aarch64': 'arm64'}.get(platform.machine())
    if platform.system() != 'Linux' or native != binding['artifact']['architecture']:
        raise CaseUnavailable('installed performance requires the selected native Linux architecture')
    drivers = {'cold-and-warm-start': start_samples, 'workflow-and-bialy-latency': workflow_and_parallel_samples,
               'memory-and-sustained-load': resource_samples}
    try:
        if case == 'architecture-specific-thresholds':
            observations, streams = architecture_thresholds(native), {}
        elif case in drivers:
            observations, streams = drivers[case](binding)
        else:
            raise ValueError('installed performance case is not declared')
        status = _evaluate_status(observations)
    except CaseFailed as error:
        extra = getattr(error, 'observations', {}) or {}
        failure = {'reason': str(error)}
        if 'gpu_probe' in extra:
            failure['metric'] = 'gpu_probe'
        observations = {
            **extra,
            'error_type': type(error).__name__,
            'reason': str(error),
            'failures': extra.get('failures') or [failure],
        }
        streams = getattr(error, 'streams', {}) or {}
        status = 'failed'
    return retain(binding, capability, case, root, status, observations, streams)
