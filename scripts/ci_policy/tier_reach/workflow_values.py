"""What a workflow step's `${{ }}` expressions come to for one matrix row: a value, or None when only a
run can tell."""

import re

TOKEN = re.compile(r"\s*(?:(?P<text>'(?:[^']|'')*')|(?P<number>-?\d+(?:\.\d+)?)|(?P<operator>&&|\|\||==|!=|[!(),])"
                   r"|(?P<name>[A-Za-z_][\w.*-]*))")
EXPRESSION = re.compile(r"\$\{\{(.*?)\}\}", re.S)


class Values:
    """Expressions of one job's steps, read with the contexts a row fixes; every other context is unknown."""

    def __init__(self, row, inputs, runner_os, steps):
        self.row = row
        self.inputs = inputs
        self.runner_os = runner_os
        self.steps = {step["id"]: step for step in steps if "id" in step}

    def environment(self, step):
        return {name: self.text(value) for name, value in step.get("env", {}).items()}

    def text(self, value):
        """A string with its expressions replaced, or None when one of them is unknown."""
        parts = EXPRESSION.split(str(value))
        for index in range(1, len(parts), 2):
            found = self.evaluate(parts[index])
            if found is None:
                return None
            parts[index] = str(found).lower() if isinstance(found, bool) else str(found)
        return "".join(parts)

    def runs(self, step):
        """Whether the row's job runs the step; None when only a run can tell."""
        condition = str(step.get("if", "true")).strip()
        whole = EXPRESSION.fullmatch(condition)
        found = self.evaluate(whole.group(1) if whole else condition)
        return None if found is None else bool(found)

    def evaluate(self, source):
        tokens, position = [], 0
        source = source.rstrip()
        while position < len(source):
            match = TOKEN.match(source, position)
            if match is None:
                raise ValueError(f"unreadable workflow expression: {source}")
            tokens.append((match.lastgroup, match.group(match.lastgroup)))
            position = match.end()
        found = self.either(tokens)
        if tokens:
            raise ValueError(f"unreadable workflow expression: {source}")
        return found

    # `a && b` is a when a is false and b otherwise; `a || b` the reverse. An unknown side decides nothing,
    # except that an unknown value and a false one are false together.
    def either(self, tokens):
        left = self.both(tokens)
        while self.take(tokens, "||"):
            right = self.both(tokens)
            left = None if left is None else left or right
        return left

    def both(self, tokens):
        left = self.compared(tokens)
        while self.take(tokens, "&&"):
            right = self.compared(tokens)
            if left is None:
                left = None if right is None or right else right
            else:
                left = left and right
        return left

    def compared(self, tokens):
        left = self.single(tokens)
        for operator in ("==", "!="):
            if self.take(tokens, operator):
                right = self.single(tokens)
                if left is None or right is None:
                    return None
                same = str(left).lower() == str(right).lower()
                return same if operator == "==" else not same
        return left

    def single(self, tokens):
        if self.take(tokens, "!"):
            value = self.single(tokens)
            return None if value is None else not value
        if self.take(tokens, "("):
            value = self.either(tokens)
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
            value = self.row.get(rest, "")
            return value if isinstance(value, (str, bool, int)) else None
        if root == "inputs":
            return self.inputs.get(rest)
        if name == "runner.os":
            return self.runner_os
        step, _, field = rest.partition(".")
        if root == "steps" and field.startswith("outputs.") and step in self.steps:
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
