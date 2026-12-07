"""Measure public health and RSS of identified signed GUI stacks in fresh homes."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
import urllib.request

from process import Installation

root = Path(sys.argv[1]).resolve()
client = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def run(*args):
    return subprocess.check_output(args, stderr=subprocess.STDOUT, text=True)


def rss(pid):
    return int(run('/bin/ps', '-p', str(pid), '-o', 'rss=').strip()) * 1024


BOOT_RECORD = re.compile(rb"startup kind=(phase|failed|ready) phase=([a-z_]+) sequence=([0-9]+) elapsed_ms=([0-9]+)")


def engine_boot_records(config):
    deadline = time.monotonic() + 2
    while True:
        log = config / "engine.log"
        if log.is_file() and log.stat().st_size <= 1024 * 1024:
            records = [
                {"kind": kind.decode("ascii"), "phase": phase.decode("ascii"),
                 "sequence": int(sequence), "elapsed_ms": int(elapsed)}
                for line in log.read_bytes().splitlines()
                if (match := BOOT_RECORD.fullmatch(line)) is not None
                for kind, phase, sequence, elapsed in [match.groups()]
            ]
            if records and records[-1]["kind"] in ("ready", "failed"):
                return records
        if time.monotonic() >= deadline:
            return []
        time.sleep(.05)


def launch(work, app, version, index):
    home = work / f'home-{index}'
    cfg = home / '.config/paintedwolf'
    cfg.mkdir(parents=True, mode=0o700)
    os.chmod(home, 0o700)
    stack = Installation(app, cfg)
    log = home / 'launch.log'
    row = {'launch': index + 1, 'sustained': []}
    monitor = subprocess.Popen([str(root/'observe-window'), str(app)],stdout=subprocess.PIPE,text=True)
    start_epoch = time.time()
    row['launcher_started_epoch_s'] = start_epoch
    try:
        start = time.monotonic()
        run('/usr/bin/open', '-n', '--env', 'HOME=' + str(home), '--env', 'LYCAON_CONFIG_DIR=' + str(cfg),
            '--env', 'LYCAON_LLM_MOCK=1', '--stdout', str(log), '--stderr', str(log), str(app))
        row['open_returned_epoch_s'] = time.time()
        while time.monotonic() - start < 90:
            if 'daemon_observed_epoch_s' not in row and (cfg / 'daemon.json').is_file():
                row['daemon_observed_epoch_s'] = time.time()
            obs = stack.observe(version) if (cfg / 'daemon.json').is_file() else None
            if obs:
                break
            time.sleep(.1)
        else:
            raise RuntimeError('Aqua health unavailable: ' + stack.last_observation['state'])
        row['engine_healthy_epoch_s'] = time.time()
        row['engine_boot_records'] = engine_boot_records(cfg)
        row.update(ready_ms=round((time.monotonic() - start) * 1000, 2),
                   engine_rss_bytes=rss(obs['engine_pid']), gui_rss_bytes=rss(obs['app_pid']),
                   health={k: obs['health'].get(k) for k in ('status','version','schema_version','store_revision')})
        if index == 1:
            base = time.monotonic()
            for n in range(20):
                time.sleep(max(0, base + n * .5 - time.monotonic()))
                with client.open(f"http://127.0.0.1:{obs['port']}/health", timeout=2) as response:
                    health = json.load(response)
                if (health['status'], health['version']) != ('ok', version):
                    raise RuntimeError('unhealthy measured session')
                row['sustained'].append({'elapsed_s': round(time.monotonic() - base, 3),
                                         'engine_rss_bytes': rss(obs['engine_pid']), 'gui_rss_bytes': rss(obs['app_pid'])})
        try:
            stamp, _ = monitor.communicate(timeout=10)
            if stamp.strip():
                row['first_visible_aqua_window_epoch_s'] = float(stamp.strip())
        except subprocess.TimeoutExpired:
            pass
    finally:
        if monitor.poll() is None:
            monitor.terminate()
            monitor.wait(5)
        stack.stop()
    row['keychain_34018_seen'] = log.is_file() and b'-34018' in log.read_bytes()
    return row


def measure(version, expected):
    dmg = root / 'archives' / f'painted-wolf-code_v{version}_darwin-aarch64.dmg'
    with dmg.open('rb') as f:
        digest = hashlib.file_digest(f, 'sha256').hexdigest()
    if digest != expected:
        raise RuntimeError('unexpected DMG digest')
    work = root / version
    work.mkdir()
    mount = work / 'mount'
    mount.mkdir()
    run('hdiutil','attach','-readonly','-nobrowse','-noautoopen','-mountpoint',str(mount),str(dmg))
    app = work / 'Painted Wolf Code.app'
    try:
        run('/usr/bin/ditto',str(mount/app.name),str(app))
    finally:
        run('hdiutil','detach',str(mount))
    run('codesign','--verify','--deep','--strict',str(app))
    gate = run('spctl','--assess','--type','execute','-vv',str(app))
    signature = run('codesign','--display','--verbose=4',str(app))
    assert 'source=Notarized Developer ID' in gate and 'TeamIdentifier=2S97GJUNVT' in signature
    report = {'version':version,'dmg_sha256':digest,'os':run('sw_vers','-productVersion').strip(),
              'os_build':run('sw_vers','-buildVersion').strip(),'machine':run('sysctl','-n','hw.model').strip(),
              'signature':[s for s in signature.splitlines() if s.startswith(('TeamIdentifier=','CDHash=','Notarization Ticket='))],
              'gatekeeper':'Notarized Developer ID','cache_state':'warm_or_uncontrolled_os_page_cache_fresh_home','launches':[]}
    out = root / 'receipts' / (version+'.json')
    try:
        for index in range(2):
            report['launches'].append(launch(work, app, version, index))
    except (RuntimeError, subprocess.CalledProcessError) as e:
        report['error'] = str(e)
        raise
    finally:
        out.write_text(json.dumps(report,indent=2)+'\n')


for version, sha in (('1.0.2','7f62a35acf736a91e971f6a2f8efb7db8a93077f7d95ad7f03defda5615ae884'),
                     ('1.0.3-rc2','42f2e63159c0aa29e4c66bd694f691ebf3443e82beec39bf057b1d7417fae611')):
    measure(version,sha)
