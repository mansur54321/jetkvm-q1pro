package usbgadget

import (
	"os"
	"testing"
	"time"
)

func touchscreenTestGadget(t *testing.T) (*UsbGadget, *os.File) {
	t.Helper()
	u := newTestGadgetWithKeyboard(t, nil)
	u.enabledDevices = Devices{
		Keyboard:      true,
		RelativeMouse: true,
		Touchscreen:   true,
	}
	u.kbdAutoReleaseTimers = make(map[byte]*time.Timer)
	u.keysDownState.Keys = make([]byte, 6)
	t.Cleanup(u.ResetHIDFiles)
	r, w := wheelReportPipe(t)
	u.touchscreenHidFile = w
	return u, r
}

func TestTouchscreenTapDragReleaseAndHoverIgnored(t *testing.T) {
	u, r := touchscreenTestGadget(t)

	// Hover without press must not emit spurious touch reports.
	if err := u.TouchscreenReport(500, 600, false); err != nil {
		t.Fatal(err)
	}
	expectNoReport(t, r)

	// Press at clamped negative / overflow bounds.
	if err := u.TouchscreenReport(-10, 40000, true); err != nil {
		t.Fatal(err)
	}
	expectReport(t, r, []byte{0x07, 0x00, 0x00, 0x00, 0xff, 0x7f, 0x01})

	// Drag to (1000, 2000).
	if err := u.TouchscreenReport(1000, 2000, true); err != nil {
		t.Fatal(err)
	}
	expectReport(t, r, []byte{0x07, 0x00, 0xe8, 0x03, 0xd0, 0x07, 0x01})

	// Disconnect / ReleaseMouseButtons lifts the held touch cleanly at last position.
	if err := u.ReleaseMouseButtons(); err != nil {
		t.Fatal(err)
	}
	expectReport(t, r, []byte{0x04, 0x00, 0xe8, 0x03, 0xd0, 0x07, 0x01})

	// Second release is a no-op.
	if err := u.ReleaseMouseButtons(); err != nil {
		t.Fatal(err)
	}
	expectNoReport(t, r)
}
