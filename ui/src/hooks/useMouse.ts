import { useCallback, useEffect, useRef } from "react";

import { useJsonRpc } from "./useJsonRpc";
import { useHidRpc } from "./useHidRpc";
import { useMouseStore, useSettingsStore } from "./stores";

export interface VideoContentRect {
  left: number;
  right: number;
  top: number;
  bottom: number;
}

export interface AbsMouseMoveHandlerProps {
  videoClientWidth: number;
  videoClientHeight: number;
  videoWidth: number;
  videoHeight: number;
  contentRect?: VideoContentRect;
}

const WHEEL_PIXELS_PER_NOTCH = 40;
const WHEEL_IDLE_RESET_MS = 600;
const MAX_REL_STEP = 127;
// Leading-edge 4 ms (250 Hz) relative mouse coalescing: sends the first move
// with 0 ms delay instead of waiting for a 16.6 ms 60 Hz animation frame, while
// still preventing 1000 Hz gaming mice from flooding WebRTC/USB HID.
const REL_MOUSE_COALESCE_MS = 4;

export default function useMouse() {
  // states
  const { setMousePosition, setMouseMove } = useMouseStore();
  // Use a ref (not React state) for wheel throttling so sendWheelPixels stays
  // referentially stable and never recreates WebRTCVideo's pointer listeners mid-gesture.
  const blockWheelRef = useRef(false);
  const blockWheelTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const { mouseMode, mouseSensitivity, scrollThrottling, invertScroll } = useSettingsStore();

  // Track last absolute mouse position and buttons
  const lastAbsPos = useRef({ x: 0, y: 0 });
  const absLastButtons = useRef<number | null>(null);
  // Sub-pixel residual, leading-edge coalescing buffer, and client-position fallback for relative mode
  const relRemainder = useRef({ x: 0, y: 0 });
  const relPending = useRef({ x: 0, y: 0, buttons: 0, dirty: false });
  const relLastButtons = useRef<number | null>(null);
  const relFlushTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const relLastFlushTs = useRef<number>(0);
  const lastRelClient = useRef<{ x: number; y: number } | null>(null);
  // Fractional pixel accumulator so Apple Trackpad / Magic Mouse smooth scroll feels natural
  const wheelAccum = useRef({ x: 0, y: 0, lastTs: 0 });

  // RPC hooks
  const { send } = useJsonRpc();
  const { reportAbsMouseEvent, reportRelMouseEvent, reportWheelEvent, rpcHidReady } = useHidRpc();

  const sendRelChunk = useCallback(
    (dx: number, dy: number, b: number) => {
      const isTransition = relLastButtons.current === null || b !== relLastButtons.current;
      let sent = true;
      if (rpcHidReady) {
        sent = reportRelMouseEvent(dx, dy, b, isTransition);
      } else {
        // kept for backward compatibility
        send("relMouseReport", { dx, dy, buttons: b });
      }
      if (sent) {
        setMouseMove({ x: dx, y: dy, buttons: b });
        relLastButtons.current = b;
      }
    },
    [send, reportRelMouseEvent, setMouseMove, rpcHidReady],
  );

  const flushRelMouseMovement = useCallback(() => {
    if (relFlushTimer.current !== null) {
      clearTimeout(relFlushTimer.current);
      relFlushTimer.current = null;
    }
    const pending = relPending.current;
    if (!pending.dirty) return;
    relLastFlushTs.current = performance.now();
    const dx = pending.x;
    const dy = pending.y;
    const b = pending.buttons;
    pending.x = 0;
    pending.y = 0;
    pending.dirty = false;

    const totalX = relRemainder.current.x + (Number.isFinite(dx) ? dx : 0);
    const totalY = relRemainder.current.y + (Number.isFinite(dy) ? dy : 0);
    let remX = Math.trunc(totalX);
    let remY = Math.trunc(totalY);
    relRemainder.current = { x: totalX - remX, y: totalY - remY };

    if (remX === 0 && remY === 0) {
      // Only send zero-delta reports on actual button transitions; avoids
      // flooding SCTP and /dev/hidg2 on hover or sub-pixel moves.
      if (b !== relLastButtons.current) {
        sendRelChunk(0, 0, b);
      }
      return;
    }

    // Split large high-DPI / trackpad flicks into valid int8 HID reports
    while (remX !== 0 || remY !== 0) {
      const stepX = Math.max(-MAX_REL_STEP, Math.min(MAX_REL_STEP, remX));
      const stepY = Math.max(-MAX_REL_STEP, Math.min(MAX_REL_STEP, remY));
      sendRelChunk(stepX, stepY, b);
      remX -= stepX;
      remY -= stepY;
    }
  }, [sendRelChunk]);

  const sendRelMouseMovement = useCallback(
    (x: number, y: number, buttons: number, immediate = false) => {
      if (mouseMode !== "relative") return;
      // Keep L/R/M/X1/X2; drop pen-eraser and any future high bits.
      const b = buttons & 0x1f;
      const scale =
        Number.isFinite(mouseSensitivity) && mouseSensitivity > 0 ? mouseSensitivity : 1;
      const sx = (Number.isFinite(x) ? x : 0) * scale;
      const sy = (Number.isFinite(y) ? y : 0) * scale;
      const buttonChanged = relLastButtons.current === null || b !== relLastButtons.current;
      const pending = relPending.current;

      // Flush any buffered movement under the previous button state BEFORE
      // applying a button press/release so fast clicks land at the new cursor position.
      if (buttonChanged && pending.dirty && (pending.x !== 0 || pending.y !== 0)) {
        flushRelMouseMovement();
      }

      pending.x += sx;
      pending.y += sy;
      pending.buttons = b;
      pending.dirty = true;

      // Flush immediately on button transitions, explicit immediate calls, or
      // leading edge (>= REL_MOUSE_COALESCE_MS since last flush) for 0 ms
      // first-move latency; coalesce rapid bursts within 4 ms.
      const now = performance.now();
      const elapsed = now - relLastFlushTs.current;
      if (immediate || buttonChanged || elapsed >= REL_MOUSE_COALESCE_MS) {
        flushRelMouseMovement();
        return;
      }
      if (relFlushTimer.current === null) {
        relFlushTimer.current = setTimeout(
          flushRelMouseMovement,
          Math.max(1, Math.ceil(REL_MOUSE_COALESCE_MS - elapsed)),
        );
      }
    },
    [mouseMode, mouseSensitivity, flushRelMouseMovement],
  );

  useEffect(() => {
    return () => {
      if (relFlushTimer.current !== null) {
        clearTimeout(relFlushTimer.current);
        relFlushTimer.current = null;
      }
      if (blockWheelTimerRef.current !== null) {
        clearTimeout(blockWheelTimerRef.current);
        blockWheelTimerRef.current = null;
      }
    };
  }, []);

  const resetRelMouseTracking = useCallback(() => {
    // Flush any pending relative motion before dropping the pointerleave baseline
    // so fast edge movements are not discarded.
    if (relPending.current.dirty) {
      flushRelMouseMovement();
    }
    if (relFlushTimer.current !== null) {
      clearTimeout(relFlushTimer.current);
      relFlushTimer.current = null;
    }
    relPending.current = { x: 0, y: 0, buttons: relLastButtons.current ?? 0, dirty: false };
    lastRelClient.current = null;
    relRemainder.current = { x: 0, y: 0 };
  }, [flushRelMouseMovement]);

  const getRelMouseMoveHandler = useCallback(
    () => (e: MouseEvent | PointerEvent) => {
      if (mouseMode !== "relative") return;

      const { buttons } = e;
      if (e.type === "pointerdown" || e.type === "pointerup" || e.type === "pointercancel") {
        lastRelClient.current = { x: e.clientX, y: e.clientY };
        sendRelMouseMovement(0, 0, e.type === "pointercancel" ? 0 : buttons, true);
        return;
      }

      let dx = 0;
      let dy = 0;
      if (document.pointerLockElement) {
        dx = e.movementX || 0;
        dy = e.movementY || 0;
        lastRelClient.current = null;
      } else {
        // Outside Pointer Lock (HTTP LAN/WireGuard), scale CSS-pixel deltas by the
        // video stream-to-viewport ratio so a smaller browser window doesn't halve
        // cursor speed on high-DPI targets like iPadOS.
        if (lastRelClient.current !== null) {
          dx = e.clientX - lastRelClient.current.x;
          dy = e.clientY - lastRelClient.current.y;
          const target = e.currentTarget as HTMLVideoElement | null;
          const rect = target?.getBoundingClientRect();
          if (target?.videoWidth && rect?.width && rect.width > 0) {
            const viewportScale = Math.max(1, Math.min(1.75, target.videoWidth / rect.width));
            dx *= viewportScale;
            dy *= viewportScale;
          }
        }
        lastRelClient.current = { x: e.clientX, y: e.clientY };
      }

      sendRelMouseMovement(dx, dy, buttons);
    },
    [sendRelMouseMovement, mouseMode],
  );

  const sendAbsMouseMovement = useCallback(
    (x: number, y: number, buttons: number) => {
      if (mouseMode !== "absolute") return;
      // Keep L/R/M/X1/X2; drop pen-eraser and any future high bits.
      const b = buttons & 0x1f;
      const clampedX = Math.max(0, Math.min(32767, Math.round(x)));
      const clampedY = Math.max(0, Math.min(32767, Math.round(y)));
      const isTransition = absLastButtons.current === null || b !== absLastButtons.current;
      let sent = true;
      if (rpcHidReady) {
        sent = reportAbsMouseEvent(clampedX, clampedY, b, isTransition);
      } else {
        // kept for backward compatibility
        send("absMouseReport", { x: clampedX, y: clampedY, buttons: b });
      }
      if (sent) {
        absLastButtons.current = b;
        setMousePosition(clampedX, clampedY);
        lastAbsPos.current = { x: clampedX, y: clampedY };
      }
    },
    [send, reportAbsMouseEvent, setMousePosition, mouseMode, rpcHidReady],
  );

  const getAbsMouseMoveHandler = useCallback(
    ({
      videoClientWidth,
      videoClientHeight,
      videoWidth,
      videoHeight,
      contentRect,
    }: AbsMouseMoveHandlerProps) =>
      (e: MouseEvent | PointerEvent) => {
        if (mouseMode !== "absolute") return;

        const target = e.currentTarget as HTMLElement | null;
        const rect = target?.getBoundingClientRect();
        const clientWidth = rect?.width || videoClientWidth;
        const clientHeight = rect?.height || videoClientHeight;
        if (!clientWidth || !clientHeight || !videoWidth || !videoHeight) return;

        // Compute coordinates from getBoundingClientRect() rather than offsetX/offsetY
        // so Safari object-contain videos and captured pointers align accurately.
        const localX = rect ? e.clientX - rect.left : e.offsetX;
        const localY = rect ? e.clientY - rect.top : e.offsetY;

        // Get the aspect ratios of the video element and the video stream
        const videoElementAspectRatio = clientWidth / clientHeight;
        const videoStreamAspectRatio = videoWidth / videoHeight;

        // Calculate the effective video display area
        let effectiveWidth = clientWidth;
        let effectiveHeight = clientHeight;
        let offsetX = 0;
        let offsetY = 0;

        if (videoElementAspectRatio > videoStreamAspectRatio) {
          // Pillarboxing: black bars on the left and right
          effectiveWidth = clientHeight * videoStreamAspectRatio;
          offsetX = (clientWidth - effectiveWidth) / 2;
        } else if (videoElementAspectRatio < videoStreamAspectRatio) {
          // Letterboxing: black bars on the top and bottom
          effectiveHeight = clientWidth / videoStreamAspectRatio;
          offsetY = (clientHeight - effectiveHeight) / 2;
        }

        // Narrow to the active non-black screen inside mirrored 16:9 frames
        // (e.g. 4:3 iPad or portrait Android phone with symmetric pillarboxes).
        if (contentRect) {
          const spanX = contentRect.right - contentRect.left;
          const spanY = contentRect.bottom - contentRect.top;
          if (spanX > 0.15 && spanX <= 1 && spanY > 0.15 && spanY <= 1) {
            offsetX += contentRect.left * effectiveWidth;
            effectiveWidth *= spanX;
            offsetY += contentRect.top * effectiveHeight;
            effectiveHeight *= spanY;
          }
        }

        // Clamp mouse position within the effective video boundaries
        const clampedX = Math.min(Math.max(offsetX, localX), offsetX + effectiveWidth);
        const clampedY = Math.min(Math.max(offsetY, localY), offsetY + effectiveHeight);

        // Map clamped mouse position to the video stream's coordinate system
        const relativeX = (clampedX - offsetX) / effectiveWidth;
        const relativeY = (clampedY - offsetY) / effectiveHeight;

        // Convert to HID absolute coordinate system (0-32767 range)
        const x = Math.round(relativeX * 32767);
        const y = Math.round(relativeY * 32767);

        let buttons = e.buttons;
        if ("pointerType" in e && e.pointerType === "touch") {
          if (e.type === "pointerdown" && buttons === 0) {
            buttons = 1;
          } else if (e.type === "pointerup" || e.type === "pointercancel") {
            buttons = 0;
          }
        } else if (e.type === "pointercancel") {
          buttons = 0;
        }

        sendAbsMouseMovement(x, y, buttons);
      },
    [mouseMode, sendAbsMouseMovement],
  );

  const flushWheelRef = useRef<() => void>(() => {});

  const flushWheelAccumulator = useCallback(() => {
    if (scrollThrottling && blockWheelRef.current) {
      return;
    }
    const acc = wheelAccum.current;
    const notchesY = Math.trunc(acc.y / WHEEL_PIXELS_PER_NOTCH);
    const notchesX = Math.trunc(acc.x / WHEEL_PIXELS_PER_NOTCH);
    if (notchesY === 0 && notchesX === 0) return;

    acc.y -= notchesY * WHEEL_PIXELS_PER_NOTCH;
    acc.x -= notchesX * WHEEL_PIXELS_PER_NOTCH;

    // Negate Y: browser deltaY positive = scroll down, HID Wheel positive = scroll up
    const wheelY = Math.max(-127, Math.min(127, (invertScroll ? 1 : -1) * notchesY));
    // X conventions already match (positive = right), but macOS Natural Scrolling
    // inverts both axes at OS level, so we negate X to counteract when inverted
    const wheelX = Math.max(-127, Math.min(127, (invertScroll ? -1 : 1) * notchesX));

    if (wheelY === 0 && wheelX === 0) return;

    reportWheelEvent(wheelY, wheelX);

    // Apply blocking delay based on throttling settings and flush any trailing
    // full notches via flushWheelRef so the timer always sees current settings.
    if (scrollThrottling && !blockWheelRef.current) {
      blockWheelRef.current = true;
      blockWheelTimerRef.current = setTimeout(() => {
        blockWheelRef.current = false;
        blockWheelTimerRef.current = null;
        flushWheelRef.current();
      }, scrollThrottling);
    }
  }, [reportWheelEvent, scrollThrottling, invertScroll]);

  flushWheelRef.current = flushWheelAccumulator;

  const sendWheelPixels = useCallback(
    (pixelDeltaY: number, pixelDeltaX: number) => {
      const now = performance.now();
      const acc = wheelAccum.current;
      if (now - acc.lastTs > WHEEL_IDLE_RESET_MS) {
        // Only clear sub-notch fractional remainder on idle; preserve whole notches.
        acc.x = Math.trunc(acc.x / WHEEL_PIXELS_PER_NOTCH) * WHEEL_PIXELS_PER_NOTCH;
        acc.y = Math.trunc(acc.y / WHEEL_PIXELS_PER_NOTCH) * WHEEL_PIXELS_PER_NOTCH;
      }
      acc.lastTs = now;

      // On direction reversal, clear only the sub-notch fractional remainder so
      // queued whole notches waiting on the throttle timer are not wiped out.
      if (pixelDeltaY !== 0 && Math.sign(pixelDeltaY) !== Math.sign(acc.y)) {
        acc.y = Math.trunc(acc.y / WHEEL_PIXELS_PER_NOTCH) * WHEEL_PIXELS_PER_NOTCH;
      }
      if (pixelDeltaX !== 0 && Math.sign(pixelDeltaX) !== Math.sign(acc.x)) {
        acc.x = Math.trunc(acc.x / WHEEL_PIXELS_PER_NOTCH) * WHEEL_PIXELS_PER_NOTCH;
      }

      // Accumulate before checking throttle so throttled ticks preserve slow trackpad input.
      acc.y += pixelDeltaY;
      acc.x += pixelDeltaX;

      flushWheelAccumulator();
    },
    [flushWheelAccumulator],
  );

  const getMouseWheelHandler = useCallback(
    () => (e: WheelEvent) => {
      // Prevent Safari horizontal two-finger back/forward navigation & rubber-band scroll
      e.preventDefault();

      // Monotonic normalization: discrete wheel clicks (Chrome 100px/detent,
      // Firefox 3 lines/detent) map to 1 HID notch while small trackpad deltas
      // accumulate monotonically at 40px/notch without any discontinuity at 80px.
      const toNotchPixels = (delta: number): number => {
        if (delta === 0) return 0;
        if (e.deltaMode === WheelEvent.DOM_DELTA_LINE) {
          const lines = Math.abs(delta) >= 3 ? delta / 3 : Math.sign(delta);
          return lines * WHEEL_PIXELS_PER_NOTCH;
        }
        if (e.deltaMode === WheelEvent.DOM_DELTA_PAGE) {
          return Math.sign(delta) * WHEEL_PIXELS_PER_NOTCH * 3;
        }
        const abs = Math.abs(delta);
        if (abs >= 100) {
          return (delta / 100) * WHEEL_PIXELS_PER_NOTCH;
        }
        return Math.sign(delta) * Math.min(WHEEL_PIXELS_PER_NOTCH, abs);
      };

      sendWheelPixels(toNotchPixels(e.deltaY), toNotchPixels(e.deltaX));
    },
    [sendWheelPixels],
  );

  const resetMousePosition = useCallback(() => {
    if (mouseMode === "relative") {
      resetRelMouseTracking();
      sendRelMouseMovement(0, 0, 0, true);
      return;
    }
    sendAbsMouseMovement(lastAbsPos.current.x, lastAbsPos.current.y, 0);
  }, [mouseMode, resetRelMouseTracking, sendRelMouseMovement, sendAbsMouseMovement]);

  return {
    getRelMouseMoveHandler,
    getAbsMouseMoveHandler,
    getMouseWheelHandler,
    sendRelMouseMovement,
    sendWheelPixels,
    resetRelMouseTracking,
    resetMousePosition,
  };
}
