package usbgadget

import (
	"fmt"
	"os"
	"time"
)

var touchscreenConfig = gadgetConfigItem{
	order:      1001,
	device:     "hid.usb1",
	path:       []string{"functions", "hid.usb1"},
	configPath: []string{"hid.usb1"},
	attrs: gadgetAttributes{
		"protocol":        "0",
		"subclass":        "0",
		"report_length":   "7",
		"no_out_endpoint": "1",
		"wakeup_on_write": "0",
	},
	reportDesc:  touchscreenReportDesc,
	inEndpoints: 1,
}

// Single-contact HID Multi-Touch Digitizer Touchscreen (Usage Page 0x0D,
// Usage 0x04). Including Contact ID (0x51) binds Linux/Android hid-multitouch
// with INPUT_PROP_DIRECT + BTN_TOUCH + ABS_MT_POSITION_X/Y while omitting a
// Feature report so hosts never stall waiting for GET_REPORT on f_hid.
var touchscreenReportDesc = []byte{
	0x05, 0x0D, // Usage Page (Digitizer)
	0x09, 0x04, // Usage (Touch Screen)
	0xA1, 0x01, // Collection (Application)
	0x09, 0x22, //   Usage (Finger)
	0xA1, 0x02, //   Collection (Logical)
	0x09, 0x42, //     Usage (Tip Switch)
	0x09, 0x32, //     Usage (In Range)
	0x09, 0x47, //     Usage (Confidence)
	0x15, 0x00, //     Logical Minimum (0)
	0x25, 0x01, //     Logical Maximum (1)
	0x75, 0x01, //     Report Size (1)
	0x95, 0x03, //     Report Count (3)
	0x81, 0x02, //     Input (Data, Var, Abs)
	0x75, 0x05, //     Report Size (5)
	0x95, 0x01, //     Report Count (1)
	0x81, 0x03, //     Input (Cnst, Var, Abs)
	0x09, 0x51, //     Usage (Contact Identifier)
	0x15, 0x00, //     Logical Minimum (0)
	0x25, 0x0F, //     Logical Maximum (15)
	0x75, 0x08, //     Report Size (8)
	0x95, 0x01, //     Report Count (1)
	0x81, 0x02, //     Input (Data, Var, Abs)
	0x05, 0x01, //     Usage Page (Generic Desktop)
	0x09, 0x30, //     Usage (X)
	0x09, 0x31, //     Usage (Y)
	0x16, 0x00, 0x00, // Logical Minimum (0)
	0x26, 0xFF, 0x7F, // Logical Maximum (32767)
	0x36, 0x00, 0x00, // Physical Minimum (0)
	0x46, 0xFF, 0x7F, // Physical Maximum (32767)
	0x75, 0x10, //     Report Size (16)
	0x95, 0x02, //     Report Count (2)
	0x81, 0x02, //     Input (Data, Var, Abs)
	0xC0,       //   End Collection (Logical)
	0x05, 0x0D, //   Usage Page (Digitizer)
	0x09, 0x54, //   Usage (Contact Count)
	0x15, 0x00, //   Logical Minimum (0)
	0x25, 0x0F, //   Logical Maximum (15)
	0x75, 0x08, //   Report Size (8)
	0x95, 0x01, //   Report Count (1)
	0x81, 0x02, //   Input (Data, Var, Abs)
	0xC0, // End Collection (Application)
}

const (
	touchFlagTipSwitch  byte = 1 << 0
	touchFlagInRange    byte = 1 << 1
	touchFlagConfidence byte = 1 << 2
)

func (u *UsbGadget) touchscreenWriteHidFile(data []byte) error {
	if u.touchscreenHidFile == nil {
		path, err := u.hidDevicePath("touchscreen")
		if err != nil {
			return err
		}
		u.touchscreenHidFile, err = u.openWithTimeout(path, os.O_RDWR, 0666, 3*time.Second)
		if err != nil {
			return fmt.Errorf("failed to open %s: %w", path, err)
		}
	}

	n, err := u.writeWithTimeout(u.touchscreenHidFile, data)
	if err != nil {
		u.logWithSuppression("touchscreenWriteHidFile", 100, u.log, err, "failed to write to the touchscreen")
		u.touchscreenHidFile.Close()
		u.touchscreenHidFile = nil
		return err
	}
	if n != len(data) {
		return os.ErrDeadlineExceeded
	}
	u.resetLogSuppressionCounter("touchscreenWriteHidFile")
	return nil
}

func (u *UsbGadget) HasTouchscreen() bool {
	return u.activeDevices().Touchscreen
}

// TouchscreenReport translates an absolute coordinate + press state into a
// 7-byte HID Multi-Touch Digitizer report for Android / touch targets.
func (u *UsbGadget) TouchscreenReport(x int, y int, pressed bool) error {
	u.hidLifecycle.RLock()
	defer u.hidLifecycle.RUnlock()

	if !u.HasTouchscreen() {
		return nil
	}

	u.touchscreenLock.Lock()
	defer u.touchscreenLock.Unlock()

	if !pressed && !u.touchscreenDown {
		return nil
	}
	if err := u.touchscreenReportLocked(x, y, pressed); err != nil {
		return err
	}
	u.resetUserInputTime()
	return nil
}

func (u *UsbGadget) touchscreenReportLocked(x int, y int, pressed bool) error {
	if x < 0 {
		x = 0
	} else if x > 32767 {
		x = 32767
	}
	if y < 0 {
		y = 0
	} else if y > 32767 {
		y = 32767
	}

	flags := touchFlagConfidence
	if pressed {
		flags |= touchFlagTipSwitch | touchFlagInRange
	}
	// Contact Count stays 1 for the lift frame so hid-multitouch processes
	// Contact ID 0 with TipSwitch=0 and emits BTN_TOUCH=0 cleanly.
	err := u.touchscreenWriteHidFile([]byte{
		flags,
		0,            // Contact ID 0
		byte(x),      // X Low Byte
		byte(x >> 8), // X High Byte
		byte(y),      // Y Low Byte
		byte(y >> 8), // Y High Byte
		1,            // Contact Count = 1 contact in this frame
	})
	if err != nil {
		return err
	}

	prevDown := u.touchscreenDown
	u.touchscreenDown = pressed
	u.touchscreenX = x
	u.touchscreenY = y
	if pressed != prevDown {
		updateHidHandover(func(h *hidHandover) {
			h.TouchDown, h.TouchX, h.TouchY = pressed, x, y
		})
	}
	return nil
}

func (u *UsbGadget) releaseTouchscreen() error {
	u.hidLifecycle.RLock()
	defer u.hidLifecycle.RUnlock()

	if !u.HasTouchscreen() {
		return nil
	}

	u.touchscreenLock.Lock()
	defer u.touchscreenLock.Unlock()

	if !u.touchscreenDown {
		return nil
	}
	return u.touchscreenReportLocked(u.touchscreenX, u.touchscreenY, false)
}
