import json, os, re, subprocess, sys, time, urllib.request, tkinter, ctypes
from pathlib import Path
from ctypes import wintypes
ctypes.windll.shcore.SetProcessDpiAwareness(2)
data = Path(os.environ["APPDATA"], "Ferry"); os.environ["FERRY_UPDATES"] = "http://127.0.0.1:9"
app = subprocess.Popen(["Ferry.exe", "--quiet"]); time.sleep(3)
def ask(path, body=None):
    key = json.loads((data / "config.json").read_text())["pcKey"]
    return urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:47801" + path, data=json.dumps(body).encode() if body is not None else None, headers={"X-Ferry-Key": key}), timeout=10).read()
def screens(): return json.loads(ask("/state"))["displays"]
print("SCREENS at first", screens(), flush=True)
for n in range(2):
    print(subprocess.run(["usbmmidd_v2\\deviceinstaller64.exe", "enableidd", "1"], cwd=".", capture_output=True, text=True).stdout[-200:]); time.sleep(4)
subprocess.run(["DisplaySwitch.exe", "/extend"]); time.sleep(5)
found = screens(); print("SCREENS now", json.dumps(found), flush=True)
ask("/do/identify", {}); time.sleep(1); user32 = ctypes.windll.user32; w = None; seen = []
while w := user32.FindWindowExW(None, w, "FerryNumber", None):
    box = wintypes.RECT(); text = ctypes.create_unicode_buffer(8); user32.GetWindowRect(w, ctypes.byref(box)); user32.GetWindowTextW(w, text, 8); seen.append((text.value, box.left, box.top, box.right, box.bottom))
print("SCREENS numbers shown", sorted(seen), flush=True); time.sleep(3); print("SCREENS numbers left", user32.FindWindowW("FerryNumber", None))
root = tkinter.Tk(); root.withdraw(); colors = ["red", "lime", "blue", "yellow"]
for d, c in zip(found, colors):
    top = tkinter.Toplevel(root, bg=c); top.overrideredirect(True); top.geometry(f"{d['w']}x{d['h']}+{d['x']}+{d['y']}"); top.attributes("-topmost", True)
for _ in range(20): root.update(); time.sleep(.05)
go = subprocess.Popen(["go", "test", "-count=1", "-run", "TestScreens", "-v", "."], cwd="airplay/internal/airplay", env=os.environ | {"SCREENS": ",".join(d["id"] for d in found), "CGO_ENABLED": "1"}, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
while go.poll() is None: root.update(); time.sleep(.02)
print("\n".join("SCREENS " + l for l in go.stdout.read().splitlines()))
for name in ("card", "cpu"):
    raw = subprocess.run(["ffmpeg", "-v", "error", "-i", f"airplay/internal/airplay/{name}.h264", "-vf", "crop=iw/4:ih/4,scale=1:1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-"], capture_output=True); b = raw.stdout; runs = []
    for i in range(0, len(b), 3):
        c = "".join(l if v > 150 else "-" for l, v in zip("RGB", b[i:i + 3]))
        if runs and runs[-1][0] == c: runs[-1][1] += 1
        else: runs.append([c, 1])
    print("SCREENS", name, "colors in order:", runs, raw.stderr.decode()[-200:])
for d in found: ask("/do/tvscreen", {"Value": d["id"]})
print("SCREENS chosen", json.loads(ask("/state"))["settings"]["tvScreen"]); ask("/do/quit", {})
