package audio

import (
	"math"
	"time"
)

const (
	resampleWindowCap  = 48
	resampleMinSamples = 16
	resampleMinPeriod  = 15 * time.Millisecond
	resampleMaxPeriod  = 36 * time.Millisecond
)

// stereoResampler converts interleaved S16 stereo PCM from an arbitrary I2S
// slave input clock (e.g. 44.1 kHz from iPadOS HDMI via LT7911D) to exact
// 48 kHz frames using 4-point Catmull-Rom cubic interpolation, while tracking
// real input cadence from monotonic timestamps so browser WebRTC audio never
// suffers periodic buffer underruns or pitch shift.
type stereoResampler struct {
	targetRate float64
	activeRate float64
	bypass     bool

	// Monotonic timestamps of consecutive ALSA period completions.
	ts      [resampleWindowCap]time.Time
	tsStart int
	tsCount int

	// 4-sample lookback history per channel for seamless cubic interpolation
	// across consecutive ALSA buffers.
	histL [4]float64
	histR [4]float64
	hasH  bool
	pos   float64 // fractional index relative to the current input buffer (0..N)

	// Queued resampled 48 kHz interleaved stereo samples (2 int16 per frame).
	outBuf []int16
}

func newStereoResampler(targetRate int) *stereoResampler {
	return &stereoResampler{
		targetRate: float64(targetRate),
		activeRate: float64(targetRate),
		bypass:     true,
		outBuf:     make([]int16, 0, CaptureFrameSize*CaptureChannels*4),
	}
}

func (r *stereoResampler) resetClock() {
	r.tsStart = 0
	r.tsCount = 0
}

func (r *stereoResampler) observePeriod(now time.Time, inputFrames int) {
	if r.tsCount > 0 {
		lastIdx := (r.tsStart + r.tsCount - 1) % resampleWindowCap
		dt := now.Sub(r.ts[lastIdx])
		// Ignore burst buffer drains (<15 ms) and XRUN/idle stalls (>45 ms):
		// true 32 / 44.1 / 48 kHz I2S 960-frame periods arrive every 20..30 ms.
		if dt < resampleMinPeriod || dt > resampleMaxPeriod {
			r.tsStart = 0
			r.tsCount = 1
			r.ts[0] = now
			return
		}
	}
	if r.tsCount < resampleWindowCap {
		idx := (r.tsStart + r.tsCount) % resampleWindowCap
		r.ts[idx] = now
		r.tsCount++
	} else {
		r.ts[r.tsStart] = now
		r.tsStart = (r.tsStart + 1) % resampleWindowCap
	}

	if r.tsCount < resampleMinSamples {
		return
	}

	// Check the most recent span first so dynamic standard rate switches
	// (e.g. 48 kHz <-> 44.1 kHz) snap cleanly without averaging old timestamps.
	newestIdx := (r.tsStart + r.tsCount - 1) % resampleWindowCap
	newest := r.ts[newestIdx]
	recentIdx := (r.tsStart + r.tsCount - resampleMinSamples) % resampleWindowCap
	if recentElapsed := newest.Sub(r.ts[recentIdx]).Seconds(); recentElapsed > 0 {
		recentRate := float64((resampleMinSamples-1)*inputFrames) / recentElapsed
		if recentSnap := snapStandardAudioRate(recentRate); recentSnap > 0 && math.Abs(recentSnap-r.activeRate) > 1000 {
			r.tsStart = recentIdx
			r.tsCount = resampleMinSamples
			r.activeRate = recentSnap
			r.bypass = math.Abs(r.activeRate-r.targetRate) < r.targetRate*0.0015
			return
		}
	}

	oldest := r.ts[r.tsStart]
	elapsed := newest.Sub(oldest).Seconds()
	if elapsed <= 0 {
		return
	}
	measured := float64((r.tsCount-1)*inputFrames) / elapsed
	if measured < 28000 || measured > 50000 {
		return
	}

	snapped := snapStandardAudioRate(measured)
	if math.Abs(measured-r.activeRate) > 1000 {
		if snapped > 0 {
			r.activeRate = snapped
		} else {
			r.activeRate = measured
		}
	} else if r.tsCount >= 24 {
		// Smoothly track crystal drift once the measurement window is full.
		target := measured
		if snapped > 0 && math.Abs(measured-snapped) < snapped*0.002 {
			target = 0.7*snapped + 0.3*measured
		}
		r.activeRate = 0.9*r.activeRate + 0.1*target
	} else if snapped > 0 {
		r.activeRate = snapped
	}

	// Bypass resampling when input clock already matches 48 kHz within ±0.15%.
	r.bypass = math.Abs(r.activeRate-r.targetRate) < r.targetRate*0.0015
}

func snapStandardAudioRate(hz float64) float64 {
	standards := [...]float64{32000, 44100, 48000}
	for _, s := range standards {
		if math.Abs(hz-s) <= s*0.025 {
			return s
		}
	}
	return 0
}

// push ingests one interleaved stereo S16 period and appends resampled 48 kHz
// stereo samples into outBuf.
func (r *stereoResampler) push(in []int16) {
	inFrames := len(in) / 2
	if inFrames == 0 {
		return
	}

	if r.bypass && len(r.outBuf) == 0 {
		// Keep lookback warm in case input rate switches later.
		r.updateHistory(in, inFrames)
		r.pos = 0
		r.outBuf = append(r.outBuf, in...)
		return
	}

	if !r.hasH {
		l0 := float64(in[0])
		r0 := float64(in[1])
		for i := 0; i < 4; i++ {
			r.histL[i] = l0
			r.histR[i] = r0
		}
		r.hasH = true
		r.pos = 0
	}

	step := r.activeRate / r.targetRate
	sampleAt := func(idx int) (float64, float64) {
		if idx < 0 {
			h := 4 + idx
			if h < 0 {
				h = 0
			}
			return r.histL[h], r.histR[h]
		}
		if idx >= inFrames {
			idx = inFrames - 1
		}
		return float64(in[idx*2]), float64(in[idx*2+1])
	}

	// Emit output frames while we have at least 1 lookahead sample (idx+2 <= inFrames)
	// so cubic interpolation stays continuous across buffer boundaries.
	limit := float64(inFrames - 2)
	for r.pos < limit {
		i := int(math.Floor(r.pos))
		f := r.pos - float64(i)

		l0, r0 := sampleAt(i - 1)
		l1, r1 := sampleAt(i)
		l2, r2 := sampleAt(i + 1)
		l3, r3 := sampleAt(i + 2)

		r.outBuf = append(r.outBuf, clampInt16(catmullRom(l0, l1, l2, l3, f)))
		r.outBuf = append(r.outBuf, clampInt16(catmullRom(r0, r1, r2, r3, f)))
		r.pos += step
	}

	r.pos -= float64(inFrames)
	r.updateHistory(in, inFrames)
}

func (r *stereoResampler) updateHistory(in []int16, inFrames int) {
	if inFrames >= 4 {
		base := (inFrames - 4) * 2
		for i := 0; i < 4; i++ {
			r.histL[i] = float64(in[base+i*2])
			r.histR[i] = float64(in[base+i*2+1])
		}
		r.hasH = true
		return
	}
	for i := 0; i < inFrames; i++ {
		copy(r.histL[:3], r.histL[1:])
		copy(r.histR[:3], r.histR[1:])
		r.histL[3] = float64(in[i*2])
		r.histR[3] = float64(in[i*2+1])
	}
	r.hasH = true
}

func (r *stereoResampler) popFrame(dst []int16) bool {
	need := len(dst)
	if len(r.outBuf) < need {
		return false
	}
	copy(dst, r.outBuf[:need])
	rem := len(r.outBuf) - need
	copy(r.outBuf[:rem], r.outBuf[need:])
	r.outBuf = r.outBuf[:rem]
	return true
}

func catmullRom(p0, p1, p2, p3, t float64) float64 {
	t2 := t * t
	t3 := t2 * t
	return 0.5 * ((2 * p1) +
		(-p0+p2)*t +
		(2*p0-5*p1+4*p2-p3)*t2 +
		(-p0+3*p1-3*p2+p3)*t3)
}

func clampInt16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(math.Round(v))
}
