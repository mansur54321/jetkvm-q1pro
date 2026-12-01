package kvm

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeFixtureFile(t *testing.T, root string, rel string, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestQ1ProHardwareTelemetryAndBridgeReset(t *testing.T) {
	useQ1Pro(t)
	oldSys, oldProc := q1SysRoot, q1ProcRoot
	oldResetAt := q1LastDPBridgeResetAt
	t.Cleanup(func() {
		q1SysRoot, q1ProcRoot = oldSys, oldProc
		q1LastDPBridgeResetAt = oldResetAt
	})

	sysRoot := t.TempDir()
	procRoot := t.TempDir()
	q1SysRoot = sysRoot
	q1ProcRoot = procRoot
	q1LastDPBridgeResetAt = time.Time{}

	writeFixtureFile(t, sysRoot, "class/thermal/thermal_zone0/temp", "46386\n")
	writeFixtureFile(t, sysRoot, "bus/iio/devices/iio:device0/name", "ina226\n")
	writeFixtureFile(t, sysRoot, "bus/iio/devices/iio:device0/in_voltage1_raw", "4000\n")
	writeFixtureFile(t, sysRoot, "bus/iio/devices/iio:device0/in_voltage1_scale", "1.250000000\n")
	writeFixtureFile(t, sysRoot, "bus/iio/devices/iio:device0/in_current3_raw", "1600\n")
	writeFixtureFile(t, sysRoot, "bus/iio/devices/iio:device0/in_current3_scale", "0.250000000\n")
	writeFixtureFile(t, sysRoot, "bus/iio/devices/iio:device0/in_power2_raw", "320\n")
	writeFixtureFile(t, sysRoot, "bus/iio/devices/iio:device0/in_power2_scale", "6.250000000\n")
	writeFixtureFile(t, sysRoot, "class/lt7911d/lt7911d/fw_ver", "00000005\n")
	writeFixtureFile(t, sysRoot, "class/lt7911d/lt7911d/reset", "0\n")
	writeFixtureFile(t, sysRoot, "class/gpio/dp_hpd_in/value", "1\n")
	writeFixtureFile(t, sysRoot, "class/gpio/pd_power/value", "1\n")
	writeFixtureFile(t, sysRoot, "devices/platform/ff3e0000.usb2-phy/otg_mode", "peripheral\n")
	writeFixtureFile(t, sysRoot, "class/udc/ffb00000.usb/state", "configured\n")
	writeFixtureFile(t, sysRoot, "class/udc/ffb00000.usb/current_speed", "high-speed\n")
	writeFixtureFile(t, procRoot, "meminfo", "MemTotal: 251352 kB\nMemAvailable: 192896 kB\nCmaTotal: 40960 kB\nCmaFree: 22800 kB\n")

	st, err := rpcGetQ1HardwareStatus()
	if err != nil {
		t.Fatal(err)
	}
	if st.CPUTempC == nil || *st.CPUTempC != 46.4 {
		t.Fatalf("CPUTempC = %v, want 46.4", st.CPUTempC)
	}
	if st.VoltageMv == nil || *st.VoltageMv != 5000.0 {
		t.Fatalf("VoltageMv = %v, want 5000.0", st.VoltageMv)
	}
	if st.CurrentMa == nil || *st.CurrentMa != 400.0 {
		t.Fatalf("CurrentMa = %v, want 400.0", st.CurrentMa)
	}
	if st.PowerMw == nil || *st.PowerMw != 2000.0 {
		t.Fatalf("PowerMw = %v, want 2000.0", st.PowerMw)
	}
	if st.MemTotalKiB != 251352 || st.MemAvailableKiB != 192896 || st.CmaTotalKiB != 40960 || st.CmaFreeKiB != 22800 {
		t.Fatalf("unexpected memory stats: %+v", st)
	}
	if st.BridgeFwVer != "00000005" || st.DPHpdIn == nil || !*st.DPHpdIn || st.PDPower == nil || !*st.PDPower {
		t.Fatalf("unexpected bridge/gpio stats: %+v", st)
	}
	if st.USBOtgMode != "peripheral" || st.USBState != "configured" || st.USBSpeed != "high-speed" {
		t.Fatalf("unexpected USB stats: %+v", st)
	}

	if err := rpcResetQ1DisplayPortBridge(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(sysRoot, "class/lt7911d/lt7911d/reset"))
	if err != nil || string(b) != "1\n" {
		t.Fatalf("reset file = %q, err = %v", string(b), err)
	}
	// Cooldown blocks rapid repeated resets.
	if err := rpcResetQ1DisplayPortBridge(); err == nil {
		t.Fatal("expected cooldown rejection on immediate second reset")
	}

	// Verify firmware version cache refreshes after a bridge reset and stays cached across polls.
	writeFixtureFile(t, sysRoot, "class/lt7911d/lt7911d/fw_ver", "00000006\n")
	stAfterReset, err := rpcGetQ1HardwareStatus()
	if err != nil {
		t.Fatal(err)
	}
	if stAfterReset.BridgeFwVer != "00000006" {
		t.Fatalf("BridgeFwVer after reset = %q, want 00000006", stAfterReset.BridgeFwVer)
	}
	writeFixtureFile(t, sysRoot, "class/lt7911d/lt7911d/fw_ver", "00000007\n")
	stCached, err := rpcGetQ1HardwareStatus()
	if err != nil {
		t.Fatal(err)
	}
	if stCached.BridgeFwVer != "00000006" {
		t.Fatalf("expected cached BridgeFwVer 00000006 to avoid unlocked I2C polling, got %q", stCached.BridgeFwVer)
	}
}
