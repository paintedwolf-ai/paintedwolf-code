"""Serve graphical accessibility discovery or a deny-only chooser on the private test bus."""
import sys
from pathlib import Path
import json

DISCOVERY = """<node><interface name="org.a11y.Bus">
<method name="GetAddress"><arg type="s" direction="out"/></method></interface>
<interface name="org.a11y.Status">
<property name="IsEnabled" type="b" access="read"/>
<property name="ScreenReaderEnabled" type="b" access="read"/>
</interface></node>"""


CHOOSER = """<node><interface name="org.freedesktop.portal.FileChooser">
<method name="OpenFile"><arg type="s" direction="in"/><arg type="s" direction="in"/>
<arg type="a{sv}" direction="in"/><arg type="o" direction="out"/></method>
</interface></node>"""


def serve(bus_address, atspi_address, trace=None):
    from gi.repository import Gio, GLib
    flags = Gio.DBusConnectionFlags.AUTHENTICATION_CLIENT | Gio.DBusConnectionFlags.MESSAGE_BUS_CONNECTION
    connection = Gio.DBusConnection.new_for_address_sync(bus_address, flags, None, None)
    if trace:
        info = Gio.DBusNodeInfo.new_for_xml(CHOOSER)
        def refuse(_conn, sender, _path, _interface, method, parameters, invocation):
            from_args = parameters.unpack()
            receipt = {"method": method, "sender": sender, "directory": from_args[2].get("directory"),
                       "parent_window": from_args[0], "denial": "org.freedesktop.portal.Error.NotAllowed"}
            with Path(trace).open("a", encoding="utf-8") as stream:
                stream.write(json.dumps(receipt) + "\n")
            invocation.return_dbus_error(receipt["denial"], "The test desktop declined folder access.")
        connection.register_object("/org/freedesktop/portal/desktop", info.interfaces[0], refuse, None, None)
        Gio.bus_own_name_on_connection(connection, "org.freedesktop.portal.Desktop", Gio.BusNameOwnerFlags.NONE, None, None)
        GLib.MainLoop().run()
        return
    info = Gio.DBusNodeInfo.new_for_xml(DISCOVERY)
    def discover(_conn, _sender, _path, _interface, _method, _parameters, invocation):
        invocation.return_value(GLib.Variant("(s)", (atspi_address,)))
    def read_status(_conn, _sender, _path, _interface, name):
        return GLib.Variant("b", name == "IsEnabled")
    connection.register_object("/org/a11y/bus", info.interfaces[0], discover, None, None)
    connection.register_object("/org/a11y/bus", info.interfaces[1], None, read_status, None)
    Gio.bus_own_name_on_connection(connection, "org.a11y.Bus", Gio.BusNameOwnerFlags.NONE, None, None)
    GLib.MainLoop().run()


if __name__ == "__main__":
    serve(*sys.argv[1:])
