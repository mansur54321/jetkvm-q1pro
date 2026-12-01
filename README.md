# JetKVM for OrayBox Q1 Pro

Local, browser-based KVM for the **OrayBox XRK-Q1Pro** (Rockchip RV1106). View the connected host's 1080p60 display, hear 48 kHz stereo audio, and control keyboard, mouse, and multi-touch HID over Ethernet, Wi-Fi, or WireGuard without an Oray account. **R20** runs headless JetKVM on the board's factory `5.10.160-android` kernel with all stock hardware drivers and firmware.

**[Download R20](https://github.com/mansur54321/jetkvm-q1pro/releases/tag/v0.1.0-q1pro.20)** · **[Installation and recovery](INSTALL.md)** · **[Build from source](BUILD.md)** · **[Report an issue](https://github.com/mansur54321/jetkvm-q1pro/issues/new)**

## Choose your installation path

| What your Q1 Pro runs today | Path | What happens to settings |
| --- | --- | --- |
| Oray factory firmware `1.0.0_87160a` | Assemble the release locally with your board's factory backup, then upload it in **System Recovery Mode** | The full installer recreates the settings volume |
| JetKVM R3–R19 from this port | Use the signed `q1-handoff` maintenance updater when you have the exact currently installed system volume | Replaces only the system volume and preserves all settings, Wi-Fi, WireGuard, and SSH host keys |
| Anything else | Check the model and firmware build before proceeding | Compatibility is unverified |

The release install kit includes the prebuilt headless ARM application (`jetkvm_app-armv7`), `libopus.so.0`, the static ARM maintenance updater (`q1-handoff-armv7`), full source, and installer tooling. The assembler uses factory components from your own backup to produce the flashable `.bin` and matched factory rollback image. Keep your backups and generated images private.

## What works on R20

- **1080p60 H.264 / H.265 video.** Hardware capture uses 4-buffer YUYV DMA (`RK_FMT_YUV422_YUYV`) into Rockit VENC with single-pass rate control (`H264E_PROFILE_MAIN` matched to WebRTC `4d001f`, or H.265 Main), exact DMABUF ring-offset cache synchronization with wrap-around handling, automatic `rkcif` CSI size/overflow ring flushing, live bitrate updates without capture teardown, RTCP PLI/FIR keyframe recovery (`~36 ms`), and full-brightness `<video>` playback with LAN HTTP Pointer Lock.
- **48 kHz stereo Opus audio with adaptive HDMI/I2S resampling.** Captures DisplayPort audio from `rockchipdpin` and encodes full-band 48 kHz stereo Opus (128 kbps, in-band FEC) with G.722 and PCMU fallbacks. An adaptive 4-point Catmull-Rom stereo resampler tracks the real HDMI/I2S slave clock (such as 44.1 kHz from iPadOS) and resamples cleanly to 48 kHz (`50.00 pkt/s`) while bypassing bit-exact at 48 kHz.
- **USB HID for PC, Android, and iOS/iPadOS.** Exposes keyboard, absolute mouse, relative mouse, and a 7-byte multi-touch digitizer touchscreen (`hid.usb1`) with ready-made device presets in **Settings → Hardware**, live ConfigFS UDC rebind (~150 ms without reboot), single-channel ordered `hidrpc` mouse coalescing, and LAN Pointer Lock with first-click suppression. Tested live with Linux hosts and iPadOS (`iOS / iPadOS` relative mouse + keyboard preset).
- **Low-latency WireGuard, Wi-Fi, Ethernet, and offline HTTPS.**
  - WireGuard uses a custom **32-packet batched** userspace netstack TUN (`internal/q1vpn/net_tun.go`), `SRTP_AES128_CM_HMAC_SHA1_80` priority for ARMv7 performance, adaptive WebRTC playout-delay (`0..10 ms` on LAN, `10..40 ms` on WireGuard/Tailscale/Cloud), automatic socket rebind on `eth0` ↔ `wlan0` switch, and optional HTTPS (port 443).
  - Ethernet derives a deterministic locally administered MAC from the hardware serial when the kernel assigns a random MAC. Dual-band Wi-Fi (`aic8800_fdrv`) runs with power-save disabled (`ps_on=0 dpsm=0`). Offline self-signed TLS works without NTP using the build-epoch clock floor and an SNI allowlist.
  - Tailscale is supported as an optional userspace add-on (`GOMEMLIMIT=40MiB`). Bluetooth Improv Wi-Fi provisioning uses the board button and UART radio.
- **Hardware telemetry and control.** **Settings → Hardware** displays live RV1106 SoC temperature, TI INA226 power/voltage, RAM/CMA headroom, USB PHY/UDC/HPD state, and cached LT7911D firmware version, plus a one-click LT7911D DisplayPort bridge reset. Irrelevant LCD and cloud OTA controls are hidden on the headless Q1 Pro.
- **Virtual media & Wake-on-LAN.** Upload an ISO/IMG or download from URL into local storage and mount as USB CD/DVD or disk. A 3 MB netboot image was verified byte-for-byte over USB on hardware.
- **Status LEDs & MCP.** Enclosure and Ethernet LEDs show boot, network, control, and pairing states. Compatible with [JetKVM MCP](https://github.com/LeeroyDing/jetkvm-mcp) over LAN and WireGuard.

On the tested board, a clean installation leaves about **44 MiB of free storage** on `rootfs_data` for settings and small images. Multi-gigabyte remote HTTP Range ISO streaming and FunctionFS OS Services require kernel features not present in the factory `5.10.160-android` kernel (tested separately on a custom ARM QEMU kernel).

## Highlights since R4 (R5–R20)

- **Headless RV1106 build:** removed LVGL from the Q1 Pro binary (`HEADLESS=1`), stripped SDK libraries, dropped unused kernel modules, and reduced memory footprint.
- **Video stability & smoothness:** switched capture to 4-buffer YUYV with non-blocking busy recycle, fixed `RK_MPI_VENC_RequestIDR(RK_FALSE)`, fixed ring-buffer partial cache sync by `u32Offset` + wrap-around, disabled `RefBufShare` on `<=1080p`, matched H.264 Main Profile (`4d001f`, 4x4 transform) in SDP, added `rkcif` CSI error ring flushing, bounded 12-frame IPC FIFOs, monotonic PTS regression guard, and removed `<video>` dimming (`opacity-60!`) during Pointer Lock.
- **Audio:** added 48 kHz stereo Opus (`libopus.so.0`) + adaptive 44.1→48 kHz cubic resampler fixing periodic browser underruns and pitch shift on 44.1 kHz HDMI sources (iPadOS), plus continuous short-read accumulation and false-`SilenceGap` suppression.
- **WireGuard & WebRTC:** replaced unbuffered single-packet netstack TUN with 32-packet batched `sendmmsg` TUN, prioritized `SRTP_AES128_CM_HMAC_SHA1_80` (~26% CPU saved vs software AES-256-GCM/GHASH on Cortex-A7), added route-aware `playout-delay` (`0..10 ms` LAN / `10..40 ms` WG), and hardened SNI/cert concurrency and TLS error isolation.
- **USB HID & UI:** added multi-touch digitizer gadget, Android & iPadOS presets, deadlock-free ConfigFS UDC rebind, reliable ordered mouse coalescing with reserved button slots, and LAN HTTP Pointer Lock.

## Source and development

The application source, web UI, Q1 board support, image builder, and maintenance updater are in this repository. See [Build from source](BUILD.md) and [Q1 Pro port notes](tools/Q1-Pro.md).

| Component | Location |
| --- | --- |
| Browser UI | [`ui/`](ui/) |
| Native RV1106 capture and VENC | [`internal/native/`](internal/native/) |
| Stereo Opus & adaptive resampler | [`internal/audio/`](internal/audio/) |
| Batched WireGuard userspace TUN | [`internal/q1vpn/`](internal/q1vpn/) |
| USB HID gadget (keyboard, mice, touchscreen) | [`internal/usbgadget/`](internal/usbgadget/) |
| Board startup and root filesystem builder | [`tools/q1pro-image/`](tools/q1pro-image/) |
| Full installer and factory rollback builder | [`tools/q1pro-sysupgrade/`](tools/q1pro-sysupgrade/) |
| Signed settings-preserving updater (`q1-handoff`) | [`tools/q1pro-maintenance/`](tools/q1pro-maintenance/) |
| Virtual board and installer tests | [`tools/q1pro-system-test/`](tools/q1pro-system-test/) |

Report Q1 Pro issues with the case model, factory version, JetKVM version, and connection details. Keep backups, Wi-Fi credentials, and VPN private keys out of issue attachments.

This is an independent port of [JetKVM](https://github.com/jetkvm/kvm). JetKVM's software in this repository is distributed under [GPL-2.0](LICENSE). Refer to the [Oray Q1 Pro manual](https://service.oray.com/question/61207.html) for the manufacturer's connector diagram.
