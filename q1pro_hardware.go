package kvm

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Q1HardwareStatus exposes board-level telemetry from the OrayBox Q1 Pro PCB
// (RV1106 thermal sensor, TI INA226 USB-C power monitor, CMA memory, LT7911D
// DisplayPort bridge, and DWC3/USB2-PHY status).
type Q1HardwareStatus struct {
	CPUTempC        *float64 `json:"cpuTempC,omitempty"`
	VoltageMv       *float64 `json:"voltageMv,omitempty"`
	CurrentMa       *float64 `json:"currentMa,omitempty"`
	PowerMw         *float64 `json:"powerMw,omitempty"`
	MemTotalKiB     uint64   `json:"memTotalKiB"`
	MemAvailableKiB uint64   `json:"memAvailableKiB"`
	CmaTotalKiB     uint64   `json:"cmaTotalKiB"`
	CmaFreeKiB      uint64   `json:"cmaFreeKiB"`
	BridgeFwVer     string   `json:"bridgeFwVer,omitempty"`
	DPHpdIn         *bool    `json:"dpHpdIn,omitempty"`
	PDPower         *bool    `json:"pdPower,omitempty"`
	USBOtgMode      string   `json:"usbOtgMode,omitempty"`
	USBState        string   `json:"usbState,omitempty"`
	USBSpeed        string   `json:"usbSpeed,omitempty"`
}

var (
	q1SysRoot             = "/sys"
	q1ProcRoot            = "/proc"
	q1DPBridgeResetLock   sync.Mutex
	q1LastDPBridgeResetAt time.Time

	// Stock lt7911d fw_ver_show toggles I2C register 0x80ee without holding the
	// driver's confctl_mutex, so cache the firmware version per sysroot instead
	// of poking the LT7911D I2C bus on every telemetry poll.
	q1BridgeFwMu      sync.Mutex
	q1BridgeFwSysRoot string
	q1BridgeFwCached  bool
	q1BridgeFwVer     string
)

const q1DPBridgeResetCooldown = 3 * time.Second

func readTrimmedFile(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

func readFloatFile(path string) (float64, bool) {
	s, ok := readTrimmedFile(path)
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func readQ1Meminfo(procRoot string, st *Q1HardwareStatus) {
	f, err := os.Open(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			st.MemTotalKiB = val
		case "MemAvailable:":
			st.MemAvailableKiB = val
		case "CmaTotal:":
			st.CmaTotalKiB = val
		case "CmaFree:":
			st.CmaFreeKiB = val
		}
	}
}

func readQ1INA226(sysRoot string, st *Q1HardwareStatus) {
	devices, err := filepath.Glob(filepath.Join(sysRoot, "bus", "iio", "devices", "iio:device*"))
	if err != nil {
		return
	}
	for _, dev := range devices {
		name, ok := readTrimmedFile(filepath.Join(dev, "name"))
		if !ok || !strings.HasPrefix(strings.ToLower(name), "ina226") {
			continue
		}
		if raw, ok := readFloatFile(filepath.Join(dev, "in_voltage1_raw")); ok {
			if scale, ok := readFloatFile(filepath.Join(dev, "in_voltage1_scale")); ok {
				v := round1(raw * scale)
				st.VoltageMv = &v
			}
		}
		if raw, ok := readFloatFile(filepath.Join(dev, "in_current3_raw")); ok {
			if scale, ok := readFloatFile(filepath.Join(dev, "in_current3_scale")); ok {
				v := round1(raw * scale)
				st.CurrentMa = &v
			}
		}
		if raw, ok := readFloatFile(filepath.Join(dev, "in_power2_raw")); ok {
			if scale, ok := readFloatFile(filepath.Join(dev, "in_power2_scale")); ok {
				v := round1(raw * scale)
				st.PowerMw = &v
			}
		}
		return
	}
}

func readGPIOBool(sysRoot, name string) *bool {
	s, ok := readTrimmedFile(filepath.Join(sysRoot, "class", "gpio", name, "value"))
	if !ok {
		return nil
	}
	v := s == "1"
	return &v
}

func readQ1BridgeFwVer(sysRoot string) string {
	q1BridgeFwMu.Lock()
	defer q1BridgeFwMu.Unlock()
	if q1BridgeFwCached && q1BridgeFwSysRoot == sysRoot {
		return q1BridgeFwVer
	}
	fw, ok := readTrimmedFile(filepath.Join(sysRoot, "class", "lt7911d", "lt7911d", "fw_ver"))
	if ok && fw != "" {
		q1BridgeFwSysRoot = sysRoot
		q1BridgeFwVer = fw
		q1BridgeFwCached = true
	}
	return fw
}

func invalidateQ1BridgeFwVer() {
	q1BridgeFwMu.Lock()
	q1BridgeFwCached = false
	q1BridgeFwVer = ""
	q1BridgeFwSysRoot = ""
	q1BridgeFwMu.Unlock()
}

func readQ1HardwareStatus(sysRoot, procRoot string) Q1HardwareStatus {
	var st Q1HardwareStatus
	if milliC, ok := readFloatFile(filepath.Join(sysRoot, "class", "thermal", "thermal_zone0", "temp")); ok {
		tempC := round1(milliC / 1000.0)
		st.CPUTempC = &tempC
	}
	readQ1INA226(sysRoot, &st)
	readQ1Meminfo(procRoot, &st)

	if fw := readQ1BridgeFwVer(sysRoot); fw != "" {
		st.BridgeFwVer = fw
	}
	st.DPHpdIn = readGPIOBool(sysRoot, "dp_hpd_in")
	st.PDPower = readGPIOBool(sysRoot, "pd_power")

	if mode, ok := readTrimmedFile(filepath.Join(sysRoot, "devices", "platform", "ff3e0000.usb2-phy", "otg_mode")); ok {
		st.USBOtgMode = mode
	}
	if state, ok := readTrimmedFile(filepath.Join(sysRoot, "class", "udc", "ffb00000.usb", "state")); ok {
		st.USBState = state
	}
	if speed, ok := readTrimmedFile(filepath.Join(sysRoot, "class", "udc", "ffb00000.usb", "current_speed")); ok {
		st.USBSpeed = speed
	}
	return st
}

func rpcGetQ1HardwareStatus() (Q1HardwareStatus, error) {
	if !isQ1Pro() {
		return Q1HardwareStatus{}, errors.New("Q1 hardware status is only available on Q1 Pro")
	}
	return readQ1HardwareStatus(q1SysRoot, q1ProcRoot), nil
}

func rpcResetQ1DisplayPortBridge() error {
	if !isQ1Pro() {
		return errors.New("DisplayPort bridge reset is only available on Q1 Pro")
	}

	q1DPBridgeResetLock.Lock()
	defer q1DPBridgeResetLock.Unlock()
	if !q1LastDPBridgeResetAt.IsZero() && time.Since(q1LastDPBridgeResetAt) < q1DPBridgeResetCooldown {
		return errors.New("DisplayPort bridge was reset recently; wait a few seconds")
	}

	resetPath := filepath.Join(q1SysRoot, "class", "lt7911d", "lt7911d", "reset")
	if err := os.WriteFile(resetPath, []byte("1\n"), 0200); err != nil {
		return fmt.Errorf("failed to reset LT7911D bridge: %w", err)
	}
	q1LastDPBridgeResetAt = time.Now()
	invalidateQ1BridgeFwVer()
	logger.Info().Msg("LT7911D DisplayPort bridge hardware reset triggered")
	return nil
}
