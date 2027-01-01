"""The scripted commands carry their values to the named columns unaltered."""
import json
import sqlite3
import unittest
from contextlib import closing
import record_rows
from test_plan_rows import apply_plan


class RecordRowsTests(unittest.TestCase):
    def test_values_reach_their_columns_with_their_text_unaltered(self):
        goal = "Don't drop \"quotes\", $HOME or `ticks`;\nkeep\\ lines"
        workers = [record_rows.worker(name, 'implementer', goal=goal, done_when='Tests pass.', mode='write', paths=["it's.py"])
                   for name in ('first', 'second')]
        with closing(sqlite3.connect(':memory:')) as db:
            db.executescript('''
                CREATE TABLE workers(name TEXT, agent_type TEXT, scope TEXT, brief TEXT);
                CREATE TABLE decision_requests(request_id TEXT, worker TEXT, state TEXT);
                CREATE TABLE decision_answers(request_id TEXT, answer TEXT);
                INSERT INTO decision_requests VALUES ('old', 'first', 'answered'), ('open', 'first', 'waiting'), ('other', 'second', 'waiting');
            ''')
            apply_plan(db, record_rows.start(*workers))
            rows = db.execute('SELECT name, agent_type, scope, brief FROM workers').fetchall()
            self.assertEqual([{'name': n, 'agent_type': a, 'scope': json.loads(s), 'brief': json.loads(b)} for n, a, s, b in rows], workers)
            apply_plan(db, record_rows.answer('first', "Use B's form"))
            self.assertEqual(db.execute('SELECT * FROM decision_answers').fetchall(), [('open', "Use B's form")])

    def test_rows_of_one_insert_must_share_their_columns(self):
        with self.assertRaises(ValueError):
            record_rows.insert('plan', {'label': 'a', 'state': 'done'}, {'state': 'done', 'label': 'b'})
        with self.assertRaises(TypeError):
            record_rows.literal(True)


if __name__ == '__main__':
    unittest.main()
