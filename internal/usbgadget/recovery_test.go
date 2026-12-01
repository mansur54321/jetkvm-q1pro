package usbgadget

import (
	"testing"
	"time"
)

func TestShouldAttemptUSBRecovery(t *testing.T) {
	now := time.Unix(100, 0)

	tests := []struct {
		name        string
		state       string
		desired     bool
		lastAttempt time.Time
		want        bool
	}{
		{
			name:    "recover when detached and unbound",
			state:   USBStateNotAttached,
			desired: true,
			want:    true,
		},
		{
			name:    "skip when emulation intentionally disabled",
			state:   USBStateNotAttached,
			desired: false,
			want:    false,
		},
		{
			name:    "skip when USB is configured",
			state:   "configured",
			desired: true,
			want:    false,
		},
		{
			name:        "rate limit repeated recovery attempts",
			state:       USBStateNotAttached,
			desired:     true,
			lastAttempt: now.Add(-USBRecoveryRetryInterval + time.Second),
			want:        false,
		},
		{
			name:        "allow retry after interval passes",
			state:       USBStateNotAttached,
			desired:     true,
			lastAttempt: now.Add(-USBRecoveryRetryInterval),
			want:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ShouldAttemptUSBRecovery(tt.state, tt.desired, tt.lastAttempt, now)
			if got != tt.want {
				t.Fatalf("ShouldAttemptUSBRecovery() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestShouldSkipSoftReconnectWhenHostAbsent(t *testing.T) {
	tests := []struct {
		name          string
		hostKnown     bool
		hostPresent   bool
		pullupEnabled bool
		want          bool
	}{
		{"absent host with active pullup skips churn", true, false, true, true},
		{"absent host with pullup off still recovers", true, false, false, false},
		{"present host still recovers", true, true, true, false},
		{"unknown host still recovers", false, false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ShouldSkipSoftReconnectWhenHostAbsent(tt.hostKnown, tt.hostPresent, tt.pullupEnabled); got != tt.want {
				t.Fatalf("ShouldSkipSoftReconnectWhenHostAbsent(%v, %v, %v) = %v, want %v",
					tt.hostKnown, tt.hostPresent, tt.pullupEnabled, got, tt.want)
			}
		})
	}

	g := &UsbGadget{}
	g.waitingForUDC.Store(true)
	if g.IsPullupEnabled() {
		t.Fatal("waitingForUDC gadget reported pullup enabled")
	}
	g.waitingForUDC.Store(false)
	if g.IsPullupEnabled() {
		t.Fatal("gadget with empty UDC reported pullup enabled")
	}
}
