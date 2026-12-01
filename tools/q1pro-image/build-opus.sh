#!/bin/sh
# Build fixed-point ARMv7 libopus for full-band 48 kHz stereo WebRTC audio on Q1 Pro.
set -eu
: "${BUILDKIT_PATH:=/opt/jetkvm-native-buildkit}"
archive=$(realpath "${1:?path to opus-1.5.2.tar.gz}")
out=$(realpath -m "${2:?output path for libopus.so.0}")
printf '%s  %s\n' 65c1d2f78b9f2fb20082c38cbe47c951ad5839345876e46941612ee87f9a7ce1 "$archive" | sha256sum -c -
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
tar -xf "$archive" -C "$work"
cd "$work/opus-1.5.2"
target=arm-rockchip830-linux-uclibcgnueabihf
export SOURCE_DATE_EPOCH=1 PATH="$BUILDKIT_PATH/bin:$PATH"
CFLAGS="-Os -mfpu=neon -mfloat-abi=hard" \
./configure --host="$target" --prefix=/usr \
    --enable-fixed-point --enable-shared --disable-static \
    --disable-extra-programs --disable-doc >/dev/null
make -j"$(nproc)" >/dev/null
lib=$(find .libs -maxdepth 1 -name 'libopus.so.0.*' -type f | head -n 1)
[ -n "$lib" ]
"$target-strip" --strip-unneeded "$lib"
mkdir -p "$(dirname "$out")"
install -m 0755 "$lib" "$out"
