#!/bin/sh
# Cross-compiles dist/ArchReuploader.exe from Linux/macOS.
set -e
cd "$(dirname "$0")"
mkdir -p dist
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -H=windowsgui" -o dist/ArchReuploader.exe ./cmd/assetmigrator
echo "OK -> dist/ArchReuploader.exe"
