"""Expose only AT-SPI bus discovery inside a disposable session."""
import sys
from gi.repository import Gio, GLib

DISCOVERY = """<node><interface name="org.a11y.Bus">
<method name="GetAddress"><arg type="s" direction="out"/></method></interface>
<interface name="org.a11y.Status">
<property name="IsEnabled" type="b" access="read"/>
<property name="ScreenReaderEnabled" type="b" access="read"/>
</interface></node>"""


def serve(bus_address, atspi_address):
    flags = Gio.DBusConnectionFlags.AUTHENTICATION_CLIENT | Gio.DBusConnectionFlags.MESSAGE_BUS_CONNECTION
    connection = Gio.DBusConnection.new_for_address_sync(bus_address, flags, None, None)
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
