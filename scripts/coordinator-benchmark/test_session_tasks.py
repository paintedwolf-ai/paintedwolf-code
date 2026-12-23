import json
import pathlib
import shutil
import tempfile
import unittest
from unittest.mock import patch
import focused_outcomes as oracle
import session_tasks
from test_focused_outcomes import local_execute


class SessionTaskControls(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = pathlib.Path(temporary.name)
        execute = patch.object(oracle, 'execute', side_effect=local_execute)
        execute.start()
        self.addCleanup(execute.stop)

    def finished(self, case, changes=()):
        """A copy of the project as a correct run leaves it, then changed."""
        task = session_tasks.TASKS[case]
        project = pathlib.Path(tempfile.mkdtemp(dir=self.work)) / 'project'
        shutil.copytree(session_tasks.baseline(case), project)
        for name, program in task.get('produced', {}).items():
            (project / name).write_text(json.dumps(local_execute(project, program)))
        for name, body in {**task['positive'], **dict(changes)}.items():
            (project / name).write_text(body)
        return project

    def test_untouched_projects_fail_and_finished_ones_pass(self):
        self.assertEqual(set(session_tasks.TASKS), set(session_tasks.CASES))
        for case in session_tasks.CASES:
            with self.subTest(case=case):
                self.assertFalse(session_tasks.grade(session_tasks.baseline(case), case)['passed'])
                result = session_tasks.grade(self.finished(case), case)
                self.assertTrue(result['passed'], result['checks'])

    def test_each_plausible_mistake_fails(self):
        for case, task in session_tasks.TASKS.items():
            for mistake, changes in task['negative'].items():
                with self.subTest(case=case, mistake=mistake):
                    self.assertFalse(session_tasks.grade(self.finished(case, changes), case)['passed'])

    def test_report_grades_only_finished_cases(self):
        case = 'hot-blades'
        report = {'cases': [
            {'id': case, 'run': 1, 'session_id': 'a', 'status': 'review_required', 'project_dir': str(self.finished(case))},
            {'id': case, 'run': 2, 'session_id': 'b', 'status': 'review_required',
             'project_dir': str(session_tasks.baseline(case))},
            {'id': case, 'run': 3, 'session_id': 'c', 'status': 'error', 'project_dir': str(self.finished(case))}]}
        self.assertEqual([r['passed'] for r in session_tasks.grade_report(report)], [True, False, None])


if __name__ == '__main__':
    unittest.main()
