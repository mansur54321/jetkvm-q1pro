#!/bin/sh
# BusyBox supervises Wi-Fi separately from Ethernet and the app.
set -eu
export PATH=/bin:/sbin:/usr/bin:/usr/sbin
while [ ! -e /run/jetkvm-ready ]; do sleep 2; done
umask 077
conf=/userdata/jetkvm/wifi.conf
if [ ! -f "$conf" ]; then
    { echo 'ctrl_interface=/run/wpa_supplicant'; echo 'update_config=1'; } >"$conf.new"
    mv "$conf.new" "$conf"
fi
chmod 600 "$conf"
mkdir -p /run/wpa_supplicant
modules=/lib/modules/$(uname -r)
while read -r mod; do
    if [ ! -d "/sys/module/$mod" ]; then
        extra=""
        # Keep the AIC8800 radio out of deep power-save so Wi-Fi stays reachable
        # for incoming ARP/HTTP/WireGuard after Ethernet is unplugged, and
        # silence periodic driver debug printks (aicwf_dbg_level=0) to avoid
        # dmesg spam and RX/TX jitter.
        if [ "$mod" = "aic8800_fdrv" ]; then
            extra="ps_on=0 dpsm=0 aicwf_dbg_level=0"
        fi
        if ! insmod "$modules/$mod.ko" $extra && { [ -z "$extra" ] || ! insmod "$modules/$mod.ko"; }; then
            echo "Wi-Fi module failed: $mod" >&2
            sleep 10
            exit 1
        fi
        if [ "$mod" = "aic8800_fdrv" ] && [ -w /sys/module/aic8800_fdrv/parameters/aicwf_dbg_level ]; then
            echo 0 >/sys/module/aic8800_fdrv/parameters/aicwf_dbg_level || true
        fi
    fi
done </etc/jetkvm-wifi-modules
while [ ! -e /sys/class/net/wlan0 ]; do sleep 2; done
ip link set wlan0 up
# If aic8800 misses the initial boot scan during SDIO firmware bring-up, nudge
# wpa_supplicant once after 12s so saved networks associate without waiting for
# exponential scan backoff.
(
    sleep 12
    if [ -S /run/wpa_supplicant/wlan0 ]; then
        st=$(wpa_cli -p /run/wpa_supplicant -i wlan0 status 2>/dev/null || true)
        case "$st" in
            *wpa_state=COMPLETED*) ;;
            *) wpa_cli -p /run/wpa_supplicant -i wlan0 scan >/dev/null 2>&1 || true ;;
        esac
    fi
) &
# Delay a retry if the interface disappears while wpa_supplicant is running.
/usr/sbin/wpa_supplicant -Dnl80211 -i wlan0 -c "$conf" || true
sleep 5
