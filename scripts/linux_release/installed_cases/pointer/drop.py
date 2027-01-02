"""Drop an external GTK file into a real installed project and observe its attachment."""
from contextlib import contextmanager
import time
import json
from pathlib import Path
import re
import select
import subprocess
import tempfile
import uuid

from ..provider import ProviderFixture
from ..records import CaseFailed, CaseUnavailable
from ..ui_adapter import GuiToolTurn


@contextmanager
def project_session(app):
    with tempfile.TemporaryDirectory(prefix="pw-pointer-project-") as directory:
        project = Path(directory).resolve()
        with ProviderFixture.gui([{"name": "command", "arguments": {"command": "cat unused.txt"}}]) as provider:
            with GuiToolTurn(app, provider, project) as turn:
                yield project, turn.observations


def _message(stream):
    if not select.select([stream], [], [], 8)[0]:
        raise CaseUnavailable("external-gtk-drag-source-did-not-respond")
    line = stream.readline(4097)
    if not line or len(line) > 4096:
        raise CaseUnavailable("external-gtk-drag-source-closed-or-exceeded-bound")
    return json.loads(line)


def drag_command(xdotool, start, end):
    sx, sy = start
    ex, ey = end
    if start == end:
        raise CaseUnavailable("GTK drag source obscures the destination")
    command = [xdotool, "mousemove", str(sx), str(sy), "mousedown", "1", "sleep", "0.15"]
    # Cross GTK's drag threshold while the pointer is still inside its source tile.
    dx, dy = ex - sx, ey - sy
    initial = min(1, 16 / max(abs(dx), abs(dy)))
    for fraction in sorted({initial, .08, .25, .5, .75, 1}):
        x, y = round(sx + (ex - sx) * fraction), round(sy + (ey - sy) * fraction)
        command.extend(["mousemove", str(x), str(y), "sleep", "0.12"])
    return [*command, "mouseup", "1"]


def drop_project_file(ui, project: Path, target, env, xdotool):
    folder = project / "drag input"
    folder.mkdir()
    source = folder / f"drop-{uuid.uuid4().hex}.md"
    source.write_text("Installed project file for drag and drop.\n", encoding="utf-8")
    worker = subprocess.Popen(
        ["/usr/bin/python3", str(Path(__file__).with_name("gtk_source.py")), str(source)],
        env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, bufsize=0,
    )
    try:
        ready = _message(worker.stdout)
        if ready == {"event": "unavailable", "reason": "gtk3-typelib"}:
            raise CaseUnavailable("external-drag-source-requires-gtk3-typelib")
        if ready.get("event") != "ready" or any(type(ready.get(key)) is not int for key in ("x", "y")):
            raise CaseUnavailable("external-gtk-drag-source-has-no-owned-window")
        try:
            subprocess.run(drag_command(xdotool, (ready["x"], ready["y"]), target), env=env,
                           stdin=subprocess.DEVNULL, capture_output=True, timeout=8, check=True)
        except subprocess.SubprocessError as error:
            raise CaseUnavailable("external-gtk-drag-could-not-complete") from error
        offer = _message(worker.stdout)
        if offer != {"event": "offered", "uri": source.as_uri()}:
            raise CaseFailed("desktop did not request the owned file URI from the external GTK source")
        name = "Remove " + source.name
        remove = ui.find(ui.api.ROLE_PUSH_BUTTON, name)
        # A rejected attachment also has a remove button. The accepted project file shows its relative path.
        row = remove.parent
        for _ in range(16):
            if row is None or row.getRole() == ui.api.ROLE_LIST_ITEM:
                break
            row = row.parent
        relative = str(source.relative_to(project))
        path_label = re.compile(r"(?<!\S)" + re.escape(relative) + r"(?!\S)")
        if row is None or row.getRole() != ui.api.ROLE_LIST_ITEM or not any(
            path_label.search(node.name or "") for node in ui.descendants(row) if ui.visible(node)
        ):
            raise CaseFailed("installed composer did not render the dropped project-file attachment")
        ui.click(name)
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            windows = list(ui.windows(deadline))
            if windows and not any(node.name == name for _, window in windows
                                   for node in ui.descendants(window, deadline)):
                break
            time.sleep(.1)
        else:
            raise CaseFailed("the dropped attachment remained after its remove action")
        return {"source_mime_type": "text/uri-list", "file": relative, "attachment_control": name,
                "source_offered_uri": True, "attachment_removed": True}
    finally:
        worker.terminate()
        try:
            worker.wait(timeout=3)
        except subprocess.TimeoutExpired:
            worker.kill()
            worker.wait()
        worker.stdout.close()
