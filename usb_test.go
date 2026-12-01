package kvm

import (
	"fmt"
	"slices"
	"testing"
)

type fakeMouseTarget struct {
	touch bool
	abs   bool
	rel   bool
	calls []string
}

func (f *fakeMouseTarget) HasTouchscreen() bool   { return f.touch }
func (f *fakeMouseTarget) HasAbsoluteMouse() bool { return f.abs }
func (f *fakeMouseTarget) HasRelativeMouse() bool { return f.rel }
func (f *fakeMouseTarget) TouchscreenReport(x int, y int, pressed bool) error {
	f.calls = append(f.calls, fmt.Sprintf("touch(%d,%d,%t)", x, y, pressed))
	return nil
}
func (f *fakeMouseTarget) AbsMouseReport(x int, y int, buttons uint8) error {
	f.calls = append(f.calls, fmt.Sprintf("abs(%d,%d,%d)", x, y, buttons))
	return nil
}
func (f *fakeMouseTarget) RelMouseReport(mx int8, my int8, buttons uint8) error {
	f.calls = append(f.calls, fmt.Sprintf("rel(%d,%d,%d)", mx, my, buttons))
	return nil
}
func (f *fakeMouseTarget) AbsMouseWheelReport(wheelY int8, wheelX int8) error {
	f.calls = append(f.calls, fmt.Sprintf("absWheel(%d,%d)", wheelY, wheelX))
	return nil
}
func (f *fakeMouseTarget) RelMouseWheelReport(wheelY int8, wheelX int8) error {
	f.calls = append(f.calls, fmt.Sprintf("relWheel(%d,%d)", wheelY, wheelX))
	return nil
}

func TestRouteAbsMouseReportAndroidTouchscreenAndBack(t *testing.T) {
	touchRightClickForwarded.Store(false)
	t.Cleanup(func() { touchRightClickForwarded.Store(false) })

	f := &fakeMouseTarget{touch: true, abs: false, rel: true}
	_ = routeAbsMouseReport(f, 100, 200, 1) // left tap down
	_ = routeAbsMouseReport(f, 150, 250, 1) // drag
	_ = routeAbsMouseReport(f, 150, 250, 0) // release
	_ = routeAbsMouseReport(f, 150, 250, 2) // right click down -> Android Back
	_ = routeAbsMouseReport(f, 150, 250, 2) // held right click must not duplicate rel report
	_ = routeAbsMouseReport(f, 150, 250, 0) // right click up

	want := []string{
		"touch(100,200,true)",
		"touch(150,250,true)",
		"touch(150,250,false)",
		"touch(150,250,false)",
		"rel(0,0,2)",
		"touch(150,250,false)",
		"touch(150,250,false)",
		"rel(0,0,0)",
	}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
}

func TestRouteWheelReportFollowsActiveMode(t *testing.T) {
	f := &fakeMouseTarget{abs: true, rel: true}
	lastMouseModeRelative.Store(true)
	_ = routeWheelReport(f, -1, 0)

	lastMouseModeRelative.Store(false)
	_ = routeWheelReport(f, 1, -1)

	// When absolute mouse is disabled (e.g. Android/iOS preset), wheel falls back to relative.
	f.abs = false
	_ = routeWheelReport(f, 2, 0)

	want := []string{"relWheel(-1,0)", "absWheel(1,-1)", "relWheel(2,0)"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
}
