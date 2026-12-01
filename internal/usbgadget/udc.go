package usbgadget

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func getUdcs() []string {
	var udcs []string

	files, err := os.ReadDir("/sys/devices/platform/usbdrd")
	if err != nil {
		return nil
	}

	for _, file := range files {
		if !file.IsDir() || !strings.HasSuffix(file.Name(), ".usb") {
			continue
		}
		udcs = append(udcs, file.Name())
	}

	return udcs
}

func registeredUDCForDevice(classDir, device string) (string, error) {
	target, err := os.Stat(device)
	if err != nil {
		return "", err
	}
	controllers, err := os.ReadDir(classDir)
	if err != nil {
		return "", err
	}
	for _, entry := range controllers {
		parent := path.Join(classDir, entry.Name(), "device")
		for _, attr := range []string{parent, path.Join(parent, "of_node")} {
			info, err := os.Stat(attr)
			if err == nil && os.SameFile(target, info) {
				return entry.Name(), nil
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
	}
	return "", nil
}

// AttachRegisteredUDC is polled during startup. A configfs UDC write claims a
// free controller atomically, even if another gadget binds after our read.
func (u *UsbGadget) AttachRegisteredUDC() (bool, error) {
	if !u.waitingForUDC.Load() {
		return true, nil
	}
	u.configLock.Lock()
	defer u.configLock.Unlock()
	if !u.waitingForUDC.Load() {
		return true, nil
	}
	if u.attachDisabled {
		return false, nil
	}
	name, err := registeredUDCForDevice(udcClassPath, u.controllerDevice)
	if errors.Is(err, os.ErrNotExist) || (err == nil && name == "") {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	function, err := os.ReadFile(path.Join(udcClassPath, name, "function"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner := strings.TrimSpace(string(function))
	if owner != "" && owner != u.name {
		return false, nil
	}
	bound, err := os.ReadFile(path.Join(u.kvmGadgetPath, "UDC"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if other := strings.TrimSpace(string(bound)); other != "" && other != name {
		return false, fmt.Errorf("gadget %s already bound to %s", u.name, other)
	}
	u.udc = name
	if owner == u.name {
		u.syncMassStorageImageFromKernel()
	}
	u.hidLifecycle.Lock()
	adopted, err := u.configureUsbGadgetLocked(false, false)
	u.hidLifecycle.Unlock()
	if err != nil {
		return false, err
	}
	u.waitingForUDC.Store(false)
	if adopted {
		u.adoptLiveGadget()
	}
	return true, nil
}

// hidgDevicePath is the chardev used to verify HID function health after rebind.
const hidgDevicePath = "/dev/hidg0"

func rebindUsb(udc string, ignoreUnbindError bool) error {
	_ = softDisconnect(udc)

	err := os.WriteFile(path.Join(dwc3Path, "unbind"), []byte(udc), 0644)
	if err != nil && !ignoreUnbindError {
		return err
	}
	err = os.WriteFile(path.Join(dwc3Path, "bind"), []byte(udc), 0644)
	if err != nil {
		return err
	}

	// The DWC3 controller on the RV1106 has a race condition where rapid
	// unbind→bind can leave HID chardevs (e.g. /dev/hidg0) permanently
	// returning ENXIO even though the sysfs entry and device node exist.
	// Verify the chardev is functional; if not, rebind once more with a
	// brief pause to allow the kernel to finish cleanup.
	if !isHidgChardevHealthy() {
		_ = os.WriteFile(path.Join(dwc3Path, "unbind"), []byte(udc), 0644)
		time.Sleep(100 * time.Millisecond)
		if err := os.WriteFile(path.Join(dwc3Path, "bind"), []byte(udc), 0644); err != nil {
			return fmt.Errorf("retry bind after hidg verification failed: %w", err)
		}
	}

	return nil
}

func softConnectPath(udc string) string {
	return path.Join(udcClassPath, udc, "soft_connect")
}

// dwc3RegdumpPath is the controller register dump debugfs exposes. JetKVM
// mounts debugfs from fstab.
func dwc3RegdumpPath(udc string) string {
	return path.Join("/sys/kernel/debug/usb", udc, "regdump")
}

// dwc3RunStop reads DCTL.RUN_STOP from a register dump. The bit is the
// pull-up: soft_connect clears it on "disconnect" and sets it on "connect",
// while the sysfs state and speed files keep their last value across both.
func dwc3RunStop(regdump []byte) (bool, error) {
	for _, line := range strings.Split(string(regdump), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(name) != "DCTL" {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(value), "0x"), 16, 32)
		if err != nil {
			return false, fmt.Errorf("parse DCTL %q: %w", value, err)
		}
		return v&(1<<31) != 0, nil
	}
	return false, fmt.Errorf("DCTL not found in register dump")
}

// isPullupEnabled reports whether the controller presents the gadget to the
// host. Without a readable register dump it reports false, which makes the
// caller rebind as it always did before adoption existed.
func isPullupEnabled(udc string) bool {
	regdump, err := os.ReadFile(dwc3RegdumpPath(udc))
	if err != nil {
		return false
	}
	on, err := dwc3RunStop(regdump)
	return err == nil && on
}

// IsPullupEnabled reports whether the bound UDC currently asserts its D+ pull-up.
func (u *UsbGadget) IsPullupEnabled() bool {
	if u.waitingForUDC.Load() || u.udc == "" {
		return false
	}
	return isPullupEnabled(u.udc)
}

func softDisconnect(udc string) error {
	err := os.WriteFile(softConnectPath(udc), []byte("disconnect"), 0644)
	if err == nil {
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

func softConnect(udc string) error {
	return os.WriteFile(softConnectPath(udc), []byte("connect"), 0644)
}

func (u *UsbGadget) SoftReconnect() error {
	u.configLock.Lock()
	defer u.configLock.Unlock()

	if u.waitingForUDC.Load() {
		return syscall.ENODEV
	}
	if u.controllerDevice != "" {
		// On Q1 Pro stock RV1106 kernel, soft_connect("disconnect") stops the
		// DWC3 IRQ while composite functions remain bound; use clean ConfigFS
		// UDC detach/reattach under hidLifecycle instead.
		return u.withHIDRebind(func() error { return u.rebindUsb(true) })
	}
	if err := softDisconnect(u.udc); err != nil {
		return err
	}
	// The host re-enumerates on reconnect, the same as after a rebind.
	u.resetHidHandover()
	return softConnect(u.udc)
}

func isHidgChardevHealthy() bool {
	f, err := os.OpenFile(hidgDevicePath, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

func (u *UsbGadget) rebindUsb(ignoreUnbindError bool) error {
	u.log.Info().Str("udc", u.udc).Msg("rebinding USB gadget to UDC")
	// f_hid re-initialises the same cdev on every bind. Descriptors left open
	// from the previous bind would drop the fresh refcount to zero when they
	// are finally closed, and every open after that fails with ENXIO.
	u.ResetHIDFiles()
	if u.controllerDevice != "" {
		// On Q1 Pro stock RV1106 kernel, write "\n" directly to configfs UDC
		// (without soft_connect("disconnect") or dwc3/unbind) so Linux runs
		// disconnect -> synchronize_irq -> unbind -> udc_stop in safe order.
		if u.IsGadgetAttachedToUDC() {
			if err := os.WriteFile(path.Join(u.kvmGadgetPath, "UDC"), []byte("\n"), 0644); err != nil && !ignoreUnbindError {
				return err
			}
		}
		u.resetHidHandover()
		time.Sleep(150 * time.Millisecond)
		return os.WriteFile(path.Join(u.kvmGadgetPath, "UDC"), []byte(u.udc), 0644)
	}
	if err := rebindUsb(u.udc, ignoreUnbindError); err != nil {
		return err
	}
	u.resetHidHandover()
	time.Sleep(100 * time.Millisecond)
	if !u.IsGadgetAttachedToUDC() {
		return os.WriteFile(path.Join(u.kvmGadgetPath, "UDC"), []byte(u.udc), 0644)
	}
	return nil
}

// RebindUsb rebinds the USB gadget to the UDC.
func (u *UsbGadget) RebindUsb(ignoreUnbindError bool) error {
	return u.rebindUsbWith(func() error { return u.rebindUsb(ignoreUnbindError) })
}

// rebindUsbWith excludes descriptor admission for the entire public rebind.
// Configuration transactions use withHIDRebind while already holding configLock.
func (u *UsbGadget) rebindUsbWith(rebind func() error) error {
	u.configLock.Lock()
	defer u.configLock.Unlock()

	return u.withHIDRebind(rebind)
}

// withHIDRebind requires configLock and excludes HID access during a rebind.
func (u *UsbGadget) withHIDRebind(rebind func() error) error {
	if u.waitingForUDC.Load() {
		return syscall.ENODEV
	}
	u.hidLifecycle.Lock()
	defer u.hidLifecycle.Unlock()
	// An open may outlive its caller's timeout. It must return and close its
	// old-generation descriptor before the controller can be rebound.
	if err := u.hidOpens.wait(hidOpenDrainTimeout); err != nil {
		return err
	}

	return rebind()
}

// GetUsbState returns the current state of the USB gadget
func (u *UsbGadget) GetUsbState() (state string) {
	if u.waitingForUDC.Load() {
		return USBStateNotAttached
	}
	stateFile := path.Join(udcClassPath, u.udc, "state")
	stateBytes, err := os.ReadFile(stateFile)
	if err != nil {
		if os.IsNotExist(err) {
			return "not attached"
		} else {
			u.log.Trace().Err(err).Msg("failed to read usb state")
		}
		return "unknown"
	}
	return strings.TrimSpace(string(stateBytes))
}

// IsUDCBound checks if the UDC state is bound.
func (u *UsbGadget) IsUDCBound() (bool, error) {
	if u.waitingForUDC.Load() {
		return false, nil
	}
	if u.controllerDevice != "" {
		return u.IsGadgetAttachedToUDC(), nil
	}
	udcFilePath := path.Join(dwc3Path, u.udc)
	_, err := os.Stat(udcFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("error checking USB emulation state: %w", err)
	}
	return true, nil
}

func (u *UsbGadget) IsGadgetAttachedToUDC() bool {
	content, err := os.ReadFile(path.Join(u.kvmGadgetPath, "UDC"))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(content)) != ""
}

// SetEmulationEnabled enables or disables USB emulation after draining HID opens
// and closing cached handles, so no old descriptor survives the controller change.
func (u *UsbGadget) SetEmulationEnabled(enabled bool) error {
	u.configLock.Lock()
	defer u.configLock.Unlock()
	if u.waitingForUDC.Load() {
		u.attachDisabled = !enabled
		return nil
	}
	return u.withHIDRebind(func() error {
		bound, err := u.IsUDCBound()
		if err != nil {
			return err
		}
		// A repeated request must not close healthy HID handles or their LED reader.
		if bound == enabled {
			return nil
		}
		u.ResetHIDFiles()
		if enabled {
			return u.BindUDC()
		}
		return u.UnbindUDC()
	})
}

// BindUDC binds the gadget to the UDC.
func (u *UsbGadget) BindUDC() error {
	if u.waitingForUDC.Load() {
		return syscall.ENODEV
	}
	if u.controllerDevice != "" {
		if err := os.WriteFile(path.Join(u.kvmGadgetPath, "UDC"), []byte(u.udc), 0644); err != nil {
			return fmt.Errorf("error attaching gadget to UDC: %w", err)
		}
		return nil
	}
	err := os.WriteFile(path.Join(dwc3Path, "bind"), []byte(u.udc), 0644)
	if err != nil {
		return fmt.Errorf("error binding UDC: %w", err)
	}
	return nil
}

// UnbindUDC unbinds the gadget from the UDC.
func (u *UsbGadget) UnbindUDC() error {
	if u.waitingForUDC.Load() {
		return syscall.ENODEV
	}
	if u.controllerDevice != "" {
		if err := os.WriteFile(path.Join(u.kvmGadgetPath, "UDC"), []byte("\n"), 0644); err != nil {
			return fmt.Errorf("error detaching gadget from UDC: %w", err)
		}
		return nil
	}
	_ = softDisconnect(u.udc)
	err := os.WriteFile(path.Join(dwc3Path, "unbind"), []byte(u.udc), 0644)
	if err != nil {
		return fmt.Errorf("error unbinding UDC: %w", err)
	}
	return nil
}
