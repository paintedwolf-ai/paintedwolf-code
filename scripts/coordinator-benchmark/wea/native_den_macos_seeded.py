"""Reopen an isolated TB10 episode in the real macOS Den and prove which chat is visible."""

import argparse
import json
import os
import pathlib
import shutil
import sqlite3
import subprocess
import time

from wea.native_den_macos import capture_owned_window_screenshot
from wea.provenance import REPO_ROOT, collect_provenance, file_sha256

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--bundle", type=pathlib.Path, required=True)
parser.add_argument("--probe", type=pathlib.Path, required=True)
parser.add_argument("--episode", type=pathlib.Path, required=True)
parser.add_argument("--out", type=pathlib.Path, required=True)
parser.add_argument("--engine-manifest", type=pathlib.Path, required=True)
args = parser.parse_args()
episode = args.episode.resolve()
variant = episode.name
out = args.out.resolve()
profile = out / "profile/config"
profile.mkdir(parents=True, exist_ok=False)
bundle = args.bundle.resolve()
app = bundle / "Contents/MacOS/painted-wolf-code"
packaged_engine = bundle / "Contents/Helpers/Painted Wolf Code engine.app/Contents/MacOS/pw"
probe = args.probe.resolve()
seed_dir = episode / "app"
provenance = collect_provenance(
    REPO_ROOT, engine_bin=packaged_engine, engine_manifest=args.engine_manifest, lane="sidecar-native-den"
)
if not provenance["product_source"].get("verified"):
    raise RuntimeError("The bundled engine does not match its source manifest")
episode_receipt = seed_dir.parent / 'episode-receipt.json'
with sqlite3.connect((seed_dir / 'store.db').as_uri() + '?mode=ro', uri=True) as source:
    matches = source.execute(
        """SELECT DISTINCT s.id,s.title,s.project_id FROM sessions s JOIN messages m ON m.session_id=s.id
           WHERE s.parent_session_id IS NULL AND m.role='user' AND substr(m.content,1,?)=?""",
        (len('TB10 ' + variant), 'TB10 ' + variant),
    ).fetchall()
    [(session_id, title, project_id)] = matches
    with sqlite3.connect(profile / 'store.db') as seeded:
        source.backup(seeded)
for name in ('source-content', 'session-output', 'tool-output', 'session-checkpoints'):
    staged = seed_dir / name
    if staged.is_dir():
        shutil.copytree(staged, profile / name)

env = dict(os.environ, LYCAON_CONFIG_DIR=str(profile), LYCAON_LLM_MOCK='1',
           XDG_CONFIG_HOME=str(profile.parent / 'xdg-config'),
           XDG_DATA_HOME=str(profile.parent / 'xdg-data'))
result = {'schema':'wea-macos-native-seeded-v1', 'variant_id':variant, 'provenance':provenance,
          'session_id':session_id, 'session_title':title, 'project_id':project_id,
          'app_sha256':file_sha256(app), 'engine_sha256':file_sha256(packaged_engine),
          'seed_sha256':file_sha256(profile / 'store.db'), 'episode_receipt_sha256':file_sha256(episode_receipt),
          'episode_passed':json.loads(episode_receipt.read_text())['passed'], 'passed':False}
with (out / 'app.log').open('wb') as log:
    proc = subprocess.Popen([str(app)], env=env, stdout=log, stderr=subprocess.STDOUT)
    def inspect(action):
        return json.loads(subprocess.check_output([str(probe), str(proc.pid), action], text=True, timeout=15))
    def buttons(rows):
        return [row['label'] for row in rows if row['pressable'] == 'yes']
    def press(label):
        sent = subprocess.run([str(probe), str(proc.pid), 'press', label], capture_output=True, text=True, timeout=15)
        if sent.returncode:
            raise RuntimeError(f'AX action failed ({sent.returncode}) for {label!r}')
        result.setdefault('actions', []).append(label)
    try:
        for _ in range(45):
            if proc.poll() is not None:
                raise RuntimeError(f'app exited with {proc.returncode}')
            try:
                window = inspect('inspect')
            except subprocess.CalledProcessError:
                time.sleep(1)
                continue
            if window['window'] and window['axWindows'] and window['screenRecording']:
                break
            time.sleep(1)
        else:
            raise RuntimeError('no owned window')
        result['window'] = window['window']
        result['owned_pid'] = proc.pid
        for _ in range(50):
            rows = inspect('list')
            ready = buttons(rows)
            if any(label in {'Continue', 'All projects'} or variant in label for label in ready):
                break
            time.sleep(1)
        for _ in range(12):
            rows = inspect('list')
            choices = buttons(rows)
            match = next((label for label in choices if label.startswith(title)), None)
            if match:
                press(match)
                time.sleep(2)
                break
            onboarding = next((label for label in ('Continue', 'Get started', 'Skip', 'Disable tips')
                               if label in choices and label not in result.get('actions', [])), None)
            if onboarding:
                press(onboarding)
            else:
                tried = result.get('actions', [])
                hierarchy = ('All projects', 'Open project', 'project')
                selector = next((label for label in hierarchy if label in choices and label not in tried), None)
                if not selector:
                    selector = next((label for label in choices if '/'+variant+'/project' in label and label not in tried), None)
                if selector:
                    press(selector)
            time.sleep(2)
        rows = inspect('list')
        result['accessible_control_labels'] = buttons(rows)[:35]
        result['fixture_chat_visible'] = any(
            row['label'].startswith(title) and 'Selected chat, visible.' in row['label'] for row in rows
        )
        result['selected_fixture_chat'] = any(label.startswith(title) for label in result.get('actions', [])) and result['fixture_chat_visible']
        result['screenshot'] = capture_owned_window_screenshot(window['window'], out / 'chat.png')
        result['fixture_prompt_visible'] = any(('TB10 ' + variant) in row['label'] for row in rows)
        result['passed'] = result['selected_fixture_chat'] and result['screenshot']['captured'] and result['fixture_prompt_visible']
    except (OSError, ValueError, subprocess.SubprocessError, RuntimeError) as exc:
        result['failure'] = str(exc)
    finally:
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=15)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
(out / 'receipt.json').write_text(json.dumps(result, indent=2) + '\n')
print({key: result.get(key) for key in ('passed', 'failure', 'variant_id', 'fixture_chat_visible')})
raise SystemExit(0 if result['passed'] else 1)
