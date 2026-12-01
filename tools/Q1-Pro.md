# Q1 Pro port notes

The port targets the OrayBox XRK-Q1Pro with an RV1106 and factory system `1.0.0_87160a`. The stable build starts JetKVM under BusyBox and uses the board's stock `5.10.160-android` kernel, hardware firmware and compatible drivers. The device runs in headless mode, with the browser providing the control interface.

## Hardware paths

- **Video.** The LT7911D receives USB-C DisplayPort. The Rockchip CIF driver delivers YUYV (`RK_FMT_YUV422_YUYV`) DMA buffers (4-buffer pool at `<=1080p`, 3-buffer pool at `>1080p` with `RefBufShare`) to Rockit VENC (`H264E_PROFILE_MAIN` with 4x4 transform matched to WebRTC `4d001f`, or H.265 Main). At most one capture buffer is kept in flight in VENC while incoming V4L2 frames recycle non-blocking, CSI size/overflow errors flush the capture ring, and ring-buffer cache sync tracks each packet's exact DMABUF offset and wrap-around boundary.
- **Audio.** The `rockchipdpin` ALSA capture device supplies 16-bit stereo PCM encoded to full-band 48 kHz stereo Opus (`libopus.so.0`, 128 kbps, in-band FEC) with G.722 and PCMU fallbacks. An adaptive 4-point Catmull-Rom stereo resampler automatically tracks the real HDMI/I2S slave clock (e.g. 44.1 kHz from iPadOS) and resamples smoothly to 48 kHz (50.00 pkt/s) while bypassing at 48 kHz.
- **HID.** The Linux USB gadget exposes an eight-byte keyboard, absolute and relative mice, a 7-byte multi-touch digitizer touchscreen (`hid.usb1`, mutually exclusive with absolute mouse), and device presets for PC, Android, and iOS/iPadOS with live ConfigFS UDC rebind, mouse motion coalescing, and full-brightness LAN Pointer Lock.
- **Networking.** Ethernet (with deterministic locally administered MAC derivation when the kernel assigns a random MAC) and Wi-Fi (with `aic8800_fdrv` power-save disabled) run locally. WireGuard uses a batched 32-packet userspace netstack TUN with SRTP `AES128_CM_HMAC_SHA1_80` priority, adaptive WebRTC playout-delay (`0..10 ms` LAN, `10..40 ms` tunneled), and optional HTTPS (port 443) with SNI-guarded offline self-signed TLS. Tailscale is an optional userspace add-on. The LED driver, board telemetry (RV1106 temperature, INA226, CMA, USB/HPD, LT7911D reset), and Bluetooth setup use the board GPIO, I2C, and UART resources.

| Feature | Hardware coverage |
| --- | --- |
| Local login, USB keyboard and mouse, H.264 video, DisplayPort audio | Tested on a physical XRK-Q1Pro and a Linux host |
| WireGuard | Tested with an independent peer and browser WebRTC |
| ISO download and USB CD/DVD | A 3 MB HTTPS ISO was downloaded and read back byte-for-byte by the host |
| Wi-Fi and Bluetooth | The board scanned 2.4 and 5 GHz networks and advertised the Improv service after a physical button gesture. Complete provisioning against a new network was tested in an ARM fixture |
| Android as the controlled computer | DisplayPort video worked on a OnePlus 12, but that phone did not enumerate USB |
| HTTP Range ISO and FunctionFS OS Services | Tested with a separate kernel in ARM QEMU. See [remote media notes](q1pro-remote-media/README.md) |

## Test the media and network paths

~~~sh
JETKVM_HEADLESS=1 go test -count=1 . ./internal/native
tools/tests/test-video-lifecycle.sh
tools/tests/webrtc/run.sh
tools/tests/webrtc/run.sh --clock-recovery
tools/tests/test-q1-wifi.sh
~~~

See the [R4 feature guide](Q1-Pro-R4.md), [LED states](q1pro-image/leds.md), [USB development guide](q1pro-usb/README.md), and [headless boot tests](q1pro-system-test/README.md).
