//go:build !linux

package kvm

import "time"

func monotonicClockNow() time.Duration {
	return 0
}
