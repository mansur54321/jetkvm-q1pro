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
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Q1HardwareStatus exposes board-level telemetry from the OrayBox Q1 Pro PCB
// (RV1106 thermal sensor, TI INA226 USB-C power monitor, CMA/RAM/storage,
// LT7911D DisplayPort bridge, DWC3/USB2-PHY, Wi-Fi RSSI, audio clock, and LED mode).
type Q1HardwareStatus struct {
	CPUTempC         *float64 `json:"cpuTempC,omitempty"`
	CPUUsagePct      *float64 `json:"cpuUsagePct,omitempty"`
	VoltageMv        *float64 `json:"voltageMv,omitempty"`
	CurrentMa        *float64 `json:"currentMa,omitempty"`
	PowerMw          *float64 `json:"powerMw,omitempty"`
	MemTotalKiB      uint64   `json:"memTotalKiB"`
	MemAvailableKiB  uint64   `json:"memAvailableKiB"`
	CmaTotalKiB      uint64   `json:"cmaTotalKiB"`
	CmaFreeKiB       uint64   `json:"cmaFreeKiB"`
	CmaAllocatedKiB  uint64   `json:"cmaAllocatedKiB,omitempty"`
	StorageTotalKiB  uint64   `json:"storageTotalKiB,omitempty"`
	StorageFreeKiB   uint64   `json:"storageFreeKiB,omitempty"`
	UptimeSec        uint64   `json:"uptimeSec,omitempty"`
	LoadAvg1m        *float64 `json:"loadAvg1m,omitempty"`
	HWRevision       string   `json:"hwRevision,omitempty"`
	LEDMode          string   `json:"ledMode,omitempty"`
	BridgeFwVer      string   `json:"bridgeFwVer,omitempty"`
	DPHpdIn          *bool    `json:"dpHpdIn,omitempty"`
	PDPower          *bool    `json:"pdPower,omitempty"`
	USBOtgMode       string   `json:"usbOtgMode,omitempty"`
	USBState         string   `json:"usbState,omitempty"`
	USBSpeed         string   `json:"usbSpeed,omitempty"`
	AudioInputRateHz int      `json:"audioInputRateHz,omitempty"`
	AudioResampling  bool     `json:"audioResampling,omitempty"`
	WiFiConnected    *bool    `json:"wifiConnected,omitempty"`
	WiFiRSSI         *int     `json:"wifiRssiDbm,omitempty"`
	WiFiChannel      int      `json:"wifiChannel,omitempty"`
}

const (
	Q1LedModeNormal     = "normal"
	Q1LedModeStatusOnly = "status-only"
	Q1LedModeOff        = "off"
)

var (
	q1SysRoot             = "/sys"
	q1ProcRoot            = "/proc"
	q1StoragePath         = "/userdata"
	q1LedModeStatePath    = "/run/q1-led-mode"
	q1DPBridgeResetLock   sync.Mutex
	q1LastDPBridgeResetAt time.Time
	q1MetricsRegistered   sync.Once

	// Stock lt7911d fw_ver_show toggles I2C register 0x80ee without holding the
	// driver's confctl_mutex, so cache the firmware version per sysroot instead
	// of poking the LT7911D I2C bus on every telemetry poll.
	q1BridgeFwMu      sync.Mutex
	q1BridgeFwSysRoot string
	q1BridgeFwCached  bool
	q1BridgeFwVer     string

	// Previous /proc/stat CPU jiffies per procRoot so cpuUsagePct reflects
	// real recent CPU utilization instead of RV1106's inflated /proc/loadavg
	// (9 idle rk_mpi kernel threads sit permanently in TASK_UNINTERRUPTIBLE).
	q1CPUStatMu       sync.Mutex
	q1CPUStatProcRoot string
	q1CPUStatHavePrev bool
	q1CPUStatPrevBusy uint64
	q1CPUStatPrevTot  uint64
	q1CPUStatLastPct  float64
	q1CPUStatHavePct  bool
)

// Minimum /proc/stat total-jiffy delta (50 jiffies = 500ms at HZ=100) before
// computing a fresh CPU% sample, preventing 1-jiffy 100% spikes when multiple
// callers (InfoBar, Settings, /metrics) poll back-to-back.
const q1CPUStatMinDeltaJiffies = 50

const q1DPBridgeResetCooldown = 3 * time.Second

func normalizeQ1LedMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", Q1LedModeNormal:
		return Q1LedModeNormal, nil
	case Q1LedModeStatusOnly:
		return Q1LedModeStatusOnly, nil
	case Q1LedModeOff:
		return Q1LedModeOff, nil
	default:
		return "", fmt.Errorf("invalid LED mode %q (expected normal, status-only, or off)", mode)
	}
}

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

	var cmaAllocated, cmaReleased uint64
	var haveCmaAllocated, haveCmaReleased bool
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
		case "CmaAllocated:":
			cmaAllocated = val
			haveCmaAllocated = true
		case "CmaReleased:":
			cmaReleased = val
			haveCmaReleased = true
		}
	}
	// Rockchip's kernel exposes CmaAllocated/CmaReleased separately from CmaFree
	// (Linux temporarily parks reclaimable pagecache inside CMA, making CmaFree
	// look low even when <1 MiB of DMA memory is actually allocated).
	if haveCmaAllocated {
		st.CmaAllocatedKiB = cmaAllocated
		if haveCmaReleased {
			st.CmaFreeKiB = cmaReleased
		} else if st.CmaTotalKiB >= cmaAllocated {
			st.CmaFreeKiB = st.CmaTotalKiB - cmaAllocated
		}
	}
}

func readQ1CPUUsage(procRoot string) *float64 {
	raw, ok := readTrimmedFile(filepath.Join(procRoot, "stat"))
	if !ok {
		return nil
	}
	firstLine, _, _ := strings.Cut(raw, "\n")
	fields := strings.Fields(firstLine)
	if len(fields) < 5 || fields[0] != "cpu" {
		return nil
	}
	var vals [8]uint64
	n := len(fields) - 1
	if n > len(vals) {
		n = len(vals)
	}
	var total uint64
	for i := 0; i < n; i++ {
		v, err := strconv.ParseUint(fields[i+1], 10, 64)
		if err != nil {
			return nil
		}
		vals[i] = v
		total += v
	}
	if total == 0 {
		return nil
	}
	idle := vals[3]
	if n > 4 {
		idle += vals[4] // iowait
	}
	busy := total - idle

	q1CPUStatMu.Lock()
	defer q1CPUStatMu.Unlock()
	if q1CPUStatProcRoot != procRoot {
		q1CPUStatProcRoot = procRoot
		q1CPUStatHavePrev = false
		q1CPUStatHavePct = false
	}
	var pct float64
	if q1CPUStatHavePrev && total >= q1CPUStatPrevTot && busy >= q1CPUStatPrevBusy {
		dTot := total - q1CPUStatPrevTot
		if dTot >= q1CPUStatMinDeltaJiffies {
			dBusy := busy - q1CPUStatPrevBusy
			pct = round1(float64(dBusy) * 100.0 / float64(dTot))
			q1CPUStatLastPct = pct
			q1CPUStatHavePct = true
			q1CPUStatPrevBusy = busy
			q1CPUStatPrevTot = total
			return &pct
		}
		if q1CPUStatHavePct {
			pct = q1CPUStatLastPct
			return &pct
		}
	}
	// First sample after startup (or counter reset): cumulative average since boot.
	pct = round1(float64(busy) * 100.0 / float64(total))
	q1CPUStatLastPct = pct
	q1CPUStatHavePct = true
	q1CPUStatPrevBusy = busy
	q1CPUStatPrevTot = total
	q1CPUStatHavePrev = true
	return &pct
}

func readQ1UptimeAndLoad(procRoot string, st *Q1HardwareStatus) {
	if raw, ok := readTrimmedFile(filepath.Join(procRoot, "uptime")); ok {
		if fields := strings.Fields(raw); len(fields) >= 1 {
			if sec, err := strconv.ParseFloat(fields[0], 64); err == nil && sec >= 0 && !math.IsNaN(sec) && !math.IsInf(sec, 0) {
				st.UptimeSec = uint64(sec)
			}
		}
	}
	if raw, ok := readTrimmedFile(filepath.Join(procRoot, "loadavg")); ok {
		if fields := strings.Fields(raw); len(fields) >= 1 {
			if l1, err := strconv.ParseFloat(fields[0], 64); err == nil && !math.IsNaN(l1) && !math.IsInf(l1, 0) {
				v := math.Round(l1*100) / 100
				st.LoadAvg1m = &v
			}
		}
	}
}

func readQ1Storage(storagePath string, st *Q1HardwareStatus) {
	if storagePath == "" {
		return
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(storagePath, &fs); err != nil || fs.Bsize <= 0 {
		return
	}
	bsize := uint64(fs.Bsize)
	st.StorageTotalKiB = (fs.Blocks * bsize) / 1024
	st.StorageFreeKiB = (fs.Bavail * bsize) / 1024
}

func readQ1HWRevision(sysRoot string) string {
	var bits int
	found := false
	for i, name := range []string{"hw_ver_in0", "hw_ver_in1", "hw_ver_in2"} {
		if v := readGPIOBool(sysRoot, name); v != nil {
			found = true
			if *v {
				bits |= 1 << i
			}
		}
	}
	if !found {
		return ""
	}
	return fmt.Sprintf("rev-%d", bits)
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

func currentQ1LedMode() string {
	if config != nil {
		if m, err := normalizeQ1LedMode(config.Q1LedMode); err == nil {
			return m
		}
	}
	return Q1LedModeNormal
}

func writeLEDTriggerAndBrightness(sysRoot, ledName, trigger, brightness string) {
	base := filepath.Join(sysRoot, "class", "leds", ledName)
	if trigger != "" {
		_ = os.WriteFile(filepath.Join(base, "trigger"), []byte(trigger+"\n"), 0644)
	}
	if brightness != "" {
		_ = os.WriteFile(filepath.Join(base, "brightness"), []byte(brightness+"\n"), 0644)
	}
}

func applyQ1LedMode(mode string) error {
	normalized, err := normalizeQ1LedMode(mode)
	if err != nil {
		return err
	}
	if dir := filepath.Dir(q1LedModeStatePath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0755)
	}
	if err := os.WriteFile(q1LedModeStatePath, []byte(normalized+"\n"), 0644); err != nil {
		return fmt.Errorf("write LED mode state: %w", err)
	}
	// Apply dark modes immediately without waiting for status-led.sh's 5s poll.
	switch normalized {
	case Q1LedModeOff:
		for _, led := range []string{"status:red", "status:green", "status:blue", "eth:link", "eth:act"} {
			writeLEDTriggerAndBrightness(q1SysRoot, led, "none", "0")
		}
	case Q1LedModeStatusOnly:
		for _, led := range []string{"eth:link", "eth:act"} {
			writeLEDTriggerAndBrightness(q1SysRoot, led, "none", "0")
		}
	}
	return nil
}

func rpcGetQ1LedMode() (string, error) {
	if !isQ1Pro() {
		return "", errors.New("LED mode control is only available on Q1 Pro")
	}
	return currentQ1LedMode(), nil
}

func rpcSetQ1LedMode(mode string) error {
	if !isQ1Pro() {
		return errors.New("LED mode control is only available on Q1 Pro")
	}
	normalized, err := normalizeQ1LedMode(mode)
	if err != nil {
		return err
	}
	if err := applyQ1LedMode(normalized); err != nil {
		return err
	}
	configLock.Lock()
	if config != nil {
		config.Q1LedMode = normalized
	}
	configLock.Unlock()
	return SaveConfig()
}

func readQ1HardwareStatus(sysRoot, procRoot string) Q1HardwareStatus {
	var st Q1HardwareStatus
	if milliC, ok := readFloatFile(filepath.Join(sysRoot, "class", "thermal", "thermal_zone0", "temp")); ok {
		tempC := round1(milliC / 1000.0)
		st.CPUTempC = &tempC
	}
	readQ1INA226(sysRoot, &st)
	readQ1Meminfo(procRoot, &st)
	readQ1UptimeAndLoad(procRoot, &st)
	st.CPUUsagePct = readQ1CPUUsage(procRoot)
	readQ1Storage(q1StoragePath, &st)

	st.HWRevision = readQ1HWRevision(sysRoot)
	st.LEDMode = currentQ1LedMode()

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

	if rateHz, resampling := getAudioInputRateTelemetry(); rateHz > 0 {
		st.AudioInputRateHz = rateHz
		st.AudioResampling = resampling
	}

	if station := q1WifiStation.Load(); station != nil {
		if ws, err := station.Settings(); err == nil && ws.Available {
			conn := ws.Connected
			st.WiFiConnected = &conn
			if ws.Connected {
				rssi := ws.RSSI
				st.WiFiRSSI = &rssi
				st.WiFiChannel = ws.Channel
			}
		}
	}
	return st
}

// Q1QuickTelemetry is a lightweight thermal/CPU snapshot for periodic InfoBar
// polling without invoking wpa_supplicant or statfs on every tick.
type Q1QuickTelemetry struct {
	CPUTempC    *float64 `json:"cpuTempC,omitempty"`
	CPUUsagePct *float64 `json:"cpuUsagePct,omitempty"`
}

func rpcGetQ1QuickTelemetry() (Q1QuickTelemetry, error) {
	if !isQ1Pro() {
		return Q1QuickTelemetry{}, errors.New("Q1 quick telemetry is only available on Q1 Pro")
	}
	var qt Q1QuickTelemetry
	if milliC, ok := readFloatFile(filepath.Join(q1SysRoot, "class", "thermal", "thermal_zone0", "temp")); ok {
		tempC := round1(milliC / 1000.0)
		qt.CPUTempC = &tempC
	}
	qt.CPUUsagePct = readQ1CPUUsage(q1ProcRoot)
	return qt, nil
}

func isQ1DPHostAttached() bool {
	if !isQ1Pro() {
		return false
	}
	v := readGPIOBool(q1SysRoot, "dp_hpd_in")
	return v != nil && *v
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

type q1HardwareCollector struct {
	cpuTempDesc    *prometheus.Desc
	cpuUsageDesc   *prometheus.Desc
	cmaFreeDesc    *prometheus.Desc
	memAvailDesc   *prometheus.Desc
	storageFree    *prometheus.Desc
	audioInputRate *prometheus.Desc
	uptimeSecDesc  *prometheus.Desc
}

func newQ1HardwareCollector() *q1HardwareCollector {
	return &q1HardwareCollector{
		cpuTempDesc:    prometheus.NewDesc("jetkvm_q1_cpu_temp_celsius", "RV1106 SoC temperature in Celsius", nil, nil),
		cpuUsageDesc:   prometheus.NewDesc("jetkvm_q1_cpu_usage_percent", "RV1106 CPU utilization percentage from /proc/stat", nil, nil),
		cmaFreeDesc:    prometheus.NewDesc("jetkvm_q1_cma_free_bytes", "Available CMA DMA memory in bytes", nil, nil),
		memAvailDesc:   prometheus.NewDesc("jetkvm_q1_mem_available_bytes", "Available system RAM in bytes", nil, nil),
		storageFree:    prometheus.NewDesc("jetkvm_q1_storage_free_bytes", "Available /userdata UBIFS storage in bytes", nil, nil),
		audioInputRate: prometheus.NewDesc("jetkvm_q1_audio_input_rate_hz", "Detected HDMI/I2S input audio sample rate in Hz", nil, nil),
		uptimeSecDesc:  prometheus.NewDesc("jetkvm_q1_uptime_seconds", "System uptime in seconds", nil, nil),
	}
}

func (c *q1HardwareCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.cpuTempDesc
	ch <- c.cpuUsageDesc
	ch <- c.cmaFreeDesc
	ch <- c.memAvailDesc
	ch <- c.storageFree
	ch <- c.audioInputRate
	ch <- c.uptimeSecDesc
}

func (c *q1HardwareCollector) Collect(ch chan<- prometheus.Metric) {
	st := readQ1HardwareStatus(q1SysRoot, q1ProcRoot)
	if st.CPUTempC != nil {
		ch <- prometheus.MustNewConstMetric(c.cpuTempDesc, prometheus.GaugeValue, *st.CPUTempC)
	}
	if st.CPUUsagePct != nil {
		ch <- prometheus.MustNewConstMetric(c.cpuUsageDesc, prometheus.GaugeValue, *st.CPUUsagePct)
	}
	ch <- prometheus.MustNewConstMetric(c.cmaFreeDesc, prometheus.GaugeValue, float64(st.CmaFreeKiB)*1024)
	ch <- prometheus.MustNewConstMetric(c.memAvailDesc, prometheus.GaugeValue, float64(st.MemAvailableKiB)*1024)
	if st.StorageTotalKiB > 0 {
		ch <- prometheus.MustNewConstMetric(c.storageFree, prometheus.GaugeValue, float64(st.StorageFreeKiB)*1024)
	}
	if st.AudioInputRateHz > 0 {
		ch <- prometheus.MustNewConstMetric(c.audioInputRate, prometheus.GaugeValue, float64(st.AudioInputRateHz))
	}
	if st.UptimeSec > 0 {
		ch <- prometheus.MustNewConstMetric(c.uptimeSecDesc, prometheus.GaugeValue, float64(st.UptimeSec))
	}
}

func registerQ1Metrics() {
	q1MetricsRegistered.Do(func() {
		prometheus.MustRegister(newQ1HardwareCollector())
	})
}
