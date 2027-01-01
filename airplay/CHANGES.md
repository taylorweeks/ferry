# Changes from doubletake

`internal/airplay` comes from [doubletake](https://github.com/omarroth/doubletake), commit `456ae033578b` (10 December 2026), under the GNU LGPL 3.0 or later. See `LICENSE` and `COPYING.GPL`.

Ferry changed it in December 2026 and January 2027. doubletake runs on several systems, with many kinds of video and sound, for several TVs at once. Ferry shows a Windows screen on one TV and a phone on Windows, so everything else is gone and the rest is shorter:

- Rewritten to do the same in less code: `alac.go`, `audio.go`, `client.go`, `clock.go`, `credentials.go`, `digest.go`, `discovery.go`, `events.go`, `fairplay.go`, `info.go`, `latency.go`, `pairing.go`, `plist.go`, `session.go`, `video.go`, `audio_windows.go` and `video_windows.go`.
- `video.go`: each picture is packed, encrypted and sent in one buffer that is used again, instead of being copied several times.
- `alac.go`: makes the same bytes as before in half the time.
- `session.go`: allows for Wi-Fi delays on Windows too, where doubletake only did so on Linux.
- `latency.go`: the picture's delay follows how long this PC and the network need, and sound on Wi-Fi starts closer to the picture.
- `screen_windows.c`: reads any of the PC's screens, and can change to another while it's on the TV.
- `pace.go` and `video_windows.go`: pictures are taken when Windows draws them, and keep that time, instead of whenever a timer fires.
- `priority_windows.go`: asks Windows to send the picture and the sound ahead of other traffic.
- `audio_windows.c`: follows the sound when it moves to other speakers, and plays a phone's sound.
- `screen_windows.c` and `video_windows.c`: read, resize and encode the screen on the graphics card, or on the processor if that doesn't work. A screen that doesn't change is hardly sent at all. Colors follow BT.709, as HD screens expect. Ferry still opens on editions of Windows without Media Foundation.
- `nv12.h` and `engine_test.go` are new. `test/nv12_test.c` checks `nv12.h` against simpler code.
- `receiver.go`, `receiver_media.go`, `speaker.go`, `sps.go`, `eld.go` and `phone_test.go` are new, and show an iPhone's screen on the PC. They use doubletake's FairPlay code from the other side. `eld.go` and `eld_tables.go` follow FFmpeg's AAC-ELD decoder (LGPL-2.1-or-later).
- Left out: GStreamer, Linux and Mac capture, HEVC, speakers without a screen, the system keyring, the test receiver and doubletake's own tests.

The FairPlay files (`fpsap*.go` and `fairplay_*.go`), `saved_pairing.go` and `receiver_identity.go` are doubletake's, apart from removed lines.

`sender.go` and `phone.go` are new. `sender.go` replaces doubletake's command line and follows its pairing rules.

To change this code, edit it and run `build.sh`.
