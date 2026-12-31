"""What a workflow step's `${{ }}` expressions come to for one matrix row: a value, or None when only a
run can tell."""

import re

from verification_plan import CATALOG

ROOT = CATALOG.parent.parent
TOKEN = re.compile(r"\s*(?:(?P<text>'(?:[^']|'')*')|(?P<number>-?\d+(?:\.\d+)?)|(?P<operator>&&|\|\||==|!=|[!(),])"
                   r"|(?P<name>[A-Za-z_][\w.*-]*))")
EXPRESSION = re.compile(r"\$\{\{(.*?)\}\}", re.S)
OUTPUT_FILE = re.compile(r"\$\{?GITHUB_OUTPUT\b")
# A line whose text names a static output key (`echo "a=1" >> "$GITHUB_OUTPUT"`), or the end of a `{ ...; }` group.
WRITTEN_OUT = re.compile(r"""\s*(?:(?:echo|printf)\s+(?:-n\s+)?['"]?[A-Za-z_][\w-]*(?:=|<<)|\}\s)""")


def written(value):
    """The text GitHub passes for a YAML scalar."""
    if value is None:
        return ""
    return str(value).lower() if isinstance(value, bool) else str(value)


def writes(step, name):
    """Whether the step can write the output. Only a step that shows its outputs can rule one out: a program it
    calls may write to the file unseen."""
    used = str(step.get("uses", ""))
    if used.startswith("./"):
        action = next((ROOT / used).glob("action.y*ml")).read_text()
        import yaml
        return name in yaml.safe_load(action).get("outputs", {})
    if used:
        return True
    script = str(step.get("run", ""))
    if re.search(rf"(?<![\w-]){re.escape(name)}(?:=|<<)", script):
        return True
    lines = [line for line in script.splitlines() if OUTPUT_FILE.search(line)]
    return not lines or any(not WRITTEN_OUT.match(line) for line in lines)


class Values:
    """Expressions of one job's steps, read with the contexts a row fixes; every other context is unknown.
    A job without a known row passes None for it."""

    def __init__(self, row, inputs, runner_os, steps):
        self.row = row
        self.inputs = inputs
        self.runner_os = runner_os
        self.steps = {step["id"]: step for step in steps if "id" in step}

    def environment(self, step):
        return {name: self.text(value) for name, value in step.get("env", {}).items()}

    def text(self, value):
        """A string with its expressions replaced, or None when one of them is unknown."""
        parts = EXPRESSION.split(written(value))
        for index in range(1, len(parts), 2):
            found = self.evaluate(parts[index])
            if found is None:
                return None
            parts[index] = written(found)
        return "".join(parts)

    def runs(self, step):
        """Whether the condition of a step or job lets it run; None when only a run can tell."""
        condition = written(step.get("if", True)).strip()
        whole = EXPRESSION.fullmatch(condition)
        found = self.evaluate(whole.group(1) if whole else condition, boolean=True)
        return None if found is None else bool(found)

    def evaluate(self, source, *, boolean=False):
        tokens, position = [], 0
        source = source.rstrip()
        while position < len(source):
            match = TOKEN.match(source, position)
            if match is None:
                raise ValueError(f"unreadable workflow expression: {source}")
            tokens.append((match.lastgroup, match.group(match.lastgroup)))
            position = match.end()
        found = self.either(tokens, boolean=boolean)
        if tokens:
            raise ValueError(f"unreadable workflow expression: {source}")
        return found

    # `a && b` is a when a is false and b otherwise; `a || b` the reverse. An unknown left side decides nothing
    # for value expressions, while a condition with a false right side is certainly false.
    def either(self, tokens, *, boolean=False):
        left = self.both(tokens, boolean=boolean)
        while self.take(tokens, "||"):
            right = self.both(tokens, boolean=boolean)
            if left is None:
                left = True if boolean and right is not None and right else None
            else:
                left = left or right
        return left

    def both(self, tokens, *, boolean=False):
        left = self.compared(tokens, boolean=boolean)
        while self.take(tokens, "&&"):
            right = self.compared(tokens, boolean=boolean)
            if left is None:
                left = False if boolean and right is not None and not right else None
            else:
                left = left and right
        return left

    def compared(self, tokens, *, boolean=False):
        left = self.single(tokens, boolean=boolean)
        for operator in ("==", "!="):
            if self.take(tokens, operator):
                right = self.single(tokens, boolean=False)
                if left is None or right is None:
                    return None
                same = str(left).lower() == str(right).lower()
                return same if operator == "==" else not same
        return left

    def single(self, tokens, *, boolean=False):
        if self.take(tokens, "!"):
            value = self.single(tokens, boolean=True)
            return None if value is None else not value
        if self.take(tokens, "("):
            value = self.either(tokens, boolean=boolean)
            self.expect(tokens, ")")
            return value
        kind, token = tokens.pop(0) if tokens else ("end", "")
        if kind == "text":
            return token[1:-1].replace("''", "'")
        if kind == "number":
            return float(token) if "." in token else int(token)
        if kind != "name":
            raise ValueError(f"unreadable workflow expression at {token!r}")
        if self.take(tokens, "("):
            while not self.take(tokens, ")"):
                self.either(tokens)
                self.take(tokens, ",")
            return None
        return {"true": True, "false": False, "null": ""}.get(token, self.context(token))

    def context(self, name):
        root, _, rest = name.partition(".")
        if root == "matrix":
            if self.row is None:
                return None
            value = self.row.get(rest, "")
            return value if isinstance(value, (str, bool, int)) else None
        if root == "inputs":
            return self.inputs.get(rest)
        if name == "runner.os":
            return self.runner_os
        step, _, field = rest.partition(".")
        if root == "steps" and field.startswith("outputs."):
            if step not in self.steps:
                raise ValueError(f"the job has no step {step!r} for {name}")
            if not writes(self.steps[step], field.removeprefix("outputs.")):
                raise ValueError(f"the step never writes {name}")
            return "" if self.runs(self.steps[step]) is False else None
        return None

    @staticmethod
    def take(tokens, operator):
        if tokens and tokens[0] == ("operator", operator):
            tokens.pop(0)
            return True
        return False

    def expect(self, tokens, operator):
        if not self.take(tokens, operator):
            raise ValueError(f"workflow expression lacks {operator}")
