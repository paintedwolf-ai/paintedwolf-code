"""Static compositor, keymap, virtual-keyboard, and peer-window templates for pure-Wayland cases."""
from __future__ import annotations

_SWAY_CONFIG = """\
xwayland disable
output HEADLESS-1 mode 1280x800@60Hz scale 1 pos 0 0
input * xkb_layout "de"
default_border normal 2
"""

_US_XKB_INPUT = """\
xkb_keymap {
  xkb_keycodes  { include "evdev+aliases(qwerty)" };
  xkb_types     { include "complete" };
  xkb_compat    { include "complete" };
  xkb_symbols   { include "pc+us+inet(evdev)" };
};
"""

_VK_PROTOCOL_XML = """\
<?xml version="1.0" encoding="UTF-8"?>
<protocol name="virtual_keyboard_unstable_v1">
  <interface name="zwp_virtual_keyboard_v1" version="1">
    <request name="keymap">
      <arg name="format" type="uint"/>
      <arg name="fd" type="fd"/>
      <arg name="size" type="uint"/>
    </request>
    <request name="key">
      <arg name="time" type="uint"/>
      <arg name="key" type="uint"/>
      <arg name="state" type="uint"/>
    </request>
    <request name="modifiers">
      <arg name="mods_depressed" type="uint"/>
      <arg name="mods_latched" type="uint"/>
      <arg name="mods_locked" type="uint"/>
      <arg name="group" type="uint"/>
    </request>
    <request name="destroy" type="destructor"/>
  </interface>
  <interface name="zwp_virtual_keyboard_manager_v1" version="1">
    <request name="create_virtual_keyboard">
      <arg name="seat" type="object" interface="wl_seat"/>
      <arg name="id" type="new_id" interface="zwp_virtual_keyboard_v1"/>
    </request>
  </interface>
</protocol>
"""

_VK_COMBO_C = """\
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>
#include <wayland-client.h>
#include "vk-client.h"

static struct wl_seat *seat = NULL;
static struct zwp_virtual_keyboard_manager_v1 *vk_mgr = NULL;

static void reg_global(void *data, struct wl_registry *reg, uint32_t name, const char *iface, uint32_t ver) {
    (void)data; (void)ver;
    if (strcmp(iface, wl_seat_interface.name) == 0) {
        seat = wl_registry_bind(reg, name, &wl_seat_interface, 1);
    } else if (strcmp(iface, zwp_virtual_keyboard_manager_v1_interface.name) == 0) {
        vk_mgr = wl_registry_bind(reg, name, &zwp_virtual_keyboard_manager_v1_interface, 1);
    }
}
static void reg_remove(void *data, struct wl_registry *reg, uint32_t name) { (void)data; (void)reg; (void)name; }
static const struct wl_registry_listener reg_listener = { reg_global, reg_remove };

static void send_key(struct wl_display *d, struct zwp_virtual_keyboard_v1 *vk, uint32_t code, uint32_t state) {
    zwp_virtual_keyboard_v1_key(vk, 100, code, state);
    wl_display_flush(d);
    usleep(30000);
}

int main(int argc, char **argv) {
    if (argc < 3) return 2;
    int kfd = open(argv[1], O_RDONLY);
    if (kfd < 0) return 1;
    struct stat st;
    if (fstat(kfd, &st) < 0) { close(kfd); return 1; }
    size_t sz = (size_t)st.st_size + 1;
    char *buf = calloc(1, sz);
    if (!buf || read(kfd, buf, (size_t)st.st_size) != st.st_size) { close(kfd); free(buf); return 1; }
    close(kfd);
    int mfd = memfd_create("xkb", MFD_CLOEXEC);
    if (mfd < 0 || write(mfd, buf, sz) != (ssize_t)sz) { free(buf); return 1; }
    lseek(mfd, 0, SEEK_SET);
    free(buf);
    struct wl_display *d = wl_display_connect(NULL);
    if (!d) return 1;
    struct wl_registry *reg = wl_display_get_registry(d);
    wl_registry_add_listener(reg, &reg_listener, NULL);
    wl_display_roundtrip(d);
    if (!seat || !vk_mgr) return 1;
    struct zwp_virtual_keyboard_v1 *vk = zwp_virtual_keyboard_manager_v1_create_virtual_keyboard(vk_mgr, seat);
    zwp_virtual_keyboard_v1_keymap(vk, WL_KEYBOARD_KEYMAP_FORMAT_XKB_V1, mfd, (uint32_t)sz);
    wl_display_roundtrip(d);
    close(mfd);
    usleep(150000);
    for (int i = 2; i < argc; i++) {
        const char *cmd = argv[i];
        uint32_t code = 0;
        int ctrl = 0;
        if (strcmp(cmd, "ctrl+v") == 0) { ctrl = 1; code = 47; }
        else if (strcmp(cmd, "ctrl+c") == 0) { ctrl = 1; code = 46; }
        else if (strcmp(cmd, "ctrl+a") == 0) { ctrl = 1; code = 30; }
        else if (strcmp(cmd, "backspace") == 0) { ctrl = 0; code = 14; }
        else continue;
        if (ctrl) {
            send_key(d, vk, 29, 1);
            zwp_virtual_keyboard_v1_modifiers(vk, 4, 0, 0, 0); wl_display_flush(d); usleep(30000);
        }
        send_key(d, vk, code, 1);
        send_key(d, vk, code, 0);
        if (ctrl) {
            zwp_virtual_keyboard_v1_modifiers(vk, 0, 0, 0, 0); wl_display_flush(d); usleep(30000);
            send_key(d, vk, 29, 0);
        }
        usleep(120000);
    }
    usleep(300000);
    zwp_virtual_keyboard_v1_destroy(vk);
    wl_display_roundtrip(d);
    wl_display_disconnect(d);
    return 0;
}
"""

_PEER_WINDOW_PY = """\
import gi
gi.require_version("Gtk", "3.0")
from gi.repository import Gtk
w = Gtk.Window(title="pw-wayland-tiling-peer")
w.set_default_size(400, 400)
w.show_all()
Gtk.main()
"""


