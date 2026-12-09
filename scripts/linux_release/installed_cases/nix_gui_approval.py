"""Observe and approve the fixed offline native Nix rehearsal's one-shot GUI action."""
from pathlib import Path
import re
import shlex
import sys

from .gui_host_approval import approve_gui_host_once
from .nix_workflows import SCRIPT, SOCKET


def offline_nix_command(program, nonce, mode, target, store_path):
    # Bind the program bytes in the reviewed command instead of reopening a mutable project script after approval.
    return shlex.join([str(Path(sys.executable).resolve()), '-I', '-c', SCRIPT, str(program), SOCKET,
                       nonce, mode, target, store_path])


def fixed_nix_command(turn, arguments):
    # Import the native inputs lazily because the caller also imports this adapter.
    from .package_development import native_nix_client, native_source_target
    if set(arguments) != {'command', 'capability_request'} or arguments['capability_request'] != {'host_execution': True}:
        raise ValueError('offline Nix rehearsal requires its single host-execution request')
    argv = shlex.split(arguments['command'])
    if (len(argv) != 10 or not re.fullmatch('[0-9a-f]{32}', argv[6])
            or argv[7] not in ('daemon', 'develop')):
        raise ValueError('Nix approval is outside the fixed offline rehearsal')
    program = native_nix_client()
    target, store_path = native_source_target(turn.app.binding, program) if argv[7] == 'develop' else ('', '')
    if arguments['command'] != offline_nix_command(program, argv[6], argv[7], target, store_path):
        raise ValueError('Nix approval differs from the fixed offline program or validated native inputs')


def approve_nix_host_once(turn, arguments):
    fixed_nix_command(turn, arguments)
    return approve_gui_host_once(turn, arguments)
