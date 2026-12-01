package audio

import (
	"math"
	"testing"
	"time"
)

func TestStereoResampler44100To48000ToneAndRate(t *testing.T) {
	r := newStereoResampler(CaptureSampleRate)
	base := time.Unix(1000, 0)
	period441 := time.Second * CaptureFrameSize / 44100

	// Feed 2 seconds of 1000 Hz stereo sine wave sampled at 44100 Hz.
	const totalInPeriods = 92 // ~2.0 seconds at 21.7687 ms/period
	inBuf := make([]int16, CaptureFrameSize*CaptureChannels)
	outBuf := make([]int16, CaptureFrameSize*CaptureChannels)
	var allOutL []int16
	outFramesAfterLock := 0

	sampleIdx := 0
	for p := 0; p < totalInPeriods; p++ {
		for i := 0; i < CaptureFrameSize; i++ {
			ph := 2 * math.Pi * 1000.0 * float64(sampleIdx) / 44100.0
			v := int16(20000 * math.Sin(ph))
			inBuf[i*2] = v
			inBuf[i*2+1] = -v
			sampleIdx++
		}
		now := base.Add(time.Duration(p+1) * period441)
		r.observePeriod(now, CaptureFrameSize)
		r.push(inBuf)
		for r.popFrame(outBuf) {
			if p >= 25 { // after rate locks onto 44100 Hz
				outFramesAfterLock++
				for i := 0; i < CaptureFrameSize; i++ {
					allOutL = append(allOutL, outBuf[i*2])
				}
			}
		}
	}

	if r.bypass {
		t.Fatalf("expected bypass=false at 44100 Hz, activeRate=%.2f", r.activeRate)
	}
	if math.Abs(r.activeRate-44100) > 100 {
		t.Fatalf("activeRate = %.2f, want ~44100", r.activeRate)
	}

	// Verify output frequency is 1000 Hz at 48000 Hz via zero-crossing count.
	crossings := 0
	for i := 1; i < len(allOutL); i++ {
		if allOutL[i-1] <= 0 && allOutL[i] > 0 {
			crossings++
		}
	}
	durSec := float64(len(allOutL)) / 48000.0
	measuredHz := float64(crossings) / durSec
	if math.Abs(measuredHz-1000.0) > 5.0 {
		t.Fatalf("resampled tone frequency = %.2f Hz, want 1000 Hz (outFrames=%d)", measuredHz, outFramesAfterLock)
	}

	// After 44100 Hz lock, verify output cadence matches ~50.00 frames/sec (vs 45.94 raw).
	inSec := float64((totalInPeriods-25)*CaptureFrameSize) / 44100.0
	outRate := float64(outFramesAfterLock) / inSec
	if outRate < 49.0 || outRate > 51.0 {
		t.Fatalf("output packet rate = %.2f pkt/s, want ~50.00 pkt/s", outRate)
	}
}

func TestStereoResampler48000BypassAndSwitch(t *testing.T) {
	r := newStereoResampler(CaptureSampleRate)
	base := time.Unix(2000, 0)
	period48 := 20 * time.Millisecond
	inBuf := make([]int16, CaptureFrameSize*CaptureChannels)
	outBuf := make([]int16, CaptureFrameSize*CaptureChannels)
	for i := range inBuf {
		inBuf[i] = int16(i % 1000)
	}

	for p := 0; p < 20; p++ {
		r.observePeriod(base.Add(time.Duration(p+1)*period48), CaptureFrameSize)
		r.push(inBuf)
		if !r.popFrame(outBuf) {
			t.Fatalf("period %d did not yield a frame in 48k bypass mode", p)
		}
	}
	if !r.bypass {
		t.Fatalf("expected 48 kHz bypass=true, activeRate=%.2f", r.activeRate)
	}

	// Switch dynamically to 44100 Hz mid-stream.
	tStart := base.Add(21 * period48)
	period441 := time.Second * CaptureFrameSize / 44100
	for p := 0; p < 20; p++ {
		r.observePeriod(tStart.Add(time.Duration(p+1)*period441), CaptureFrameSize)
		r.push(inBuf)
		for r.popFrame(outBuf) {
		}
	}
	if r.bypass || math.Abs(r.activeRate-44100) > 150 {
		t.Fatalf("expected dynamic switch to 44100 Hz, bypass=%v activeRate=%.2f", r.bypass, r.activeRate)
	}
}
