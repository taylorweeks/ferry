#!/bin/sh
# Builds Ferry.exe. GitHub gives each build it publishes a number in BUILD.
# One without a number neither installs nor updates itself.
# Needs Go 1.25 or newer and a MinGW-w64 C compiler
# (MSYS2 on Windows, or gcc-mingw-w64-x86-64 on Linux).
export GOOS=windows GOARCH=amd64 CGO_ENABLED=1 CC="${CC:-x86_64-w64-mingw32-gcc}"
export CGO_CFLAGS="${CGO_CFLAGS:--O2}"
go build -trimpath -ldflags "-s -w -H windowsgui -extldflags=-static -X main.build=$BUILD" -o Ferry.exe .
