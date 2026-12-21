"""Read dispatch identifiers from the trusted workflows, never from a contribution."""
from pathlib import Path
import re
from urllib.parse import urlencode

from ci_policy.github import pages

WORKFLOWS = Path(__file__).resolve().parents[2] / '.github/workflows'


def dispatch_format(workflow):
    source = (WORKFLOWS / workflow).read_text()
    marker, = re.findall(r"^run-name: >-\n  \$\{\{ github\.event_name == 'workflow_dispatch' &&\n +format\('([^']+)',", source, re.M)
    return marker


CI = dispatch_format('ci.yml')
DCO = dispatch_format('dco.yml')
NO_CHECK = {'cancelled', 'skipped', 'action_required', 'startup_failure'}


def runs(repository, workflow, **filters):
    query = f'repos/{repository}/actions/workflows/{workflow}/runs?{urlencode(filters)}'
    for run in pages(query, 'workflow_runs'):
        if (run['repository']['full_name'] == repository and run['path'] == f'.github/workflows/{workflow}'
                and run['head_repository']['full_name'] == repository):
            yield run


def dispatched(repository, marker, since=None):
    filters = {'created': '>=' + since} if since else {}
    return any(row['event'] == 'workflow_dispatch' and row['head_branch'] == 'main'
               and row['conclusion'] not in NO_CHECK and row['display_title'] == marker
               for row in runs(repository, 'dco.yml', event='workflow_dispatch', branch='main', **filters))


def pending_checks(repository, pull):
    """Identify missing work independently so a partial dispatch can resume."""
    number, sha = pull['number'], pull['head']['sha']
    branch = pull['head']['ref']
    ci = {CI.format('fast', '', pr, sha) for pr in (number, '')}
    fast = False
    for run in runs(repository, 'ci.yml', head_sha=sha, branch=branch):
        if run['head_sha'] != sha or run['head_branch'] != branch or run['conclusion'] in NO_CHECK:
            continue
        if run['event'] == 'workflow_dispatch' and run['display_title'] in ci:
            fast = True
        if (run['event'] == 'pull_request' and len(run['pull_requests']) == 1
                and run['pull_requests'][0]['number'] == number and run['pull_requests'][0]['base']['ref'] == 'main'
                and run['pull_requests'][0]['head']['sha'] == sha):
            # Ordinary PR CI starts certification on completion.
            return False, False
    return not fast, not dispatched(repository, DCO.format('', '', number, sha), pull['created_at'])
