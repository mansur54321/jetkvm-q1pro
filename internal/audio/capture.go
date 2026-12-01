package audio

import "errors"

const (
	CaptureSampleRate    = 48000
	CaptureChannels      = 2
	CaptureFrameSize     = 960
	PCMUFrameSize        = 160
	G722InputSampleRate  = 16000
	G722InputFrameSize   = 320
	G722EncodedFrameSize = 160
	OpusSampleRate       = 48000
	OpusChannels         = 2
	OpusFrameSize        = 960
	OpusBitrate          = 128000
	OpusMaxPacketBytes   = 1276
)

type Codec int

const (
	CodecPCMU Codec = iota
	CodecG722
	CodecOpus
)

func (c Codec) String() string {
	switch c {
	case CodecOpus:
		return "Opus"
	case CodecG722:
		return "G722"
	case CodecPCMU:
		return "PCMU"
	default:
		return "unknown"
	}
}

// ErrNoAudioData is returned when the capture device produced no frames this
// poll cycle. The caller should retry; it is not a fatal error.
var ErrNoAudioData = errors.New("audio capture idle")
