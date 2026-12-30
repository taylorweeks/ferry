#!/bin/sh
# Builds Ferry.exe. Needs only Go 1.24 or newer; works on Windows (Git Bash), Mac or Linux.
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui" -o dist/Ferry.exe .
