import ctypes, json, os, shutil, subprocess, time, urllib.request
from ctypes import wintypes
from pathlib import Path
user32, gdi32 = ctypes.WinDLL("user32"), ctypes.WinDLL("gdi32"); user32.GetDC.restype = ctypes.c_void_p
home, data = Path(os.environ["LOCALAPPDATA"], "Programs", "Ferry"), Path(os.environ["APPDATA"], "Ferry"); home.mkdir(parents=True, exist_ok=True); os.environ["FERRY_UPDATES"] = "http://127.0.0.1:9"
def find(): return user32.FindWindowW("FerryWindow", None)
def drawn():
    w = find(); box = wintypes.RECT()
    if not w or not user32.GetWindowRect(wintypes.HWND(w), ctypes.byref(box)): return False
    dc = ctypes.c_void_p(user32.GetDC(None)); n = sum(gdi32.GetPixel(dc, x, y) & 0xffffff == 0xfbfcfc for x in range(box.left + 20, box.right - 20, 60) for y in range(box.top + 60, box.bottom - 20, 60)); user32.ReleaseDC(None, dc); return n > 40
def quit():
    key = json.loads((data / "config.json").read_text())["pcKey"]
    try: urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:47801/do/quit", data=b"{}", headers={"X-Ferry-Key": key}), timeout=5).read()
    except OSError: pass
    time.sleep(2.5)
shutil.copy("Ferry.exe", home / "Ferry.exe")
quiet = "--disable-background-networking --disable-component-update --disable-sync --no-first-run --disable-default-apps"
for args in ["", "--no-proxy-server", quiet, "--disable-gpu", "--disable-features=msSmartScreenProtection,Translate,OptimizationHints,msWebOOUI,msPdfOOUI,RendererCodeIntegrity", "--no-proxy-server " + quiet + " --disable-gpu", "--in-process-gpu", "--no-sandbox"]:
    os.environ["WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS"] = args; times = []
    for run in range(4):
        began = time.perf_counter(); p = subprocess.Popen([str(home / "Ferry.exe")], stderr=open("stages.txt", "w"))
        while not drawn() and time.perf_counter() - began < 20: time.sleep(.005)
        times.append(round((time.perf_counter() - began) * 1000)); time.sleep(.7); quit()
    print("START", times, args[:70], "|", open("stages.txt").read()[:330], flush=True)
