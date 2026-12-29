#!/usr/bin/env sh
# Packaged as a native library, but executed as an arm64 executable.
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$ROOT/build"
out="$ROOT/build/libm2od_core.so"

# Use Bionic's resolver on Android. A broken installed toolchain must fail
# the build, not silently ship the Linux fallback.
clang=
if [ "${M2OD_LINUX_STATIC:-0}" != 1 ]; then
  sdk=${ANDROID_SDK_ROOT:-${ANDROID_HOME:-"$HOME/Library/Android/sdk"}}
  ndk=${ANDROID_NDK_HOME:-"$sdk/ndk/28.2.13676358"}
  for cc in "$ndk"/toolchains/llvm/prebuilt/*/bin/aarch64-linux-android29-clang; do
    if [ -x "$cc" ]; then
      clang=$cc
      break
    fi
  done
fi
export GOARCH=arm64
if [ -n "$clang" ]; then
  export GOOS=android CGO_ENABLED=1 CC="$clang"
else
  export GOOS=linux CGO_ENABLED=0
fi
echo "Building m2od-core for $GOOS/$GOARCH (CGO_ENABLED=$CGO_ENABLED)"
go build -C "$ROOT" -trimpath -ldflags="-s -w" -o "$out" ./cmd/m2od-core
ls -lh "$out"
