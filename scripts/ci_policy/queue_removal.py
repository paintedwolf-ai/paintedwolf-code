"""Tell a PR's owner which lanes failed when a merge group removes it from the queue."""
import json
import os

from ci_policy.github import api, pages


def failed_group(repository, number, *, enqueued_at=None):
    """The newest merge group run for this PR's current stay, when it has failed jobs."""
    prefix = f'gh-readonly-queue/main/pr-{number}-'
    runs = api(f'repos/{repository}/actions/workflows/ci.yml/runs?event=merge_group&per_page=100')['workflow_runs']
    for run in runs:
        if run['head_branch'].startswith(prefix):
            if enqueued_at and (run.get('created_at') or '') < enqueued_at:
                return None, []
            jobs = pages(f'repos/{repository}/actions/runs/{run["id"]}/jobs', 'jobs')
            return run, sorted(job['name'] for job in jobs if job['conclusion'] == 'failure')
    return None, []


def notify(repository, number, *, reason=None, enqueued_at=None):
    # A manual removal or non-check dequeue must not blame an earlier failed stay.
    if reason is not None and str(reason).upper() != 'CHECKS_FAILED':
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


if __name__ == '__main__':
    with open(os.environ['GITHUB_EVENT_PATH'], encoding='utf-8') as event:
        payload = json.load(event)
        entry = (payload.get('pull_request') or {}).get('merge_queue_entry') or {}
        notify(
            os.environ['GITHUB_REPOSITORY'],
            payload['pull_request']['number'],
            reason=payload.get('reason'),
            enqueued_at=payload.get('enqueued_at') or entry.get('enqueued_at'),
        )
