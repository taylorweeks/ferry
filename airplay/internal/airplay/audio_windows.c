#define COBJMACROS
#include <windows.h>
#include <initguid.h>
#include <mmdeviceapi.h>
#include <audioclient.h>
#include <avrt.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef struct DTLoopback {
    IAudioClient *client;
    IAudioCaptureClient *reader;
    HANDLE ready;
    HANDLE audio_task;
    BYTE *samples;
    size_t capacity;
    LPWSTR device; // its name, to notice when another one becomes the default
} DTLoopback;

void dt_loopback_close(DTLoopback *capture) {
    if (!capture) return;
    if (capture->client) IAudioClient_Stop(capture->client);
    if (capture->reader) IAudioCaptureClient_Release(capture->reader);
    if (capture->client) IAudioClient_Release(capture->client);
    if (capture->ready) CloseHandle(capture->ready);
    if (capture->audio_task) AvRevertMmThreadCharacteristics(capture->audio_task);
    free(capture->samples);
    CoTaskMemFree(capture->device);
    free(capture);
    CoUninitialize();
}

static HRESULT dt_loopback_device(IMMDeviceEnumerator *enumerator, IMMDevice **device, const char **stage) {
    static const ERole roles[] = { eConsole, eMultimedia };
    const HRESULT not_found = HRESULT_FROM_WIN32(ERROR_NOT_FOUND);
    *stage = "look up the default Windows playback output";
    for (size_t i = 0; i < sizeof(roles) / sizeof(roles[0]); i++) {
        HRESULT hr = IMMDeviceEnumerator_GetDefaultAudioEndpoint(enumerator, eRender, roles[i], device);
        if (hr != not_found) return hr;
    }

    // A new or redirected Windows session can have an active render device
    // before either default role is populated. Pick it only if unambiguous.
    *stage = "enumerate active Windows playback outputs";
    IMMDeviceCollection *outputs = NULL;
    HRESULT hr = IMMDeviceEnumerator_EnumAudioEndpoints(enumerator, eRender, DEVICE_STATE_ACTIVE, &outputs);
    if (FAILED(hr)) return hr;
    UINT count = 0;
    hr = IMMDeviceCollection_GetCount(outputs, &count);
    if (SUCCEEDED(hr)) {
        if (count == 1) {
            *stage = "select the active Windows playback output";
            hr = IMMDeviceCollection_Item(outputs, 0, device);
        } else {
            *stage = count == 0
                ? "no active Windows playback output; enable an output in Settings > System > Sound"
                : "no default Windows playback output; select an output in Settings > System > Sound";
            hr = not_found;
        }
    }
    IMMDeviceCollection_Release(outputs);
    return hr;
}

// Opens the device that Windows plays sound on.
static HRESULT dt_output(IAudioClient **client, LPWSTR *name, const char **stage) {
    IMMDeviceEnumerator *enumerator = NULL;
    IMMDevice *device = NULL;
    *stage = "open the Windows audio device enumerator";
    HRESULT hr = CoCreateInstance(&CLSID_MMDeviceEnumerator, NULL, CLSCTX_ALL, &IID_IMMDeviceEnumerator, (void **)&enumerator);
    if (SUCCEEDED(hr)) hr = dt_loopback_device(enumerator, &device, stage);
    if (SUCCEEDED(hr)) hr = IMMDevice_GetId(device, name);
    if (SUCCEEDED(hr) && client) {
        *stage = "activate the Windows playback output";
        hr = IMMDevice_Activate(device, &IID_IAudioClient, CLSCTX_ALL, NULL, (void **)client);
    }
    if (device) IMMDevice_Release(device);
    if (enumerator) IMMDeviceEnumerator_Release(enumerator);
    return hr;
}

// dt_output_moved reports if Windows now plays sound somewhere else.
static BOOL dt_output_moved(LPCWSTR name) {
    LPWSTR now = NULL;
    const char *stage;
    BOOL moved = SUCCEEDED(dt_output(NULL, &now, &stage)) && wcscmp(now, name);
    CoTaskMemFree(now);
    return moved;
}

int dt_loopback_moved(DTLoopback *capture) { return dt_output_moved(capture->device); }

DTLoopback *dt_loopback_open(int32_t *status, const char **stage, uint32_t *scheduler_error) {
    *stage = "initialize Windows COM";
    HRESULT hr = CoInitializeEx(NULL, COINIT_MULTITHREADED);
    if (FAILED(hr)) {
        *status = hr;
        return NULL;
    }
    *stage = "allocate loopback capture";
    DTLoopback *capture = calloc(1, sizeof(*capture));
    if (!capture) {
        CoUninitialize();
        *status = E_OUTOFMEMORY;
        return NULL;
    }
    hr = dt_output(&capture->client, &capture->device, stage);
    if (FAILED(hr)) goto fail;

    WAVEFORMATEX format = { WAVE_FORMAT_PCM, 2, 44100, 44100 * 4, 4, 16, 0 };
    DWORD flags = AUDCLNT_STREAMFLAGS_LOOPBACK | AUDCLNT_STREAMFLAGS_EVENTCALLBACK |
        AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM | AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY;
    *stage = "initialize stereo 44.1 kHz loopback on the Windows playback output";
    hr = IAudioClient_Initialize(capture->client, AUDCLNT_SHAREMODE_SHARED, flags, 0, 0, &format, NULL);
    if (FAILED(hr)) goto fail;
    *stage = "create the WASAPI capture event";
    capture->ready = CreateEventW(NULL, FALSE, FALSE, NULL);
    if (!capture->ready) {
        hr = HRESULT_FROM_WIN32(GetLastError());
        goto fail;
    }
    *stage = "register the WASAPI capture event";
    hr = IAudioClient_SetEventHandle(capture->client, capture->ready);
    if (FAILED(hr)) goto fail;
    *stage = "get the WASAPI capture service";
    hr = IAudioClient_GetService(capture->client, &IID_IAudioCaptureClient, (void **)&capture->reader);
    if (FAILED(hr)) goto fail;

    // Keep endpoint servicing timely while desktop capture and encoding use
    // the same CPUs. The audio service can be unavailable in some guests.
    DWORD task_index = 0;
    capture->audio_task = AvSetMmThreadCharacteristicsW(L"Audio", &task_index);
    if (!capture->audio_task) *scheduler_error = GetLastError();

    *stage = "start WASAPI capture on the Windows playback output";
    hr = IAudioClient_Start(capture->client);
    if (FAILED(hr)) goto fail;
    return capture;

fail:
    *status = hr;
    dt_loopback_close(capture);
    return NULL;
}

// GetBuffer returns an absolute performance-counter timestamp in units of
// 100 ns for the first frame. Return its age only if the timestamp is valid.
int32_t dt_loopback_pull(DTLoopback *capture, const void **bytes, int *size,
        int64_t *age, int *timestamp_valid, int *discontinuity) {
    UINT32 frames = 0;
    HRESULT hr = IAudioCaptureClient_GetNextPacketSize(capture->reader, &frames);
    if (FAILED(hr)) return hr;
    if (!frames) {
        WaitForSingleObject(capture->ready, 10);
        hr = IAudioCaptureClient_GetNextPacketSize(capture->reader, &frames);
        if (FAILED(hr) || !frames) return hr;
    }
    DWORD flags = 0;
    UINT64 qpc = 0;
    BYTE *data = NULL;
    hr = IAudioCaptureClient_GetBuffer(capture->reader, &data, &frames, &flags, NULL, &qpc);
    if (hr == AUDCLNT_E_BUFFER_ERROR) {
        // The buffer was unavailable this pass. Continue on the next event.
        WaitForSingleObject(capture->ready, 10);
        return S_FALSE;
    }
    if (FAILED(hr) || !frames) return hr;
    size_t length = (size_t)frames * 4;
    if (length > capture->capacity) {
        BYTE *new_samples = realloc(capture->samples, length);
        if (!new_samples) {
            IAudioCaptureClient_ReleaseBuffer(capture->reader, frames);
            return E_OUTOFMEMORY;
        }
        capture->samples = new_samples;
        capture->capacity = length;
    }
    if (flags & AUDCLNT_BUFFERFLAGS_SILENT) memset(capture->samples, 0, length);
    else memcpy(capture->samples, data, length);
    *bytes = capture->samples;
    *size = (int)length;
    *discontinuity = (flags & AUDCLNT_BUFFERFLAGS_DATA_DISCONTINUITY) != 0;
    LARGE_INTEGER now, frequency;
    if (!(flags & AUDCLNT_BUFFERFLAGS_TIMESTAMP_ERROR) && qpc &&
        QueryPerformanceCounter(&now) && QueryPerformanceFrequency(&frequency)) {
        int64_t ticks = (now.QuadPart / frequency.QuadPart) * 10000000LL +
            (now.QuadPart % frequency.QuadPart) * 10000000LL / frequency.QuadPart;
        *age = ticks - (int64_t)qpc;
        *timestamp_valid = 1;
    }
    return IAudioCaptureClient_ReleaseBuffer(capture->reader, frames);
}

// ---- playing ----

typedef struct DTPlayback {
    IAudioClient *client;
    IAudioRenderClient *writer;
    HANDLE ready, task;
    UINT32 room; // how much may wait in Windows
    LPWSTR device;
} DTPlayback;

void dt_playback_close(DTPlayback *p) {
    if (!p) return;
    if (p->client) IAudioClient_Stop(p->client);
    if (p->writer) IAudioRenderClient_Release(p->writer);
    if (p->client) IAudioClient_Release(p->client);
    if (p->ready) CloseHandle(p->ready);
    if (p->task) AvRevertMmThreadCharacteristics(p->task);
    CoTaskMemFree(p->device);
    free(p);
    CoUninitialize();
}

int dt_playback_moved(DTPlayback *p) { return dt_output_moved(p->device); }

// Opens the speakers for stereo floats at their own rate, with as little
// waiting in Windows as it allows.
DTPlayback *dt_playback_open(int32_t *status, const char **stage, int *rate, int *size) {
    *stage = "initialize Windows COM";
    *status = CoInitializeEx(NULL, COINIT_MULTITHREADED);
    if (FAILED(*status)) return NULL;
    DTPlayback *p = calloc(1, sizeof(*p));
    if (!p) {
        CoUninitialize();
        *status = E_OUTOFMEMORY;
        return NULL;
    }
    WAVEFORMATEX *mix = NULL;
    HRESULT hr = dt_output(&p->client, &p->device, stage);
    if (SUCCEEDED(hr)) {
        *stage = "set up the speakers";
        hr = IAudioClient_GetMixFormat(p->client, &mix);
    }
    if (SUCCEEDED(hr)) {
        *rate = mix->nSamplesPerSec;
        WAVEFORMATEX format = { WAVE_FORMAT_IEEE_FLOAT, 2, mix->nSamplesPerSec, mix->nSamplesPerSec * 8, 8, 32, 0 };
        hr = IAudioClient_Initialize(p->client, AUDCLNT_SHAREMODE_SHARED, AUDCLNT_STREAMFLAGS_EVENTCALLBACK |
            AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM | AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY, 0, 0, &format, NULL);
    }
    CoTaskMemFree(mix);
    if (SUCCEEDED(hr)) hr = IAudioClient_GetBufferSize(p->client, &p->room);
    REFERENCE_TIME period;
    if (SUCCEEDED(hr) && SUCCEEDED(IAudioClient_GetDevicePeriod(p->client, &period, NULL))) {
        *size = p->room;
        UINT32 enough = (UINT32)(period * 2 * *rate / 10000000); // it takes one of them at a time
        if (enough && enough < p->room) p->room = enough;
    }
    if (SUCCEEDED(hr) && !(p->ready = CreateEventW(NULL, FALSE, FALSE, NULL))) hr = HRESULT_FROM_WIN32(GetLastError());
    if (SUCCEEDED(hr)) hr = IAudioClient_SetEventHandle(p->client, p->ready);
    if (SUCCEEDED(hr)) hr = IAudioClient_GetService(p->client, &IID_IAudioRenderClient, (void **)&p->writer);
    if (SUCCEEDED(hr)) {
        DWORD index = 0;
        p->task = AvSetMmThreadCharacteristicsW(L"Pro Audio", &index);
        hr = IAudioClient_Start(p->client);
    }
    if (SUCCEEDED(hr)) return p;
    *status = hr;
    dt_playback_close(p);
    return NULL;
}

// Waits until the speakers want more, and says where to put how many frames.
int32_t dt_playback_wait(DTPlayback *p, float **to, int *frames) {
    UINT32 waiting = 0;
    *frames = 0;
    WaitForSingleObject(p->ready, 100);
    HRESULT hr = IAudioClient_GetCurrentPadding(p->client, &waiting);
    if (FAILED(hr) || waiting >= p->room) return hr;
    *frames = p->room - waiting;
    return IAudioRenderClient_GetBuffer(p->writer, *frames, (BYTE **)to);
}

int32_t dt_playback_done(DTPlayback *p, int frames) { return IAudioRenderClient_ReleaseBuffer(p->writer, frames, 0); }
