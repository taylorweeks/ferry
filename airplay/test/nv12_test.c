// gcc -O2 -o /tmp/nv12 airplay/test/nv12_test.c && /tmp/nv12
#include "../internal/airplay/nv12.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

typedef uint8_t BYTE;
static void original(const BYTE *rgb, int w, int h, BYTE *nv12) { // one pixel at a time
    BYTE *uv = nv12 + w * h;
    for (int y = 0; y < h; y += 2) {
        for (int x = 0; x < w; x += 2) {
            int r = 0, g = 0, b = 0;
            for (int row = 0; row < 2; row++) {
                for (int col = 0; col < 2; col++) {
                    int pixel = (y + row) * w + x + col;
                    const BYTE *bgra = rgb + 4 * pixel;
                    nv12[pixel] = 16 + ((47 * bgra[2] + 157 * bgra[1] + 16 * bgra[0] + 128) >> 8);
                    r += bgra[2]; g += bgra[1]; b += bgra[0];
                }
            }
            uv[x + y / 2 * w] = 128 + ((-26 * r - 86 * g + 112 * b + 512) >> 10);
            uv[x + y / 2 * w + 1] = 128 + ((112 * r - 102 * g - 10 * b + 512) >> 10);
        }
    }
}
static double ms(void) { struct timespec t; clock_gettime(CLOCK_MONOTONIC, &t); return t.tv_sec * 1e3 + t.tv_nsec / 1e6; }
int main(void) {
    int W = 1920, H = 1080;
    BYTE *in = malloc(W * H * 16), *a = malloc(W * H * 4), *b = malloc(W * H * 4);
    for (int round = 0; round < 60; round++) {
        int w = 2 + rand() % 120 * 2, h = 2 + rand() % 40 * 2;
        for (int i = 0; i < w * h * 4; i++) in[i] = round % 3 ? rand() : (rand() & 1) * 255;
        original(in, w, h, a); dt_nv12(in, w, h, b);
        if (memcmp(a, b, w * h * 3 / 2)) { printf("MISMATCH %dx%d\n", w, h); return 1; }
        int hw = w / 2, hh = h / 2; dt_half(in, b, hw, hh);
        for (int y = 0; y < hh; y++) for (int x = 0; x < hw; x++) for (int k = 0; k < 4; k++) {
            const BYTE *p = in + (y * 2 * w + x * 2) * 4 + k, *q = p + w * 4;
            int want = (((p[0] + q[0] + 1) >> 1) + ((p[4] + q[4] + 1) >> 1) + 1) >> 1;
            if (b[(y * hw + x) * 4 + k] != want) { printf("HALF MISMATCH\n"); return 1; }
        }
    }
    for (int round = 0; round < 60; round++) { // a plain color stays, and a ramp stays smooth
        int sw = 2 + rand() % 300, sh = 2 + rand() % 200, w = 2 + rand() % 200, h = 2 + rand() % 200;
        void *room = malloc(dt_resize_room(sw, w));
        for (int i = 0; i < sw * sh; i++) { in[i * 4] = 7; in[i * 4 + 1] = 255; in[i * 4 + 2] = (i % sw) * 255 / (sw - 1); in[i * 4 + 3] = (i / sw) * 255 / (sh - 1); }
        dt_resize(in, sw, sh, b, w, h, w * 4, room);
        for (int i = 0; i < w * h; i++) {
            double x = (i % w + 0.5) * sw / w - 0.5, y = (i / w + 0.5) * sh / h - 0.5;
            x = x < 0 ? 0 : x > sw - 1 ? sw - 1 : x; y = y < 0 ? 0 : y > sh - 1 ? sh - 1 : y;
            double dx = b[i * 4 + 2] - x * 255 / (sw - 1), dy = b[i * 4 + 3] - y * 255 / (sh - 1);
            double most = 3 + 2.0 * 255 / 128 / (sw < sh ? sw - 1 : sh - 1);
            if (b[i * 4] != 7 || b[i * 4 + 1] != 255 || dx > most || dx < -most || dy > most || dy < -most) { printf("RESIZE MISMATCH %d %d to %d %d at %d: %g %g\n", sw, sh, w, h, i, dx, dy); return 1; }
        }
        free(room);
    }
    for (int i = 0; i < W * H * 16; i++) in[i] = rand();
    double t = ms(); for (int i = 0; i < 60; i++) original(in, W, H, a); double t1 = ms();
    for (int i = 0; i < 60; i++) dt_nv12(in, W, H, b); double t2 = ms();
    for (int i = 0; i < 60; i++) dt_half(in, b, W, H); double t3 = ms();
    void *room = malloc(dt_resize_room(2560, W));
    for (int i = 0; i < 60; i++) dt_resize(in, 2560, 1440, b, W, H, W * 4, room); double t4 = ms();
    printf("identical. 1080p convert: %.2f ms the simple way, %.2f ms here. 4K to 1080p: %.2f ms. 1440p to 1080p: %.2f ms\n", (t1 - t) / 60, (t2 - t1) / 60, (t3 - t2) / 60, (t4 - t3) / 60);
}
