//go:build linux && cgo

package audio

/*
#cgo LDFLAGS: -ldl

#include <dlfcn.h>
#include <stdint.h>
#include <stdio.h>

typedef struct OpusEncoder OpusEncoder;

enum {
	JK_OPUS_OK = 0,
	JK_OPUS_APPLICATION_AUDIO = 2049,
	JK_OPUS_SET_BITRATE_REQUEST = 4002,
	JK_OPUS_SET_COMPLEXITY_REQUEST = 4010,
	JK_OPUS_SET_INBAND_FEC_REQUEST = 4012,
	JK_OPUS_SET_PACKET_LOSS_PERC_REQUEST = 4014,
	JK_OPUS_SET_SIGNAL_REQUEST = 4024,
	JK_OPUS_SIGNAL_MUSIC = 3002,
};

typedef struct {
	void *lib;
	OpusEncoder *(*encoder_create)(int32_t fs, int channels, int application, int *error);
	void (*encoder_destroy)(OpusEncoder *st);
	int32_t (*encode)(OpusEncoder *st, const int16_t *pcm, int frame_size, unsigned char *data, int32_t max_data_bytes);
	int (*encoder_ctl)(OpusEncoder *st, int request, ...);
	const char *(*strerror)(int error);
} jk_opus_api;

static jk_opus_api jk_opus;
static int jk_opus_state = 0; // 0 = unloaded, 1 = loaded, -1 = unavailable

static int jk_opus_load_sym(void **target, const char *name) {
	*target = dlsym(jk_opus.lib, name);
	return *target == NULL ? -1 : 0;
}

static int jk_opus_load(void) {
	if (jk_opus_state != 0) {
		return jk_opus_state == 1 ? 0 : -1;
	}

	const char *candidates[] = {"libopus.so.0", "libopus.so", NULL};
	for (int i = 0; candidates[i] != NULL; i++) {
		jk_opus.lib = dlopen(candidates[i], RTLD_NOW | RTLD_LOCAL);
		if (jk_opus.lib != NULL) {
			break;
		}
	}
	if (jk_opus.lib == NULL) {
		jk_opus_state = -1;
		return -1;
	}

	int err = 0;
	err |= jk_opus_load_sym((void **)&jk_opus.encoder_create, "opus_encoder_create");
	err |= jk_opus_load_sym((void **)&jk_opus.encoder_destroy, "opus_encoder_destroy");
	err |= jk_opus_load_sym((void **)&jk_opus.encode, "opus_encode");
	err |= jk_opus_load_sym((void **)&jk_opus.encoder_ctl, "opus_encoder_ctl");
	jk_opus.strerror = dlsym(jk_opus.lib, "opus_strerror");
	if (err != 0) {
		dlclose(jk_opus.lib);
		jk_opus.lib = NULL;
		jk_opus_state = -1;
		return -1;
	}

	jk_opus_state = 1;
	return 0;
}

static OpusEncoder *jk_opus_create(int sample_rate, int channels, int bitrate, char *errbuf, int errbuf_len) {
	if (jk_opus_load() != 0) {
		snprintf(errbuf, errbuf_len, "libopus.so.0 not available");
		return NULL;
	}

	int err = JK_OPUS_OK;
	OpusEncoder *enc = jk_opus.encoder_create(sample_rate, channels, JK_OPUS_APPLICATION_AUDIO, &err);
	if (enc == NULL || err != JK_OPUS_OK) {
		snprintf(errbuf, errbuf_len, "opus_encoder_create failed: %s",
			jk_opus.strerror ? jk_opus.strerror(err) : "unknown");
		if (enc != NULL) {
			jk_opus.encoder_destroy(enc);
		}
		return NULL;
	}

	// Complexity 4 keeps RV1106 Cortex-A7 CPU usage low (~3-4%) while preserving
	// full-band 20 kHz stereo quality at 128 kbps.
	(void)jk_opus.encoder_ctl(enc, JK_OPUS_SET_BITRATE_REQUEST, (int32_t)bitrate);
	(void)jk_opus.encoder_ctl(enc, JK_OPUS_SET_COMPLEXITY_REQUEST, (int32_t)4);
	(void)jk_opus.encoder_ctl(enc, JK_OPUS_SET_SIGNAL_REQUEST, (int32_t)JK_OPUS_SIGNAL_MUSIC);
	(void)jk_opus.encoder_ctl(enc, JK_OPUS_SET_INBAND_FEC_REQUEST, (int32_t)1);
	(void)jk_opus.encoder_ctl(enc, JK_OPUS_SET_PACKET_LOSS_PERC_REQUEST, (int32_t)5);
	return enc;
}

static int jk_opus_encode(OpusEncoder *enc, const int16_t *pcm, int frame_size, unsigned char *dst, int dst_len) {
	return (int)jk_opus.encode(enc, pcm, frame_size, dst, (int32_t)dst_len);
}

static void jk_opus_destroy(OpusEncoder *enc) {
	if (enc != NULL && jk_opus.encoder_destroy != NULL) {
		jk_opus.encoder_destroy(enc);
	}
}
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

var (
	opusProbeOnce sync.Once
	opusAvailable bool
)

// OpusAvailable reports whether libopus.so.0 can be loaded on this system.
func OpusAvailable() bool {
	opusProbeOnce.Do(func() {
		opusAvailable = C.jk_opus_load() == 0
	})
	return opusAvailable
}

type OpusEncoder struct {
	enc      *C.OpusEncoder
	channels int
}

func NewOpusEncoder(sampleRate, channels, bitrate int) (*OpusEncoder, error) {
	errBuf := make([]byte, 128)
	enc := C.jk_opus_create(
		C.int(sampleRate),
		C.int(channels),
		C.int(bitrate),
		(*C.char)(unsafe.Pointer(&errBuf[0])),
		C.int(len(errBuf)),
	)
	if enc == nil {
		return nil, fmt.Errorf("%s", C.GoString((*C.char)(unsafe.Pointer(&errBuf[0]))))
	}
	return &OpusEncoder{enc: enc, channels: channels}, nil
}

func (e *OpusEncoder) Encode(dst []byte, pcm []int16) (int, error) {
	if e == nil || e.enc == nil {
		return 0, fmt.Errorf("opus encoder is closed")
	}
	if len(pcm) == 0 || len(pcm)%e.channels != 0 {
		return 0, fmt.Errorf("invalid pcm length %d for %d channels", len(pcm), e.channels)
	}
	if len(dst) == 0 {
		return 0, fmt.Errorf("empty destination buffer")
	}
	frameSize := len(pcm) / e.channels
	n := int(C.jk_opus_encode(
		e.enc,
		(*C.int16_t)(unsafe.Pointer(&pcm[0])),
		C.int(frameSize),
		(*C.uchar)(unsafe.Pointer(&dst[0])),
		C.int(len(dst)),
	))
	if n < 0 {
		return 0, fmt.Errorf("opus_encode failed: %d", n)
	}
	return n, nil
}

func (e *OpusEncoder) Close() {
	if e != nil && e.enc != nil {
		C.jk_opus_destroy(e.enc)
		e.enc = nil
	}
}
