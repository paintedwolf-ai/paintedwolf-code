"""The commands with which an agent changes its plan, for scripted turns."""
from record_rows import command, insert, literal, writes


def _insert(items):
    pairs = [(item, 'pending') if isinstance(item, str) else item for item in items]
    return insert('plan', *({'label': label, 'state': state} for label, state in pairs))


def _acknowledge(results):
    return [insert('result_acknowledgements', *({'result_ref': ref} for ref in results))] if results else []


def add(*items):
    """Add items, each a label or a (label, state) pair."""
    return command(_insert(items))


def replace(items, results=()):
    """Put items in place of the whole plan and acknowledge results."""
    return command('DELETE FROM plan', _insert(items), *_acknowledge(results))


def change(states, results=()):
    """Set the state of items by their id and acknowledge results."""
    return command(
        *(f'UPDATE plan SET state = {literal(state)} WHERE id = {int(item.removeprefix("p"))}' for item, state in states),
        *_acknowledge(results),
    )


def finish(label):
    """Mark the item with this label done."""
    return command(f"UPDATE plan SET state = 'done' WHERE label = {literal(label)}")


def changes_plan(args):
    """Whether a command's arguments are one of these plan changes."""
    return writes(args, 'plan', 'result_acknowledgements')
