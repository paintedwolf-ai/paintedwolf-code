"""Recover suppressed merge-group events without replacing existing verification."""
import os

from .github import api

PREFIX = 'refs/heads/gh-readonly-queue/main/'


def entries(repository):
    owner, name = repository.split('/')
    result = api('graphql', 'POST', {'query': '''query($owner:String!,$name:String!){
      repository(owner:$owner,name:$name){mergeQueue{entries(first:100){nodes{
      state enqueuedAt baseCommit{oid} headCommit{oid}}}}}}''', 'variables': {'owner': owner, 'name': name}})
    if result.get('errors'):
        raise ValueError(str(result['errors']))
    return result['data']['repository']['mergeQueue']['entries']['nodes']


def context(repository, ref, sha):
    if not ref.startswith(PREFIX):
        raise ValueError('integration dispatch requires a live merge-queue ref')
    current = api(f'repos/{repository}/git/ref/{ref.removeprefix("refs/")}')
    if current['object']['sha'] != sha:
        raise ValueError('merge-queue ref no longer identifies this exact commit')
    for entry in entries(repository):
        if entry['state'] == 'AWAITING_CHECKS' and (entry.get('headCommit') or {}).get('oid') == sha:
            return entry['baseCommit']['oid']
    raise ValueError('commit is no longer an active merge group')


def certification_started(repository, sha):
    from . import dispatch_identity as identity
    statuses = api(f'repos/{repository}/commits/{sha}/status')['statuses']
    return any(row['context'] == 'DCO-owned' for row in statuses) or any(
        run['event'] == 'merge_group' and run['head_sha'] == sha
        for run in identity.runs(repository, 'dco.yml', head_sha=sha, event='merge_group'))


def certification_dispatched(repository, ref, sha, since=None):
    from . import dispatch_identity as identity
    return identity.dispatched(repository, identity.DCO.format(ref, sha, '', '-'), since)


def integration_started(repository, ref, sha):
    from . import dispatch_identity as identity
    branch = ref.removeprefix('refs/heads/')
    # Never replace failed merge-group verification. Diagnostics cannot issue its result.
    return any(run['head_sha'] == sha and run['head_branch'] == branch and (
        run['event'] == 'merge_group' or
        (run['event'] == 'workflow_dispatch' and run['conclusion'] not in identity.NO_CHECK
         and run['display_title'] == identity.CI.format('integration', '', '', sha)))
        for run in identity.runs(repository, 'ci.yml', head_sha=sha, branch=branch))


def missing(repository, ref, sha):
    dco = certification_started(repository, sha) or certification_dispatched(repository, ref, sha)
    return not dco, not integration_started(repository, ref, sha)


def recover(repository):
    active = {row['headCommit']['oid']: row.get('enqueuedAt') for row in entries(repository)
              if row['state'] == 'AWAITING_CHECKS' and row.get('headCommit')}
    if not active:
        return []
    refs = api(f'repos/{repository}/git/matching-refs/heads/gh-readonly-queue/main/')
    dispatched = []
    for ref in refs:
        sha = ref['object']['sha']
        if sha not in active:
            continue
        since = active.pop(sha)
        certification, integration = missing(repository, ref['ref'], sha)
        # Native runs can start while the controller pages through older dispatches.
        if certification and not certification_dispatched(repository, ref['ref'], sha, since):
            context(repository, ref['ref'], sha)
            if not certification_started(repository, sha):
                api(f'repos/{repository}/actions/workflows/dco.yml/dispatches', 'POST',
                    {'ref': 'main', 'inputs': {'queue_ref': ref['ref'], 'queue_sha': sha, 'automatic_recovery': True}})
        if not integration:
            continue
        branch = ref['ref'].removeprefix('refs/heads/')
        context(repository, ref['ref'], sha)
        if integration_started(repository, ref['ref'], sha):
            continue
        api(f'repos/{repository}/actions/workflows/ci.yml/dispatches', 'POST',
            {'ref': branch, 'inputs': {'profile': 'integration'}})
        dispatched.append({'ref': branch, 'sha': sha})
    return dispatched


if __name__ == '__main__':
    print(context(os.environ['GITHUB_REPOSITORY'], os.environ['GITHUB_REF'], os.environ['GITHUB_SHA']))
