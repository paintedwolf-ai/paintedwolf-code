"""Asks WebKitGTK for AT-SPI text attributes across the whole Den window, as a screen reader does.

WebKitGTK can abort its web process while answering `GetAttributeRun` for an
object whose content it lays out unusually; Orca asks for those attributes when
focus or the braille line reaches the object. This loads the harness Den in a
WebKitGTK view with the shell's web engine fact stood in, walks it through a chat with a
transcript and an approval, the Files view with an open file, Settings and
Home, and on each calls `GetAttributeRun` at every caret offset, with and
without defaults, `GetDefaultAttributes` and `GetNSelections` on every text
object in the window.

usage: webkit_atspi_text_attributes.py <harness URL>
exit: 0 every call answered; 1 a call aborted the web process or failed;
      2 the scenario could not be set up (unverified, never a pass)
"""

import json
import queue
import subprocess
import sys
import threading
import time

from webkit_atspi_scenarios import HOME_OVERFLOW, diagnostic_scenario

# A person who finished first-run setup and turned tips off, so nothing covers the window.
FIRST_RUN_DONE = """
localStorage.setItem("paintedwolf.app-state.v1.onboarding", JSON.stringify({ completedSetupRevision: 2, completedLocalModelStepRevision: 2 }));
localStorage.setItem("paintedwolf.app-state.v1.firstTimeTips", JSON.stringify({ enabled: false }));
"""

PAUSE = "await new Promise((r) => setTimeout(r, 750));"

# Each surface is an async function body run in the page; it returns {ok, ...} as JSON.
SURFACES = [
    ("chat", r"""
for (let i = 0; i < 240 && !window.__harness; i++) await new Promise((r) => setTimeout(r, 250));
if (!window.__harness) return { ok: false, error: "harness API missing; page reads " + JSON.stringify(document.body.innerText.slice(0, 200)) };
for (let i = 0; i < 480 && !(__harness.state().connected && __harness.state().view !== "loading"); i++) await new Promise((r) => setTimeout(r, 250));
// The shell reports its web engine; the plain WebKitGTK view has no shell to report it.
__harness.setWebEngine("webkitgtk", "WEBKIT_VERSION");
const opened = await __harness.openProject("Harness");
if (opened?.ok !== true) return { ok: false, error: "open project: " + JSON.stringify(opened) };
const session = await __harness.newSession();
if (session?.ok !== true) return { ok: false, error: "new session: " + JSON.stringify(session) };
const replied = await __harness.prompt("Say hello");
if (replied?.ok !== true) return { ok: false, error: "prompt: " + JSON.stringify(replied) };
const seeded = await __harness.goto("scroll-transcript", { turns: 3, activity: true });
if (seeded?.ok !== true || !seeded.sessionId || !seeded.lastMessageId) return { ok: false, error: "transcript: " + JSON.stringify(seeded) };
// The admitted tail row mounts in the seeded session's chat.
const tailRow = () => document.querySelector(`[data-testid="chat-stream"][data-session-id="${CSS.escape(seeded.sessionId)}"] [data-msg-id="${CSS.escape(seeded.lastMessageId)}"]`);
for (let i = 0; i < 60 && !tailRow(); i++) await new Promise((r) => setTimeout(r, 250));
if (!tailRow()) return { ok: false, error: "admitted transcript tail did not mount: " + JSON.stringify({ lastMessageId: seeded.lastMessageId, state: __harness.state(), transcript: __harness.transcript() }) };
const folders = document.querySelector('[data-testid="project-folder-summary"][aria-expanded="false"]');
if (folders) folders.click();
PAUSE
const rename = document.querySelector('[data-testid="session-rename-action"]');
if (!rename) return { ok: false, error: "no chat row rename action" };
rename.focus();
PAUSE
return { ok: true, folders: document.querySelectorAll('[data-testid^="project-folder-row-"]').length };
"""),
    ("approval", r"""
const held = await __harness.goto("checkpoint-held");
if (held?.ok !== true) return { ok: false, error: "checkpoint: " + JSON.stringify(held) };
PAUSE
return { ok: !!document.querySelector('[data-testid="tool-approval-card"]'), error: "no approval card" };
"""),
    ("files", r"""
const file = await __harness.openFile("cmd/fixture/main.go");
if (file?.ok !== true) return { ok: false, error: "open file: " + JSON.stringify(file) };
PAUSE
return { ok: true };
"""),
    ("settings", r"""
const settings = await __harness.openSettings();
if (settings?.ok !== true) return { ok: false, error: "settings: " + JSON.stringify(settings) };
PAUSE
return { ok: true };
"""),
    ("home", HOME_OVERFLOW),
]


def run_page(url: str) -> int:
    """Serves the page; each stdin line names a surface to reach, answered with `ready <json>`."""
    import gi

    gi.require_version("Gtk", "3.0")
    gi.require_version("WebKit2", "4.1")
    from gi.repository import GLib, Gtk, WebKit2

    window = Gtk.Window(title="Den accessibility text attributes")
    window.set_default_size(1280, 800)
    view = WebKit2.WebView(is_ephemeral=True)
    view.get_user_content_manager().add_script(WebKit2.UserScript.new(
        FIRST_RUN_DONE, WebKit2.UserContentInjectedFrames.TOP_FRAME,
        WebKit2.UserScriptInjectionTime.START, None, None))
    # Page console lines reach the scan's log when setup fails.
    view.get_settings().set_enable_write_console_messages_to_stdout(True)
    window.add(view)
    window.show_all()
    version = f"{WebKit2.get_major_version()}.{WebKit2.get_minor_version()}.{WebKit2.get_micro_version()}"
    bodies = {name: diagnostic_scenario(body.replace("PAUSE", PAUSE).replace("WEBKIT_VERSION", version)) for name, body in SURFACES}

    def report(line: str) -> None:
        print(line, flush=True)

    def terminated(_view, reason):
        report(f"terminated {reason.value_nick}")
        Gtk.main_quit()

    def reached(source, result):
        try:
            value = source.call_async_javascript_function_finish(result)
            report("ready " + json.dumps(json.loads(value.to_json(0))))
        except GLib.Error as error:
            report("ready " + json.dumps({"ok": False, "error": error.message}))

    def command(channel, _condition):
        name = channel.readline().strip()
        if not name:
            Gtk.main_quit()
            return False
        view.call_async_javascript_function(bodies[name], -1, None, None, None, None, reached)
        return True

    def loaded(_view, event):
        if event == WebKit2.LoadEvent.FINISHED:
            report("loaded")

    view.connect("web-process-terminated", terminated)
    view.connect("load-changed", loaded)
    GLib.io_add_watch(GLib.IOChannel.unix_new(sys.stdin.fileno()), GLib.IO_IN | GLib.IO_HUP, command)
    view.load_uri(url)
    Gtk.main()
    return 0


def ancestry(node) -> str:
    chain = []
    try:
        parent = node.get_parent()
        while parent is not None and len(chain) < 8:
            attrs = parent.get_attributes() or {}
            chain.append(f"{parent.get_role_name()} {parent.get_name()!r} <{attrs.get('tag', '?')}>")
            parent = parent.get_parent()
    except Exception:  # noqa: BLE001
        pass
    return " < ".join(chain) or "?"


def describe(node) -> str:
    try:
        attrs = node.get_attributes() or {}
        children = [f"{c.get_role_name()} {c.get_name()!r}" for c in
                    (node.get_child_at_index(i) for i in range(min(node.get_child_count(), 4))) if c is not None]
        return f"{node.get_role_name()} {node.get_name()!r} <{attrs.get('tag', '?')}> children={children}"
    except Exception as error:  # noqa: BLE001
        return f"<unreadable: {error}>"


def probe_text_node(Atspi, node, label: str, state: dict[str, str]) -> int:
    """Queries all AT-SPI text attributes on a single node and returns the call count."""
    state["call"] = "GetText"
    state["label"] = label
    calls = 0
    text = node.get_text_iface()
    if text is None:
        raise LookupError("text interface unavailable")
    count = Atspi.Text.get_character_count(text)
    state["label"] = f"{label} text={Atspi.Text.get_text(text, 0, -1)!r}"
    for offset in range(0, count + 1):
        for defaults in (True, False):
            state["call"] = f"GetAttributeRun({offset}, include_defaults={defaults})"
            Atspi.Text.get_attribute_run(text, offset, defaults)
            calls += 1
    state["call"] = "GetDefaultAttributes"
    Atspi.Text.get_default_attributes(text)
    state["call"] = "GetNSelections"
    Atspi.Text.get_n_selections(text)
    return calls


def resolve_path(root, path: tuple[int, ...]):
    """Re-walks child indices from the application root; returns None if the object is gone."""
    current = root
    for index in path:
        if current is None:
            return None
        if index < 0 or index >= current.get_child_count():
            return None
        current = current.get_child_at_index(index)
    return current


def run_scan(url: str) -> int:
    from atspi_client import enable_accessibility_bus, load_atspi

    # Large text objects answer slowly; a crash still ends the call at once.
    Atspi = load_atspi(60_000, 60_000)
    try:
        enable_accessibility_bus()
    except RuntimeError as error:
        print(f"unverified: {error}", file=sys.stderr)
        return 2
    page = subprocess.Popen([sys.executable, __file__, "--page", url],
                            stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    console: list[str] = []
    # A reader thread keeps the pipe drained: page console output must never block the web process.
    lines: queue.Queue[str | None] = queue.Queue()

    def drain() -> None:
        for raw in page.stdout:
            lines.put(raw.strip())
        lines.put(None)

    threading.Thread(target=drain, daemon=True).start()

    def await_line(prefixes: tuple[str, ...], seconds: float) -> str:
        deadline = time.monotonic() + seconds
        while (left := deadline - time.monotonic()) > 0:
            try:
                line = lines.get(timeout=left)
            except queue.Empty:
                break
            if line is None:
                break
            if line.startswith(prefixes):
                return line
            if line:
                console[:] = (console + [line])[-20:]
        return ""

    def unverified(reason: str) -> int:
        print(f"unverified: {reason}", file=sys.stderr)
        for entry in console:
            print(f"  console: {entry}", file=sys.stderr)
        return 2

    def web_process_ended() -> str | None:
        """The page exits once WebKitGTK reports its web process gone; None while it still runs."""
        if not page_exits(5):
            return None
        line = await_line(("terminated",), 5)
        return line or f"the page exited with status {page.returncode}"

    def page_exits(seconds: float) -> bool:
        deadline = time.monotonic() + seconds
        while time.monotonic() < deadline:
            if page.poll() is not None:
                return True
            time.sleep(min(0.1, max(0.0, deadline - time.monotonic())))
        return page.poll() is not None

    def application():
        desktop = Atspi.get_desktop(0)
        for i in range(desktop.get_child_count()):
            child = desktop.get_child_at_index(i)
            if child is not None and child.get_process_id() == page.pid:
                return child
        return None

    def collect(node, depth, out, path, unreadable):
        if node is None:
            unreadable.append(f"path={path}: missing accessibility node")
            return
        if depth > 120:
            unreadable.append(f"path={path}: accessibility tree depth exceeds 120")
            return
        try:
            if node.get_text_iface() is not None:
                out.append((path, node))
            child_count = node.get_child_count()
            for i in range(child_count):
                child = node.get_child_at_index(i)
                if child is None:
                    unreadable.append(f"path={path + (i,)}: missing child at index {i}")
                    continue
                collect(child, depth + 1, out, path + (i,), unreadable)
        except Exception as error:  # noqa: BLE001
            unreadable.append(f"path={path}: {error}")

    MAX_RESCANS = 2
    try:
        if not await_line(("loaded", "terminated"), 120).startswith("loaded"):
            return unverified("the page did not load")
        totals = {"objects": 0, "calls": 0, "stale": 0}
        reached = []
        for surface, _ in SURFACES:
            page.stdin.write(surface + "\n")
            page.stdin.flush()
            line = await_line(("ready", "terminated"), 300)
            if line.startswith("terminated"):
                print(f"failed: the web process ended reaching {surface}: {line}", file=sys.stderr)
                return 1
            state = json.loads(line.split(" ", 1)[1]) if line.startswith("ready") else {}
            if not state.get("ok"):
                return unverified(f"{surface}: {state.get('error') or 'the page did not answer'}")
            if "attention" in state:
                print(f"{surface}: attention overflow {json.dumps(state['attention'])}", flush=True)
            print(surface + ": DOM " + json.dumps(state.get("diagnostics")), flush=True)
            surface_completed = False
            for attempt in range(MAX_RESCANS + 1):
                app = application()
                if app is None:
                    return unverified("the page is not on the accessibility bus")
                objects: list[tuple[tuple[int, ...], object]] = []
                unreadable: list[str] = []
                collect(app, 0, objects, (), unreadable)
                if unreadable:
                    return unverified(f"{surface}: unreadable accessibility subtree ({unreadable[0]})")
                if not any(o.get_role() == Atspi.Role.LIST_ITEM for _, o in objects):
                    return unverified(f"{surface}: no list items reached the accessibility bus")
                rescan_needed = False
                for _path, node in objects:
                    # Read before the calls: a crash leaves nothing to ask.
                    label = describe(node)
                    inside = ancestry(node)
                    probe_state = {"call": "GetText", "label": label}
                    try:
                        totals["calls"] += probe_text_node(Atspi, node, label, probe_state)
                    except Exception as error:  # noqa: BLE001
                        ended = web_process_ended()
                        if ended is not None:
                            print(f"failed: {surface}: {probe_state['call']} on {probe_state['label']}: {error}", file=sys.stderr)
                            print(f"  inside: {inside}", file=sys.stderr)
                            print(f"  web process: {ended}", file=sys.stderr)
                            return 1
                        if attempt < MAX_RESCANS:
                            totals["stale"] += 1
                            rescan_needed = True
                            break
                        # On the last pass, confirm whether the same node still fails or went away / recovered.
                        retry_state = {"call": "GetText", "label": label}
                        try:
                            totals["calls"] += probe_text_node(Atspi, node, label, retry_state)
                            totals["stale"] += 1
                            rescan_needed = True
                            break
                        except Exception as retry_error:  # noqa: BLE001
                            ended = web_process_ended()
                            if ended is None:
                                refreshed_app = application()
                                if refreshed_app is None:
                                    return unverified(f"{surface}: the page left the accessibility bus")
                                refreshed_objects: list[tuple[tuple[int, ...], object]] = []
                                refreshed_unreadable: list[str] = []
                                collect(refreshed_app, 0, refreshed_objects, (), refreshed_unreadable)
                                if refreshed_unreadable:
                                    return unverified(f"{surface}: unreadable accessibility subtree ({refreshed_unreadable[0]})")
                                if not any(n is node for _, n in refreshed_objects):
                                    totals["stale"] += 1
                                    rescan_needed = True
                                    break
                            print(f"failed: {surface}: {retry_state['call']} on {retry_state['label']}: {retry_error}", file=sys.stderr)
                            print(f"  inside: {inside}", file=sys.stderr)
                            if ended is not None:
                                print(f"  web process: {ended}", file=sys.stderr)
                            return 1
                if not rescan_needed:
                    totals["objects"] += len(objects)
                    reached.append(f"{surface} {len(objects)}")
                    surface_completed = True
                    break
            if not surface_completed:
                return unverified(f"{surface}: accessibility tree kept changing during scan")
        if page.poll() is not None:
            print("failed: the page exited during the scan", file=sys.stderr)
            return 1
        print(f"ok: {totals['objects']} text objects ({', '.join(reached)}), {totals['calls']} attribute calls, "
              f"{totals['stale']} re-rendered during the scan")
        return 0
    finally:
        try:
            page.stdin.close()
        except BrokenPipeError:
            pass
        page.terminate()
        try:
            page.wait(timeout=10)
        except subprocess.TimeoutExpired:
            page.kill()


def main() -> int:
    if len(sys.argv) == 3 and sys.argv[1] == "--page":
        return run_page(sys.argv[2])
    if len(sys.argv) != 2:
        print(__doc__, file=sys.stderr)
        return 2
    return run_scan(sys.argv[1])


if __name__ == "__main__":
    sys.exit(main())
