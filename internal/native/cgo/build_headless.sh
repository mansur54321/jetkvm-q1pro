#!/bin/sh
# Build the lightweight headless native static library (no LVGL / screen assets).
set -eu
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
sdk=${BUILDKIT_PATH:-/opt/jetkvm-native-buildkit}
target=arm-rockchip830-linux-uclibcgnueabihf
cc=$sdk/bin/$target-gcc
ar=$sdk/bin/$target-ar
sysroot=$sdk/$target/sysroot

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cflags="-std=gnu11 -Os -ffunction-sections -fdata-sections -Wall -Wno-unused-parameter -D_GNU_SOURCE --sysroot=$sysroot -I$here -I$sysroot/usr/include"
for src in video.c edid.c log_handler.c ctrl_headless.c; do
    "$cc" $cflags -c "$here/$src" -o "$work/${src%.c}.o"
done

mkdir -p "$here/lib"
rm -f "$here/lib/libjknative_headless.a"
"$ar" rcs "$here/lib/libjknative_headless.a" "$work"/*.o
echo "Built $here/lib/libjknative_headless.a ($(stat -c%s "$here/lib/libjknative_headless.a") bytes)"
