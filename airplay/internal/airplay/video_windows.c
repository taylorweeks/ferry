#include "video_windows.h"
#include <initguid.h>
#include <mftransform.h>
// Older MinGW headers define this struct twice; give one copy another name.
#define CodecAPIEventData dt_CodecAPIEventData
#include <icodecapi.h>
#undef CodecAPIEventData
#include <codecapi.h>
#include <oleauto.h>
#include <timeapi.h>
#include <avrt.h>
#include <stdlib.h>

// CLSID_CMSH264EncoderMFT from wmcodecdsp.h. That header pulls in legacy
// DirectShow declarations that clash with icodecapi.h in newer MinGW headers.
static const GUID dt_CMSH264EncoderMFT = {0x6ca50344, 0x051a, 0x4ded, {0x97, 0x79, 0xa4, 0x33, 0x05, 0x16, 0x5e, 0x35}};

// Not in every MinGW import library.
static const GUID dt_IID_ICodecAPI = {0x901db4c7, 0x31ce, 0x41a2, {0x85, 0xdc, 0x8f, 0xa0, 0xbf, 0x41, 0xb8, 0xda}};
static const GUID dt_AVEncCommonMeanBitRate = {STATIC_CODECAPI_AVEncCommonMeanBitRate};
static const GUID dt_AVEncCommonBufferSize = {STATIC_CODECAPI_AVEncCommonBufferSize};
static const GUID dt_AVEncVideoForceKeyFrame = {STATIC_CODECAPI_AVEncVideoForceKeyFrame};
static const GUID dt_AVLowLatencyMode = {STATIC_CODECAPI_AVLowLatencyMode};
static const GUID dt_AVEncCommonRateControlMode = {STATIC_CODECAPI_AVEncCommonRateControlMode};
static const GUID dt_AVEncMPVGOPSize = {STATIC_CODECAPI_AVEncMPVGOPSize};
static const GUID dt_AVEncMPVDefaultBPictureCount = {STATIC_CODECAPI_AVEncMPVDefaultBPictureCount};

// "N" editions of Windows can lack Media Foundation. Loading it here instead of
// linking to it lets the rest of Ferry work there.
#define DT_FUNCTIONS(use) use(MFStartup) use(MFShutdown) use(MFCreateSample) use(MFCreateMemoryBuffer) \
    use(MFCreateMediaType) use(MFCreateAttributes) use(MFCreateDXGIDeviceManager) use(MFCreateVideoSampleAllocatorEx) use(MFTEnumEx)
#define DT_DECLARE(name) __typeof__(&name) name;
static struct { DT_FUNCTIONS(DT_DECLARE) } mf;

static HRESULT dt_load(void) {
    HMODULE dll = LoadLibraryExW(L"mfplat.dll", NULL, LOAD_LIBRARY_SEARCH_SYSTEM32);
    if (!dll) return HRESULT_FROM_WIN32(GetLastError());
#define DT_FIND(name) if (!(mf.name = (__typeof__(&name))(void *)GetProcAddress(dll, #name))) return E_NOTIMPL;
    DT_FUNCTIONS(DT_FIND)
    return S_OK;
}

#define DT_PICTURES 4

typedef struct {
    DTScreen screen;
    int width, height, fps, bitrate, gop, profile;
    BOOL com, loaded, started;

    IMFTransform *encoder;
    ICodecAPI *controls;
    DWORD in, out; // stream numbers

    // Encoders on the graphics card say when they want a picture or have one.
    IMFMediaEventGenerator *events;
    IMFDXGIDeviceManager *manager;
    IMFVideoSampleAllocatorEx *textures;
    int wanted, ready;

    // The encoder on the processor takes pictures from memory. One thread
    // reads the screen into them while another encodes.
    IMFMediaBuffer *pictures[DT_PICTURES];
    IMFMediaBuffer *picture; // the latest of them
    SRWLOCK turn;            // for picture

    BYTE *encoded;
    size_t capacity;
    BYTE *configuration;
    UINT32 configuration_size;
} DTVideo;

static HRESULT dt_set(DTVideo *v, const GUID *key, VARTYPE kind, UINT32 value) {
    if (!v->controls) return E_NOINTERFACE;
    VARIANT setting = { .vt = kind };
    if (kind == VT_BOOL) V_BOOL(&setting) = value ? VARIANT_TRUE : VARIANT_FALSE;
    else V_UI4(&setting) = value;
    return ICodecAPI_SetValue(v->controls, key, &setting);
}

// dt_urgent keeps other programs from holding up the thread it's called on.
void dt_urgent(void) {
    DWORD index = 0;
    AvSetMmThreadCharacteristicsW(L"Capture", &index);
}

// A sixth of a second's worth, so that no picture is huge.
static void dt_limit(DTVideo *v, int bits) { dt_set(v, &dt_AVEncCommonBufferSize, VT_UI4, bits / 8 / 6); }

int32_t dt_video_bitrate(DTVideo *v, int bits) {
    dt_limit(v, bits);
    return dt_set(v, &dt_AVEncCommonMeanBitRate, VT_UI4, (UINT32)bits);
}

int32_t dt_video_keyframe(DTVideo *v) {
    return dt_set(v, &dt_AVEncVideoForceKeyFrame, VT_UI4, 1);
}

static HRESULT dt_type(DTVideo *v, BOOL output, BOOL colors, IMFMediaType **type) {
    HRESULT hr = mf.MFCreateMediaType(type);
    if (FAILED(hr)) return hr;
    IMFMediaType *t = *type;
    IMFMediaType_SetGUID(t, &MF_MT_MAJOR_TYPE, &MFMediaType_Video);
    IMFMediaType_SetGUID(t, &MF_MT_SUBTYPE, output ? &MFVideoFormat_H264 : &MFVideoFormat_NV12);
    IMFMediaType_SetUINT64(t, &MF_MT_FRAME_SIZE, ((UINT64)v->width << 32) | (UINT32)v->height);
    IMFMediaType_SetUINT64(t, &MF_MT_FRAME_RATE, ((UINT64)v->fps << 32) | 1);
    IMFMediaType_SetUINT64(t, &MF_MT_PIXEL_ASPECT_RATIO, (1ULL << 32) | 1);
    IMFMediaType_SetUINT32(t, &MF_MT_INTERLACE_MODE, MFVideoInterlace_Progressive);
    if (colors) { // how to turn the picture back into them
        IMFMediaType_SetUINT32(t, &MF_MT_YUV_MATRIX, MFVideoTransferMatrix_BT709);
        IMFMediaType_SetUINT32(t, &MF_MT_VIDEO_PRIMARIES, MFVideoPrimaries_BT709);
        IMFMediaType_SetUINT32(t, &MF_MT_TRANSFER_FUNCTION, MFVideoTransFunc_709);
        IMFMediaType_SetUINT32(t, &MF_MT_VIDEO_NOMINAL_RANGE, MFNominalRange_16_235);
    }
    if (output) {
        IMFMediaType_SetUINT32(t, &MF_MT_MPEG2_PROFILE, v->profile);
        IMFMediaType_SetUINT32(t, &MF_MT_AVG_BITRATE, v->bitrate);
    }
    return S_OK;
}

static void dt_encoder_close(DTVideo *v) {
    if (v->encoder && v->started) {
        IMFTransform_ProcessMessage(v->encoder, MFT_MESSAGE_NOTIFY_END_STREAMING, 0);
        IMFTransform_ProcessMessage(v->encoder, MFT_MESSAGE_COMMAND_FLUSH, 0);
    }
    v->started = FALSE;
    if (v->textures) IMFVideoSampleAllocatorEx_UninitializeSampleAllocator(v->textures);
    RELEASE(v->textures);
    IMFShutdown *shutdown = NULL; // encoders on the graphics card need this
    if (v->events && SUCCEEDED(IMFTransform_QueryInterface(v->encoder, &IID_IMFShutdown, (void **)&shutdown))) IMFShutdown_Shutdown(shutdown);
    RELEASE(shutdown);
    RELEASE(v->events);
    RELEASE(v->controls);
    RELEASE(v->encoder);
    v->wanted = v->ready = 0;
}

// Sets up an encoder that was just created.
static HRESULT dt_encoder_start(DTVideo *v) {
    HRESULT hr = S_OK;
    IMFAttributes *about = NULL;
    if (v->manager) {
        hr = IMFTransform_GetAttributes(v->encoder, &about);
        if (SUCCEEDED(hr)) hr = IMFAttributes_SetUINT32(about, &MF_TRANSFORM_ASYNC_UNLOCK, TRUE);
        if (SUCCEEDED(hr)) IMFAttributes_SetUINT32(about, &MF_LOW_LATENCY, TRUE);
        RELEASE(about);
        if (SUCCEEDED(hr)) hr = IMFTransform_QueryInterface(v->encoder, &IID_IMFMediaEventGenerator, (void **)&v->events);
        if (SUCCEEDED(hr)) hr = IMFTransform_ProcessMessage(v->encoder, MFT_MESSAGE_SET_D3D_MANAGER, (ULONG_PTR)v->manager);
        if (FAILED(hr)) return hr;
        if (FAILED(IMFTransform_GetStreamIDs(v->encoder, 1, &v->in, 1, &v->out))) v->in = v->out = 0;
    }
    IMFTransform_QueryInterface(v->encoder, &dt_IID_ICodecAPI, (void **)&v->controls);
    dt_set(v, &dt_AVLowLatencyMode, VT_BOOL, TRUE);
    dt_set(v, &dt_AVEncCommonRateControlMode, VT_UI4, eAVEncCommonRateControlMode_CBR);
    dt_set(v, &dt_AVEncCommonMeanBitRate, VT_UI4, v->bitrate);
    dt_limit(v, v->bitrate);
    dt_set(v, &dt_AVEncMPVGOPSize, VT_UI4, v->gop);
    dt_set(v, &dt_AVEncMPVDefaultBPictureCount, VT_UI4, 0);

    IMFMediaType *output = NULL, *input = NULL;
    hr = E_FAIL;
    for (int plain = 0; plain < 4 && FAILED(hr); plain++) { // some encoders refuse the best there is
        BOOL colors = !(plain & 1);
        v->profile = plain & 2 ? eAVEncH264VProfile_Main : eAVEncH264VProfile_High;
        RELEASE(input);
        RELEASE(output);
        hr = dt_type(v, TRUE, colors, &output);
        if (SUCCEEDED(hr)) hr = dt_type(v, FALSE, colors, &input);
        if (SUCCEEDED(hr)) hr = IMFTransform_SetOutputType(v->encoder, v->out, output, 0);
        if (SUCCEEDED(hr)) hr = IMFTransform_SetInputType(v->encoder, v->in, input, 0);
    }
    if (SUCCEEDED(hr) && v->manager) {
        hr = mf.MFCreateVideoSampleAllocatorEx(&IID_IMFVideoSampleAllocatorEx, (void **)&v->textures);
        if (SUCCEEDED(hr)) hr = IMFVideoSampleAllocatorEx_SetDirectXManager(v->textures, (IUnknown *)v->manager);
        if (SUCCEEDED(hr)) hr = mf.MFCreateAttributes(&about, 1);
        if (SUCCEEDED(hr)) hr = IMFAttributes_SetUINT32(about, &MF_SA_D3D11_BINDFLAGS, D3D11_BIND_RENDER_TARGET);
        if (SUCCEEDED(hr)) hr = IMFVideoSampleAllocatorEx_InitializeSampleAllocatorEx(v->textures, 2, 10, about, input);
        RELEASE(about);
    }
    RELEASE(input);
    RELEASE(output);
    if (SUCCEEDED(hr)) hr = IMFTransform_ProcessMessage(v->encoder, MFT_MESSAGE_NOTIFY_BEGIN_STREAMING, 0);
    v->started = SUCCEEDED(hr);
    if (SUCCEEDED(hr)) hr = IMFTransform_ProcessMessage(v->encoder, MFT_MESSAGE_NOTIFY_START_OF_STREAM, 0);
    return hr;
}

// Uses the first encoder on the graphics card that accepts this work.
static HRESULT dt_encoder_card(DTVideo *v) {
    UINT token;
    HRESULT hr = mf.MFCreateDXGIDeviceManager(&token, &v->manager);
    if (SUCCEEDED(hr)) hr = IMFDXGIDeviceManager_ResetDevice(v->manager, (IUnknown *)v->screen.device, token);
    if (FAILED(hr)) return hr;
    MFT_REGISTER_TYPE_INFO in = { MFMediaType_Video, MFVideoFormat_NV12 }, out = { MFMediaType_Video, MFVideoFormat_H264 };
    IMFActivate **found = NULL;
    UINT32 count = 0;
    hr = mf.MFTEnumEx(MFT_CATEGORY_VIDEO_ENCODER, MFT_ENUM_FLAG_HARDWARE | MFT_ENUM_FLAG_SORTANDFILTER, &in, &out, &found, &count);
    if (FAILED(hr)) return hr;
    hr = MF_E_TOPO_CODEC_NOT_FOUND;
    for (UINT32 i = 0; i < count; i++) {
        if (FAILED(hr)) {
            hr = IMFActivate_ActivateObject(found[i], &IID_IMFTransform, (void **)&v->encoder);
            if (SUCCEEDED(hr)) hr = dt_encoder_start(v);
            if (FAILED(hr)) dt_encoder_close(v);
        }
        RELEASE(found[i]);
    }
    CoTaskMemFree(found);
    return hr;
}

void dt_video_close(DTVideo *v) {
    if (!v) return;
    dt_encoder_close(v);
    for (int i = 0; i < DT_PICTURES; i++) RELEASE(v->pictures[i]);
    RELEASE(v->manager);
    dt_screen_close(&v->screen);
    if (v->loaded) mf.MFShutdown();
    timeEndPeriod(1);
    if (v->com) CoUninitialize();
    free(v->encoded);
    CoTaskMemFree(v->configuration);
    free(v);
}

// screen names the one to read, or is empty for the main one. read_card and
// encode_card choose where each half of the work happens.
DTVideo *dt_video_open(const WCHAR *screen, int read_card, int encode_card, int width, int height, int fps, int bitrate, int gop,
        int32_t *status, const char **stage) {
    DTVideo *v = calloc(1, sizeof(*v));
    if (!v) {
        *stage = "make room for the screen";
        *status = E_OUTOFMEMORY;
        return NULL;
    }
    v->width = width;
    v->height = height;
    v->fps = fps;
    v->bitrate = bitrate;
    v->gop = gop;
    timeBeginPeriod(1); // so that short waits are short
    *stage = "start Media Foundation";
    HRESULT hr = CoInitializeEx(NULL, COINIT_MULTITHREADED);
    v->com = SUCCEEDED(hr);
    if (SUCCEEDED(hr)) hr = dt_load();
    if (SUCCEEDED(hr)) hr = mf.MFStartup(MF_VERSION, MFSTARTUP_LITE);
    v->loaded = SUCCEEDED(hr);
    if (SUCCEEDED(hr)) {
        *stage = "read the screen";
        hr = dt_screen_open(&v->screen, screen, read_card, width, height);
    }
    if (SUCCEEDED(hr)) {
        *stage = "start the video encoder";
        if (encode_card && !v->screen.video) {
            hr = E_NOTIMPL;
        } else if (encode_card) {
            hr = dt_encoder_card(v);
        } else {
            hr = CoCreateInstance(&dt_CMSH264EncoderMFT, NULL, CLSCTX_INPROC_SERVER, &IID_IMFTransform, (void **)&v->encoder);
            if (SUCCEEDED(hr)) hr = dt_encoder_start(v);
        }
    }
    if (SUCCEEDED(hr)) return v;
    *status = hr;
    dt_video_close(v);
    return NULL;
}

// Finds a picture buffer that the encoder has finished with.
static HRESULT dt_picture(DTVideo *v, IMFMediaBuffer **buffer) {
    for (int i = 0; i < DT_PICTURES; i++) {
        IMFMediaBuffer **b = &v->pictures[i];
        if (!*b) {
            HRESULT hr = mf.MFCreateMemoryBuffer(v->width * v->height * 3 / 2, b);
            if (SUCCEEDED(hr)) hr = IMFMediaBuffer_SetCurrentLength(*b, v->width * v->height * 3 / 2);
            *buffer = *b;
            return hr;
        }
        IMFMediaBuffer_AddRef(*b);
        if (IMFMediaBuffer_Release(*b) == 1 && *b != v->picture) {
            *buffer = *b;
            return S_OK;
        }
    }
    return S_FALSE;
}

// Reads the screen, and reports if it looks different from last time. age is how
// long ago Windows drew it, or 0 if that isn't known, in units of 100 ns.
int32_t dt_video_grab(DTVideo *v, int *changed, int64_t *age) {
    BOOL different;
    HRESULT hr = dt_screen_grab(&v->screen, &different);
    LARGE_INTEGER now, second;
    *changed = different;
    *age = 0;
    if (v->screen.shown && QueryPerformanceCounter(&now) && QueryPerformanceFrequency(&second))
        *age = (now.QuadPart - v->screen.shown) * 10000000 / second.QuadPart;
    return hr;
}

// Makes a picture of what was read, for dt_video_input. Returns 1 if there is no
// room for it yet.
int32_t dt_video_draw(DTVideo *v) {
    dt_screen_draw(&v->screen);
    if (v->manager) return S_OK;
    IMFMediaBuffer *next = NULL;
    BYTE *data;
    HRESULT hr = dt_picture(v, &next);
    if (hr == S_OK) hr = IMFMediaBuffer_Lock(next, &data, NULL, NULL);
    if (hr != S_OK) return hr;
    hr = dt_screen_memory(&v->screen, data);
    IMFMediaBuffer_Unlock(next);
    if (hr == S_OK) {
        AcquireSRWLockExclusive(&v->turn);
        v->picture = next;
        ReleaseSRWLockExclusive(&v->turn);
    }
    return hr;
}

// Notes what an encoder on the graphics card has asked for or finished.
static HRESULT dt_events(DTVideo *v) {
    IMFMediaEvent *event = NULL;
    HRESULT hr;
    while (SUCCEEDED(hr = IMFMediaEventGenerator_GetEvent(v->events, MF_EVENT_FLAG_NO_WAIT, &event))) {
        MediaEventType kind = MEUnknown;
        HRESULT status = S_OK;
        IMFMediaEvent_GetType(event, &kind);
        IMFMediaEvent_GetStatus(event, &status);
        RELEASE(event);
        if (FAILED(status)) return status;
        if (kind == METransformNeedInput) v->wanted++;
        if (kind == METransformHaveOutput) v->ready++;
    }
    return hr == MF_E_NO_EVENTS_AVAILABLE ? S_OK : hr;
}

// Gives the latest picture to the encoder. Returns 1 if it can't take one yet,
// and 2 if there is nothing to show.
int32_t dt_video_input(DTVideo *v, int64_t pts, int64_t duration) {
    IMFSample *sample = NULL;
    HRESULT hr;
    if (v->events) {
        hr = dt_events(v);
        if (FAILED(hr)) return hr;
        if (!v->screen.scaler || v->screen.first) return 2;
        if (!v->wanted) return S_FALSE;
        hr = IMFVideoSampleAllocatorEx_AllocateSample(v->textures, &sample);
        if (hr == MF_E_SAMPLEALLOCATOR_EMPTY) return S_FALSE;
        IMFMediaBuffer *buffer = NULL;
        IMFDXGIBuffer *dxgi = NULL;
        ID3D11Texture2D *texture = NULL;
        UINT index = 0;
        DWORD bytes = 0;
        if (SUCCEEDED(hr)) hr = IMFSample_GetBufferByIndex(sample, 0, &buffer);
        if (SUCCEEDED(hr)) hr = IMFMediaBuffer_QueryInterface(buffer, &IID_IMFDXGIBuffer, (void **)&dxgi);
        if (SUCCEEDED(hr)) hr = IMFDXGIBuffer_GetResource(dxgi, &IID_ID3D11Texture2D, (void **)&texture);
        if (SUCCEEDED(hr)) hr = IMFDXGIBuffer_GetSubresourceIndex(dxgi, &index);
        if (SUCCEEDED(hr)) hr = dt_screen_texture(&v->screen, texture, index);
        if (hr == S_OK && SUCCEEDED(IMFMediaBuffer_GetMaxLength(buffer, &bytes))) IMFMediaBuffer_SetCurrentLength(buffer, bytes);
        RELEASE(texture);
        RELEASE(dxgi);
        RELEASE(buffer);
    } else {
        AcquireSRWLockExclusive(&v->turn);
        BOOL empty = !v->picture;
        hr = empty ? S_OK : mf.MFCreateSample(&sample);
        if (SUCCEEDED(hr) && !empty) hr = IMFSample_AddBuffer(sample, v->picture);
        ReleaseSRWLockExclusive(&v->turn);
        if (empty) return 2;
    }
    if (hr == S_OK) hr = IMFSample_SetSampleTime(sample, pts);
    if (hr == S_OK) hr = IMFSample_SetSampleDuration(sample, duration);
    if (hr == S_OK) hr = IMFTransform_ProcessInput(v->encoder, v->in, sample, 0);
    RELEASE(sample);
    if (hr == S_OK && v->events) v->wanted--;
    return hr;
}

// Copies out one encoded picture.
static HRESULT dt_take(DTVideo *v, IMFSample *sample, uint32_t *size, int64_t *pts) {
    IMFMediaBuffer *buffer = NULL;
    BYTE *data = NULL;
    DWORD bytes = 0;
    HRESULT hr = IMFSample_GetSampleTime(sample, pts);
    if (SUCCEEDED(hr)) hr = IMFSample_ConvertToContiguousBuffer(sample, &buffer);
    if (SUCCEEDED(hr)) hr = IMFMediaBuffer_Lock(buffer, &data, NULL, &bytes);
    if (SUCCEEDED(hr)) {
        if (bytes > v->capacity) {
            free(v->encoded);
            v->capacity = 0;
            v->encoded = malloc(bytes);
            if (v->encoded) v->capacity = bytes;
            else hr = E_OUTOFMEMORY;
        }
        if (SUCCEEDED(hr)) {
            memcpy(v->encoded, data, bytes);
            *size = bytes;
        }
        IMFMediaBuffer_Unlock(buffer);
    }
    RELEASE(buffer);
    return hr;
}

// Returns 1 if there is no encoded picture yet, and 2 to ask again.
int32_t dt_video_output(DTVideo *v, const void **data, uint32_t *size, int64_t *pts,
        const void **config, uint32_t *config_size) {
    HRESULT hr;
    if (v->events) {
        hr = dt_events(v);
        if (FAILED(hr)) return hr;
        if (!v->ready) return S_FALSE;
        v->ready--;
    }
    MFT_OUTPUT_STREAM_INFO info;
    MFT_OUTPUT_DATA_BUFFER output = { .dwStreamID = v->out };
    IMFSample *own = NULL;
    DWORD status = 0;
    hr = IMFTransform_GetOutputStreamInfo(v->encoder, v->out, &info);
    if (SUCCEEDED(hr) && !(info.dwFlags & (MFT_OUTPUT_STREAM_PROVIDES_SAMPLES | MFT_OUTPUT_STREAM_CAN_PROVIDE_SAMPLES))) {
        IMFMediaBuffer *buffer = NULL;
        hr = mf.MFCreateSample(&own);
        if (SUCCEEDED(hr)) hr = mf.MFCreateMemoryBuffer(info.cbSize ? info.cbSize : (DWORD)(v->width * v->height * 2), &buffer);
        if (SUCCEEDED(hr)) hr = IMFSample_AddBuffer(own, buffer);
        RELEASE(buffer);
        output.pSample = own;
    }
    if (SUCCEEDED(hr)) hr = IMFTransform_ProcessOutput(v->encoder, 0, 1, &output, &status);
    if (hr == S_OK) hr = output.pSample ? dt_take(v, output.pSample, size, pts) : E_UNEXPECTED;
    RELEASE(output.pEvents);
    if (output.pSample != own) RELEASE(output.pSample);
    RELEASE(own);
    if (hr == MF_E_TRANSFORM_NEED_MORE_INPUT) return S_FALSE;
    if (hr == MF_E_TRANSFORM_STREAM_CHANGE) {
        IMFMediaType *type = NULL;
        hr = IMFTransform_GetOutputAvailableType(v->encoder, v->out, 0, &type);
        if (SUCCEEDED(hr)) hr = IMFTransform_SetOutputType(v->encoder, v->out, type, 0);
        RELEASE(type);
        return SUCCEEDED(hr) ? 2 : hr;
    }
    if (FAILED(hr)) return hr;
    if (!v->configuration) {
        IMFMediaType *type = NULL;
        if (SUCCEEDED(IMFTransform_GetOutputCurrentType(v->encoder, v->out, &type)))
            IMFMediaType_GetAllocatedBlob(type, &MF_MT_MPEG_SEQUENCE_HEADER, &v->configuration, &v->configuration_size);
        RELEASE(type);
    }
    *data = v->encoded;
    *config = v->configuration;
    *config_size = v->configuration_size;
    return S_OK;
}
