"""Grade session query tasks from the files each task left behind.

Usage: session_tasks.py REPORT, where REPORT is the suite report of a completed run.
"""
import json
import pathlib
import sys
import fixture_contracts

HERE = pathlib.Path(__file__).resolve().parent
EVAL = HERE.parents[1] / 'lycaon/test/fixtures/eval'
CASES = {case['id']: case for case in json.loads((EVAL / 'session-query-tasks.json').read_text())['cases']}
TASKS = json.loads((HERE / 'session-task-contracts.json').read_text())


def baseline(case):
    return EVAL / CASES[case]['project']


def grade(project, case):
    return fixture_contracts.grade(pathlib.Path(project), baseline(case), case, contract=TASKS[case]['contract'])


def grade_report(report):
    """Grade each finished case. A case that did not finish has no result to grade."""
    return [{'id': case['id'], 'run': case['run'], 'session_id': case['session_id'], 'status': case['status'],
             **(grade(case['project_dir'], case['id']) if case['status'] == 'review_required'
                else {'passed': None, 'checks': []})}
            for case in report['cases']]


if __name__ == '__main__':
    print(json.dumps(grade_report(json.loads(pathlib.Path(sys.argv[1]).read_text())), indent=2))
