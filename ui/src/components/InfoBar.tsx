import { useEffect, useMemo, useState } from "react";

import {
  useCapability,
  useHidStore,
  useMouseStore,
  useRTCStore,
  useSettingsStore,
  useVideoStore,
  VideoState,
} from "@hooks/stores";
import { useHidRpc } from "@hooks/useHidRpc";
import { JsonRpcResponse, useJsonRpc } from "@hooks/useJsonRpc";
import useKeyboard from "@hooks/useKeyboard";
import { keys, modifiers } from "@/keyboardMappings";
import { cx } from "@/cva.config";
import { m } from "@localizations/messages.js";

// One cell of the OS Services state: dim until its state is on.
function GuestIndicator({ on, label }: { on: boolean; label: string }) {
  return (
    <div
      className={cx(
        "shrink-0 p-1 px-1.5 text-xs",
        on ? "text-black dark:text-white" : "text-slate-800/20 dark:text-slate-300/20",
      )}
    >
      {label}
    </div>
  );
}

export default function InfoBar() {
  const { keysDownState } = useHidStore();
  const { mouseX, mouseY, mouseMove } = useMouseStore();
  const { rpcHidStatus, rpcHidReady } = useHidRpc();
  const { send } = useJsonRpc();
  const { handleKeyPress } = useKeyboard();

  const videoClientSize = useVideoStore(
    (state: VideoState) => `${Math.round(state.clientWidth)}x${Math.round(state.clientHeight)}`,
  );

  const videoSize = useVideoStore(
    (state: VideoState) => `${Math.round(state.width)}x${Math.round(state.height)}`,
  );

  const { debugMode, mouseMode, showPressedKeys } = useSettingsStore();
  const { isPasteInProgress } = useHidStore();
  const { keyboardLedState, usbState } = useHidStore();
  const { isTurnServerInUse, peerConnection, peerConnectionState, rpcDataChannel } = useRTCStore();
  const { hdmiState, osServices, width: videoWidth, height: videoHeight } = useVideoStore();
  const hasOsServices = useCapability("os_services");

  const keyboardAvailable =
    usbState === "configured" && (rpcHidReady || rpcDataChannel?.readyState === "open");

  const toggleLock = (key: number) => {
    if (!keyboardAvailable) return;
    void handleKeyPress(key, true);
    setTimeout(() => void handleKeyPress(key, false), 100);
  };

  const [videoCodec, setVideoCodec] = useState<string | null>(null);
  const [videoBitrate, setVideoBitrate] = useState<string | null>(null);
  const [videoFps, setVideoFps] = useState<number | null>(null);
  const [jitterMs, setJitterMs] = useState<number | null>(null);
  const [q1TempC, setQ1TempC] = useState<number | null>(null);
  const [q1CpuPct, setQ1CpuPct] = useState<number | null>(null);

  useEffect(() => {
    if (rpcDataChannel?.readyState !== "open") {
      setQ1TempC(null);
      setQ1CpuPct(null);
      return;
    }
    let cancelled = false;
    let supported = true;

    const pollQ1 = () => {
      if (cancelled || !supported || document.visibilityState === "hidden") return;
      send("getQ1HardwareStatus", {}, (resp: JsonRpcResponse) => {
        if (cancelled) return;
        if ("error" in resp) {
          supported = false;
          return;
        }
        const st = resp.result as { cpuTempC?: number; cpuUsagePct?: number };
        if (typeof st.cpuTempC === "number") setQ1TempC(st.cpuTempC);
        if (typeof st.cpuUsagePct === "number") setQ1CpuPct(st.cpuUsagePct);
      });
    };

    pollQ1();
    const timer = setInterval(pollQ1, 15000);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [rpcDataChannel?.readyState, send]);

  useEffect(() => {
    if (!peerConnection || peerConnectionState !== "connected") {
      setVideoCodec(null);
      setVideoBitrate(null);
      setVideoFps(null);
      setJitterMs(null);
      return;
    }

    let cancelled = false;
    let lastBytes = 0;
    let lastTimestamp = 0;
    let lastJbDelay = 0;
    let lastJbEmitted = 0;

    async function extractStats() {
      const stats = await peerConnection!.getStats();
      let codecId: string | null = null;
      stats.forEach(report => {
        if (report.type === "inbound-rtp" && report.kind === "video") {
          codecId = report.codecId ?? null;

          if (typeof report.framesPerSecond === "number") {
            setVideoFps(Math.round(report.framesPerSecond));
          }

          const jbDelay =
            typeof report.jitterBufferDelay === "number" ? report.jitterBufferDelay : 0;
          const jbEmitted =
            typeof report.jitterBufferEmittedCount === "number"
              ? report.jitterBufferEmittedCount
              : 0;
          if (lastJbEmitted > 0 && jbEmitted > lastJbEmitted && jbDelay >= lastJbDelay) {
            const ms = Math.round(((jbDelay - lastJbDelay) / (jbEmitted - lastJbEmitted)) * 1000);
            setJitterMs(ms);
          }
          lastJbDelay = jbDelay;
          lastJbEmitted = jbEmitted;

          const bytes = report.bytesReceived as number;
          const ts = report.timestamp as number;
          if (lastBytes > 0 && lastTimestamp > 0) {
            const deltaSec = (ts - lastTimestamp) / 1000;
            if (deltaSec > 0) {
              const kbps = ((bytes - lastBytes) * 8) / 1000 / deltaSec;
              if (kbps >= 1000) {
                setVideoBitrate(`${(kbps / 1000).toFixed(1)} Mbps`);
              } else {
                setVideoBitrate(`${Math.round(kbps)} kbps`);
              }
            }
          }
          lastBytes = bytes;
          lastTimestamp = ts;
        }
      });
      if (cancelled || !codecId) return false;
      const codecReport = stats.get(codecId);
      if (codecReport?.mimeType) {
        const mime = codecReport.mimeType as string;
        const short = mime.replace("video/", "").replace("H264", "H.264").replace("H265", "H.265");
        setVideoCodec(short);
        return true;
      }
      return false;
    }

    const timer = setInterval(() => {
      if (cancelled) {
        clearInterval(timer);
        return;
      }
      void extractStats();
    }, 2000);

    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [peerConnection, peerConnectionState]);

  const displayKeys = useMemo(() => {
    if (!showPressedKeys) return "";

    const activeModifierMask = keysDownState.modifier || 0;
    const keysDown = keysDownState.keys || [];
    const modifierNames = Object.entries(modifiers)
      .filter(([_, mask]) => (activeModifierMask & mask) !== 0)
      .map(([name]) => name);
    const keyNames = Object.entries(keys)
      .filter(([_, value]) => keysDown.includes(value))
      .map(([name]) => name);

    return [...modifierNames, ...keyNames].join(", ");
  }, [keysDownState, showPressedKeys]);

  return (
    <div className="border-t border-t-slate-800/30 bg-white text-slate-800 dark:border-t-slate-300/20 dark:bg-slate-900 dark:text-slate-300">
      <div className="flex flex-wrap items-stretch justify-between gap-1">
        <div className="flex items-center">
          <div className="flex flex-wrap items-center gap-x-4 pl-2">
            {debugMode ? (
              <div className="flex">
                <span className="text-xs font-semibold">{m.info_resolution()}</span>{" "}
                <span className="text-xs">{videoSize}</span>
              </div>
            ) : null}

            {debugMode ? (
              <div className="flex">
                <span className="text-xs font-semibold">{m.info_video_size()}</span>
                <span className="text-xs">{videoClientSize}</span>
              </div>
            ) : null}

            {debugMode && mouseMode == "absolute" ? (
              <div className="flex w-[118px] items-center gap-x-1">
                <span className="text-xs font-semibold">{m.info_pointer()}</span>
                <span className="text-xs">
                  {mouseX},{mouseY}
                </span>
              </div>
            ) : null}

            {debugMode && mouseMode == "relative" ? (
              <div className="flex w-[118px] items-center gap-x-1">
                <span className="text-xs font-semibold">{m.info_last_move()}</span>
                <span className="text-xs">
                  {mouseMove
                    ? `${mouseMove.x},${mouseMove.y} ${mouseMove.buttons ? `(${mouseMove.buttons})` : ""}`
                    : "N/A"}
                </span>
              </div>
            ) : null}

            {debugMode && (
              <div className="flex w-[156px] items-center gap-x-1">
                <span className="text-xs font-semibold">{m.info_usb_state()}</span>
                <span className="text-xs">{usbState}</span>
              </div>
            )}

            {debugMode && (
              <div className="flex w-[156px] items-center gap-x-1">
                <span className="text-xs font-semibold">{m.info_hdmi_state()}</span>
                <span className="text-xs">{hdmiState}</span>
              </div>
            )}

            {debugMode && videoCodec && (
              <div className="flex items-center gap-x-1">
                <span className="text-xs font-semibold">{m.info_codec()}</span>
                <span className="text-xs">{videoCodec}</span>
              </div>
            )}

            {debugMode && videoBitrate && (
              <div className="flex items-center gap-x-1">
                <span className="text-xs font-semibold">{m.info_bitrate()}</span>
                <span className="text-xs">{videoBitrate}</span>
              </div>
            )}

            {debugMode && (
              <div className="flex w-[156px] items-center gap-x-1">
                <span className="text-xs font-semibold">{m.info_hidrpc_state()}</span>
                <span className="text-xs">{rpcHidStatus}</span>
              </div>
            )}

            {isPasteInProgress && (
              <div className="flex w-[156px] items-center gap-x-1">
                <span className="text-xs font-semibold">{m.info_paste_mode()}</span>
                <span className="text-xs">{m.info_paste_enabled()}</span>
              </div>
            )}

            {!debugMode &&
              peerConnectionState === "connected" &&
              videoWidth > 0 &&
              videoHeight > 0 && (
                <div className="hidden items-center gap-x-2 font-mono text-xs text-slate-600 sm:flex dark:text-slate-400">
                  <span>{videoSize}</span>
                  {videoFps !== null && <span>· {videoFps} fps</span>}
                  {videoCodec && <span>· {videoCodec}</span>}
                  {videoBitrate && <span>· {videoBitrate}</span>}
                  {jitterMs !== null && <span>· {jitterMs} ms</span>}
                </div>
              )}

            {q1TempC !== null && (
              <div
                className={cx(
                  "hidden items-center gap-x-1.5 font-mono text-xs md:flex",
                  q1TempC >= 85
                    ? "font-semibold text-red-600 dark:text-red-400"
                    : q1TempC >= 75
                      ? "font-semibold text-amber-600 dark:text-amber-400"
                      : "text-slate-600 dark:text-slate-400",
                )}
              >
                <span>{q1TempC.toFixed(1)}°C</span>
                {q1CpuPct !== null && <span>· {q1CpuPct.toFixed(0)}% CPU</span>}
              </div>
            )}

            {showPressedKeys && (
              <div className="flex items-center gap-x-1">
                <span className="text-xs font-semibold">{m.info_keys()}</span>
                <h2 className="text-xs">{displayKeys}</h2>
              </div>
            )}
          </div>
        </div>

        <div className="first:divide-l flex items-center divide-x divide-slate-800/20 dark:divide-slate-300/20">
          {isTurnServerInUse && (
            <div className="shrink-0 p-1 px-1.5 text-xs text-black dark:text-white">
              {m.info_relayed_by_cloudflare()}
            </div>
          )}

          {hasOsServices && osServices.enabled && (
            <div className="flex items-center divide-x divide-slate-800/20 border-r-2 border-r-slate-800/30 dark:divide-slate-300/20 dark:border-r-slate-300/30">
              <GuestIndicator on={osServices.connected} label={m.info_os_services()} />
              <GuestIndicator on={osServices.video} label={m.info_guest_video()} />
              <GuestIndicator on={osServices.clipboard} label={m.info_guest_clipboard()} />
            </div>
          )}

          <LockToggle
            label={m.info_caps_lock()}
            active={keyboardLedState.caps_lock}
            disabled={!keyboardAvailable}
            onToggle={() => toggleLock(keys.CapsLock)}
          />

          <LockToggle
            label={m.info_num_lock()}
            active={keyboardLedState.num_lock}
            disabled={!keyboardAvailable}
            onToggle={() => toggleLock(keys.NumLock)}
          />

          <LockToggle
            label={m.info_scroll_lock()}
            active={keyboardLedState.scroll_lock}
            disabled={!keyboardAvailable}
            onToggle={() => toggleLock(keys.ScrollLock)}
          />

          {keyboardLedState.compose ? (
            <div className="shrink-0 p-1 px-1.5 text-xs">{m.info_compose()}</div>
          ) : null}

          {keyboardLedState.kana ? (
            <div className="shrink-0 p-1 px-1.5 text-xs">{m.info_kana()}</div>
          ) : null}

          {keyboardLedState.shift ? (
            <div className="shrink-0 p-1 px-1.5 text-xs">{m.info_shift()}</div>
          ) : null}
        </div>
      </div>
    </div>
  );
}

function LockToggle({
  label,
  active,
  disabled,
  onToggle,
}: {
  label: string;
  active: boolean;
  disabled: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      aria-pressed={active}
      disabled={disabled}
      onMouseDown={e => e.preventDefault()}
      onClick={onToggle}
      className={cx(
        "shrink-0 cursor-pointer p-1 px-1.5 text-xs outline-hidden disabled:cursor-default",
        "focus-visible:ring-1 focus-visible:ring-blue-700 focus-visible:ring-inset enabled:hover:bg-slate-800/5 dark:enabled:hover:bg-slate-300/10",
        active ? "text-black dark:text-white" : "text-slate-800/20 dark:text-slate-300/20",
      )}
    >
      {label}
    </button>
  );
}
