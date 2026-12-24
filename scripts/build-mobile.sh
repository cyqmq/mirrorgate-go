#!/usr/bin/env bash
# Builds gomobile bindings for Android (AAR) and optionally iOS (XCFramework).
#
# Prerequisites:
#   go install golang.org/x/mobile/cmd/gomobile@latest
#   go install golang.org/x/mobile/cmd/gobind@latest
#   Android SDK + NDK (ANDROID_HOME / ANDROID_NDK_HOME) for Android
#   Xcode for iOS (macOS only)
#
# Usage:
#   scripts/build-mobile.sh            # Android AAR only
#   scripts/build-mobile.sh --ios      # Android AAR + iOS XCFramework
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

ANDROID_API="${ANDROID_API:-24}"
# gomobile prefixes the Go package name ("mirrorgate"); "com" yields
# com.mirrorgate.Mirrorgate and com.mirrorgate.Session.
JAVA_PKG="${JAVA_PKG:-com}"
OUT_DIR="${OUT_DIR:-dist}"
case "$OUT_DIR" in
  /*) ;;
  *) OUT_DIR="$ROOT/$OUT_DIR" ;;
esac

if [[ -n "${ANDROID_HOME:-}" && -z "${ANDROID_NDK_HOME:-}" ]]; then
  # Pick the newest installed NDK side by side with the SDK.
  latest_ndk="$(ls -1 "$ANDROID_HOME/ndk" 2>/dev/null | sort -V | tail -n 1 || true)"
  if [[ -n "$latest_ndk" ]]; then
    export ANDROID_NDK_HOME="$ANDROID_HOME/ndk/$latest_ndk"
  fi
fi

mkdir -p "$OUT_DIR/android"
# ffi/mobile is its own Go module so the root module stays dependency-free.
cd "$ROOT/ffi/mobile"
echo "==> gomobile bind (android, api $ANDROID_API) -> $OUT_DIR/android/mirrorgate.aar"
gomobile bind \
  -target=android \
  -androidapi "$ANDROID_API" \
  -javapkg="$JAVA_PKG" \
  -ldflags="-s -w" \
  -o "$OUT_DIR/android/mirrorgate.aar" \
  .

if [[ "${1:-}" == "--ios" ]]; then
  if [[ "$(uname -s)" != "Darwin" ]]; then
    echo "警告: iOS 绑定只能在 macOS + Xcode 上构建，已跳过。" >&2
    exit 0
  fi
  mkdir -p "$OUT_DIR/ios"
  echo "==> gomobile bind (ios) -> $OUT_DIR/ios/Mirrorgate.xcframework"
  gomobile bind \
    -target=ios \
    -ldflags="-s -w" \
    -o "$OUT_DIR/ios/Mirrorgate.xcframework" \
    .
fi

echo "完成。"
