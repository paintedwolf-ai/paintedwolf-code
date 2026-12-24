"""Prepare a disposable GitHub-hosted Ubuntu desktop for native installed rehearsals."""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import platform
import pwd
import secrets
import stat
import subprocess
import time

from ..installed_evidence import GuestMarker
from ..campaign.environment import release

USER = 'paintedwolf-test'
GNOME_X11_UNIT = Path('/usr/lib/systemd/user/org.gnome.Shell@x11.service')
INSTALL_PARENT = Path('/opt')
SHARED_PARENT = Path('/usr/share')
DESKTOP_PARENTS = tuple(Path('/usr/share') / part for part in (
    'applications', 'doc', 'polkit-1', 'polkit-1/actions', 'lintian', 'lintian/overrides',
    'icons', 'icons/hicolor', 'icons/hicolor/32x32', 'icons/hicolor/32x32/apps',
    'icons/hicolor/128x128', 'icons/hicolor/128x128/apps',
    'icons/hicolor/256x256', 'icons/hicolor/256x256/apps'))
PACKAGES = ['apt-utils', 'python3-apt', 'gdm3', 'gnome-session', 'gnome-shell', 'gnome-settings-daemon', 'gnome-keyring',
            'at-spi2-core', 'python3-pyatspi', 'python3-yaml', 'dbus-x11', 'xclip', 'xdotool', 'libxres1',
            'gir1.2-gtk-3.0', 'xserver-xorg-core',
            'xserver-xorg-video-dummy', 'xserver-xorg-input-libinput', 'x11-xserver-utils',
            'libgl1-mesa-dri', 'mesa-utils', 'fonts-dejavu-core', 'libglib2.0-bin', 'xauth']
XORG = '''Section "Device"
    Identifier "QualificationDummy"
    Driver "dummy"
    VideoRam 256000
EndSection
Section "Monitor"
    Identifier "QualificationMonitor"
    HorizSync 28.0-80.0
    VertRefresh 48.0-75.0
    Modeline "1920x1080" 148.5 1920 2008 2052 2200 1080 1084 1089 1125 +HSync +VSync
EndSection
Section "Screen"
    Identifier "QualificationScreen"
    Device "QualificationDummy"
    Monitor "QualificationMonitor"
    DefaultDepth 24
    SubSection "Display"
        Depth 24
        Modes "1920x1080"
    EndSubSection
EndSection
'''
GNOME_NO_LOCK_SCHEMA_OVERRIDE = '''[org.gnome.desktop.session]
idle-delay=uint32 0

[org.gnome.desktop.screensaver]
lock-enabled=false
idle-activation-enabled=false

[org.gnome.desktop.lockdown]
disable-lock-screen=true

[org.gnome.shell]
welcome-dialog-last-shown-version='9999999999'
'''


def validate_host(environment: dict, uid: int, machine: str, distribution: dict):
    if (uid != 0 or environment.get('GITHUB_ACTIONS') != 'true'
            or environment.get('RUNNER_ENVIRONMENT') != 'github-hosted'
            or not environment.get('GITHUB_RUN_ID', '').isdigit()
            or environment.get('RUNNER_ARCH') not in {'ARM64', 'X64'}):
        raise ValueError('desktop preparation requires an explicitly selected disposable hosted runner')
    expected = {'ARM64': 'aarch64', 'X64': 'x86_64'}[environment['RUNNER_ARCH']]
    if machine != expected or distribution.get('ID') != 'ubuntu' or distribution.get('VERSION_ID') != '24.04':
        raise ValueError('desktop preparation requires the selected native Ubuntu 24.04 runner')
    source = environment.get('GITHUB_SHA', '')
    if len(source) != 40 or any(value not in '0123456789abcdef' for value in source):
        raise ValueError('hosted desktop preparation requires its exact controller commit')


def run(arguments: list[str], *, input: bytes | None = None, timeout=1200, cwd=None) -> bytes:
    result = subprocess.run(arguments, input=input, capture_output=True, timeout=timeout, cwd=cwd,
                            env={**os.environ, 'DEBIAN_FRONTEND': 'noninteractive', 'LC_ALL': 'C.UTF-8'})
    if result.returncode or len(result.stdout) + len(result.stderr) > 16 << 20:
        raise OSError('hosted desktop preparation command failed or exceeded its output bound: ' + arguments[0])
    return result.stdout


def fresh(path: Path, text: str, mode=0o644):
    path.parent.mkdir(parents=True, exist_ok=True)
    descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, mode)
    with os.fdopen(descriptor, 'w') as stream:
        stream.write(text)
    path.chmod(mode)


def selected_controller(environment: dict, explicit: str | None) -> str:
    selected = environment['GITHUB_SHA'] if explicit is None else explicit
    if not isinstance(selected, str) or len(selected) != 40 or any(value not in '0123456789abcdef' for value in selected):
        raise ValueError('hosted desktop controller must be one exact immutable commit')
    return selected


def prepare_install_parent(path=None) -> dict:
    validate_host(os.environ, os.getuid(), platform.machine(), release())
    path = INSTALL_PARENT if path is None else path
    if path not in {INSTALL_PARENT, SHARED_PARENT, *DESKTOP_PARENTS}:
        raise ValueError('hosted package preparation refuses undeclared shared ancestors')
    if path.resolve(strict=True) != path or os.path.lexists(path / 'painted-wolf-code'):
        raise ValueError('hosted package preparation preserves existing or nonphysical installation owners')
    descriptor = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
    try:
        before = os.fstat(descriptor)
        mode = stat.S_IMODE(before.st_mode)
        if (not stat.S_ISDIR(before.st_mode) or (before.st_uid, before.st_gid) != (0, 0)
                or mode not in {0o755, 0o777}):
            raise ValueError('hosted installation parent has an undeclared owner or permission policy')
        if mode == 0o777:
            # Hosted runners can supply /opt world-writable; package trust requires
            # an administrator-owned ancestor before any installed code can run.
            os.fchmod(descriptor, 0o755)
        after, current = os.fstat(descriptor), path.lstat()
        identity = lambda info: (info.st_dev, info.st_ino, info.st_uid, info.st_gid, info.st_mode)
        if (identity(after) != identity(current) or (after.st_dev, after.st_ino) != (before.st_dev, before.st_ino)
                or (after.st_uid, after.st_gid) != (0, 0) or stat.S_IMODE(after.st_mode) != 0o755):
            raise ValueError('hosted installation parent changed during secure preparation')
        return {'path': str(path), 'uid': 0, 'gid': 0, 'before_mode': mode, 'prepared_mode': 0o755,
                'device': after.st_dev, 'inode': after.st_ino}
    finally:
        os.close(descriptor)


def desktop_record(environment: dict, controller: str, checkout: Path, session: dict, account) -> dict:
    return {'format_version': 1, 'controller_commit': selected_controller(environment, controller),
            'workflow_commit': environment['GITHUB_SHA'], 'github_run_id': environment['GITHUB_RUN_ID'],
            'architecture': platform.machine(), 'controller_checkout': str(checkout),
            'session': session, 'user': USER, 'uid': account.pw_uid, 'desktop': 'gnome',
            'display_protocol': 'x11', 'graphics': 'software',
            'application_qualified': False, 'physical_gpu_qualified': False}


def verify_motion_shell(home: Path, pid: int, proc: Path = Path('/proc')) -> None:
    owner = proc / str(pid)
    argv = (owner / 'cmdline').read_bytes().split(b'\0')
    environment = (owner / 'environ').read_bytes().split(b'\0')
    if b'--force-animations' not in argv:
        raise ValueError('the selected X11 Shell did not load the motion fixture')
    if f'HOME={home}'.encode() not in environment or f'XDG_CONFIG_HOME={home / ".config"}'.encode() not in environment:
        raise ValueError('the selected X11 Shell is reading a different user preference store')


def settle_startup_overview(user_session_env: list[str], home: Path) -> str:
    shell = [*user_session_env, 'gdbus', 'call', '--session', '--dest', 'org.gnome.Shell',
             '--object-path', '/org/gnome/Shell', '--method']
    property_args = ['org.gnome.Shell', 'OverviewActive']
    deadline = time.monotonic() + 30
    remaining = deadline - time.monotonic()
    last_state, last_error = None, None
    while remaining > 0:
        try:
            last_state = run(
                [*shell, 'org.freedesktop.DBus.Properties.Get', *property_args],
                timeout=min(15, remaining), cwd=home,
            ).decode(errors='replace').strip()
            last_error = None
            if last_state == '(<false>,)':
                return last_state
            remaining = deadline - time.monotonic()
            if last_state == '(<true>,)' and remaining > 0:
                run([*shell, 'org.freedesktop.DBus.Properties.Set', *property_args, '<false>'],
                    timeout=min(15, remaining), cwd=home)
        except (OSError, subprocess.SubprocessError) as error:
            last_error = error
        remaining = deadline - time.monotonic()
        if remaining > 0:
            time.sleep(min(0.5, remaining))
        remaining = deadline - time.monotonic()
    raise OSError(f'hosted GNOME startup Overview did not become inactive: {last_state!r}') from last_error


def configure_motion_fixture(home: Path, account, shell_unit: Path | None = None) -> None:
    """Keep the software desktop still by default but let the motion case opt in."""
    shell_unit = shell_unit or GNOME_X11_UNIT
    exec_start = [line for line in shell_unit.read_text().splitlines() if line.startswith('ExecStart=')]
    if exec_start != ['ExecStart=/usr/bin/gnome-shell']:
        raise ValueError('hosted X11 Shell unit differs from the selected Ubuntu unit')
    # Shell inhibits animations on software renderers, even when the user
    # enables them. Its X11 launch option removes that inhibition while
    # St.Settings still honors the real enable-animations preference.
    config = home / '.config'
    # useradd may copy an existing .config from /etc/skel. Never follow a
    # link or reuse a writable tree, or replace an existing launch override.
    unit = config / 'systemd/user/org.gnome.Shell@x11.service.d'
    for directory in (config, unit.parent.parent, unit.parent, unit):
        try:
            directory.mkdir(mode=0o700)
        except FileExistsError:
            info = directory.lstat()
            if (directory == unit or not stat.S_ISDIR(info.st_mode)
                    or info.st_uid != account.pw_uid or info.st_mode & 0o022):
                raise
        else:
            os.chown(directory, account.pw_uid, account.pw_gid)
    dropin = unit / 'paintedwolf-motion.conf'
    fresh(dropin,
          f'[Service]\nEnvironment="HOME={home}" "XDG_CONFIG_HOME={config}"\n'
          'ExecStart=\nExecStart=/usr/bin/gnome-shell --force-animations\n')
    os.chown(dropin, account.pw_uid, account.pw_gid)
    # Seed only this new account, before GDM starts. Never inherit the
    # runner's D-Bus, dconf or XDG paths.
    run(['runuser', '-u', USER, '--', 'env', '-i', 'PATH=/usr/bin:/bin', 'HOME=' + str(home),
         'dbus-run-session', '--', 'gsettings', 'set', 'org.gnome.desktop.interface',
         'enable-animations', 'false'], cwd=home, timeout=15)


def prepare(checkout: Path, output: Path, controller_commit: str | None = None) -> dict:
    validate_host(os.environ, os.getuid(), platform.machine(), release())
    selected = selected_controller(os.environ, controller_commit)
    checkout = checkout.resolve(strict=True)
    if not (checkout / 'scripts/linux_release/campaign/environment.py').is_file() or output.exists() or output.is_symlink():
        raise ValueError('desktop preparation requires the checked-out controller and a fresh result path')
    revision = run(['git', '-c', 'safe.directory=' + str(checkout), '-C', str(checkout), 'rev-parse', 'HEAD'], timeout=10).decode().strip()
    if revision != selected:
        raise ValueError('desktop checkout differs from its selected controller commit')
    marker = Path('/etc/paintedwolf-qualification.json')
    if marker.exists() or marker.is_symlink():
        raise ValueError('hosted runner already belongs to a qualification campaign')
    try:
        pwd.getpwnam(USER)
    except KeyError:
        pass
    else:
        raise ValueError('hosted desktop account already exists; preserving its owner')
    install_parent = prepare_install_parent()
    shared_parent = prepare_install_parent(SHARED_PARENT)
    desktop_parents = [prepare_install_parent(path) for path in DESKTOP_PARENTS if path.exists() or path.is_symlink()]
    run(['apt-get', 'update'])
    run(['apt-get', 'install', '-y', '--no-install-recommends', *PACKAGES])
    run(['useradd', '--create-home', '--shell', '/bin/bash', USER])
    # Autologin uses a disposable account; no reusable OS or app secret is retained.
    run(['chpasswd'], input=(USER + ':' + secrets.token_urlsafe(48) + '\n').encode())
    account = pwd.getpwnam(USER)
    home = Path(account.pw_dir)
    controller = home / 'controller'
    run(['git', '-c', 'safe.directory=' + str(checkout), 'clone', '--no-local',
         str(checkout), str(controller)], timeout=120)
    cloned = run(['git', '-C', str(controller), 'rev-parse', 'HEAD'], timeout=10).decode().strip()
    if cloned != selected:
        raise ValueError('graphical account controller differs from the selected immutable commit')
    run(['chown', '-R', str(account.pw_uid) + ':' + str(account.pw_gid), str(controller)])
    (home / '.ssh').mkdir(mode=0o700)
    os.chown(home / '.ssh', account.pw_uid, account.pw_gid)
    fresh(Path('/etc/sudoers.d/paintedwolf-qualification'), USER + ' ALL=(ALL) NOPASSWD: ALL\n', 0o440)
    fresh(Path('/etc/X11/xorg.conf.d/20-paintedwolf-qualification.conf'), XORG)
    sessions = Path('/usr/share/xsessions')
    session_name = next((name for name in ('gnome-xorg', 'gnome') if (sessions / (name + '.desktop')).is_file()), None)
    if session_name is None:
        raise ValueError('installed GNOME package has no declared X11 session entry')
    entry = sessions / (session_name + '.desktop')
    if entry.is_symlink() or entry.stat().st_uid != 0 or entry.stat().st_mode & 0o022:
        raise ValueError('GNOME session entry is not owned by the package administrator')
    gdm = Path('/etc/gdm3/custom.conf')
    if gdm.is_symlink() or not gdm.is_file() or gdm.stat().st_uid != 0 or gdm.stat().st_mode & 0o022:
        raise ValueError('hosted GDM configuration is not an administrator-owned regular file')
    # This file is confined to the newly allocated ephemeral hosted machine.
    gdm.write_text('[daemon]\nWaylandEnable=false\nAutomaticLoginEnable=true\nAutomaticLogin=' + USER + '\nDefaultSession=' + session_name + '.desktop\n')
    fresh(Path('/var/lib/AccountsService/users') / USER,
          '[User]\nSession=' + session_name + '\nXSession=' + session_name + '\nSystemAccount=false\n')
    fresh(home / '.dmrc', '[Desktop]\nSession=' + session_name + '\n')
    os.chown(home / '.dmrc', account.pw_uid, account.pw_gid)
    environment_file = Path('/etc/environment')
    if environment_file.is_symlink() or not environment_file.is_file() or environment_file.stat().st_uid != 0:
        raise ValueError('hosted environment file is not administrator-owned')
    with environment_file.open('a') as stream:
        stream.write('\nLIBGL_ALWAYS_SOFTWARE=1\n')
    fresh(Path('/usr/share/glib-2.0/schemas/99-paintedwolf-qualification.gschema.override'),
          GNOME_NO_LOCK_SCHEMA_OVERRIDE)
    run(['glib-compile-schemas', '/usr/share/glib-2.0/schemas'], timeout=60)
    configure_motion_fixture(home, account)
    run(['systemctl', 'restart', 'gdm3'])
    probe = ('import json; from linux_release.campaign.environment import graphical_session; '
             'print(json.dumps(graphical_session()))')
    deadline, session = time.monotonic() + 180, None
    while time.monotonic() < deadline:
        try:
            raw = run(['runuser', '-u', USER, '--', 'env',
                       'HOME=' + str(home), 'PYTHONPATH=' + str(controller / 'scripts'), '/usr/bin/python3', '-c', probe], timeout=15, cwd=home)
            session = json.loads(raw)
            if (session.get('Type') == 'x11' and session.get('Active') == 'yes'
                    and session.get('User') == str(account.pw_uid)):
                break
        except (OSError, subprocess.TimeoutExpired, ValueError):
            pass
        time.sleep(1)
    else:
        raise OSError('hosted GNOME did not establish a measured active X11 session')
    verify_motion_shell(home, session['DesktopOwner']['pid'])
    authority = Path('/run/user') / str(account.pw_uid) / 'gdm/Xauthority'
    info = authority.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_uid != account.pw_uid or stat.S_IMODE(info.st_mode) & 0o077:
        raise ValueError('hosted GDM did not supply a private display authority for its account')
    (home / '.Xauthority').symlink_to(authority)
    os.lchown(home / '.Xauthority', account.pw_uid, account.pw_gid)
    runtime_dir = f'/run/user/{account.pw_uid}'
    user_session_env = [
        'runuser', '-u', USER, '--', 'env',
        f'HOME={home}',
        f'XDG_RUNTIME_DIR={runtime_dir}',
        f'DBUS_SESSION_BUS_ADDRESS=unix:path={runtime_dir}/bus',
    ]
    for schema, key, value in (
        ('org.gnome.desktop.session', 'idle-delay', 'uint32 0'),
        ('org.gnome.desktop.screensaver', 'lock-enabled', 'false'),
        ('org.gnome.desktop.screensaver', 'idle-activation-enabled', 'false'),
        ('org.gnome.desktop.lockdown', 'disable-lock-screen', 'true'),
    ):
        run([*user_session_env, 'gsettings', 'set', schema, key, value], timeout=15, cwd=home)
    try:
        run([*user_session_env, 'gdbus', 'call', '--session',
             '--dest', 'org.gnome.ScreenSaver',
             '--object-path', '/org/gnome/ScreenSaver',
             '--method', 'org.gnome.ScreenSaver.SetActive', 'false'], timeout=15, cwd=home)
    except (OSError, subprocess.SubprocessError):
        pass
    overview_active = settle_startup_overview(user_session_env, home)
    session_id = session.get('id')
    session_lock_state: dict[str, object] = {
        'session_id': session_id,
        'locked_hint': None,
        'screensaver_active': None,
        'overview_active': overview_active,
    }
    if isinstance(session_id, str) and session_id:
        run(['loginctl', 'unlock-session', session_id], timeout=15)
        try:
            session_lock_state['locked_hint'] = run(
                ['loginctl', 'show-session', session_id, '-p', 'LockedHint', '--value'], timeout=15
            ).decode(errors='replace').strip()
        except (OSError, subprocess.SubprocessError):
            pass
    try:
        session_lock_state['screensaver_active'] = run(
            [*user_session_env, 'gdbus', 'call', '--session',
             '--dest', 'org.gnome.ScreenSaver',
             '--object-path', '/org/gnome/ScreenSaver',
             '--method', 'org.gnome.ScreenSaver.GetActive'], timeout=15, cwd=home
        ).decode(errors='replace').strip()
    except (OSError, subprocess.SubprocessError):
        pass
    fresh(marker, json.dumps(GuestMarker(format_version=1, desktop='gnome', package='/opt/painted-wolf-code')) + '\n')
    result = desktop_record(os.environ, selected, controller, session, account)
    result['session_lock_state'] = session_lock_state
    result['software_motion'] = {'shell_option': '--force-animations', 'initial_enable_animations': False}
    result['install_parent_preparation'] = install_parent
    result['shared_parent_preparation'] = shared_parent
    result['desktop_parent_preparation'] = desktop_parents
    fresh(output, json.dumps(result, indent=2, sort_keys=True) + '\n')
    return result


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--checkout', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--controller-commit')
    arguments = parser.parse_args(argv)
    prepare(arguments.checkout, arguments.output, arguments.controller_commit)
    return 0
