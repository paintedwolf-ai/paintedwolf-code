"""The commands with which an agent changes its plan, for scripted turns."""


def _text(value):
    return "'" + value.replace("'", "''") + "'"


def _command(*statements):
    if len(statements) > 1:
        statements = ('BEGIN', *statements, 'COMMIT')
    return {'command': 'sqlite3 "$db/records.db" <<\'SQL\'\n' + ''.join(s + ';\n' for s in statements) + 'SQL'}


def _insert(items):
    pairs = [(item, 'pending') if isinstance(item, str) else item for item in items]
    return 'INSERT INTO plan(label, state) VALUES ' + ', '.join(f'({_text(label)}, {_text(state)})' for label, state in pairs)


def _acknowledge(results):
    return 'INSERT INTO result_acknowledgements(result_ref) VALUES ' + ', '.join(f'({_text(ref)})' for ref in results)


def add(*items):
    """Add items, each a label or a (label, state) pair."""
    return _command(_insert(items))


def replace(items, results=()):
    """Put items in place of the whole plan and acknowledge results."""
    return _command('DELETE FROM plan', _insert(items), *([_acknowledge(results)] if results else []))


def change(states, results=()):
    """Set the state of items by their id and acknowledge results."""
    return _command(
        *(f'UPDATE plan SET state = {_text(state)} WHERE id = {int(item.removeprefix("p"))}' for item, state in states),
        *([_acknowledge(results)] if results else []),
    )


def finish(label):
    """Mark the item with this label done."""
    return _command(f"UPDATE plan SET state = 'done' WHERE label = {_text(label)}")


def changes_plan(args):
    """Whether a command's arguments are one of these plan changes."""
    return str((args or {}).get('command') or '').startswith('sqlite3 "$db/records.db" <<')
