"""The finished Ferry.exe opened from the Downloads folder, as a person would, then used, updated and uninstalled.
Run on GitHub (build.yml), which also builds newer.exe and newest.exe to update to."""
import ctypes, functools, hashlib, http.server, json, os, shutil, subprocess, sys, threading, time, urllib.error, urllib.request, winreg
from ctypes import wintypes
from pathlib import Path

BUILD = int(sys.argv[1])
downloads, data, roaming = Path.home() / "Downloads", Path(os.environ["APPDATA"], "Ferry"), Path(os.environ["APPDATA"])
there = Path(os.environ["LOCALAPPDATA"], "Programs", "Ferry", "Ferry.exe")
links = [roaming / "Microsoft/Windows/Start Menu/Programs/Ferry.lnk", Path.home() / "Desktop/Ferry.lnk"]
LISTED = r"Software\Microsoft\Windows\CurrentVersion\Uninstall\Ferry"
web = Path("web-test"); web.mkdir(exist_ok=True); downloads.mkdir(exist_ok=True)

class Quiet(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *a): pass
server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(Quiet, directory=str(web)))
threading.Thread(target=server.serve_forever, daemon=True).start()
os.environ["FERRY_UPDATES"] = f"http://127.0.0.1:{server.server_port}"

def publish(build, file, digest=None):
    exe = Path(file).read_bytes(); (web / "Ferry.exe").write_bytes(exe)
    (web / "update.json").write_text(json.dumps({"build": build, "windows": {"name": "Ferry.exe", "size": len(exe), "sha256": digest or hashlib.sha256(exe).hexdigest()}}))
def ask(path, body=None, port=47801, form=False):
    key = json.loads((data / "config.json").read_text("utf-8"))["pcKey"]
    request = urllib.request.Request(f"http://127.0.0.1:{port}{path}", data=body if isinstance(body, (bytes, type(None))) else json.dumps(body).encode(),
                                     headers={"X-Ferry-Key": key} | ({"Content-Type": "application/x-www-form-urlencoded"} if form else {}))
    with urllib.request.urlopen(request, timeout=60) as reply: return reply.read().decode()
def refused(path, body):
    try: ask(path, body); return ""
    except urllib.error.HTTPError as error: return error.read().decode()
def state(): return json.loads(ask("/state"))
def build():
    try: return state()["build"]
    except OSError: return None
def until(what, why, seconds=60):
    end = time.time() + seconds
    while time.time() < end:
        try:
            if what(): return
        except (OSError, ValueError, KeyError): pass
        time.sleep(0.3)
    log = data / "ferry.log"
    raise SystemExit(f"FAILED: {why}\n{log.read_text('utf-8') if log.exists() else ''}")
def listed(name):
    try:
        with winreg.OpenKey(winreg.HKEY_CURRENT_USER, LISTED) as key: return winreg.QueryValueEx(key, name)[0]
    except FileNotFoundError: return None
def run_key():
    return subprocess.run(["reg", "query", r"HKCU\Software\Microsoft\Windows\CurrentVersion\Run"], capture_output=True, text=True).stdout
user32, gdi32, kernel32 = (ctypes.WinDLL(n) for n in ("user32", "gdi32", "kernel32"))
user32.GetDC.restype = kernel32.OpenProcess.restype = ctypes.c_void_p
def windows():
    """Ferry's windows on the screen, with the program that each belongs to."""
    found = []
    @ctypes.WINFUNCTYPE(wintypes.BOOL, wintypes.HWND, wintypes.LPARAM)
    def each(wnd, _):
        name = ctypes.create_unicode_buffer(64); user32.GetClassNameW(wintypes.HWND(wnd), name, 64)
        if name.value == "FerryWindow" and user32.IsWindowVisible(wintypes.HWND(wnd)):
            pid, path, size = wintypes.DWORD(), ctypes.create_unicode_buffer(1024), wintypes.DWORD(1024)
            user32.GetWindowThreadProcessId(wintypes.HWND(wnd), ctypes.byref(pid))
            process = ctypes.c_void_p(kernel32.OpenProcess(0x1000, False, pid)); kernel32.QueryFullProcessImageNameW(process, 0, path, ctypes.byref(size)); kernel32.CloseHandle(process)
            found.append((wnd, path.value))
        return True
    user32.EnumWindows(each, 0)
    return found
def colors():
    """What the window looks like: the color at each place of a grid over it."""
    box = wintypes.RECT(); user32.GetWindowRect(wintypes.HWND(windows()[0][0]), ctypes.byref(box)); screen = ctypes.c_void_p(user32.GetDC(None))
    return [[gdi32.GetPixel(screen, x, y) & 0xffffff for x in range(box.left + 10, box.right - 10, 11)] for y in range(box.top + 6, box.bottom - 6, 20)]
def drawn(): return sum(c == 0xfbfcfc for row in colors() for c in row) > 200   # the page's own background
def edge(): return "--app=http://127.0.0.1" in subprocess.run(["powershell", "-NoProfile", "-Command", "(Get-CimInstance Win32_Process).CommandLine"], capture_output=True, text=True).stdout
def target(link):
    return subprocess.run(["powershell", "-NoProfile", "-Command", "(New-Object -ComObject WScript.Shell).CreateShortcut($env:L).TargetPath"], env=os.environ | {"L": str(link)}, capture_output=True, text=True).stdout.strip()

publish(BUILD, "Ferry.exe")
got = Path(shutil.copy2("Ferry.exe", downloads / "Ferry (1).exe")); subprocess.Popen([str(got)])
until(lambda: there.exists() and build() == BUILD, "it didn't open from the programs folder")
until(lambda: not got.exists(), "the download is still there")
until(lambda: all(l.exists() for l in links), "a shortcut is missing")
assert all(Path(target(l)) == there for l in links), [target(l) for l in links]
assert listed("DisplayName") == "Ferry" and listed("DisplayVersion").endswith(f".{BUILD}"), listed("DisplayVersion")
print("OK  moved in from Downloads")

until(lambda: len(windows()) == 1 and Path(windows()[0][1]) == there, "it has no window of its own")
until(drawn, "its window stays empty"); assert not edge(), "it opened Edge as well"
for row in colors(): print("   ", "".join(" " if c == 0xfbfcfc else "#" if c == 0xf1f2f1 else "+" for c in row))
subprocess.run([str(there)], timeout=30); time.sleep(2); assert len(windows()) == 1, "it opened a second window"
user32.PostMessageW(wintypes.HWND(windows()[0][0]), 0x10, 0, 0); until(lambda: not windows(), "its window didn't close")
time.sleep(2); assert build() == BUILD, "it quit with its window"
subprocess.run([str(there)], timeout=30); until(lambda: windows() and drawn(), "its window didn't open again")
print("OK  has its own window")

first = there.stat().st_ino; got = Path(shutil.copy2("Ferry.exe", downloads / "Ferry.exe")); again = subprocess.run([str(got)], timeout=60)
assert again.returncode == 0 and there.stat().st_ino == first and build() == BUILD, "opening the download again changed something"
got.unlink()
for name in ("startup", "rightMenu"): ask("/do/set", {"id": name, "on": True})
assert str(there) in run_key(), run_key()
page = "/p/" + json.loads((data / "config.json").read_text("utf-8"))["token"] + "/"
ask(page + "clip", b"text=caf%C3%A9", 47800, True); assert ask(page + "clip", None, 47800) == "café"
ask(page + "upload?name=from-phone.txt", b"hello", 47800); received = downloads / "from-phone.txt"; assert received.read_text() == "hello"
subprocess.run([str(there), "--send", str(Path("go.mod").resolve())], timeout=30, check=True); assert state()["out"][0]["name"] == "go.mod"
print("OK  sends, receives, shares the clipboard, and starts with Windows")

def phone_window():
    """The size of the window with the phone's screen, and its colors above, below and in the middle."""
    others = [w for w, _ in windows() if w != main]
    if not others: return None
    box, corner = wintypes.RECT(), wintypes.POINT(0, 0); user32.GetClientRect(wintypes.HWND(others[0]), ctypes.byref(box)); user32.ClientToScreen(wintypes.HWND(others[0]), ctypes.byref(corner))
    screen = ctypes.c_void_p(user32.GetDC(None)); at = lambda x, y: gdi32.GetPixel(screen, corner.x + int(box.right * x), corner.y + int(box.bottom * y)) & 0xffffff
    return box.right / box.bottom, at(.25, .2), at(.25, .8), at(.5, .5)
def right(size, colors): return lambda: (p := phone_window()) and abs(p[0] - size) < .03 and [(c & 255 > 200, c >> 8 & 255 > 200, c >> 16 > 200) for c in p[1:]] == colors
main = windows()[0][0]; flag = [(True, False, False), (False, False, True), (True, True, True)]
phone = subprocess.Popen([str(Path("phone.exe").resolve()), "-test.run", "TestPhone", "-test.v"], cwd="airplay/internal/airplay", env=os.environ | {"PHONE": "find", "SECONDS": "25"}, stdout=open("phone.log", "w"), stderr=subprocess.STDOUT)
try:
    until(lambda: state()["screen"] == "Test iPhone", "the phone couldn't connect", 40)
    until(right(498 / 1080, flag), "its picture is wrong", 20); until(right(1920 / 886, flag), "it didn't turn with the phone", 20); print("    ", phone_window())
    until(lambda: not state()["screen"] and len(windows()) == 1, "its window didn't close", 60)
except SystemExit: print(phone_window(), open("phone.log").read(), (data / "ferry.log").read_text("utf-8")); raise
assert phone.wait(20) == 0, open("phone.log").read()
print("OK  shows an iPhone's screen")

def tv_status(): return state()["tv"]["now"]["status"]
def extra(): return [d for d in state()["displays"] if d["extra"]]
def driver(): return "USB Mobile Monitor" in subprocess.run(["pnputil", "/enum-devices", "/class", "Display"], capture_output=True, text=True).stdout
def show(): ask("/do/tvstart", {"value": "127.0.0.1"}); until(lambda: tv_status() == "on", "the TV couldn't be reached", 40)
def grows(what):
    size = received_h264.stat().st_size; until(lambda: received_h264.stat().st_size > size + 2000, what, 15)
engine = Path("airplay/internal/airplay").resolve(); received_h264 = engine / "tv.h264"
tv = subprocess.Popen([str(Path("phone.exe").resolve()), "-test.run", "TestTV$"], cwd=engine, env=os.environ | {"TV": "127.0.0.1:7000"}, stdout=open("tv.log", "w"), stderr=subprocess.STDOUT); time.sleep(1)
try:
    show(); grows("no picture reaches the TV")
    subprocess.run([str(there), "--add-screen-driver"], timeout=120, check=True); until(lambda: state()["extraDriver"] and not extra(), "the display driver isn't ready")
    ask("/do/tvextend", {"on": True}); until(lambda: [(d["w"], d["h"]) for d in extra()] == [(1920, 1080)], "the TV has no screen of its own", 20); grows("its own screen doesn't reach the TV"); print("    ", state()["displays"])
    ask("/do/tvextend", {"on": False}); until(lambda: not extra(), "its screen stays when it isn't used"); grows("the TV doesn't go back to this screen"); assert tv_status() == "on"
    ask("/do/tvvolume", {"value": "50"}); until(lambda: "volume: -15.0" in open("tv.log").read(), "the TV's volume doesn't change"); assert state()["tv"]["now"]["volume"] == 50
    ask("/do/tvextend", {"on": True}); until(extra, "its screen doesn't come back"); ask("/do/tvstop", {}); until(lambda: not extra(), "its screen stays after stopping")
    show(); until(extra, "its screen isn't there from the start")
    subprocess.run(["powershell", "-NoProfile", "-Command", "Get-CimInstance Win32_Process | Where-Object CommandLine -like '*--airplay*' | Where-Object Name -eq 'Ferry.exe' | ForEach-Object { Stop-Process -Force $_.ProcessId }"])
    ask("/do/tvextend", {"on": False}); until(lambda: not extra(), "its screen stays after a crash"); ask("/do/tvstop", {})
except BaseException: print(open("tv.log").read()[-3000:], (data / "airplay.log").read_text("utf-8")); raise
print((data / "airplay.log").read_text("utf-8")[-600:]); tv.kill(); print("OK  shows this PC on a TV, and gives it a screen of its own")

ask("/do/look", {}); assert not state()["update"], "it wants to update to itself"
publish(1000001, "newer.exe", "0" * 64); assert refused("/do/look", {}) and not state()["update"], "a damaged update got in"
publish(1000001, "newer.exe"); ask("/do/look", {}); assert state()["update"] == "ready", state()["update"]
assert "waiting for your iPhone" in refused("/do/update", {}), "it would have lost a waiting file"
ask("/do/remove", {"id": state()["out"][0]["id"]}); ask("/do/update", {})
until(lambda: build() == 1000001, "it didn't come back as the new version"); until(lambda: windows() and drawn(), "its window didn't come back")
until(lambda: listed("DisplayVersion").endswith(".1000001") and not there.with_name("Ferry.old.exe").exists(), "the old version is still around")
print("OK  updated itself when asked, and came back")

publish(1000002, "newest.exe"); ask("/do/look", {}); ask("/do/quit", {})
until(lambda: build() is None, "it didn't quit"); time.sleep(2); subprocess.Popen([str(there), "--quiet"])
until(lambda: build() == 1000002, "the update didn't go in when it closed")
got = Path(shutil.copy2("Ferry.exe", downloads / "Ferry.exe")); subprocess.run([str(got)], timeout=60); assert build() == 1000002, "an old download replaced a newer Ferry"
got.unlink()
print("OK  updated itself when it closed")

subprocess.run([str(there), "--uninstall"], timeout=90, check=True)
until(lambda: build() is None if (data / "config.json").exists() else not there.parent.exists(), "the program is still there")
assert not data.exists() and not Path(os.environ["LOCALAPPDATA"], "Ferry").exists() and not any(l.exists() for l in links) and listed("DisplayName") is None and "Ferry" not in run_key(), "something was left behind"
assert received.exists(), "it removed a file from the phone"
assert not driver(), "the display driver is still there"
print("OK  uninstalled, and kept what came from the phone"); sys.stdout.flush(); os._exit(0)
