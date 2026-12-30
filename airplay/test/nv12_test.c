// gcc -O2 -o /tmp/nv12 airplay/test/nv12_test.c && /tmp/nv12
#include "../internal/airplay/nv12.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

typedef uint8_t BYTE;
static void original(const BYTE *rgb, int w, int h, BYTE *nv12) { // doubletake's loop
    BYTE *uv = nv12 + w * h;
    for (int y = 0; y < h; y += 2) {
        for (int x = 0; x < w; x += 2) {
            int r = 0, g = 0, b = 0;
            for (int row = 0; row < 2; row++) {
                for (int col = 0; col < 2; col++) {
                    int pixel = (y + row) * w + x + col;
                    const BYTE *bgra = rgb + 4 * pixel;
                    nv12[pixel] = 16 + ((66 * bgra[2] + 129 * bgra[1] + 25 * bgra[0] + 128) >> 8);
                    r += bgra[2]; g += bgra[1]; b += bgra[0];
                }
            }
            uv[x + y / 2 * w] = 128 + ((-38 * r - 74 * g + 112 * b + 512) >> 10);
            uv[x + y / 2 * w + 1] = 128 + ((112 * r - 94 * g - 18 * b + 512) >> 10);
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
    for (int i = 0; i < W * H * 16; i++) in[i] = rand();
    double t = ms(); for (int i = 0; i < 60; i++) original(in, W, H, a); double t1 = ms();
    for (int i = 0; i < 60; i++) dt_nv12(in, W, H, b); double t2 = ms();
    for (int i = 0; i < 60; i++) dt_half(in, b, W, H); double t3 = ms();
    printf("identical. 1080p convert: %.2f ms before, %.2f ms now. 4K to 1080p: %.2f ms\n", (t1 - t) / 60, (t2 - t1) / 60, (t3 - t2) / 60);
}
