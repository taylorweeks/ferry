// Ferry's own window. The page in it is drawn by WebView2, the part of Edge
// that Windows lends to other programs.
#define _WIN32_WINNT 0x0A00
#include <windows.h>
#include <dwmapi.h>

// call uses one of an object's functions, by its place in Microsoft's tables.
// None here takes more than two values, and x64 ignores the ones it doesn't.
static HRESULT call(void *object, int place, const void *a, const void *b) {
    typedef HRESULT (STDMETHODCALLTYPE *Function)(void *, const void *, const void *);
    return (*(Function **)object)[place](object, a, b);
}

enum {
    ADD_REF = 1, RELEASE = 2,
    ENVIRONMENT_CREATE_CONTROLLER = 3,
    CONTROLLER_PUT_BOUNDS = 6, CONTROLLER_MOVE_FOCUS = 12, CONTROLLER_MOVED = 23, CONTROLLER_CLOSE = 24, CONTROLLER_GET_VIEW = 25,
    VIEW_GET_SETTINGS = 3, VIEW_NAVIGATE = 5,
    SETTINGS_PUT_STATUS_BAR = 10, SETTINGS_PUT_DEV_TOOLS = 12,
};

typedef struct Window Window;

// Handler is called by WebView2 when something it was asked for is ready.
typedef struct {
    const void *const *table;
    const IID *id;
    HRESULT (*done)(Window *w, void *result);
    Window *window;
} Handler;

struct Window {
    HWND wnd;
    const wchar_t *url;
    void *controller;
    HRESULT status;
    BOOL black; // around a phone's screen
    COLORREF color;
    Handler environment, control;
};

static const IID environment_done = { 0x4e8a3389, 0xc9d8, 0x4bd2, { 0xb6, 0xb5, 0x12, 0x4f, 0xee, 0x6c, 0xc1, 0x4d } };
static const IID controller_done = { 0x6c4819f3, 0xc9b7, 0x4260, { 0x81, 0x27, 0xc9, 0xf5, 0xbd, 0xe7, 0xf6, 0x8c } };

static HRESULT STDMETHODCALLTYPE handler_query(Handler *h, REFIID id, void **out) {
    BOOL known = IsEqualIID(id, &IID_IUnknown) || IsEqualIID(id, h->id);
    *out = known ? h : NULL;
    return known ? S_OK : E_NOINTERFACE;
}

static ULONG STDMETHODCALLTYPE handler_count(Handler *h) { return 1; } // it lives as long as the window

static HRESULT STDMETHODCALLTYPE handler_invoke(Handler *h, HRESULT status, void *result) {
    if (SUCCEEDED(status) && result) status = h->done(h->window, result);
    if (FAILED(status)) {
        h->window->status = status;
        DestroyWindow(h->window->wnd);
    }
    return S_OK;
}

static const void *const handler_table[] = { handler_query, handler_count, handler_count, handler_invoke };

static void fill(Window *w) {
    RECT all;
    GetClientRect(w->wnd, &all);
    if (w->controller) call(w->controller, CONTROLLER_PUT_BOUNDS, &all, NULL); // x64 passes a RECT by its address
}

// dress gives the title bar the color of the page below it (--base in pc.html).
// Windows 10 only knows light and dark.
static void dress(Window *w) {
    DWORD light = 1, size = sizeof(light);
    RegGetValueW(HKEY_CURRENT_USER, L"Software\\Microsoft\\Windows\\CurrentVersion\\Themes\\Personalize", L"AppsUseLightTheme",
        RRF_RT_REG_DWORD, NULL, &light, &size);
    BOOL dark = w->black || !light;
    w->color = w->black ? RGB(0, 0, 0) : dark ? RGB(0x13, 0x15, 0x16) : RGB(0xf1, 0xf2, 0xf1);
    DwmSetWindowAttribute(w->wnd, 20, &dark, sizeof(dark)); // DWMWA_USE_IMMERSIVE_DARK_MODE
    DwmSetWindowAttribute(w->wnd, 35, &w->color, sizeof(w->color)); // DWMWA_CAPTION_COLOR
}

static HRESULT on_controller(Window *w, void *controller) {
    void *view = NULL, *settings = NULL;
    call(controller, ADD_REF, NULL, NULL);
    w->controller = controller;
    HRESULT hr = call(controller, CONTROLLER_GET_VIEW, &view, NULL);
    if (FAILED(hr)) return hr;
    if (SUCCEEDED(call(view, VIEW_GET_SETTINGS, &settings, NULL))) {
        call(settings, SETTINGS_PUT_STATUS_BAR, NULL, NULL);
        call(settings, SETTINGS_PUT_DEV_TOOLS, NULL, NULL);
        call(settings, RELEASE, NULL, NULL);
    }
    fill(w);
    hr = call(view, VIEW_NAVIGATE, w->url, NULL);
    call(view, RELEASE, NULL, NULL);
    call(controller, CONTROLLER_MOVE_FOCUS, NULL, NULL);
    return hr;
}

static HRESULT on_environment(Window *w, void *environment) {
    return call(environment, ENVIRONMENT_CREATE_CONTROLLER, w->wnd, &w->control);
}

static LRESULT CALLBACK on_message(HWND wnd, UINT msg, WPARAM wp, LPARAM lp) {
    Window *w = (Window *)GetWindowLongPtrW(wnd, GWLP_USERDATA);
    if (!w) return DefWindowProcW(wnd, msg, wp, lp);
    switch (msg) {
    case WM_SIZE:
        fill(w);
        return 0;
    case WM_MOVE:
        if (w->controller) call(w->controller, CONTROLLER_MOVED, NULL, NULL);
        return 0;
    case WM_SETFOCUS:
        if (w->controller) call(w->controller, CONTROLLER_MOVE_FOCUS, NULL, NULL);
        return 0;
    case WM_ERASEBKGND: {
        RECT all;
        HBRUSH brush = CreateSolidBrush(w->color);
        GetClientRect(wnd, &all);
        FillRect((HDC)wp, &all, brush);
        DeleteObject(brush);
        return 1;
    }
    case WM_SETTINGCHANGE:
        if (lp && !lstrcmpW((const wchar_t *)lp, L"ImmersiveColorSet")) dress(w);
        break;
    case WM_GETMINMAXINFO:
        ((MINMAXINFO *)lp)->ptMinTrackSize = (POINT){ 240, 240 };
        return 0;
    case WM_DPICHANGED: {
        RECT *r = (RECT *)lp;
        SetWindowPos(wnd, NULL, r->left, r->top, r->right - r->left, r->bottom - r->top, SWP_NOZORDER | SWP_NOACTIVATE);
        return 0;
    }
    case WM_DESTROY:
        if (w->controller) {
            call(w->controller, CONTROLLER_CLOSE, NULL, NULL);
            call(w->controller, RELEASE, NULL, NULL);
            w->controller = NULL;
        }
        PostQuitMessage(0);
        return 0;
    }
    return DefWindowProcW(wnd, msg, wp, lp);
}

// ferry_window shows url until the window is closed. opened hears its handle.
// The thread must be its own. A failure means that nothing could be shown.
HRESULT ferry_window(const wchar_t *loader, const wchar_t *data, const wchar_t *url, const wchar_t *title, int width, int height,
        BOOL black, HWND *opened) {
    HRESULT hr = CoInitializeEx(NULL, COINIT_APARTMENTTHREADED);
    if (FAILED(hr)) return hr;
    typedef HRESULT (STDAPICALLTYPE *Create)(const wchar_t *, const wchar_t *, void *, void *);
    HMODULE dll = LoadLibraryExW(loader, NULL, LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_SYSTEM32);
    Create create = dll ? (Create)(void *)GetProcAddress(dll, "CreateCoreWebView2EnvironmentWithOptions") : NULL;
    if (!create) {
        hr = HRESULT_FROM_WIN32(GetLastError());
        CoUninitialize();
        return hr;
    }

    HINSTANCE self = GetModuleHandleW(NULL);
    WNDCLASSEXW class = {
        .cbSize = sizeof(class), .lpfnWndProc = on_message, .hInstance = self, .lpszClassName = L"FerryWindow",
        .hCursor = LoadCursorW(NULL, (LPCWSTR)IDC_ARROW),
        .hIcon = LoadImageW(self, MAKEINTRESOURCEW(1), IMAGE_ICON, GetSystemMetrics(SM_CXICON), GetSystemMetrics(SM_CYICON), 0),
        .hIconSm = LoadImageW(self, MAKEINTRESOURCEW(1), IMAGE_ICON, GetSystemMetrics(SM_CXSMICON), GetSystemMetrics(SM_CYSMICON), 0),
    };
    RegisterClassExW(&class); // fails harmlessly the second time

    RECT room;
    SystemParametersInfoW(SPI_GETWORKAREA, 0, &room, 0);
    int dpi = GetDpiForSystem();
    width = MulDiv(width, dpi, 96);
    height = MulDiv(height, dpi, 96);
    if (width > room.right - room.left) width = room.right - room.left;
    if (height > room.bottom - room.top) height = room.bottom - room.top;
    Window w = {
        .url = url, .black = black,
        .environment = { handler_table, &environment_done, on_environment, &w },
        .control = { handler_table, &controller_done, on_controller, &w },
    };
    w.wnd = CreateWindowExW(0, class.lpszClassName, title, WS_OVERLAPPEDWINDOW, (room.left + room.right - width) / 2,
        (room.top + room.bottom - height) / 2, width, height, NULL, NULL, self, NULL);
    SetWindowLongPtrW(w.wnd, GWLP_USERDATA, (LONG_PTR)&w);
    if (w.wnd) dress(&w);
    hr = w.wnd ? create(NULL, data, NULL, &w.environment) : E_FAIL;
    if (SUCCEEDED(hr)) {
        ShowWindow(w.wnd, SW_SHOWNORMAL);
        SetForegroundWindow(w.wnd);
        InterlockedExchangePointer((void **)opened, w.wnd);
        MSG msg;
        while (GetMessageW(&msg, NULL, 0, 0) > 0) {
            TranslateMessage(&msg);
            DispatchMessageW(&msg);
        }
        InterlockedExchangePointer((void **)opened, NULL);
        hr = w.status;
    } else if (w.wnd) {
        DestroyWindow(w.wnd);
    }
    CoUninitialize();
    return hr;
}

// ferry_shape makes the window fit a picture, as large as looks good.
void ferry_shape(HWND wnd, int width, int height) {
    MONITORINFO screen = { .cbSize = sizeof(screen) };
    if (IsZoomed(wnd) || width < 1 || height < 1 || !GetMonitorInfoW(MonitorFromWindow(wnd, MONITOR_DEFAULTTONEAREST), &screen)) return;
    RECT room = screen.rcWork, frame = { 0 };
    AdjustWindowRectExForDpi(&frame, WS_OVERLAPPEDWINDOW, FALSE, 0, GetDpiForWindow(wnd));
    int most = (room.bottom - room.top) * 85 / 100, wide = (room.right - room.left) * 85 / 100;
    int w = MulDiv(most, width, height), h = most;
    if (w > wide) {
        w = wide;
        h = MulDiv(wide, height, width);
    }
    w += frame.right - frame.left;
    h += frame.bottom - frame.top;
    SetWindowPos(wnd, NULL, (room.left + room.right - w) / 2, (room.top + room.bottom - h) / 2, w, h, SWP_NOZORDER | SWP_NOACTIVATE);
}

static LRESULT CALLBACK on_number(HWND wnd, UINT msg, WPARAM wp, LPARAM lp) {
    switch (msg) {
    case WM_PAINT: {
        PAINTSTRUCT paint;
        RECT all;
        wchar_t number[8];
        HDC dc = BeginPaint(wnd, &paint);
        GetClientRect(wnd, &all);
        HFONT font = CreateFontW(-all.bottom * 6 / 10, 0, 0, 0, FW_SEMIBOLD, 0, 0, 0, DEFAULT_CHARSET, 0, 0, CLEARTYPE_QUALITY, 0, L"Segoe UI");
        HGDIOBJ before = SelectObject(dc, font);
        SetBkMode(dc, TRANSPARENT);
        SetTextColor(dc, RGB(255, 255, 255));
        GetWindowTextW(wnd, number, 8);
        DrawTextW(dc, number, -1, &all, DT_CENTER | DT_VCENTER | DT_SINGLELINE);
        SelectObject(dc, before);
        DeleteObject(font);
        EndPaint(wnd, &paint);
        return 0;
    }
    case WM_TIMER:
        DestroyWindow(wnd);
        return 0;
    case WM_DESTROY:
        PostQuitMessage(0);
        return 0;
    }
    return DefWindowProcW(wnd, msg, wp, lp);
}

// ferry_number shows a number in the corner of a screen for a moment. The
// thread must be its own.
void ferry_number(const wchar_t *number, int left, int top, int height) {
    WNDCLASSEXW class = {
        .cbSize = sizeof(class), .lpfnWndProc = on_number, .hInstance = GetModuleHandleW(NULL), .lpszClassName = L"FerryNumber",
        .hCursor = LoadCursorW(NULL, (LPCWSTR)IDC_ARROW), .hbrBackground = CreateSolidBrush(RGB(0x0e, 0x5f, 0x73)),
    };
    if (!RegisterClassExW(&class)) DeleteObject(class.hbrBackground); // it's there from last time
    int side = height / 5, edge = height / 30;
    HWND wnd = CreateWindowExW(WS_EX_TOPMOST | WS_EX_TOOLWINDOW | WS_EX_NOACTIVATE, class.lpszClassName, number, WS_POPUP,
        left + edge, top + height - side - 2 * edge, side, side, NULL, NULL, class.hInstance, NULL);
    if (!wnd) return;
    ShowWindow(wnd, SW_SHOWNOACTIVATE);
    SetTimer(wnd, 1, 3000, NULL);
    MSG msg;
    while (GetMessageW(&msg, NULL, 0, 0) > 0) DispatchMessageW(&msg);
}

void ferry_close(HWND wnd) { PostMessageW(wnd, WM_CLOSE, 0, 0); }

// ferry_front brings the window in front of the others.
void ferry_front(HWND wnd) {
    if (IsIconic(wnd)) ShowWindow(wnd, SW_RESTORE);
    SetForegroundWindow(wnd);
}
