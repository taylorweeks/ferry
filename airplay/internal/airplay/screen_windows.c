#include "video_windows.h"
#include <initguid.h>
#include <d3d10.h>
#include <stdlib.h>
#include "nv12.h"

// How long the screen can be unreadable for an unknown reason.
#define DT_LOST_LIMIT 5000
#define DT_TRY_EVERY 30 // ms

// Draws the pointer on a picture of the screen that starts at left, top.
static void dt_draw_pointer(HDC dc, int left, int top, int sw, int sh) {
    CURSORINFO cursor = { .cbSize = sizeof(cursor) };
    ICONINFO icon;
    if (!GetCursorInfo(&cursor) || !(cursor.flags & CURSOR_SHOWING)) return;
    int x = cursor.ptScreenPos.x - left, y = cursor.ptScreenPos.y - top;
    if (x < 0 || x >= sw || y < 0 || y >= sh || !GetIconInfo(cursor.hCursor, &icon)) return;
    DrawIconEx(dc, x - (int)icon.xHotspot, y - (int)icon.yHotspot, cursor.hCursor, 0, 0, 0, NULL, DI_NORMAL);
    if (icon.hbmMask) DeleteObject(icon.hbmMask);
    if (icon.hbmColor) DeleteObject(icon.hbmColor);
}

// Fits sw by sh into w by h, with black bars where the shapes differ.
static RECT dt_fit(int sw, int sh, int w, int h) {
    int fw = w, fh = h;
    if ((int64_t)w * sh > (int64_t)h * sw) fw = (int)((int64_t)h * sw / sh);
    else fh = (int)((int64_t)w * sh / sw);
    RECT r = { (w - fw) / 2, (h - fh) / 2, 0, 0 };
    r.right = r.left + fw;
    r.bottom = r.top + fh;
    return r;
}

// ---- with the graphics card ----

// Finds a screen by name, or the main one if name is NULL, and the graphics
// card it is connected to.
static HRESULT dt_find_screen(const WCHAR *name, IDXGIAdapter1 **adapter, IDXGIOutput1 **output) {
    IDXGIFactory1 *factory = NULL;
    HRESULT hr = CreateDXGIFactory1(&IID_IDXGIFactory1, (void **)&factory);
    if (FAILED(hr)) return hr;
    hr = DXGI_ERROR_NOT_FOUND;
    *adapter = NULL;
    for (UINT a = 0; hr != S_OK && IDXGIFactory1_EnumAdapters1(factory, a, adapter) == S_OK; a++) {
        IDXGIOutput *found = NULL;
        for (UINT o = 0; hr != S_OK && IDXGIAdapter1_EnumOutputs(*adapter, o, &found) == S_OK; o++) {
            DXGI_OUTPUT_DESC desc;
            if (SUCCEEDED(IDXGIOutput_GetDesc(found, &desc)) && desc.AttachedToDesktop &&
                (name ? !wcscmp(name, desc.DeviceName) : !desc.DesktopCoordinates.left && !desc.DesktopCoordinates.top))
                hr = IDXGIOutput_QueryInterface(found, &IID_IDXGIOutput1, (void **)output);
            RELEASE(found);
        }
        if (hr != S_OK) RELEASE(*adapter);
    }
    RELEASE(factory);
    return hr;
}

// A screen that was unplugged gives way to the main one.
static HRESULT dt_chosen_screen(DTScreen *s, IDXGIAdapter1 **adapter, IDXGIOutput1 **output) {
    HRESULT hr = s->name[0] ? dt_find_screen(s->name, adapter, output) : DXGI_ERROR_NOT_FOUND;
    return SUCCEEDED(hr) ? hr : dt_find_screen(NULL, adapter, output);
}

static void dt_card_stop(DTScreen *s) {
    RELEASE(s->source);
    RELEASE(s->scaler);
    RELEASE(s->modes);
    RELEASE(s->drawn);
    RELEASE(s->clean);
    RELEASE(s->copy);
    if (!s->video) RELEASE(s->readable); // it's as large as the screen
}

// Makes room for resizing a screen that is sw wide on the processor.
static HRESULT dt_resize_ready(DTScreen *s, int sw, int sh) {
    free(s->resized);
    free(s->room);
    free(s->flat);
    s->resized = calloc((size_t)s->width * s->height, 4);
    s->room = malloc(dt_resize_room(sw, s->width));
    s->flat = s->device ? malloc((size_t)sw * sh * 4) : NULL;
    return s->resized && s->room && (s->flat || !s->device) ? S_OK : E_OUTOFMEMORY;
}

// Starts copying the screen. It has to start over when the resolution changes.
static HRESULT dt_card_start(DTScreen *s) {
    IDXGIAdapter1 *adapter = NULL;
    IDXGIOutput1 *output = NULL;
    HRESULT hr = dt_chosen_screen(s, &adapter, &output);
    if (FAILED(hr)) return hr;
    DXGI_OUTPUT_DESC place;
    IDXGIOutput1_GetDesc(output, &place);
    s->left = place.DesktopCoordinates.left;
    s->top = place.DesktopCoordinates.top;
    DXGI_ADAPTER_DESC1 card;
    IDXGIAdapter1_GetDesc1(adapter, &card);
    if (memcmp(&card.AdapterLuid, &s->adapter, sizeof(LUID))) hr = DXGI_ERROR_DEVICE_REMOVED;
    if (SUCCEEDED(hr)) hr = IDXGIOutput1_DuplicateOutput(output, (IUnknown *)s->device, &s->copy);
    RELEASE(output);
    RELEASE(adapter);
    if (FAILED(hr)) return hr;

    DXGI_OUTDUPL_DESC desc;
    IDXGIOutputDuplication_GetDesc(s->copy, &desc);
    int sw = s->sw = desc.ModeDesc.Width, sh = s->sh = desc.ModeDesc.Height;
    if (desc.Rotation > DXGI_MODE_ROTATION_IDENTITY) hr = E_NOTIMPL; // GDI turns it the right way
    D3D11_TEXTURE2D_DESC texture = {
        .Width = sw, .Height = sh, .MipLevels = 1, .ArraySize = 1, .Format = DXGI_FORMAT_B8G8R8A8_UNORM,
        .SampleDesc.Count = 1, .BindFlags = D3D11_BIND_RENDER_TARGET,
    };
    if (SUCCEEDED(hr)) hr = ID3D11Device_CreateTexture2D(s->device, &texture, NULL, &s->clean);
    texture.MiscFlags = D3D11_RESOURCE_MISC_GDI_COMPATIBLE;
    if (SUCCEEDED(hr)) hr = ID3D11Device_CreateTexture2D(s->device, &texture, NULL, &s->drawn);
    s->first = s->pointer = TRUE;
    if (!s->video) {
        texture.BindFlags = texture.MiscFlags = 0;
        texture.Usage = D3D11_USAGE_STAGING;
        texture.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        if (SUCCEEDED(hr)) hr = ID3D11Device_CreateTexture2D(s->device, &texture, NULL, &s->readable);
        if (SUCCEEDED(hr)) hr = dt_resize_ready(s, sw, sh);
        if (FAILED(hr)) dt_card_stop(s);
        return hr;
    }
    D3D11_VIDEO_PROCESSOR_CONTENT_DESC content = {
        .InputFrameFormat = D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE, .InputFrameRate = {60, 1}, .OutputFrameRate = {60, 1},
        .InputWidth = sw, .InputHeight = sh, .OutputWidth = s->width, .OutputHeight = s->height,
        .Usage = D3D11_VIDEO_USAGE_PLAYBACK_NORMAL,
    };
    if (SUCCEEDED(hr)) hr = ID3D11VideoDevice_CreateVideoProcessorEnumerator(s->video, &content, &s->modes);
    if (SUCCEEDED(hr)) hr = ID3D11VideoDevice_CreateVideoProcessor(s->video, s->modes, 0, &s->scaler);
    D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC view = { .ViewDimension = D3D11_VPIV_DIMENSION_TEXTURE2D };
    if (SUCCEEDED(hr)) hr = ID3D11VideoDevice_CreateVideoProcessorInputView(s->video, (ID3D11Resource *)s->drawn, s->modes, &view, &s->source);
    if (FAILED(hr)) {
        dt_card_stop(s);
        return hr;
    }
    RECT all = { 0, 0, s->width, s->height }, fit = dt_fit(sw, sh, s->width, s->height);
    D3D11_VIDEO_PROCESSOR_COLOR_SPACE rgb = {0}, tv = { .YCbCr_Matrix = 1, .Nominal_Range = 1 }; // BT.709, 16 to 235
    D3D11_VIDEO_COLOR black = { .RGBA = {0, 0, 0, 1} };
    ID3D11VideoContext_VideoProcessorSetStreamAutoProcessingMode(s->scaling, s->scaler, 0, FALSE);
    ID3D11VideoContext_VideoProcessorSetStreamFrameFormat(s->scaling, s->scaler, 0, D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE);
    ID3D11VideoContext_VideoProcessorSetStreamColorSpace(s->scaling, s->scaler, 0, &rgb);
    ID3D11VideoContext_VideoProcessorSetStreamDestRect(s->scaling, s->scaler, 0, TRUE, &fit);
    ID3D11VideoContext_VideoProcessorSetOutputTargetRect(s->scaling, s->scaler, TRUE, &all);
    ID3D11VideoContext_VideoProcessorSetOutputColorSpace(s->scaling, s->scaler, &tv);
    ID3D11VideoContext_VideoProcessorSetOutputBackgroundColor(s->scaling, s->scaler, FALSE, &black);
    return S_OK;
}

static HRESULT dt_card_open(DTScreen *s) {
    IDXGIAdapter1 *adapter = NULL;
    IDXGIOutput1 *output = NULL;
    HRESULT hr = dt_chosen_screen(s, &adapter, &output);
    if (FAILED(hr)) return hr;
    RELEASE(output);
    DXGI_ADAPTER_DESC1 card;
    IDXGIAdapter1_GetDesc1(adapter, &card);
    s->adapter = card.AdapterLuid;
    hr = D3D11CreateDevice((IDXGIAdapter *)adapter, D3D_DRIVER_TYPE_UNKNOWN, NULL,
        D3D11_CREATE_DEVICE_BGRA_SUPPORT | D3D11_CREATE_DEVICE_VIDEO_SUPPORT, NULL, 0, D3D11_SDK_VERSION, &s->device, NULL, &s->context);
    if (hr == DXGI_ERROR_UNSUPPORTED)
        hr = D3D11CreateDevice((IDXGIAdapter *)adapter, D3D_DRIVER_TYPE_UNKNOWN, NULL, D3D11_CREATE_DEVICE_BGRA_SUPPORT, NULL, 0,
            D3D11_SDK_VERSION, &s->device, NULL, &s->context);
    RELEASE(adapter);
    ID3D10Multithread *threads = NULL; // the encoder uses the card from its own threads
    if (SUCCEEDED(hr)) hr = ID3D11Device_QueryInterface(s->device, &IID_ID3D10Multithread, (void **)&threads);
    if (SUCCEEDED(hr)) ID3D10Multithread_SetMultithreadProtected(threads, TRUE);
    RELEASE(threads);
    IDXGIDevice *queue = NULL; // a game that keeps the card busy shouldn't make the TV stutter
    if (SUCCEEDED(hr) && SUCCEEDED(ID3D11Device_QueryInterface(s->device, &IID_IDXGIDevice, (void **)&queue)))
        IDXGIDevice_SetGPUThreadPriority(queue, 7);
    RELEASE(queue);
    if (SUCCEEDED(hr) && SUCCEEDED(ID3D11Device_QueryInterface(s->device, &IID_ID3D11VideoDevice, (void **)&s->video)))
        hr = ID3D11DeviceContext_QueryInterface(s->context, &IID_ID3D11VideoContext, (void **)&s->scaling);
    if (SUCCEEDED(hr)) hr = dt_card_start(s);
    return hr;
}

static HRESULT dt_card_grab(DTScreen *s, BOOL *changed) {
    HRESULT hr = S_OK;
    if (!s->copy) {
        DWORD tick = GetTickCount() | 1;
        if (s->tried && tick - s->tried < DT_TRY_EVERY) return S_OK;
        s->tried = tick;
        hr = dt_card_start(s);
        if (hr == DXGI_ERROR_DEVICE_REMOVED || hr == DXGI_ERROR_DEVICE_RESET) return hr;
        // Windows hides the screen while it asks for permission or is locked.
        if (hr == E_ACCESSDENIED || hr == DXGI_ERROR_SESSION_DISCONNECTED) {
            s->lost = 0;
            return S_OK;
        }
        if (FAILED(hr)) {
            DWORD now = GetTickCount() | 1;
            if (!s->lost) s->lost = now;
            return now - s->lost > DT_LOST_LIMIT ? hr : S_OK;
        }
    }
    s->lost = 0;
    DXGI_OUTDUPL_FRAME_INFO info;
    IDXGIResource *resource = NULL;
    hr = IDXGIOutputDuplication_AcquireNextFrame(s->copy, s->first ? 100 : 0, &info, &resource);
    if (hr == DXGI_ERROR_WAIT_TIMEOUT) return S_OK;
    if (hr == DXGI_ERROR_DEVICE_REMOVED || hr == DXGI_ERROR_DEVICE_RESET) return hr;
    if (FAILED(hr)) {
        dt_card_stop(s); // start over next time
        return S_OK;
    }
    s->shown = info.LastPresentTime.QuadPart;
    if (info.LastMouseUpdateTime.QuadPart) {
        s->pointer = info.PointerPosition.Visible; // otherwise Windows has drawn it already
        *changed = TRUE;
    }
    if (s->first || info.LastPresentTime.QuadPart) {
        ID3D11Texture2D *texture = NULL;
        hr = IDXGIResource_QueryInterface(resource, &IID_ID3D11Texture2D, (void **)&texture);
        if (SUCCEEDED(hr)) {
            ID3D11DeviceContext_CopyResource(s->context, (ID3D11Resource *)s->clean, (ID3D11Resource *)texture);
            *changed = TRUE;
            s->first = FALSE;
        }
        RELEASE(texture);
    }
    RELEASE(resource);
    IDXGIOutputDuplication_ReleaseFrame(s->copy);
    s->undrawn |= *changed;
    return hr;
}

void dt_screen_draw(DTScreen *s) {
    if (!s->undrawn || !s->copy) return;
    s->undrawn = FALSE;
    ID3D11DeviceContext_CopyResource(s->context, (ID3D11Resource *)s->drawn, (ID3D11Resource *)s->clean);
    IDXGISurface1 *surface = NULL;
    HDC dc;
    if (s->pointer && SUCCEEDED(ID3D11Texture2D_QueryInterface(s->drawn, &IID_IDXGISurface1, (void **)&surface)) &&
        SUCCEEDED(IDXGISurface1_GetDC(surface, FALSE, &dc))) {
        D3D11_TEXTURE2D_DESC size;
        ID3D11Texture2D_GetDesc(s->drawn, &size);
        dt_draw_pointer(dc, s->left, s->top, size.Width, size.Height);
        IDXGISurface1_ReleaseDC(surface, NULL);
    }
    RELEASE(surface);
}

HRESULT dt_screen_texture(DTScreen *s, ID3D11Texture2D *to, UINT index) {
    if (!s->scaler) return S_FALSE;
    D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC desc = { .ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D };
    D3D11_TEXTURE2D_DESC texture;
    ID3D11Texture2D_GetDesc(to, &texture);
    if (texture.ArraySize > 1) {
        desc.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2DARRAY;
        desc.Texture2DArray.FirstArraySlice = index;
        desc.Texture2DArray.ArraySize = 1;
    }
    ID3D11VideoProcessorOutputView *view = NULL;
    HRESULT hr = ID3D11VideoDevice_CreateVideoProcessorOutputView(s->video, (ID3D11Resource *)to, s->modes, &desc, &view);
    if (FAILED(hr)) return hr;
    D3D11_VIDEO_PROCESSOR_STREAM stream = { .Enable = TRUE, .pInputSurface = s->source };
    hr = ID3D11VideoContext_VideoProcessorBlt(s->scaling, s->scaler, view, 0, 1, &stream);
    RELEASE(view);
    return hr;
}

// Resizes a picture of the screen on the processor.
static void dt_shrink(DTScreen *s, const BYTE *picture, int sw, int sh, BYTE *nv12) {
    if (sw == 2 * s->width && sh == 2 * s->height) { // much quicker, and common
        dt_half(picture, s->resized, s->width, s->height);
        picture = s->resized;
    } else if (sw != s->width || sh != s->height) {
        RECT fit = dt_fit(sw, sh, s->width, s->height);
        dt_resize(picture, sw, sh, s->resized + ((size_t)fit.top * s->width + fit.left) * 4,
            fit.right - fit.left, fit.bottom - fit.top, (size_t)s->width * 4, s->room);
        picture = s->resized;
    }
    dt_nv12(picture, s->width, s->height, nv12);
}

static HRESULT dt_card_memory(DTScreen *s, BYTE *nv12) {
    HRESULT hr = S_OK;
    if (!s->video) {
        if (!s->readable) return S_FALSE;
        ID3D11DeviceContext_CopyResource(s->context, (ID3D11Resource *)s->readable, (ID3D11Resource *)s->drawn);
        D3D11_MAPPED_SUBRESOURCE map;
        hr = ID3D11DeviceContext_Map(s->context, (ID3D11Resource *)s->readable, 0, D3D11_MAP_READ, 0, &map);
        if (FAILED(hr)) return hr;
        const BYTE *picture = map.pData;
        if (map.RowPitch != (UINT)s->sw * 4) {
            for (int y = 0; y < s->sh; y++) memcpy(s->flat + (size_t)y * s->sw * 4, picture + (size_t)y * map.RowPitch, (size_t)s->sw * 4);
            picture = s->flat;
        }
        dt_shrink(s, picture, s->sw, s->sh, nv12);
        ID3D11DeviceContext_Unmap(s->context, (ID3D11Resource *)s->readable, 0);
        return S_OK;
    }
    if (!s->small) {
        D3D11_TEXTURE2D_DESC desc = {
            .Width = s->width, .Height = s->height, .MipLevels = 1, .ArraySize = 1, .Format = DXGI_FORMAT_NV12,
            .SampleDesc.Count = 1, .BindFlags = D3D11_BIND_RENDER_TARGET,
        };
        hr = ID3D11Device_CreateTexture2D(s->device, &desc, NULL, &s->small);
        desc.BindFlags = 0;
        desc.Usage = D3D11_USAGE_STAGING;
        desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        if (SUCCEEDED(hr)) hr = ID3D11Device_CreateTexture2D(s->device, &desc, NULL, &s->readable);
    }
    if (SUCCEEDED(hr)) hr = dt_screen_texture(s, s->small, 0);
    if (hr != S_OK) return hr;
    ID3D11DeviceContext_CopyResource(s->context, (ID3D11Resource *)s->readable, (ID3D11Resource *)s->small);
    D3D11_MAPPED_SUBRESOURCE map;
    hr = ID3D11DeviceContext_Map(s->context, (ID3D11Resource *)s->readable, 0, D3D11_MAP_READ, 0, &map);
    if (FAILED(hr)) return hr;
    for (int y = 0; y < s->height * 3 / 2; y++)
        memcpy(nv12 + (size_t)y * s->width, (BYTE *)map.pData + (size_t)y * map.RowPitch, s->width);
    ID3D11DeviceContext_Unmap(s->context, (ID3D11Resource *)s->readable, 0);
    return S_OK;
}

// ---- with GDI ----

static void dt_bitmap_close(DTBitmap *b) {
    if (b->previous) SelectObject(b->dc, b->previous);
    if (b->bitmap) DeleteObject(b->bitmap);
    if (b->dc) DeleteDC(b->dc);
    memset(b, 0, sizeof(*b));
}

static HRESULT dt_bitmap_open(DTBitmap *b, HDC screen, int width, int height) {
    BITMAPINFO info = { .bmiHeader = {
        .biSize = sizeof(info.bmiHeader), .biWidth = width, .biHeight = -height, .biPlanes = 1, .biBitCount = 32, .biCompression = BI_RGB,
    } };
    dt_bitmap_close(b);
    b->dc = CreateCompatibleDC(screen);
    if (b->dc) b->bitmap = CreateDIBSection(screen, &info, DIB_RGB_COLORS, (void **)&b->pixels, NULL, 0);
    if (!b->bitmap) return E_OUTOFMEMORY;
    b->previous = SelectObject(b->dc, b->bitmap);
    b->width = width;
    b->height = height;
    return S_OK;
}

static void dt_gdi_close(DTScreen *s) {
    dt_bitmap_close(&s->now);
    dt_bitmap_close(&s->before);
    if (s->screen) ReleaseDC(NULL, s->screen);
    s->screen = NULL;
    free(s->resized);
    free(s->room);
    free(s->flat);
    s->resized = s->flat = NULL;
    s->room = NULL;
}

static HRESULT dt_gdi_open(DTScreen *s, int sw, int sh) {
    dt_gdi_close(s);
    s->screen = GetDC(NULL);
    HRESULT hr = s->screen ? dt_bitmap_open(&s->now, s->screen, sw, sh) : E_FAIL;
    if (SUCCEEDED(hr)) hr = dt_bitmap_open(&s->before, s->screen, sw, sh);
    if (SUCCEEDED(hr)) hr = dt_resize_ready(s, sw, sh);
    s->first = TRUE;
    return hr;
}

static HRESULT dt_gdi_grab(DTScreen *s, BOOL *changed) {
    int sw = GetSystemMetrics(SM_CXSCREEN), sh = GetSystemMetrics(SM_CYSCREEN);
    DEVMODEW mode = { .dmSize = sizeof(mode) };
    s->left = s->top = 0; // where the main screen always is
    if (s->name[0] && EnumDisplaySettingsW(s->name, ENUM_CURRENT_SETTINGS, &mode) && mode.dmPelsWidth) {
        s->left = mode.dmPosition.x;
        s->top = mode.dmPosition.y;
        sw = mode.dmPelsWidth;
        sh = mode.dmPelsHeight;
    }
    if (sw < 2 || sh < 2) return S_OK;
    if (!s->screen || sw != s->now.width || sh != s->now.height) {
        HRESULT hr = dt_gdi_open(s, sw, sh);
        if (FAILED(hr)) return hr;
    }
    DTBitmap last = s->now;
    s->now = s->before;
    s->before = last;
    // CAPTUREBLT would make the pointer flicker on this PC.
    if (!BitBlt(s->now.dc, 0, 0, sw, sh, s->screen, s->left, s->top, SRCCOPY)) {
        dt_gdi_close(s); // Windows hides the screen while it asks for permission or is locked
        return S_OK;
    }
    dt_draw_pointer(s->now.dc, s->left, s->top, sw, sh);
    GdiFlush();
    *changed = s->first || memcmp(s->now.pixels, s->before.pixels, (size_t)sw * sh * 4);
    s->first = FALSE;
    return S_OK;
}

// ---- either way ----

HRESULT dt_screen_open(DTScreen *s, const WCHAR *name, BOOL card, int width, int height) {
    lstrcpynW(s->name, name, CCHDEVICENAME);
    SetProcessDPIAware();
    s->width = width;
    s->height = height;
    return card ? dt_card_open(s) : S_OK;
}

void dt_screen_close(DTScreen *s) {
    dt_card_stop(s);
    RELEASE(s->readable);
    RELEASE(s->small);
    RELEASE(s->scaling);
    RELEASE(s->video);
    RELEASE(s->context);
    RELEASE(s->device);
    dt_gdi_close(s);
}

HRESULT dt_screen_grab(DTScreen *s, BOOL *changed) {
    *changed = FALSE;
    s->shown = 0;
    return s->device ? dt_card_grab(s, changed) : dt_gdi_grab(s, changed);
}

HRESULT dt_screen_memory(DTScreen *s, BYTE *nv12) {
    if (s->device) return dt_card_memory(s, nv12);
    if (!s->now.pixels) return S_FALSE;
    dt_shrink(s, s->now.pixels, s->now.width, s->now.height, nv12);
    return S_OK;
}
