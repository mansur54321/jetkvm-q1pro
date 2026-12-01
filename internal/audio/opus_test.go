package audio

import (
	"math"
	"testing"
)

func TestOpusEncoderFullBandStereo(t *testing.T) {
	if !OpusAvailable() {
		t.Skip("libopus.so.0 not available on this host")
	}

	enc, err := NewOpusEncoder(OpusSampleRate, OpusChannels, OpusBitrate)
	if err != nil {
		t.Fatalf("NewOpusEncoder failed: %v", err)
	}
	defer enc.Close()

	// Generate distinct left (1 kHz) and right (15 kHz — impossible in G.722!) tones.
	pcm := make([]int16, OpusFrameSize*OpusChannels)
	dst := make([]byte, OpusMaxPacketBytes)
	totalBytes := 0
	for frame := 0; frame < 5; frame++ {
		for i := 0; i < OpusFrameSize; i++ {
			sampleIdx := float64(frame*OpusFrameSize + i)
			left := math.Sin(2 * math.Pi * 1000.0 * sampleIdx / float64(OpusSampleRate))
			right := math.Sin(2 * math.Pi * 15000.0 * sampleIdx / float64(OpusSampleRate))
			pcm[2*i] = int16(left * 16000)
			pcm[2*i+1] = int16(right * 16000)
		}
		n, err := enc.Encode(dst, pcm)
		if err != nil {
			t.Fatalf("frame %d encode failed: %v", frame, err)
		}
		if n < 20 || n > OpusMaxPacketBytes {
			t.Fatalf("frame %d encoded unexpected size %d", frame, n)
		}
		// RFC 6716 TOC byte: stereo bit is bit 2 (0x04); CELT fullband configs are >= 16 (bits 7..3).
		toc := dst[0]
		if toc&0x04 == 0 {
			t.Fatalf("frame %d TOC %#02x did not set stereo flag", frame, toc)
		}
		totalBytes += n
	}
	if totalBytes < 500 {
		t.Fatalf("expected high-bitrate stereo Opus output, got only %d bytes across 5 frames", totalBytes)
	}
}
