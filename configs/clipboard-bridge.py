#!/usr/bin/env python3
# Crystal-Core VPS Install Manager: мост текстового буфера обмена для xrdp.
#
# xrdp-chansrv (0.10.x) понимает только X-цели UTF8_STRING/STRING, а современные
# приложения (Electron/VS Code, GTK4, Chromium) просят MIME-цели
# text/plain;charset=utf-8 (а для картинок — image/png). Из-за этого вставка
# текста не работает в одну из сторон.
#
# Мост следит за CLIPBOARD: если текущий владелец не отдаёт одновременно
# UTF8_STRING и MIME-текст, мост забирает текст себе через GTK. GTK объявляет
# полный набор текстовых целей, поэтому текст видят и chansrv, и приложения.
# Файлы и изображения не трогаются: их по-прежнему обслуживает chansrv.
#
# Запускается автозапуском XFCE и установщиком в уже открытых RDP-сессиях.
import os

os.environ.setdefault("NO_AT_BRIDGE", "1")

import fcntl
import re
import sys
import tempfile
import time

try:
    import gi

    gi.require_version("Gtk", "3.0")
    gi.require_version("Gdk", "3.0")
    from gi.repository import Gdk, GLib, Gtk
except Exception as exc:  # pragma: no cover - зависит от системы
    print("vps-setup-clipboard: нужен GTK3/PyGObject: %s" % exc, file=sys.stderr)
    sys.exit(1)

POLL_MS = 500
REQUEST_TIMEOUT = 3.0
UTF8 = "UTF8_STRING"
MIME = "text/plain;charset=utf-8"

# Если во владении есть файлы или картинки, мост не вмешивается: их умеет
# передавать сам chansrv, а подмена на текст только сломала бы вставку.
SKIP_TARGETS = {
    "text/uri-list",
    "x-special/gnome-copied-files",
    "x-special/nautilus-clipboard",
    "image/bmp",
    "image/png",
    "image/jpeg",
    "image/gif",
    "image/tiff",
    "image/x-MS-bmp",
    "image/x-bmp",
    "PIXMAP",
}


def log(message):
    print("vps-setup-clipboard: " + message, file=sys.stderr, flush=True)


def is_xrdp_display(display):
    """True, если DISPLAY обслуживает X-сервер, запущенный xrdp.

    Мост нужен только в RDP-сессиях: в локальной сессии он бы заменял
    rich-text в буфере на простой текст. Если определить сервер не удалось
    (например, /proc скрыт), считаем, что сессия RDP, — лучше починить буфер,
    чем оставить его сломанным.
    """
    number = display.split(".")[0]
    if not number.startswith(":") or not number[1:].isdigit():
        return False
    where = re.compile(r"(?:^|\s)%s(?:\s|$)" % re.escape(number))
    xserver = re.compile(r"(?:^|/)X(?:org|vnc|vfb|wayland)(?:\s|$)")
    found = False
    for entry in os.listdir("/proc"):
        if not entry.isdigit():
            continue
        try:
            with open("/proc/%s/cmdline" % entry, "rb") as fh:
                cmdline = fh.read().replace(b"\0", b" ").decode("utf-8", "replace")
        except OSError:
            continue
        if not where.search(cmdline) or not xserver.search(cmdline):
            continue
        found = True
        if "xrdp" in cmdline.lower():
            return True
    return not found


def take_lock(display):
    """Один мост на пользователя и дисплей (автозапуск + установщик)."""
    safe = re.sub(r"[^A-Za-z0-9_.-]", "_", display)
    path = os.path.join(
        tempfile.gettempdir(), "vps-setup-clipboard-%d-%s.lock" % (os.getuid(), safe)
    )
    handle = open(path, "w")
    try:
        fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        handle.close()
        return None
    return handle


class Bridge:
    def __init__(self):
        self.clipboard = Gtk.Clipboard.get(Gdk.SELECTION_CLIPBOARD)
        self.pending = False
        self.seq = 0
        self.deadline = 0.0
        self.previous = ""

    def finish(self):
        self.pending = False

    def poll(self):
        if self.pending:
            if time.monotonic() < self.deadline:
                return True
            # Владелец не ответил: не блокируем буфер, попробуем в следующий раз.
            self.pending = False
        self.seq += 1
        self.pending = True
        self.deadline = time.monotonic() + REQUEST_TIMEOUT
        self.clipboard.request_targets(self.on_targets, self.seq)
        return True

    def on_targets(self, clipboard, targets, _n_targets, seq):
        if seq != self.seq:
            return
        names = {atom.name() for atom in (targets or []) if atom.name()}
        self.previous = ", ".join(sorted(names))
        if names & SKIP_TARGETS:
            self.finish()
            return
        if UTF8 in names and MIME in names:
            self.finish()
            return
        clipboard.request_text(self.on_text, seq)

    def on_text(self, clipboard, text, seq):
        if seq != self.seq:
            return
        try:
            if not text:
                return
            clipboard.set_text(text, -1)
            log("текст переопубликован (было: %s)" % (self.previous or "без TARGETS"))
        except Exception as exc:  # не роняем мост из-за одного неудачного буфера
            log("ошибка: %s" % exc)
        finally:
            self.finish()


def main(argv):
    force = "--force" in argv[1:] or os.environ.get("VPS_SETUP_CLIPBOARD_FORCE") == "1"
    display = os.environ.get("DISPLAY", "")
    if not display:
        return 0
    if not force and not is_xrdp_display(display):
        return 0
    try:
        Gtk.init([])
    except Exception as exc:
        log("не удалось открыть дисплей %s: %s" % (display, exc))
        return 1
    display_obj = Gdk.Display.get_default()
    if display_obj is not None:
        # Завершаемся вместе с X-сессией, чтобы не держать блокировку после logout.
        display_obj.connect("closed", lambda _d: Gtk.main_quit())
    lock = take_lock(display)
    if lock is None:
        return 0
    bridge = Bridge()
    GLib.timeout_add(POLL_MS, bridge.poll)
    Gtk.main()
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
