"""Offer exactly one owned fixture file over GTK's native X11 drag protocol."""
import json
from pathlib import Path
import sys


def serve(path: Path):
    try:
        import gi
        gi.require_version("Gdk", "3.0")
        gi.require_version("Gtk", "3.0")
        from gi.repository import Gdk, GLib, Gtk
    except (ImportError, ValueError):
        print(json.dumps({"event": "unavailable", "reason": "gtk3-typelib"}), flush=True)
        return

    def report(**fields):
        print(json.dumps(fields), flush=True)

    window = Gtk.Window()
    window.set_title("Installed drag source")
    window.set_decorated(False)
    window.set_keep_above(True)
    window.move(32, 64)
    tile = Gtk.EventBox()
    tile.add(Gtk.Label(label=path.name))
    tile.set_size_request(180, 62)
    window.add(tile)
    tile.drag_source_set(Gdk.ModifierType.BUTTON1_MASK, [Gtk.TargetEntry.new("text/uri-list", 0, 0)],
                         Gdk.DragAction.COPY)

    def offer(_widget, _context, selection, _info, _time):
        if selection.set_uris([path.as_uri()]):
            report(event="offered", uri=path.as_uri())

    def ready():
        _, x, y = tile.get_window().get_origin()
        report(event="ready", x=x + tile.get_allocated_width() // 2, y=y + tile.get_allocated_height() // 2)
        return False

    tile.connect("drag-data-get", offer)
    window.show_all()
    GLib.idle_add(ready)
    Gtk.main()


if __name__ == "__main__":
    serve(Path(sys.argv[1]).resolve(strict=True))
