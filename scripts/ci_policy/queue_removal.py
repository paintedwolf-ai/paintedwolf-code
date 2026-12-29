"""Tell a PR's owner which lanes failed when a merge group removes it from the queue."""
import json
import os

from ci_policy.github import api, pages


FAILURE_REASONS = frozenset({'CI_FAILURE', 'CI_TIMEOUT', 'FAILED_CHECKS'})

TIMELINE_QUERY = """
query($owner: String!, $name: String!, $pr: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $pr) {
      timelineItems(itemTypes: [ADDED_TO_MERGE_QUEUE_EVENT, REMOVED_FROM_MERGE_QUEUE_EVENT], last: 40) {
        nodes {
          __typename
          ... on AddedToMergeQueueEvent {
            createdAt
          }
          ... on RemovedFromMergeQueueEvent {
            createdAt
            reason
          }
        }
      }
    }
  }
}
"""


def _is_failure_reason(reason):
    return str(reason or '').upper() in FAILURE_REASONS


def latest_stay(repository, number):
    """Return (enqueued_at, removed_at, removal_reason) for the newest removal and entry before it."""
    owner, name = repository.split('/', 1)
    data = api('graphql', 'POST', {
        'query': TIMELINE_QUERY,
        'variables': {'owner': owner, 'name': name, 'pr': number},
    })
    nodes = ((((data or {}).get('data') or {}).get('repository') or {}).get('pullRequest') or {}).get(
        'timelineItems', {},
    ).get('nodes') or []
    added = []
    removed = []
    for node in nodes:
        if not isinstance(node, dict) or not node.get('createdAt'):
            continue
        kind = node.get('__typename')
        if kind == 'RemovedFromMergeQueueEvent' or (kind is None and 'reason' in node):
            removed.append((node['createdAt'], node.get('reason')))
        elif kind == 'AddedToMergeQueueEvent' or kind is None:
            added.append(node['createdAt'])
    if not removed:
        return None, None, None
    removed_at, removal_reason = max(removed, key=lambda item: item[0])
    prior_added = [stamp for stamp in added if stamp <= removed_at]
    enqueued_at = max(prior_added) if prior_added else None
    return enqueued_at, removed_at, removal_reason


def failed_group(repository, number, *, enqueued_at=None, removed_at=None):
    """The newest merge group run for this PR's current stay, when it has failed jobs."""
    if not enqueued_at:
        return None, []
    prefix = f'gh-readonly-queue/main/pr-{number}-'
    runs = api(f'repos/{repository}/actions/workflows/ci.yml/runs?event=merge_group&per_page=100')['workflow_runs']
    for run in runs:
        if run['head_branch'].startswith(prefix):
            created = run.get('created_at') or ''
            if removed_at and created > removed_at:
                continue
            if created < enqueued_at:
                return None, []
            jobs = pages(f'repos/{repository}/actions/runs/{run["id"]}/jobs', 'jobs')
            return run, sorted(job['name'] for job in jobs if job['conclusion'] == 'failure')
    return None, []


def notify(repository, number, *, reason=None, enqueued_at=None, removed_at=None):
    # Only CI failures and timeouts in the current queue stay warrant a failure comment.
    if reason is not None and not _is_failure_reason(reason):
        return False
    timeline_reason = None
    if enqueued_at is None:
        enqueued_at, removed_at, timeline_reason = latest_stay(repository, number)
        if timeline_reason is not None and not _is_failure_reason(timeline_reason):
            return False
    if not (_is_failure_reason(reason) or _is_failure_reason(timeline_reason)):
        return False
    if not enqueued_at:
        return False
    run, failed = failed_group(repository, number, enqueued_at=enqueued_at, removed_at=removed_at)
    # A manual removal or batch withdrawal has no failed job to report.
    if not failed:
        return False
    names = ', '.join(f'`{name}`' for name in failed)
    api(f'repos/{repository}/issues/{number}/comments', 'POST', {'body': (
        f'Removed from the merge queue: {names} failed in [this run]({run["html_url"]}). '
        'Fix it and add the PR to the queue again.')})
    return True


def main(event_path=None, repository=None):
    path = event_path or os.environ['GITHUB_EVENT_PATH']
    repo = repository or os.environ['GITHUB_REPOSITORY']
    with open(path, encoding='utf-8') as event:
        payload = json.load(event)
    pr = payload.get('pull_request') or {}
    return notify(repo, pr['number'], reason=payload.get('reason'))


if __name__ == '__main__':
    main()
