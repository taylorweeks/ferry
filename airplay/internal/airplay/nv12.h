// Resizes the screen, and turns it into the kind of picture that video encoders take.
#ifndef FERRY_NV12_H
#define FERRY_NV12_H

#include <stdint.h>
#include <stddef.h>
#include <string.h>
#ifdef __SSE2__
#include <emmintrin.h>
#endif

static inline uint8_t dt_luma(const uint8_t *p) {
    return 16 + ((47 * p[2] + 157 * p[1] + 16 * p[0] + 128) >> 8);
}

#ifdef __SSE2__
typedef struct { __m128i b, g, r; } dt_bgr;

// Splits 8 BGRA pixels into 16-bit blue, green and red.
static inline dt_bgr dt_split(const uint8_t *p) {
    const __m128i low = _mm_set1_epi32(255);
    __m128i a = _mm_loadu_si128((const __m128i *)p), c = _mm_loadu_si128((const __m128i *)(p + 16));
    dt_bgr o;
    o.b = _mm_packs_epi32(_mm_and_si128(a, low), _mm_and_si128(c, low));
    o.g = _mm_packs_epi32(_mm_and_si128(_mm_srli_epi32(a, 8), low), _mm_and_si128(_mm_srli_epi32(c, 8), low));
    o.r = _mm_packs_epi32(_mm_and_si128(_mm_srli_epi32(a, 16), low), _mm_and_si128(_mm_srli_epi32(c, 16), low));
    return o;
}

static inline __m128i dt_luma8(dt_bgr p) {
    __m128i y = _mm_add_epi16(_mm_mullo_epi16(p.r, _mm_set1_epi16(47)), _mm_mullo_epi16(p.g, _mm_set1_epi16(157)));
    y = _mm_add_epi16(y, _mm_add_epi16(_mm_mullo_epi16(p.b, _mm_set1_epi16(16)), _mm_set1_epi16(128)));
    return _mm_add_epi16(_mm_srli_epi16(y, 8), _mm_set1_epi16(16));
}

// k holds two 16-bit factors, for a and b.
static inline __m128i dt_mix(__m128i a, __m128i b, int ka, int kb) {
    return _mm_madd_epi16(_mm_or_si128(a, _mm_slli_epi32(b, 16)), _mm_set1_epi32(kb * 65536 + (ka & 0xffff)));
}

// Four 2x2 blocks to four interleaved chroma pairs, as 16-bit values.
static inline __m128i dt_chroma8(dt_bgr t, dt_bgr u) {
    const __m128i one = _mm_set1_epi16(1), half = _mm_set1_epi32(512), mid = _mm_set1_epi32(128);
    __m128i r = _mm_madd_epi16(_mm_add_epi16(t.r, u.r), one);
    __m128i g = _mm_madd_epi16(_mm_add_epi16(t.g, u.g), one);
    __m128i b = _mm_madd_epi16(_mm_add_epi16(t.b, u.b), one);
    __m128i cb = _mm_add_epi32(dt_mix(r, g, -26, -86), _mm_add_epi32(dt_mix(b, b, 112, 0), half));
    __m128i cr = _mm_add_epi32(dt_mix(g, b, -102, -10), _mm_add_epi32(dt_mix(r, r, 112, 0), half));
    cb = _mm_add_epi32(_mm_srai_epi32(cb, 10), mid);
    cr = _mm_add_epi32(_mm_srai_epi32(cr, 10), mid);
    return _mm_or_si128(cb, _mm_slli_epi32(cr, 16));
}
#endif

// BGRA to studio-range BT.709 NV12. Width and height must be even.
static void dt_nv12(const uint8_t *bgra, int w, int h, uint8_t *nv12) {
    uint8_t *uv = nv12 + (size_t)w * h;
    for (int y = 0; y < h; y += 2) {
        const uint8_t *s0 = bgra + (size_t)y * w * 4, *s1 = s0 + (size_t)w * 4;
        uint8_t *y0 = nv12 + (size_t)y * w, *y1 = y0 + w, *c = uv + (size_t)y / 2 * w;
        int x = 0;
#ifdef __SSE2__
        for (; x + 16 <= w; x += 16) {
            dt_bgr a = dt_split(s0 + x * 4), b = dt_split(s0 + x * 4 + 32);
            dt_bgr d = dt_split(s1 + x * 4), e = dt_split(s1 + x * 4 + 32);
            _mm_storeu_si128((__m128i *)(y0 + x), _mm_packus_epi16(dt_luma8(a), dt_luma8(b)));
            _mm_storeu_si128((__m128i *)(y1 + x), _mm_packus_epi16(dt_luma8(d), dt_luma8(e)));
            _mm_storeu_si128((__m128i *)(c + x), _mm_packus_epi16(dt_chroma8(a, d), dt_chroma8(b, e)));
        }
#endif
        for (; x < w; x += 2) {
            const uint8_t *p[4] = {s0 + x * 4, s0 + x * 4 + 4, s1 + x * 4, s1 + x * 4 + 4};
            int r = 0, g = 0, b = 0;
            for (int i = 0; i < 4; i++) { b += p[i][0]; g += p[i][1]; r += p[i][2]; }
            y0[x] = dt_luma(p[0]); y0[x + 1] = dt_luma(p[1]);
            y1[x] = dt_luma(p[2]); y1[x + 1] = dt_luma(p[3]);
            c[x] = 128 + ((-26 * r - 86 * g + 112 * b + 512) >> 10);
            c[x + 1] = 128 + ((112 * r - 102 * g - 10 * b + 512) >> 10);
        }
    }
}

// Averages each 2x2 block of a BGRA picture that is 2w by 2h.
static void dt_half(const uint8_t *src, uint8_t *dst, int w, int h) {
    for (int y = 0; y < h; y++) {
        const uint8_t *s0 = src + (size_t)y * 2 * w * 8, *s1 = s0 + (size_t)w * 8;
        uint8_t *d = dst + (size_t)y * w * 4;
        int x = 0;
#ifdef __SSE2__
        for (; x + 4 <= w; x += 4) {
            __m128i a = _mm_avg_epu8(_mm_loadu_si128((const __m128i *)(s0 + x * 8)), _mm_loadu_si128((const __m128i *)(s1 + x * 8)));
            __m128i b = _mm_avg_epu8(_mm_loadu_si128((const __m128i *)(s0 + x * 8 + 16)), _mm_loadu_si128((const __m128i *)(s1 + x * 8 + 16)));
            __m128 fa = _mm_castsi128_ps(a), fb = _mm_castsi128_ps(b);
            __m128i even = _mm_castps_si128(_mm_shuffle_ps(fa, fb, 0x88)), odd = _mm_castps_si128(_mm_shuffle_ps(fa, fb, 0xdd));
            _mm_storeu_si128((__m128i *)(d + x * 4), _mm_avg_epu8(even, odd));
        }
#endif
        for (; x < w; x++)
            for (int k = 0; k < 4; k++)
                d[x * 4 + k] = (((s0[x * 8 + k] + s1[x * 8 + k] + 1) >> 1) + ((s0[x * 8 + 4 + k] + s1[x * 8 + 4 + k] + 1) >> 1) + 1) >> 1;
    }
}

// Where one output pixel comes from: pixel left and the one after it.
typedef struct { uint16_t weights[8]; } dt_blend;

// Finds the source of pixel i when size becomes to. part counts in 1/128.
static inline int dt_source(int i, int size, int to, int *part) {
    int64_t at = (2 * (int64_t)i + 1) * size * 64 / to - 64;
    if (at < 0) at = 0;
    int left = (int)(at >> 7);
    *part = (int)(at & 127);
    if (left < size - 1) return left;
    *part = 128;
    return size - 2;
}

static size_t dt_resize_room(int sw, int w) { return (size_t)w * (sizeof(dt_blend) + sizeof(int)) + (size_t)sw * 4; }

// Resizes a BGRA picture by blending the four nearest pixels. step is the
// length of an output row in bytes, and room comes from dt_resize_room.
static void dt_resize(const uint8_t *src, int sw, int sh, uint8_t *dst, int w, int h, size_t step, void *room) {
    dt_blend *blend = room;
    int *lefts = (int *)(blend + w);
    uint8_t *row = (uint8_t *)(lefts + w);
    for (int x = 0; x < w; x++) {
        int part;
        lefts[x] = dt_source(x, sw, w, &part) * 4;
        for (int k = 0; k < 8; k++) blend[x].weights[k] = k < 4 ? 128 - part : part;
    }
    for (int y = 0; y < h; y++) {
        int part, top = dt_source(y, sh, h, &part), x = 0;
        const uint8_t *a = src + (size_t)top * sw * 4, *b = a + (size_t)sw * 4;
        uint8_t *out = dst + y * step;
#ifdef __SSE2__
        const __m128i zero = _mm_setzero_si128(), half = _mm_set1_epi16(64);
        const __m128i fa = _mm_set1_epi16(128 - part), fb = _mm_set1_epi16(part);
        for (; x + 4 <= sw; x += 4) {
            __m128i p = _mm_loadu_si128((const __m128i *)(a + x * 4)), q = _mm_loadu_si128((const __m128i *)(b + x * 4));
            __m128i lo = _mm_add_epi16(_mm_mullo_epi16(_mm_unpacklo_epi8(p, zero), fa), _mm_mullo_epi16(_mm_unpacklo_epi8(q, zero), fb));
            __m128i hi = _mm_add_epi16(_mm_mullo_epi16(_mm_unpackhi_epi8(p, zero), fa), _mm_mullo_epi16(_mm_unpackhi_epi8(q, zero), fb));
            _mm_storeu_si128((__m128i *)(row + x * 4), _mm_packus_epi16(_mm_srli_epi16(_mm_add_epi16(lo, half), 7), _mm_srli_epi16(_mm_add_epi16(hi, half), 7)));
        }
#endif
        for (x *= 4; x < sw * 4; x++) row[x] = (a[x] * (128 - part) + b[x] * part + 64) >> 7;
        for (x = 0; x < w; x++) {
            const uint8_t *p = row + lefts[x];
#ifdef __SSE2__
            __m128i v = _mm_mullo_epi16(_mm_unpacklo_epi8(_mm_loadl_epi64((const __m128i *)p), zero), _mm_loadu_si128((const __m128i *)blend[x].weights));
            v = _mm_srli_epi16(_mm_add_epi16(_mm_add_epi16(v, _mm_srli_si128(v, 8)), half), 7);
            uint32_t pixel = (uint32_t)_mm_cvtsi128_si32(_mm_packus_epi16(v, v));
            memcpy(out + x * 4, &pixel, 4);
#else
            for (int k = 0; k < 4; k++) out[x * 4 + k] = (p[k] * blend[x].weights[0] + p[k + 4] * blend[x].weights[4] + 64) >> 7;
#endif
        }
    }
}

#endif
