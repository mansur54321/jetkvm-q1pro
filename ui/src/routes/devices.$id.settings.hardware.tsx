import { useCallback, useEffect, useState } from "react";

import { BacklightSettings, useCapability, useSettingsStore } from "@hooks/stores";
import { JsonRpcResponse, useJsonRpc } from "@hooks/useJsonRpc";
import { Button } from "@components/Button";
import { Checkbox } from "@components/Checkbox";
import { SelectMenuBasic } from "@components/SelectMenuBasic";
import { SettingsItem } from "@components/SettingsItem";
import { SettingsPageHeader } from "@components/SettingsPageheader";
import { SettingsSectionHeader } from "@components/SettingsSectionHeader";
import { NestedSettingsGroup } from "@components/NestedSettingsGroup";
import { UsbDeviceSetting } from "@components/UsbDeviceSetting";
import { UsbInfoSetting } from "@components/UsbInfoSetting";
import notifications from "@/notifications";
import { m } from "@localizations/messages.js";

interface Q1HardwareStatus {
  cpuTempC?: number;
  cpuUsagePct?: number;
  voltageMv?: number;
  currentMa?: number;
  powerMw?: number;
  memTotalKiB: number;
  memAvailableKiB: number;
  cmaTotalKiB: number;
  cmaFreeKiB: number;
  cmaAllocatedKiB?: number;
  storageTotalKiB?: number;
  storageFreeKiB?: number;
  uptimeSec?: number;
  loadAvg1m?: number;
  hwRevision?: string;
  ledMode?: string;
  bridgeFwVer?: string;
  dpHpdIn?: boolean;
  pdPower?: boolean;
  usbOtgMode?: string;
  usbState?: string;
  usbSpeed?: string;
  audioInputRateHz?: number;
  audioResampling?: boolean;
  wifiConnected?: boolean;
  wifiRssiDbm?: number;
  wifiChannel?: number;
}

function formatMiB(kib: number): string {
  return `${(kib / 1024).toFixed(1)} MiB`;
}

function formatUptime(sec: number): string {
  const days = Math.floor(sec / 86400);
  const hours = Math.floor((sec % 86400) / 3600);
  const mins = Math.floor((sec % 3600) / 60);
  if (days > 0) return `${days}d ${hours}h ${mins}m`;
  if (hours > 0) return `${hours}h ${mins}m`;
  return `${mins}m ${sec % 60}s`;
}

export default function SettingsHardwareRoute() {
  const { send } = useJsonRpc();
  const q1Hardware = useCapability("q1_hardware");
  const settings = useSettingsStore();
  const { setDisplayRotation } = useSettingsStore();
  const [powerSavingEnabled, setPowerSavingEnabled] = useState(false);
  const [q1Status, setQ1Status] = useState<Q1HardwareStatus | null>(null);
  const [resettingBridge, setResettingBridge] = useState(false);
  const [ledMode, setLedMode] = useState("normal");
  const [ledModeSaving, setLedModeSaving] = useState(false);

  const fetchQ1HardwareStatus = useCallback(() => {
    send("getQ1HardwareStatus", {}, (resp: JsonRpcResponse) => {
      if ("error" in resp) return;
      const st = resp.result as Q1HardwareStatus;
      setQ1Status(st);
      if (st.ledMode) setLedMode(st.ledMode);
    });
  }, [send]);

  const handleLedModeChange = (nextMode: string) => {
    const prev = ledMode;
    setLedMode(nextMode);
    setLedModeSaving(true);
    send("setQ1LedMode", { mode: nextMode }, (resp: JsonRpcResponse) => {
      setLedModeSaving(false);
      if ("error" in resp) {
        setLedMode(prev);
        notifications.error(
          m.q1_hardware_led_mode_error({
            error: resp.error.data || resp.error.message || m.unknown_error(),
          }),
        );
        return;
      }
      notifications.success(m.q1_hardware_led_mode_updated());
      fetchQ1HardwareStatus();
    });
  };

  const handleResetDisplayPortBridge = () => {
    setResettingBridge(true);
    let settled = false;
    const timeout = window.setTimeout(() => {
      if (settled) return;
      settled = true;
      setResettingBridge(false);
    }, 6000);
    send("resetQ1DisplayPortBridge", {}, (resp: JsonRpcResponse) => {
      if (settled) return;
      settled = true;
      window.clearTimeout(timeout);
      setResettingBridge(false);
      if ("error" in resp) {
        notifications.error(
          m.q1_hardware_dp_reset_error({
            error: resp.error.data || resp.error.message || m.unknown_error(),
          }),
        );
        return;
      }
      notifications.success(m.q1_hardware_dp_reset_success());
      setTimeout(fetchQ1HardwareStatus, 1000);
    });
  };

  const handleDisplayRotationChange = (rotation: string) => {
    setDisplayRotation(rotation);

    send("setDisplayRotation", { params: { rotation } }, (resp: JsonRpcResponse) => {
      if ("error" in resp) {
        notifications.error(
          m.hardware_display_orientation_error({ error: resp.error.data || m.unknown_error() }),
        );
        return;
      }
      notifications.success(m.hardware_display_orientation_success());
    });
  };

  const { backlightSettings, setBacklightSettings } = useSettingsStore();

  const handleBacklightSettingsChange = (settings: BacklightSettings) => {
    // If the user has set the display to dim after it turns off, set the dim_after
    // value to never.
    if (settings.dim_after > settings.off_after && settings.off_after != 0) {
      settings.dim_after = 0;
    }

    setBacklightSettings(settings);
    handleBacklightSettingsSave(settings);
  };

  const handleBacklightSettingsSave = (backlightSettings: BacklightSettings) => {
    send("setBacklightSettings", { params: backlightSettings }, (resp: JsonRpcResponse) => {
      if ("error" in resp) {
        notifications.error(
          m.hardware_backlight_settings_error({ error: resp.error.data || m.unknown_error() }),
        );
        return;
      }
      notifications.success(m.hardware_backlight_settings_success());
    });
  };

  const handleBacklightMaxBrightnessChange = (max_brightness: number) => {
    const settings = { ...backlightSettings, max_brightness };
    handleBacklightSettingsChange(settings);
  };

  const handleBacklightDimAfterChange = (dim_after: number) => {
    const settings = { ...backlightSettings, dim_after };
    handleBacklightSettingsChange(settings);
  };

  const handleBacklightOffAfterChange = (off_after: number) => {
    const settings = { ...backlightSettings, off_after };
    handleBacklightSettingsChange(settings);
  };

  const handlePowerSavingChange = (enabled: boolean) => {
    setPowerSavingEnabled(enabled);
    const duration = enabled ? 90 : -1;
    send("setVideoSleepMode", { duration }, (resp: JsonRpcResponse) => {
      if ("error" in resp) {
        notifications.error(
          m.hardware_power_saving_failed_error({ error: resp.error.data || m.unknown_error() }),
        );
        setPowerSavingEnabled(!enabled); // Attempt to revert on error
        return;
      }
      notifications.success(
        enabled ? m.hardware_power_saving_enabled() : m.hardware_power_saving_disabled(),
      );
    });
  };

  useEffect(() => {
    if (!q1Hardware) return;
    fetchQ1HardwareStatus();
    const timer = window.setInterval(fetchQ1HardwareStatus, 5000);
    return () => window.clearInterval(timer);
  }, [q1Hardware, fetchQ1HardwareStatus]);

  useEffect(() => {
    if (q1Hardware) return;
    send("getBacklightSettings", {}, (resp: JsonRpcResponse) => {
      if ("error" in resp) {
        return notifications.error(
          m.hardware_backlight_settings_get_error({ error: resp.error.data || m.unknown_error() }),
        );
      }
      const result = resp.result as BacklightSettings;
      setBacklightSettings(result);
    });
  }, [q1Hardware, send, setBacklightSettings]);

  useEffect(() => {
    if (q1Hardware) return;
    send("getVideoSleepMode", {}, (resp: JsonRpcResponse) => {
      if ("error" in resp) {
        console.error("Failed to get power saving mode:", resp.error);
        return;
      }
      const result = resp.result as { enabled: boolean; duration: number };
      setPowerSavingEnabled(result.duration >= 0);
    });
  }, [q1Hardware, send]);

  useEffect(() => {
    if (q1Hardware) return;
    send("getDisplayRotation", {}, (resp: JsonRpcResponse) => {
      if ("error" in resp) {
        console.error("Failed to get display rotation:", resp.error);
        return;
      }
      const result = resp.result as { rotation: string };
      setDisplayRotation(result.rotation);
    });
  }, [q1Hardware, send, setDisplayRotation]);

  return (
    <div className="space-y-4">
      <SettingsPageHeader title={m.hardware_title()} description={m.hardware_page_description()} />
      {q1Hardware ? (
        <div className="space-y-4">
          <div className="flex items-start justify-between gap-4">
            <SettingsSectionHeader
              title={m.q1_hardware_section_title()}
              description={m.q1_hardware_section_description()}
            />
            <Button
              size="XS"
              theme="light"
              text={m.q1_hardware_refresh()}
              onClick={fetchQ1HardwareStatus}
            />
          </div>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            {q1Status?.cpuTempC !== undefined && (
              <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                <div className="text-xs text-slate-600 dark:text-slate-400">
                  {m.q1_hardware_cpu_temp()}
                </div>
                <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                  {q1Status.cpuTempC.toFixed(1)} °C
                </div>
              </div>
            )}
            {q1Status &&
              (q1Status.voltageMv !== undefined ||
                q1Status.currentMa !== undefined ||
                q1Status.powerMw !== undefined) && (
                <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                  <div className="text-xs text-slate-600 dark:text-slate-400">
                    {m.q1_hardware_power()}
                  </div>
                  <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                    {Math.abs(q1Status.voltageMv ?? 0) < 50 && Math.abs(q1Status.currentMa ?? 0) < 2
                      ? m.q1_hardware_no_pd_load()
                      : [
                          q1Status.voltageMv !== undefined
                            ? `${(q1Status.voltageMv / 1000).toFixed(2)} V`
                            : null,
                          q1Status.currentMa !== undefined
                            ? `${q1Status.currentMa.toFixed(0)} mA`
                            : null,
                          q1Status.powerMw !== undefined
                            ? `${(q1Status.powerMw / 1000).toFixed(2)} W`
                            : null,
                        ]
                          .filter(Boolean)
                          .join(" · ")}
                  </div>
                </div>
              )}
            {q1Status && q1Status.memTotalKiB > 0 && (
              <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                <div className="text-xs text-slate-600 dark:text-slate-400">
                  {m.q1_hardware_memory()}
                </div>
                <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                  {formatMiB(q1Status.memAvailableKiB)} / {formatMiB(q1Status.memTotalKiB)}
                </div>
              </div>
            )}
            {q1Status && q1Status.cmaTotalKiB > 0 && (
              <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                <div className="text-xs text-slate-600 dark:text-slate-400">
                  {m.q1_hardware_cma_memory()}
                </div>
                <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                  {formatMiB(q1Status.cmaFreeKiB)} / {formatMiB(q1Status.cmaTotalKiB)}
                </div>
              </div>
            )}
            {q1Status && (q1Status.storageTotalKiB ?? 0) > 0 && (
              <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                <div className="text-xs text-slate-600 dark:text-slate-400">
                  {m.q1_hardware_storage()}
                </div>
                <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                  {formatMiB(q1Status.storageFreeKiB ?? 0)} /{" "}
                  {formatMiB(q1Status.storageTotalKiB ?? 0)}
                </div>
              </div>
            )}
            {q1Status && q1Status.uptimeSec !== undefined && (
              <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                <div className="text-xs text-slate-600 dark:text-slate-400">
                  {m.q1_hardware_uptime_cpu()}
                </div>
                <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                  {[
                    formatUptime(q1Status.uptimeSec),
                    q1Status.cpuUsagePct !== undefined
                      ? `CPU ${q1Status.cpuUsagePct.toFixed(1)}%`
                      : null,
                    q1Status.hwRevision ?? null,
                  ]
                    .filter(Boolean)
                    .join(" · ")}
                </div>
              </div>
            )}
            {q1Status && q1Status.wifiConnected && q1Status.wifiRssiDbm !== undefined && (
              <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                <div className="text-xs text-slate-600 dark:text-slate-400">
                  {m.q1_hardware_wifi_signal()}
                </div>
                <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                  {[
                    `${q1Status.wifiRssiDbm} dBm`,
                    q1Status.wifiChannel ? `ch ${q1Status.wifiChannel}` : null,
                  ]
                    .filter(Boolean)
                    .join(" · ")}
                </div>
              </div>
            )}
            {q1Status && (q1Status.audioInputRateHz ?? 0) > 0 && (
              <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                <div className="text-xs text-slate-600 dark:text-slate-400">
                  {m.q1_hardware_audio_clock()}
                </div>
                <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                  {((q1Status.audioInputRateHz ?? 48000) / 1000).toFixed(1)} kHz (
                  {q1Status.audioResampling
                    ? m.q1_hardware_audio_resampled()
                    : m.q1_hardware_audio_native()}
                  )
                </div>
              </div>
            )}
            {q1Status && (q1Status.usbState || q1Status.usbOtgMode || q1Status.usbSpeed) && (
              <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                <div className="text-xs text-slate-600 dark:text-slate-400">
                  {m.q1_hardware_usb_phy()}
                </div>
                <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                  {[q1Status.usbState, q1Status.usbSpeed, q1Status.usbOtgMode]
                    .filter(Boolean)
                    .join(" · ")}
                </div>
              </div>
            )}
            {q1Status &&
              (q1Status.bridgeFwVer ||
                q1Status.dpHpdIn !== undefined ||
                q1Status.pdPower !== undefined) && (
                <div className="rounded-md border border-slate-800/15 bg-white px-3 py-2.5 dark:border-slate-300/15 dark:bg-slate-900">
                  <div className="text-xs text-slate-600 dark:text-slate-400">
                    {m.q1_hardware_dp_hpd()} / {m.q1_hardware_bridge_fw()}
                  </div>
                  <div className="mt-0.5 font-mono text-sm font-semibold text-slate-900 dark:text-white">
                    {[
                      q1Status.dpHpdIn !== undefined
                        ? `HPD: ${q1Status.dpHpdIn ? m.q1_hardware_signal_active() : m.q1_hardware_signal_inactive()}`
                        : null,
                      q1Status.pdPower !== undefined
                        ? `PD: ${q1Status.pdPower ? m.q1_hardware_signal_active() : m.q1_hardware_signal_inactive()}`
                        : null,
                      q1Status.bridgeFwVer ? `FW ${q1Status.bridgeFwVer}` : null,
                    ]
                      .filter(Boolean)
                      .join(" · ")}
                  </div>
                </div>
              )}
          </div>
          <SettingsItem
            title={m.q1_hardware_led_mode_title()}
            description={m.q1_hardware_led_mode_description()}
          >
            <SelectMenuBasic
              size="SM"
              label=""
              value={ledMode}
              disabled={ledModeSaving}
              options={[
                { value: "normal", label: m.q1_hardware_led_mode_normal() },
                { value: "status-only", label: m.q1_hardware_led_mode_status_only() },
                { value: "off", label: m.q1_hardware_led_mode_off() },
              ]}
              onChange={e => handleLedModeChange(e.target.value)}
            />
          </SettingsItem>
          <div className="flex items-center justify-between gap-x-4">
            <SettingsItem
              title={m.q1_hardware_dp_reset_title()}
              description={m.q1_hardware_dp_reset_description()}
            />
            <div className="shrink-0">
              <Button
                size="SM"
                theme="light"
                disabled={resettingBridge}
                text={
                  resettingBridge ? m.q1_hardware_dp_resetting() : m.q1_hardware_dp_reset_button()
                }
                onClick={handleResetDisplayPortBridge}
              />
            </div>
          </div>
        </div>
      ) : (
        <>
          <div className="space-y-4">
            <SettingsItem
              title={m.hardware_display_orientation_title()}
              description={m.hardware_display_orientation_description()}
            >
              <SelectMenuBasic
                size="SM"
                label=""
                value={settings.displayRotation.toString()}
                options={[
                  { value: "270", label: m.hardware_display_orientation_normal() },
                  { value: "90", label: m.hardware_display_orientation_inverted() },
                ]}
                onChange={e => {
                  handleDisplayRotationChange(e.target.value);
                }}
              />
            </SettingsItem>
            <SettingsItem
              title={m.hardware_display_brightness_title()}
              description={m.hardware_display_brightness_description()}
            >
              <SelectMenuBasic
                size="SM"
                label=""
                value={backlightSettings.max_brightness.toString()}
                options={[
                  { value: "0", label: m.hardware_display_brightness_off() },
                  { value: "10", label: m.hardware_display_brightness_low() },
                  { value: "35", label: m.hardware_display_brightness_medium() },
                  { value: "64", label: m.hardware_display_brightness_high() },
                ]}
                onChange={e => {
                  handleBacklightMaxBrightnessChange(Number.parseInt(e.target.value));
                }}
              />
            </SettingsItem>
            {backlightSettings.max_brightness != 0 && (
              <NestedSettingsGroup>
                <SettingsItem
                  title={m.hardware_dim_display_after_title()}
                  description={m.hardware_dim_display_after_description()}
                >
                  <SelectMenuBasic
                    size="SM"
                    label=""
                    value={backlightSettings.dim_after.toString()}
                    options={[
                      { value: "0", label: m.hardware_time_never() },
                      { value: "60", label: m.hardware_time_1_minute() },
                      { value: "300", label: m.hardware_time_5_minutes() },
                      { value: "600", label: m.hardware_time_10_minutes() },
                      { value: "1800", label: m.hardware_time_30_minutes() },
                      { value: "3600", label: m.hardware_time_1_hour() },
                    ]}
                    onChange={e => {
                      handleBacklightDimAfterChange(Number.parseInt(e.target.value));
                    }}
                  />
                </SettingsItem>
                <SettingsItem
                  title={m.hardware_turn_off_display_after_title()}
                  description={m.hardware_turn_off_display_after_description()}
                >
                  <SelectMenuBasic
                    size="SM"
                    label=""
                    value={backlightSettings.off_after.toString()}
                    options={[
                      { value: "0", label: m.hardware_time_never() },
                      { value: "300", label: m.hardware_time_5_minutes() },
                      { value: "600", label: m.hardware_time_10_minutes() },
                      { value: "1800", label: m.hardware_time_30_minutes() },
                      { value: "3600", label: m.hardware_time_1_hour() },
                    ]}
                    onChange={e => {
                      handleBacklightOffAfterChange(Number.parseInt(e.target.value));
                    }}
                  />
                </SettingsItem>
              </NestedSettingsGroup>
            )}
            <p className="text-xs text-slate-600 dark:text-slate-400">
              {m.hardware_display_wake_up_note()}
            </p>
          </div>

          <div className="space-y-4">
            <div className="h-px w-full bg-slate-800/10 dark:bg-slate-300/20" />
            <SettingsSectionHeader
              title={m.hardware_power_saving_title()}
              description={m.hardware_power_saving_description()}
            />
            <SettingsItem
              badge={m.experimental()}
              title={m.hardware_power_saving_hdmi_sleep_title()}
              description={m.hardware_power_saving_hdmi_sleep_description()}
            >
              <Checkbox
                checked={powerSavingEnabled}
                onChange={e => handlePowerSavingChange(e.target.checked)}
              />
            </SettingsItem>
          </div>
        </>
      )}

      <UsbDeviceSetting />

      <UsbInfoSetting />
    </div>
  );
}
