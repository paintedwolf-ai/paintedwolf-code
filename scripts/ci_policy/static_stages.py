"""Run the Taskfile stages omitted from the fast matrix without installing Task."""
import shlex
import subprocess
import sys

from ci_policy.hosted_plan import ROOT, STATIC_STAGES
from toolchain import python_tools


def commands(tasks, name, parents=()):
    """Limit expansion to unconditional tasks with literal directories and no arguments."""
    task = tasks[name]
    if name in parents or set(task) - {'desc', 'internal', 'dir', 'cmds'} or not task.get('cmds'):
        raise ValueError(f'Unsupported static task or dependency cycle: {name}')
    directory = task.get('dir', '.')
    if '{{' in directory or not (ROOT / directory).is_dir():
        raise ValueError(f'Invalid static task directory: {directory}')
    for command in task['cmds']:
        if isinstance(command, dict) and set(command) == {'task'}:
            yield from commands(tasks, command['task'], (*parents, name))
        elif isinstance(command, str):
            yield ROOT / directory, command
        else:
            raise ValueError(f'Unsupported static command in {name}')


def main():
    # The static job already provisions this parser for tier reachability.
    sys.path.insert(0, str(python_tools.provision(ROOT / 'scripts/workflow_lint/requirements.txt')))
    import yaml
    definition = yaml.safe_load((ROOT / 'Taskfile.yml').read_text())
    scripts = definition['vars']['SCRIPTS_DIR'].replace('{{.ROOT_DIR}}', str(ROOT))
    failed = False
    for stage in sorted(STATIC_STAGES):
        for directory, command in commands(definition['tasks'], stage):
            script = command.replace('{{.SCRIPTS_DIR}}', shlex.quote(scripts)).replace('{{.CLI_ARGS}}', '')
            if '{{' in script or not script.strip():
                raise ValueError(f'Unsupported static command template in {stage}')
            print(f'[{stage}] ({directory.relative_to(ROOT)}) {script}', flush=True)
            if subprocess.run(['bash', '-ec', script], cwd=directory).returncode:
                failed = True
    return int(failed)


if __name__ == '__main__':
    sys.exit(main())
