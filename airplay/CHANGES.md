# Changes from doubletake

`internal/airplay` is from [doubletake](https://github.com/omarroth/doubletake), commit `456ae033578b` (10 December 2026), under the GNU LGPL 3.0 or later. See `LICENSE` and `COPYING.GPL`.

Changed by Ferry in December 2026:

- Kept only the files a Windows build without GStreamer uses, and left out the tests, the test receiver, the system keyring and the optional FDK-AAC sound encoder.
- `capture_nogst_windows.c`: works with older MinGW headers, uses the faster picture conversion in `nv12.h`, and has a quicker path when the screen is exactly twice the picture size.
- `nv12.h` is new. `test/nv12_test.c` checks it against the original.

`sender.go` is new. It replaces doubletake's command line and follows its pairing rules.

To use a different version of doubletake, replace the files here and run `build.sh`.
