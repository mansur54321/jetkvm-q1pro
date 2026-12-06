package kvm

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jetkvm/kvm/internal/confparser"
	"github.com/jetkvm/kvm/internal/network/types"
	"github.com/jetkvm/kvm/internal/usbgadget"
)

const maxConfigImportBytes = 256 * 1024

// ConfigBackup is a portable, credential-free snapshot of user preferences
// (macros, Wake-on-LAN entries, video/audio/USB/LED/jiggler/TLS/network settings).
// Passwords, auth tokens, TLS private keys, and cloud/VPN secrets are excluded.
type ConfigBackup struct {
	Format               int                  `json:"format"`
	JigglerEnabled       bool                 `json:"jiggler_enabled"`
	JigglerConfig        *JigglerConfig       `json:"jiggler_config,omitempty"`
	WakeOnLanDevices     []WakeOnLanDevice    `json:"wake_on_lan_devices,omitempty"`
	KeyboardMacros       []KeyboardMacro      `json:"keyboard_macros,omitempty"`
	KeyboardLayout       string               `json:"keyboard_layout,omitempty"`
	DisplayRotation      string               `json:"display_rotation,omitempty"`
	DisplayMaxBrightness int                  `json:"display_max_brightness,omitempty"`
	DisplayDimAfterSec   int                  `json:"display_dim_after_sec,omitempty"`
	DisplayOffAfterSec   int                  `json:"display_off_after_sec,omitempty"`
	TLSMode              string               `json:"tls_mode,omitempty"`
	UsbConfig            *usbgadget.Config    `json:"usb_config,omitempty"`
	UsbDevices           *usbgadget.Devices   `json:"usb_devices,omitempty"`
	NetworkConfig        *types.NetworkConfig `json:"network_config,omitempty"`
	DefaultLogLevel      string               `json:"default_log_level,omitempty"`
	VideoSleepAfterSec   int                  `json:"video_sleep_after_sec,omitempty"`
	VideoQualityFactor   float64              `json:"video_quality_factor,omitempty"`
	VideoCodecPreference string               `json:"video_codec_preference,omitempty"`
	AudioEnabled         bool                 `json:"audio_enabled"`
	Q1LedMode            string               `json:"q1_led_mode,omitempty"`
}

func cloneNetworkConfig(src *types.NetworkConfig) *types.NetworkConfig {
	if src == nil {
		return nil
	}
	cp := *src
	if src.IPv4Static != nil {
		st := *src.IPv4Static
		if src.IPv4Static.DNS != nil {
			st.DNS = append([]string(nil), src.IPv4Static.DNS...)
		}
		cp.IPv4Static = &st
	}
	if src.LLDPTxTLVs != nil {
		cp.LLDPTxTLVs = append([]string(nil), src.LLDPTxTLVs...)
	}
	if src.TimeSyncOrdering != nil {
		cp.TimeSyncOrdering = append([]string(nil), src.TimeSyncOrdering...)
	}
	if src.TimeSyncNTPServers != nil {
		cp.TimeSyncNTPServers = append([]string(nil), src.TimeSyncNTPServers...)
	}
	if src.TimeSyncHTTPUrls != nil {
		cp.TimeSyncHTTPUrls = append([]string(nil), src.TimeSyncHTTPUrls...)
	}
	return &cp
}

func exportConfigBackup() ConfigBackup {
	configLock.Lock()
	defer configLock.Unlock()
	if config == nil {
		return ConfigBackup{Format: 1}
	}
	tlsMode := config.TLSMode
	if tlsMode == "" {
		tlsMode = "disabled"
	}
	b := ConfigBackup{
		Format:               1,
		JigglerEnabled:       config.JigglerEnabled,
		KeyboardLayout:       config.KeyboardLayout,
		DisplayRotation:      config.DisplayRotation,
		DisplayMaxBrightness: config.DisplayMaxBrightness,
		DisplayDimAfterSec:   config.DisplayDimAfterSec,
		DisplayOffAfterSec:   config.DisplayOffAfterSec,
		TLSMode:              tlsMode,
		DefaultLogLevel:      config.DefaultLogLevel,
		VideoSleepAfterSec:   config.VideoSleepAfterSec,
		VideoQualityFactor:   config.VideoQualityFactor,
		VideoCodecPreference: config.VideoCodecPreference,
		AudioEnabled:         config.AudioEnabled,
		Q1LedMode:            config.Q1LedMode,
	}
	if config.JigglerConfig != nil {
		jc := *config.JigglerConfig
		b.JigglerConfig = &jc
	}
	if len(config.WakeOnLanDevices) > 0 {
		b.WakeOnLanDevices = append([]WakeOnLanDevice(nil), config.WakeOnLanDevices...)
	}
	if len(config.KeyboardMacros) > 0 {
		b.KeyboardMacros = append([]KeyboardMacro(nil), config.KeyboardMacros...)
	}
	if config.UsbConfig != nil {
		uc := *config.UsbConfig
		b.UsbConfig = &uc
	}
	if config.UsbDevices != nil {
		ud := *config.UsbDevices
		b.UsbDevices = &ud
	}
	b.NetworkConfig = cloneNetworkConfig(config.NetworkConfig)
	return b
}

func handleConfigExport(c *gin.Context) {
	backup := exportConfigBackup()
	data, err := json.MarshalIndent(backup, "", "  ")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to serialize config backup"})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="jetkvm-config-backup.json"`)
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "application/json; charset=utf-8", append(data, '\n'))
}

func handleConfigImport(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxConfigImportBytes+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
		return
	}
	if len(body) == 0 || len(body) > maxConfigImportBytes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid backup payload size"})
		return
	}

	var incoming ConfigBackup
	if err := json.Unmarshal(body, &incoming); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON backup: " + err.Error()})
		return
	}
	if incoming.Format != 0 && incoming.Format != 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported config backup format"})
		return
	}
	if incoming.VideoQualityFactor < 0 || incoming.VideoQualityFactor > 2.0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid video_quality_factor"})
		return
	}
	if incoming.VideoCodecPreference != "" &&
		incoming.VideoCodecPreference != "auto" &&
		incoming.VideoCodecPreference != "h264" &&
		incoming.VideoCodecPreference != "h265" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid video_codec_preference"})
		return
	}
	if incoming.Q1LedMode != "" {
		if _, err := normalizeQ1LedMode(incoming.Q1LedMode); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	switch incoming.TLSMode {
	case "", "disabled", "self-signed", "custom", "user-defined":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tls_mode"})
		return
	}
	if len(incoming.KeyboardMacros) > MaxMacrosPerDevice {
		c.JSON(http.StatusBadRequest, gin.H{"error": "too many keyboard macros"})
		return
	}
	for i := range incoming.KeyboardMacros {
		if err := incoming.KeyboardMacros[i].Validate(); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid keyboard macro: " + err.Error()})
			return
		}
	}

	var validatedNetCfg *types.NetworkConfig
	if incoming.NetworkConfig != nil {
		nc := cloneNetworkConfig(incoming.NetworkConfig)
		if isQ1Pro() {
			if nc.DHCPClient.Valid && nc.DHCPClient.String != "" && nc.DHCPClient.String != "jetdhcpc" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "Q1 Pro requires the built-in jetdhcpc client"})
				return
			}
			nc.DHCPClient.SetValid("jetdhcpc")
		}
		if err := confparser.SetDefaultsAndValidate(nc); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid network_config: " + err.Error()})
			return
		}
		validatedNetCfg = nc
	}

	var warnings []string
	var applyLed string
	var applyQuality float64
	var usbChanged bool
	var jigglerChanged bool
	var tlsAppliedWarning string

	configLock.Lock()
	if config != nil {
		if config.JigglerEnabled != incoming.JigglerEnabled {
			jigglerChanged = true
		}
		config.JigglerEnabled = incoming.JigglerEnabled
		if incoming.JigglerConfig != nil {
			jc := *incoming.JigglerConfig
			config.JigglerConfig = &jc
			jigglerChanged = true
		}
		if incoming.WakeOnLanDevices != nil {
			config.WakeOnLanDevices = append([]WakeOnLanDevice(nil), incoming.WakeOnLanDevices...)
		}
		if incoming.KeyboardMacros != nil {
			config.KeyboardMacros = append([]KeyboardMacro(nil), incoming.KeyboardMacros...)
		}
		if incoming.KeyboardLayout != "" {
			config.KeyboardLayout = incoming.KeyboardLayout
		}
		if incoming.DisplayRotation != "" {
			config.DisplayRotation = incoming.DisplayRotation
		}
		if incoming.DisplayMaxBrightness > 0 {
			config.DisplayMaxBrightness = incoming.DisplayMaxBrightness
		}
		if incoming.DisplayDimAfterSec >= 0 {
			config.DisplayDimAfterSec = incoming.DisplayDimAfterSec
		}
		if incoming.DisplayOffAfterSec >= 0 {
			config.DisplayOffAfterSec = incoming.DisplayOffAfterSec
		}
		if incoming.DefaultLogLevel != "" {
			config.DefaultLogLevel = incoming.DefaultLogLevel
		}
		if incoming.VideoQualityFactor > 0 {
			config.VideoQualityFactor = incoming.VideoQualityFactor
			applyQuality = incoming.VideoQualityFactor
		}
		if incoming.VideoCodecPreference != "" {
			config.VideoCodecPreference = incoming.VideoCodecPreference
		}
		config.AudioEnabled = incoming.AudioEnabled
		if incoming.UsbConfig != nil {
			uc := *incoming.UsbConfig
			config.UsbConfig = &uc
			usbChanged = true
		}
		if incoming.UsbDevices != nil {
			ud := *incoming.UsbDevices
			if isQ1Pro() {
				ud.Audio = false
			}
			config.UsbDevices = &ud
			usbChanged = true
		}
		if validatedNetCfg != nil {
			config.NetworkConfig = validatedNetCfg
		}
		if incoming.Q1LedMode != "" {
			m, _ := normalizeQ1LedMode(incoming.Q1LedMode)
			config.Q1LedMode = m
			applyLed = m
		}
		if incoming.TLSMode != "" {
			tlsAppliedWarning = applyImportedTLSMode(incoming.TLSMode)
		}
	}
	configLock.Unlock()

	if tlsAppliedWarning != "" {
		warnings = append(warnings, tlsAppliedWarning)
	}

	if err := SaveConfig(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save imported config: " + err.Error()})
		return
	}

	if validatedNetCfg != nil {
		if networkManager != nil {
			_ = setHostname(networkManager, validatedNetCfg.Hostname.String, validatedNetCfg.Domain.String)
			if err := networkManager.SetInterfaceConfig(NetIfName, validatedNetCfg); err != nil {
				warnings = append(warnings, "network_config saved but could not be applied live: "+err.Error())
			}
		}
		if timeSync != nil {
			timeSync.SetNetworkConfig(validatedNetCfg)
			go func() {
				_ = timeSync.Sync()
			}()
		}
	}
	if isQ1Pro() && applyLed != "" {
		_ = applyQ1LedMode(applyLed)
	}
	if applyQuality > 0 && nativeInstance != nil {
		_ = nativeInstance.VideoSetQualityFactor(applyQuality)
	}
	if usbChanged && gadget != nil {
		gadget.SetGadgetConfig(config.UsbConfig)
		gadget.SetGadgetDevices(effectiveUsbDevices())
		if err := gadget.UpdateGadgetConfig(); err != nil {
			warnings = append(warnings, "USB settings saved but live UDC rebind failed: "+err.Error())
		}
	}
	if jigglerChanged {
		_ = rebuildJigglerCronTab()
	}

	resp := gin.H{"status": "ok"}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	c.JSON(http.StatusOK, resp)
}

func handleQ1HardwareStatusHTTP(c *gin.Context) {
	st, err := rpcGetQ1HardwareStatus()
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, st)
}
