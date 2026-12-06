import { Fragment, useCallback, useEffect, useRef } from "react";
import { MdOutlineContentPasteGo } from "react-icons/md";
import {
  LuCable,
  LuCamera,
  LuCopy,
  LuDownload,
  LuExternalLink,
  LuHardDrive,
  LuMaximize,
  LuRefreshCw,
  LuScanText,
  LuSettings,
  LuSignal,
  LuTerminal,
  LuVolume2,
  LuVolumeX,
  LuX,
  LuZap,
} from "react-icons/lu";
import { FaKeyboard } from "react-icons/fa6";
import { Popover, PopoverButton, PopoverPanel } from "@headlessui/react";
import { CommandLineIcon } from "@heroicons/react/20/solid";

import { SplitButtonGroup, SplitButtonPrimary, SplitButtonCaret } from "@components/SplitButton";

import { cx } from "@/cva.config";
import {
  AvailableTerminalTypes,
  useHidStore,
  useMountMediaStore,
  useCapability,
  useSettingsStore,
  useUiStore,
  useVideoStore,
} from "@hooks/stores";
import { useDeviceUiNavigation } from "@hooks/useAppNavigation";
import { Button } from "@components/Button";
import Container from "@components/Container";
import PasteModal from "@components/popovers/PasteModal";
import WakeOnLanModal from "@components/popovers/WakeOnLan/Index";
import MountPopopover from "@components/popovers/MountPopover";
import ExtensionPopover from "@components/popovers/ExtensionPopover";
import { JsonRpcResponse, useJsonRpc } from "@hooks/useJsonRpc";
import useKeyboard from "@hooks/useKeyboard";
import notifications from "@/notifications";
import { m } from "@localizations/messages.js";

export default function Actionbar({
  requestFullscreen,
  captureScreenshot,
  audioEnabled = false,
}: {
  requestFullscreen: () => Promise<void>;
  captureScreenshot?: (mode: "copy" | "download") => Promise<void>;
  audioEnabled?: boolean;
}) {
  const { navigateTo } = useDeviceUiNavigation();
  const { isVirtualKeyboardEnabled, setVirtualKeyboardEnabled } = useHidStore();
  const { executeMacro } = useKeyboard();
  const {
    setDisableVideoFocusTrap,
    terminalType,
    setTerminalType,
    toggleSidebarView,
    isOcrMode,
    setOcrMode,
    pendingPasteText,
    usbSerialConsoleEnabled,
    setUsbSerialConsoleEnabled,
    isEmbedMode,
  } = useUiStore();
  const pasteButtonRef = useRef<HTMLButtonElement>(null);

  // A clipboard chord on the video hands its text to the paste popover; the
  // popover consumes the text once it is open.
  useEffect(() => {
    if (pendingPasteText === null) return;
    const button = pasteButtonRef.current;
    if (button && !button.hasAttribute("data-open")) button.click();
  }, [pendingPasteText]);
  const { remoteVirtualMediaState } = useMountMediaStore();
  const { width: videoWidth, height: videoHeight } = useVideoStore();
  const { developerMode, audioMuted, setAudioMuted, audioVolume, setAudioVolume } =
    useSettingsStore();
  const shell = useCapability("shell");
  const kvmTerminal = developerMode && shell;
  const extensions = useCapability("extensions");
  const usbSerial = useCapability("usb_serial");
  const usbSerialConsole = usbSerialConsoleEnabled && usbSerial;
  // An OS Services sender on a device with OS Services can offer a shell.
  const osServices = useCapability("os_services");
  const guestTerminal = useVideoStore(state => state.guestTerminal) && osServices;
  const { send } = useJsonRpc();

  useEffect(() => {
    send("getUsbDevices", {}, (resp: JsonRpcResponse) => {
      if ("error" in resp) return;
      const devices = resp.result as { serial_console?: boolean };
      setUsbSerialConsoleEnabled(devices.serial_console === true);
    });
  }, [send, setUsbSerialConsoleEnabled]);

  // Track each Popover independently so switching directly between popovers
  // never leaves disableVideoFocusTrap stuck true or clears it prematurely.
  const openPopovers = useRef<Set<string>>(new Set());
  const checkIfStateChanged = useCallback(
    (id: string, open: boolean) => {
      const had = openPopovers.current.has(id);
      if (open === had) return;
      if (open) {
        openPopovers.current.add(id);
      } else {
        openPopovers.current.delete(id);
        if (openPopovers.current.size === 0) {
          setTimeout(() => {
            if (openPopovers.current.size === 0) {
              setDisableVideoFocusTrap(false);
              console.debug("Popover is closing. Returning focus trap to video");
            }
          }, 0);
        }
      }
    },
    [setDisableVideoFocusTrap],
  );

  const blurActiveActionButton = useCallback(() => {
    setTimeout(() => {
      if (document.activeElement instanceof HTMLElement) {
        document.activeElement.blur();
      }
    }, 0);
  }, []);

  // The terminals this session can open, first one on the button, the rest
  // in its menu.
  const terminals: {
    type: AvailableTerminalTypes;
    label: string;
    icon: React.FC<{ className: string | undefined }>;
  }[] = [
    ...(kvmTerminal
      ? [{ type: "kvm" as const, label: m.kvm_terminal(), icon: CommandLineIcon }]
      : []),
    ...(usbSerialConsole
      ? [{ type: "cdcacm" as const, label: "USB Serial Console", icon: LuTerminal }]
      : []),
    ...(guestTerminal
      ? [{ type: "guest" as const, label: m.guest_terminal(), icon: LuTerminal }]
      : []),
  ];
  const toggleTerminal = (type: AvailableTerminalTypes) =>
    setTerminalType(terminalType === type ? "none" : type);

  const sendQuickShortcut = useCallback(
    (keysList: string[], modifiersList: string[]) => {
      void executeMacro([{ keys: keysList, modifiers: modifiersList, delay: 60 }]);
    },
    [executeMacro],
  );

  const quickShortcutItems = [
    {
      label: m.action_bar_shortcuts_ctrl_alt_del(),
      onClick: () => sendQuickShortcut(["Delete"], ["ControlLeft", "AltLeft"]),
    },
    {
      label: m.action_bar_shortcuts_alt_tab(),
      onClick: () => sendQuickShortcut(["Tab"], ["AltLeft"]),
    },
    {
      label: m.action_bar_shortcuts_alt_f4(),
      onClick: () => sendQuickShortcut(["F4"], ["AltLeft"]),
    },
    {
      label: m.action_bar_shortcuts_meta(),
      onClick: () => sendQuickShortcut([], ["MetaLeft"]),
    },
    {
      label: m.action_bar_shortcuts_spotlight(),
      onClick: () => sendQuickShortcut(["Space"], ["MetaLeft"]),
    },
    {
      label: m.action_bar_shortcuts_ipad_home(),
      onClick: () => sendQuickShortcut(["KeyH"], ["MetaLeft"]),
    },
    {
      label: m.action_bar_shortcuts_print_screen(),
      onClick: () => sendQuickShortcut(["PrintScreen"], []),
    },
    {
      label: m.action_bar_shortcuts_wake_host(),
      icon: LuZap,
      onClick: () => {
        send("wakeHost", {}, (resp: JsonRpcResponse) => {
          if ("error" in resp) {
            notifications.error(String(resp.error.data || resp.error.message || m.unknown_error()));
            return;
          }
          notifications.success(m.action_bar_wake_sent());
        });
      },
    },
    {
      label: m.action_bar_shortcuts_release_keys(),
      onClick: () => {
        send("releaseAllHidInput", {}, (resp: JsonRpcResponse) => {
          if ("error" in resp) return;
          notifications.success(m.action_bar_keys_released());
        });
      },
    },
    {
      label: m.action_bar_shortcuts_refresh_video(),
      icon: LuRefreshCw,
      onClick: () => {
        send("requestVideoKeyframe", {}, (resp: JsonRpcResponse) => {
          if ("error" in resp) return;
          notifications.success(m.action_bar_video_refreshed());
        });
      },
    },
  ];

  return (
    <Container className="border-b border-b-slate-800/20 bg-white dark:border-b-slate-300/20 dark:bg-slate-900">
      <div
        onKeyUp={e => e.stopPropagation()}
        onKeyDown={e => e.stopPropagation()}
        className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 py-1.5"
      >
        <div className="relative flex flex-wrap items-center gap-x-2 gap-y-2">
          {terminals.length > 1 ? (
            <SplitButtonGroup>
              <SplitButtonPrimary
                icon={terminals[0].icon}
                label={terminals[0].label}
                onClick={() => toggleTerminal(terminals[0].type)}
              />
              <SplitButtonCaret
                menuItems={terminals.slice(1).map(terminal => ({
                  label: terminal.label,
                  icon: terminal.icon,
                  onClick: () => toggleTerminal(terminal.type),
                  active: terminalType === terminal.type,
                }))}
              />
            </SplitButtonGroup>
          ) : terminals.length === 1 ? (
            <Button
              size="XS"
              theme="light"
              text={terminals[0].label}
              LeadingIcon={terminals[0].icon}
              onClick={() => toggleTerminal(terminals[0].type)}
            />
          ) : null}
          <Popover>
            <SplitButtonGroup>
              <PopoverButton
                as={SplitButtonPrimary}
                ref={pasteButtonRef}
                icon={MdOutlineContentPasteGo}
                label={m.paste_text()}
                onClick={() => setDisableVideoFocusTrap(true)}
              />
              <SplitButtonCaret
                menuItems={[
                  {
                    label: m.action_bar_copy_text(),
                    icon: LuScanText,
                    onClick: () => setOcrMode(!isOcrMode),
                    active: isOcrMode,
                    disabled: videoWidth === 0 || videoHeight === 0,
                  },
                ]}
              />
            </SplitButtonGroup>
            <PopoverPanel
              anchor="bottom start"
              transition
              className={cx(
                "z-10 flex w-[420px] origin-top flex-col overflow-visible!",
                "flex origin-top flex-col transition duration-300 ease-out data-closed:translate-y-8 data-closed:opacity-0",
              )}
            >
              {({ open }) => {
                checkIfStateChanged("paste", open);
                return (
                  <div className="mx-auto w-full max-w-xl">
                    <PasteModal />
                  </div>
                );
              }}
            </PopoverPanel>
          </Popover>
          <div className="relative">
            <Popover>
              <PopoverButton as={Fragment}>
                <Button
                  size="XS"
                  theme="light"
                  text={m.action_bar_virtual_media()}
                  LeadingIcon={({ className }) => {
                    return (
                      <>
                        <LuHardDrive className={className} />
                        <div
                          className={cx(className, "h-2 w-2 rounded-full bg-blue-700", {
                            hidden: !remoteVirtualMediaState,
                          })}
                        />
                      </>
                    );
                  }}
                  onClick={() => {
                    setDisableVideoFocusTrap(true);
                  }}
                />
              </PopoverButton>
              <PopoverPanel
                anchor="bottom start"
                transition
                className={cx(
                  "z-10 flex w-[420px] origin-top flex-col overflow-visible!",
                  "flex origin-top flex-col transition duration-300 ease-out data-closed:translate-y-8 data-closed:opacity-0",
                )}
              >
                {({ open }) => {
                  checkIfStateChanged("mount", open);
                  return (
                    <div className="mx-auto w-full max-w-xl">
                      <MountPopopover />
                    </div>
                  );
                }}
              </PopoverPanel>
            </Popover>
          </div>
          <div>
            <Popover>
              <PopoverButton as={Fragment}>
                <Button
                  size="XS"
                  theme="light"
                  text={m.action_bar_wake_on_lan()}
                  onClick={() => {
                    setDisableVideoFocusTrap(true);
                  }}
                  LeadingIcon={({ className }) => (
                    <svg
                      className={className}
                      xmlns="http://www.w3.org/2000/svg"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      strokeWidth="2"
                      strokeLinecap="round"
                      strokeLinejoin="round"
                    >
                      <path d="m15 20 3-3h2a2 2 0 0 0 2-2V6a2 2 0 0 0-2-2H4a2 2 0 0 0-2 2v9a2 2 0 0 0 2 2h2l3 3z" />
                      <path d="M6 8v1" />
                      <path d="M10 8v1" />
                      <path d="M14 8v1" />
                      <path d="M18 8v1" />
                    </svg>
                  )}
                />
              </PopoverButton>
              <PopoverPanel
                anchor="bottom start"
                transition
                style={{
                  transitionProperty: "opacity",
                }}
                className={cx(
                  "z-10 flex w-[420px] origin-top flex-col overflow-visible!",
                  "flex origin-top flex-col transition duration-300 ease-out data-closed:translate-y-8 data-closed:opacity-0",
                )}
              >
                {({ open }) => {
                  checkIfStateChanged("wol", open);
                  return (
                    <div className="mx-auto w-full max-w-xl">
                      <WakeOnLanModal />
                    </div>
                  );
                }}
              </PopoverPanel>
            </Popover>
          </div>
          <div className="hidden lg:block">
            <SplitButtonGroup>
              <SplitButtonPrimary
                icon={FaKeyboard}
                label={m.action_bar_virtual_keyboard()}
                onClick={() => {
                  setVirtualKeyboardEnabled(!isVirtualKeyboardEnabled);
                  blurActiveActionButton();
                }}
              />
              <SplitButtonCaret menuItems={quickShortcutItems} />
            </SplitButtonGroup>
          </div>
          {captureScreenshot && (
            <div className="hidden sm:block">
              <SplitButtonGroup>
                <SplitButtonPrimary
                  icon={LuCamera}
                  label={m.action_bar_screenshot()}
                  disabled={videoWidth === 0 || videoHeight === 0}
                  onClick={() => {
                    void captureScreenshot("copy");
                    blurActiveActionButton();
                  }}
                />
                <SplitButtonCaret
                  menuItems={[
                    {
                      label: m.action_bar_screenshot_copy(),
                      icon: LuCopy,
                      disabled: videoWidth === 0 || videoHeight === 0,
                      onClick: () => void captureScreenshot("copy"),
                    },
                    {
                      label: m.action_bar_screenshot_download(),
                      icon: LuDownload,
                      disabled: videoWidth === 0 || videoHeight === 0,
                      onClick: () => void captureScreenshot("download"),
                    },
                  ]}
                />
              </SplitButtonGroup>
            </div>
          )}
          {audioEnabled && (
            <Popover>
              <SplitButtonGroup>
                <SplitButtonPrimary
                  icon={audioMuted || audioVolume === 0 ? LuVolumeX : LuVolume2}
                  label={`${audioMuted ? 0 : Math.round(audioVolume * 100)}%`}
                  title={audioMuted ? m.action_bar_audio_unmute() : m.action_bar_audio_mute()}
                  onClick={() => {
                    setAudioMuted(!audioMuted);
                    blurActiveActionButton();
                  }}
                />
                <PopoverButton
                  type="button"
                  aria-label={m.action_bar_audio_volume()}
                  onClick={() => setDisableVideoFocusTrap(true)}
                  className={cx(
                    "inline-flex h-[28px] cursor-pointer items-center rounded-r-sm border border-l-slate-800/15 bg-white px-1.5 text-xs text-black shadow-xs transition-all duration-200",
                    "border-slate-800/30 hover:bg-blue-50/80 dark:border-slate-300/20 dark:border-l-slate-300/10 dark:bg-slate-800 dark:text-white dark:hover:bg-slate-700",
                  )}
                >
                  ▾
                </PopoverButton>
              </SplitButtonGroup>
              <PopoverPanel
                anchor="bottom start"
                transition
                className="z-20 mt-1 w-48 rounded-md border border-slate-800/20 bg-white p-3 shadow-md transition duration-200 ease-out data-closed:opacity-0 dark:border-slate-300/20 dark:bg-slate-800"
              >
                {({ open }) => {
                  checkIfStateChanged("audio", open);
                  return (
                    <div className="space-y-2">
                      <div className="flex items-center justify-between text-xs font-medium text-slate-800 dark:text-slate-200">
                        <span>{m.action_bar_audio_volume()}</span>
                        <span>{audioMuted ? 0 : Math.round(audioVolume * 100)}%</span>
                      </div>
                      <input
                        type="range"
                        min={0}
                        max={100}
                        value={audioMuted ? 0 : Math.round(audioVolume * 100)}
                        onChange={e => {
                          const v = Number(e.target.value) / 100;
                          setAudioVolume(v);
                          if (v > 0 && audioMuted) setAudioMuted(false);
                          if (v === 0 && !audioMuted) setAudioMuted(true);
                        }}
                        className="w-full accent-blue-600"
                      />
                    </div>
                  );
                }}
              </PopoverPanel>
            </Popover>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-x-2 gap-y-2">
          {extensions && (
            <Popover>
              <PopoverButton as={Fragment}>
                <Button
                  size="XS"
                  theme="light"
                  text={m.action_bar_extension()}
                  LeadingIcon={LuCable}
                  onClick={() => {
                    setDisableVideoFocusTrap(true);
                  }}
                />
              </PopoverButton>
              <PopoverPanel
                anchor="bottom start"
                transition
                className={cx(
                  "z-10 flex w-[420px] flex-col overflow-visible!",
                  "flex origin-top flex-col transition duration-300 ease-out data-closed:translate-y-8 data-closed:opacity-0",
                )}
              >
                {({ open }) => {
                  checkIfStateChanged("extension", open);
                  return <ExtensionPopover />;
                }}
              </PopoverPanel>
            </Popover>
          )}

          <div className="block lg:hidden">
            <SplitButtonGroup>
              <SplitButtonPrimary
                icon={FaKeyboard}
                label={m.action_bar_virtual_keyboard()}
                onClick={() => {
                  setVirtualKeyboardEnabled(!isVirtualKeyboardEnabled);
                  blurActiveActionButton();
                }}
              />
              <SplitButtonCaret menuItems={quickShortcutItems} />
            </SplitButtonGroup>
          </div>
          <div className="hidden md:block">
            <Button
              size="XS"
              theme="light"
              text={m.action_bar_connection_stats()}
              LeadingIcon={({ className }) => (
                <LuSignal className={cx(className, "mb-0.5 text-green-500")} strokeWidth={4} />
              )}
              onClick={() => {
                toggleSidebarView("connection-stats");
              }}
            />
          </div>
          {!isEmbedMode && (
            <div>
              <Button
                size="XS"
                theme="light"
                text={m.action_bar_settings()}
                LeadingIcon={LuSettings}
                onClick={() => {
                  setDisableVideoFocusTrap(true);
                  navigateTo("/settings");
                }}
              />
            </div>
          )}

          <div className="hidden items-center gap-x-2 lg:flex">
            <div className="h-4 w-px bg-slate-300 dark:bg-slate-600" />
            {isEmbedMode ? (
              <Button
                size="XS"
                theme="light"
                text={m.close()}
                LeadingIcon={LuX}
                onClick={() => window.close()}
              />
            ) : (
              <SplitButtonGroup>
                <SplitButtonPrimary
                  icon={LuMaximize}
                  label={m.action_bar_fullscreen()}
                  onClick={() => requestFullscreen()}
                />
                <SplitButtonCaret
                  menuItems={[
                    {
                      label: m.action_bar_compact_window(),
                      icon: LuExternalLink,
                      onClick: () => {
                        const url = new URL(window.location.href);
                        url.searchParams.set("embed", "");
                        window.open(url.toString(), "_blank", "noopener");
                      },
                    },
                  ]}
                />
              </SplitButtonGroup>
            )}
          </div>
        </div>
      </div>
    </Container>
  );
}
