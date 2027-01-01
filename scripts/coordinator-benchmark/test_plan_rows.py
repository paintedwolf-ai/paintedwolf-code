import sqlite3
import unittest
from contextlib import closing
import plan_rows
import record_rows


def apply_plan(db, args):
    """Run the SQL of a scripted plan change against the store's own rows."""
    opening, statements = args['command'].split('\n', 1)
    if opening != 'sqlite3 "$db/records.db" <<\'SQL\'' or not statements.endswith('\nSQL'):
        raise AssertionError('not a plan change: ' + args['command'])
    db.executescript(statements.removesuffix('SQL'))


def create_plan(db):
    db.executescript('''
        CREATE TABLE plan(id INTEGER PRIMARY KEY, label TEXT, state TEXT);
        CREATE TABLE result_acknowledgements(result_ref TEXT);
    ''')


class PlanRowsTests(unittest.TestCase):
    def test_changes_reach_the_named_rows_with_their_text_unaltered(self):
        label = "Don't drop \"quotes\", $HOME or `ticks`; keep\nlines"
        with closing(sqlite3.connect(':memory:')) as db:
            create_plan(db)
            plan = lambda: db.execute('SELECT id, label, state FROM plan ORDER BY id').fetchall()
            apply_plan(db, plan_rows.add('Old', ('Settled', 'done')))
            self.assertEqual(plan(), [(1, 'Old', 'pending'), (2, 'Settled', 'done')])
            apply_plan(db, plan_rows.replace([label, ('Second', 'in_progress')], ["scout's#1"]))
            self.assertEqual(plan(), [(1, label, 'pending'), (2, 'Second', 'in_progress')])
            apply_plan(db, plan_rows.change([('p2', 'na')], ['impl#1']))
            apply_plan(db, plan_rows.finish(label))
            self.assertEqual(plan(), [(1, label, 'done'), (2, 'Second', 'na')])
            self.assertEqual(db.execute('SELECT result_ref FROM result_acknowledgements').fetchall(), [("scout's#1",), ('impl#1',)])

    def test_only_plan_changes_are_recognized(self):
        self.assertTrue(plan_rows.changes_plan(plan_rows.finish('Step')))
        others = (record_rows.leave_phase(), record_rows.command('DELETE FROM plan', record_rows.insert('notes', {'text': 'x'})))
        for args in (None, {}, {'command': 'cat notes.txt'}, {'path': 'notes.txt'}, *others):
            self.assertFalse(plan_rows.changes_plan(args))


if __name__ == '__main__':
    unittest.main()
