# Changes from doubletake

`internal/airplay` comes from [doubletake](https://github.com/omarroth/doubletake), commit `456ae033578b` (10 December 2026), under the GNU LGPL 3.0 or later. See `LICENSE` and `COPYING.GPL`.

Ferry changed it in December 2026. doubletake runs on several systems, with many kinds of video and sound, for several TVs at once. Ferry only shows a Windows screen on one TV, so everything else is gone and the rest is shorter:

- Rewritten to do the same in less code: `alac.go`, `audio.go`, `client.go`, `clock.go`, `credentials.go`, `digest.go`, `discovery.go`, `events.go`, `fairplay.go`, `info.go`, `latency.go`, `pairing.go`, `plist.go`, `session.go`, `video.go`, `audio_windows.go` and `video_windows.go`.
- `video.go`: each picture is packed, encrypted and sent in one buffer that is used again, instead of being copied several times.
- `alac.go`: makes the same bytes as before in half the time.
- `session.go`: allows for Wi-Fi delays on Windows too, where doubletake only did so on Linux.
- `video_windows.c`: works with older MinGW headers, uses the faster picture conversion in `nv12.h`, and has a quicker path when the screen is exactly twice the picture size.
- `nv12.h` and `engine_test.go` are new. `test/nv12_test.c` checks `nv12.h` against the original.
- Left out: GStreamer, Linux and Mac capture, HEVC, AAC-ELD, speakers without a screen, the system keyring, the test receiver and doubletake's own tests.

The FairPlay files (`fpsap*.go` and `fairplay_*.go`), `audio_windows.c`, `saved_pairing.go` and `receiver_identity.go` are doubletake's, apart from removed lines.

`sender.go` is new. It replaces doubletake's command line and follows its pairing rules.

To change this code, edit it and run `build.sh`.
