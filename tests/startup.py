import ctypes, json, os, shutil, subprocess, sys, time, urllib.request
from ctypes import wintypes
from pathlib import Path
user32, gdi32 = ctypes.WinDLL("user32"), ctypes.WinDLL("gdi32"); user32.GetDC.restype = ctypes.c_void_p
home, data = Path(os.environ["LOCALAPPDATA"], "Programs", "Ferry"), Path(os.environ["APPDATA"], "Ferry"); home.mkdir(parents=True, exist_ok=True); os.environ["FERRY_UPDATES"] = "http://127.0.0.1:9"
def find(): return user32.FindWindowW("FerryWindow", None)
def ask(path, body=None):
    key = json.loads((data / "config.json").read_text())["pcKey"]
    return urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:47801" + path, data=body, headers={"X-Ferry-Key": key}), timeout=5).read()
def drawn():
    w = find(); box = wintypes.RECT()
    if not w or not user32.GetWindowRect(wintypes.HWND(w), ctypes.byref(box)): return False
    dc = ctypes.c_void_p(user32.GetDC(None)); n = sum(gdi32.GetPixel(dc, x, y) & 0xffffff == 0xfbfcfc for x in range(box.left + 20, box.right - 20, 60) for y in range(box.top + 60, box.bottom - 20, 60)); user32.ReleaseDC(None, dc); return n > 40
def quit():
    try: ask("/do/quit", b"{}")
    except OSError: pass
    time.sleep(2.5)
for name in sys.argv[1:] * 2:
    shutil.copy(name, home / "Ferry.exe"); shown, done = [], []
    for run in range(7):
        began = time.perf_counter(); subprocess.Popen([str(home / "Ferry.exe")])
        while not find(): time.sleep(.002)
        a = time.perf_counter() - began
        while not drawn() and time.perf_counter() - began < 20: time.sleep(.005)
        b = time.perf_counter() - began; time.sleep(1)
        if run == 0:
            for s in ("startup", "rightMenu", "startMenu"): ask("/do/set", json.dumps({"id": s, "on": True}).encode())
        else: shown.append(a); done.append(b)
        quit()
    print(f"START {name}: window after {sorted(shown)[3]*1000:.0f} ms, page drawn after {sorted(done)[3]*1000:.0f} ms", [round(x * 1000) for x in done], flush=True)
