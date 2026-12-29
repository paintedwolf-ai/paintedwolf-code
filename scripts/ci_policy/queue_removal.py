"""Tell a PR's owner which lanes failed when a merge group removes it from the queue."""
import json
import os

from ci_policy.github import api, pages


FAILURE_REASONS = frozenset({'CI_FAILURE', 'CI_TIMEOUT'})

TIMELINE_QUERY = """
query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      timelineItems(itemTypes: [ADDED_TO_MERGE_QUEUE_EVENT], last: 20) {
        nodes {
          ... on AddedToMergeQueueEvent {
            createdAt
          }
        }
      }
    }
  }
}
"""


def stay_started_at(repository, number, removed_at=None):
    """Newest AddedToMergeQueueEvent.createdAt before removal, or None when unavailable."""
    owner, name = repository.split('/', 1)
    data = api('graphql', 'POST', {
        'query': TIMELINE_QUERY,
        'variables': {'owner': owner, 'name': name, 'number': number},
    })
    nodes = ((((data or {}).get('data') or {}).get('repository') or {}).get('pullRequest') or {}).get(
        'timelineItems', {},
    ).get('nodes') or []
    times = [node['createdAt'] for node in nodes if isinstance(node, dict) and node.get('createdAt')]
    if removed_at:
        times = [stamp for stamp in times if stamp <= removed_at]
    return max(times) if times else None


def failed_group(repository, number, *, enqueued_at=None):
    """The newest merge group run for this PR's current stay, when it has failed jobs."""
    if not enqueued_at:
        return None, []
    prefix = f'gh-readonly-queue/main/pr-{number}-'
    runs = api(f'repos/{repository}/actions/workflows/ci.yml/runs?event=merge_group&per_page=100')['workflow_runs']
    for run in runs:
        if run['head_branch'].startswith(prefix):
            if (run.get('created_at') or '') < enqueued_at:
                return None, []
            jobs = pages(f'repos/{repository}/actions/runs/{run["id"]}/jobs', 'jobs')
            return run, sorted(job['name'] for job in jobs if job['conclusion'] == 'failure')
    return None, []


def notify(repository, number, *, reason=None, removed_at=None, enqueued_at=None):
    # Only CI failures and timeouts in the current queue stay warrant a failure comment.
    if str(reason or '').upper() not in FAILURE_REASONS:
        return False
    if enqueued_at is None:
        enqueued_at = stay_started_at(repository, number, removed_at=removed_at)
    if not enqueued_at:
        return False
    run, failed = failed_group(repository, number, enqueued_at=enqueued_at)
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
    return notify(
        repo,
        pr['number'],
        reason=payload.get('reason'),
        removed_at=pr.get('updated_at'),
    )


if __name__ == '__main__':
    main()
