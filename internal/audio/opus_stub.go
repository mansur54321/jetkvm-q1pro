//go:build !linux || !cgo

package audio

import "errors"

func OpusAvailable() bool {
	return false
}

type OpusEncoder struct{}

func NewOpusEncoder(sampleRate, channels, bitrate int) (*OpusEncoder, error) {
	return nil, errors.New("opus encoding requires linux with cgo")
}

func (e *OpusEncoder) Encode(dst []byte, pcm []int16) (int, error) {
	return 0, errors.New("opus encoding requires linux with cgo")
}

func (e *OpusEncoder) Close() {}
