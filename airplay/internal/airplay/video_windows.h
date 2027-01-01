// Reading the screen (screen_windows.c) and encoding it (video_windows.c).
#ifndef FERRY_VIDEO_WINDOWS_H
#define FERRY_VIDEO_WINDOWS_H

#define COBJMACROS
#include <windows.h>
#include <d3d11.h>
#include <dxgi1_2.h>
#include <mfapi.h>
#include <mfidl.h>
#include <mferror.h>
#include <stdint.h>

#define RELEASE(p) do { if (p) IUnknown_Release((IUnknown *)(p)); (p) = NULL; } while (0)

typedef struct {
    HDC dc;
    HBITMAP bitmap;
    HGDIOBJ previous;
    BYTE *pixels;
    int width, height;
} DTBitmap;

// DTScreen reads the screen with the graphics card, or with GDI if device is NULL.
// Without video, the card can't resize, so the processor does that.
typedef struct {
    WCHAR name[CCHDEVICENAME]; // the screen to read, or empty for the main one
    int left, top;             // where it is on the desktop
    int width, height;         // of the pictures to make

    ID3D11Device *device;
    ID3D11DeviceContext *context;
    ID3D11VideoDevice *video;
    ID3D11VideoContext *scaling;
    LUID adapter;
    IDXGIOutputDuplication *copy;
    ID3D11Texture2D *clean, *drawn; // the screen without and with the pointer
    ID3D11VideoProcessorEnumerator *modes;
    ID3D11VideoProcessor *scaler;
    ID3D11VideoProcessorInputView *source;
    ID3D11Texture2D *small, *readable; // for an encoder that runs on the processor
    int sw, sh;       // of the screen
    int64_t shown;    // when Windows drew it, by its performance counter, or 0
    BOOL first, pointer;
    BOOL undrawn; // clean has changed since drawn was made
    DWORD lost; // when copying the screen stopped working, or 0
    DWORD tried; // when that was last started, or 0

    HDC screen;
    DTBitmap now, before; // the whole screen, this time and last time
    BYTE *resized;        // BGRA, in the size of the pictures
    BYTE *flat;           // BGRA, in the size of the screen
    void *room;
} DTScreen;

HRESULT dt_screen_open(DTScreen *s, const WCHAR *name, BOOL card, int width, int height);
void dt_screen_close(DTScreen *s);

// Reads the screen again. changed stays FALSE if it looks the same, or can't be
// read for now, as while Windows asks for permission.
HRESULT dt_screen_grab(DTScreen *s, BOOL *changed);

// Gets the last screen ready for these. It can be skipped for screens that
// aren't needed.
void dt_screen_draw(DTScreen *s);

// Turns the last screen into an NV12 picture, in a texture or in memory.
HRESULT dt_screen_texture(DTScreen *s, ID3D11Texture2D *to, UINT index);
HRESULT dt_screen_memory(DTScreen *s, BYTE *nv12);

#endif
