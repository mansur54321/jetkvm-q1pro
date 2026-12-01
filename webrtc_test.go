package kvm

import (
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/audio"
	"github.com/jetkvm/kvm/internal/native"
	"github.com/jetkvm/kvm/internal/usbgadget"
	"github.com/pion/webrtc/v4"
)

type recordingNative struct {
	native.EmptyNativeInterface
	mu    sync.Mutex
	calls []string
}

func (n *recordingNative) VideoSetCodecType(codecType int) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, "set-codec:"+strconv.Itoa(codecType))
	return nil
}

func (n *recordingNative) VideoStart() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, "start")
	return nil
}

func (n *recordingNative) VideoStop() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, "stop")
	return nil
}

func (n *recordingNative) VideoRequestKeyframe() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, "keyframe")
	return nil
}

func TestStartNativeVideoForSessionSetsCodecBeforeStart(t *testing.T) {
	tests := []struct {
		name  string
		codec string
		want  []string
	}{
		{
			name:  "h264",
			codec: webrtc.MimeTypeH264,
			want:  []string{"set-codec:0", "start"},
		},
		{
			name:  "h265",
			codec: webrtc.MimeTypeH265,
			want:  []string{"set-codec:1", "start"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalNative := nativeInstance
			recorder := &recordingNative{}
			nativeInstance = recorder
			t.Cleanup(func() {
				nativeInstance = originalNative
			})

			startNativeVideoForSession(&Session{codecMimeType: tt.codec})

			if !reflect.DeepEqual(recorder.calls, tt.want) {
				t.Fatalf("native calls = %v, want %v", recorder.calls, tt.want)
			}
		})
	}
}

func TestLastSessionDisconnectedPreservesReplacementAudio(t *testing.T) {
	// Do not run in parallel: this exercises the package's global session state.
	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: 8000}, "audio", "replacement")
	if err != nil {
		t.Fatal(err)
	}

	originalNative, originalConfig := nativeInstance, config
	nativeInstance = &recordingNative{} // EmptyNativeInterface disables sleep-mode support.
	config = &Config{VideoSleepAfterSec: -1}
	hostDisplayAdvertiseLock.Lock()
	originalAdvertised := hostDisplayAdvertised
	hostDisplayAdvertised = true // Avoid an EDID update during teardown.
	hostDisplayAdvertiseLock.Unlock()
	usbStateLock.Lock()
	originalUSBState := usbState
	usbState = usbgadget.USBStateNotAttached // Keyboard clear must not touch HID.
	usbStateLock.Unlock()
	activeSessionsMutex.Lock()
	originalSessions := actionSessions
	actionSessions = 1
	activeSessionsMutex.Unlock()
	audioMu.Lock()
	originalTrack, originalCancel, originalStopped := audioTrack, audioCancel, audioStopped
	audioMu.Unlock()
	t.Cleanup(func() {
		audioMu.Lock()
		audioTrack, audioCancel, audioStopped = originalTrack, originalCancel, originalStopped
		audioMu.Unlock()
		activeSessionsMutex.Lock()
		actionSessions = originalSessions
		activeSessionsMutex.Unlock()
		usbStateLock.Lock()
		usbState = originalUSBState
		usbStateLock.Unlock()
		hostDisplayAdvertiseLock.Lock()
		hostDisplayAdvertised = originalAdvertised
		hostDisplayAdvertiseLock.Unlock()
		nativeInstance, config = originalNative, originalConfig
	})

	// Reproduce the interleaving without scheduler timing: old teardown has
	// already performed its owner-specific stop and decided it was last.
	if remaining := decrActiveSessions(); remaining != 0 {
		t.Fatalf("old session left %d sessions, want 0", remaining)
	}
	// Before that teardown resumes, a replacement connects and owns capture.
	if active := incrActiveSessions(); active != 1 {
		t.Fatalf("replacement has %d sessions, want 1", active)
	}
	canceled := false
	stopped := make(chan struct{})
	close(stopped) // No capture goroutine or ALSA device is needed.
	audioMu.Lock()
	audioTrack = track
	audioCancel = func() { canceled = true }
	audioStopped = stopped
	audioMu.Unlock()

	onLastSessionDisconnected()

	audioMu.Lock()
	if canceled {
		t.Error("stale last-session teardown canceled replacement audio capture")
	}
	if audioTrack != track || audioCancel == nil || audioStopped != stopped {
		t.Error("stale last-session teardown discarded replacement audio ownership")
	}
	canceled = false
	audioMu.Unlock()

	// The replacement's own teardown must still release its capture.
	stopAudioIfOwner(track)

	audioMu.Lock()
	defer audioMu.Unlock()
	if !canceled {
		t.Error("owner teardown did not cancel replacement audio capture")
	}
	if audioTrack != nil || audioCancel != nil || audioStopped != nil {
		t.Error("owner teardown did not clear replacement audio ownership")
	}
}

func TestNegotiateAudioCodecPrefersOpus(t *testing.T) {
	offerAll := "a=rtpmap:111 opus/48000/2\r\na=rtpmap:9 G722/8000\r\na=rtpmap:0 PCMU/8000\r\n"
	want := webrtc.MimeTypeG722
	if audio.OpusAvailable() {
		want = webrtc.MimeTypeOpus
	}
	if got := negotiateAudioCodec(offerAll); got != want {
		t.Fatalf("negotiateAudioCodec(all) = %q, want %q", got, want)
	}
	if got := negotiateAudioCodec("a=rtpmap:9 G722/8000\r\na=rtpmap:0 PCMU/8000\r\n"); got != webrtc.MimeTypeG722 {
		t.Fatalf("negotiateAudioCodec(g722) = %q, want %q", got, webrtc.MimeTypeG722)
	}
	if got := negotiateAudioCodec("a=rtpmap:0 PCMU/8000\r\n"); got != webrtc.MimeTypePCMU {
		t.Fatalf("negotiateAudioCodec(pcmu) = %q, want %q", got, webrtc.MimeTypePCMU)
	}
	if got := negotiateAudioCodec("m=video 9 UDP/TLS/RTP/SAVPF 96\r\n"); got != "" {
		t.Fatalf("negotiateAudioCodec(none) = %q, want empty", got)
	}
}

func TestIsVideoKeyframe(t *testing.T) {
	h264P := []byte{0, 0, 0, 1, 0x41, 0x9a}
	h264IDR := []byte{0, 0, 0, 1, 0x67, 0x64, 0, 0, 0, 1, 0x68, 0xee, 0, 0, 0, 1, 0x65, 0x88}
	h265P := []byte{0, 0, 0, 1, 0x02, 0x01, 0xd0}
	h265IDR := []byte{0, 0, 0, 1, 0x40, 0x01, 0, 0, 0, 1, 0x42, 0x01, 0, 0, 0, 1, 0x26, 0x01}
	h265CRA := []byte{0, 0, 1, 0x2a, 0x01}

	if isVideoKeyframe(webrtc.MimeTypeH264, h264P) {
		t.Fatal("H.264 P-frame misclassified as keyframe")
	}
	if !isVideoKeyframe(webrtc.MimeTypeH264, h264IDR) {
		t.Fatal("H.264 SPS+PPS+IDR not recognized as keyframe")
	}
	if isVideoKeyframe(webrtc.MimeTypeH265, h265P) {
		t.Fatal("H.265 P-frame misclassified as keyframe")
	}
	if !isVideoKeyframe(webrtc.MimeTypeH265, h265IDR) {
		t.Fatal("H.265 VPS+SPS+IDR not recognized as keyframe")
	}
	if !isVideoKeyframe(webrtc.MimeTypeH265, h265CRA) {
		t.Fatal("H.265 CRA not recognized as keyframe")
	}
}

func TestWriteVideoFrameDropsLeadingNonKeyframes(t *testing.T) {
	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265}, "video", "kvm")
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{
		VideoTrack:    track,
		codecMimeType: webrtc.MimeTypeH265,
	}
	pFrame := []byte{0, 0, 0, 1, 0x02, 0x01, 0xd0}
	bareIDR := []byte{0, 0, 0, 1, 0x26, 0x01, 0xee}
	idrFrame := []byte{
		0, 0, 0, 1, 0x40, 0x01, // VPS
		0, 0, 0, 1, 0x42, 0x01, // SPS
		0, 0, 0, 1, 0x44, 0x01, // PPS
		0, 0, 0, 1, 0x26, 0x01, // IDR
	}

	if err := s.writeVideoFrame(videoClockHardware, pFrame, 16_000_000); err != nil {
		t.Fatal(err)
	}
	if s.videoSynced {
		t.Fatal("session synced on leading P-frame")
	}
	// Bare IDR without VPS/SPS/PPS must NOT declare sync.
	if err := s.writeVideoFrame(videoClockHardware, bareIDR, 24_000_000); err != nil {
		t.Fatal(err)
	}
	if s.videoSynced {
		t.Fatal("session synced on bare IDR without parameter sets")
	}
	if err := s.writeVideoFrame(videoClockHardware, idrFrame, 32_000_000); err != nil {
		t.Fatal(err)
	}
	if !s.videoSynced {
		t.Fatal("session did not sync on IDR frame")
	}
	// Separate VPS/SPS/PPS packets arriving before an IDR must be cached by type
	// and prepended to the IDR (even if the IDR itself carries only PPS).
	s.videoSynced = false
	s.videoVPS = nil
	s.videoSPS = nil
	s.videoPPS = nil
	vps := []byte{0, 0, 0, 1, 0x40, 0x01, 0xaa}
	sps := []byte{0, 0, 0, 1, 0x42, 0x01, 0xbb}
	ppsAndIDR := []byte{0, 0, 0, 1, 0x44, 0x01, 0xcc, 0, 0, 0, 1, 0x26, 0x01, 0xdd}
	if err := s.writeVideoFrame(videoClockHardware, vps, 48_000_000); err != nil {
		t.Fatal(err)
	}
	if err := s.writeVideoFrame(videoClockHardware, sps, 48_000_000); err != nil {
		t.Fatal(err)
	}
	if s.videoSynced || len(s.videoVPS) != len(vps) || len(s.videoSPS) != len(sps) {
		t.Fatalf("expected cached VPS+SPS before IDR, synced=%v vps=%d sps=%d", s.videoSynced, len(s.videoVPS), len(s.videoSPS))
	}
	if err := s.writeVideoFrame(videoClockHardware, ppsAndIDR, 48_000_000); err != nil {
		t.Fatal(err)
	}
	if !s.videoSynced || len(s.videoPPS) == 0 {
		t.Fatalf("expected IDR to sync and record PPS, synced=%v pps=%d", s.videoSynced, len(s.videoPPS))
	}
	// Switching source re-gates until a keyframe from the new source arrives.
	if err := s.writeVideoFrame(videoClockService, pFrame, 1_000_000); err != nil {
		t.Fatal(err)
	}
	if s.videoSynced || !s.videoSourceRestart {
		t.Fatalf("after source switch P-frame: synced=%v restart=%v, want false/true", s.videoSynced, s.videoSourceRestart)
	}
	if err := s.writeVideoFrame(videoClockService, idrFrame, 17_000_000); err != nil {
		t.Fatal(err)
	}
	if !s.videoSynced || s.videoSourceRestart {
		t.Fatalf("after source switch IDR: synced=%v restart=%v, want true/false", s.videoSynced, s.videoSourceRestart)
	}
}

func TestEnsureNativeVideoCodecHandoffAndIdleStop(t *testing.T) {
	origNative := nativeInstance
	origStarted, origCodec := nativeVideoStarted, nativeVideoCodec
	activeSessionsMutex.Lock()
	origSessions := actionSessions
	actionSessions = 1
	activeSessionsMutex.Unlock()

	rec := &recordingNative{}
	nativeInstance = rec
	nativeVideoStarted = false
	nativeVideoCodec = -1
	t.Cleanup(func() {
		nativeInstance = origNative
		nativeVideoStarted, nativeVideoCodec = origStarted, origCodec
		activeSessionsMutex.Lock()
		actionSessions = origSessions
		activeSessionsMutex.Unlock()
	})

	// 1. Initial H.265 start
	startNativeVideoForSession(&Session{codecMimeType: webrtc.MimeTypeH265})
	// 2. Handoff to another H.265 client must not restart encoder
	ensureNativeVideoCodecForSession(&Session{codecMimeType: webrtc.MimeTypeH265})
	// 3. Handoff to H.264 client must cleanly stop -> switch codec -> start
	h264Sess := &Session{codecMimeType: webrtc.MimeTypeH264}
	ensureNativeVideoCodecForSession(h264Sess)
	// 3b. A retired older H.265 session arriving late must NEVER switch VENC back
	oldRetiredH265 := &Session{codecMimeType: webrtc.MimeTypeH265}
	oldRetiredH265.retireInput()
	ensureNativeVideoCodecForSession(oldRetiredH265)
	// 4. Delayed teardown while actionSessions == 1 must NOT stop the replacement
	stopNativeVideoIfIdle()

	want := []string{"set-codec:1", "start", "stop", "set-codec:0", "start"}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Fatalf("native calls = %v, want %v", rec.calls, want)
	}

	// 5. Once active sessions reach 0, stopNativeVideoIfIdle stops capture
	activeSessionsMutex.Lock()
	actionSessions = 0
	activeSessionsMutex.Unlock()
	stopNativeVideoIfIdle()
	want = append(want, "stop")
	if !reflect.DeepEqual(rec.calls, want) {
		t.Fatalf("after idle stop calls = %v, want %v", rec.calls, want)
	}
}

func TestWriteVideoFrameDropsStaleHardwarePFrameAndResyncs(t *testing.T) {
	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265}, "video", "kvm")
	if err != nil {
		t.Fatal(err)
	}
	origNative := nativeInstance
	origClock := hardwareMonotonicNow
	rec := &recordingNative{}
	nativeInstance = rec
	lastHWKeyframeNs.Store(0)
	t.Cleanup(func() {
		nativeInstance = origNative
		hardwareMonotonicNow = origClock
	})

	s := &Session{
		VideoTrack:    track,
		codecMimeType: webrtc.MimeTypeH265,
	}
	idrFrame := []byte{
		0, 0, 0, 1, 0x40, 0x01,
		0, 0, 0, 1, 0x42, 0x01,
		0, 0, 0, 1, 0x44, 0x01,
		0, 0, 0, 1, 0x26, 0x01,
	}
	pFrame := []byte{0, 0, 0, 1, 0x02, 0x01, 0xd0}

	// Sync on a fresh IDR at monotonic t=100s
	hardwareMonotonicNow = func() time.Duration { return 100*time.Second + 10*time.Millisecond }
	if err := s.writeVideoFrame(videoClockHardware, idrFrame, 100*time.Second); err != nil {
		t.Fatal(err)
	}
	if !s.videoSynced {
		t.Fatal("expected sync on fresh IDR")
	}

	// A P-frame 400ms behind CLOCK_MONOTONIC (>350ms threshold) must be dropped and trigger resync + IDR request
	hardwareMonotonicNow = func() time.Duration { return 100*time.Second + 450*time.Millisecond }
	if err := s.writeVideoFrame(videoClockHardware, pFrame, 100*time.Second+50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if s.videoSynced {
		t.Fatal("expected stale hardware P-frame to drop sync and await fresh IDR")
	}

	// Wait briefly for the async keyframe request goroutine
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		got := len(rec.calls)
		rec.mu.Unlock()
		if got > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	rec.mu.Lock()
	calls := append([]string(nil), rec.calls...)
	rec.mu.Unlock()
	if !reflect.DeepEqual(calls, []string{"keyframe"}) {
		t.Fatalf("expected keyframe request on stale frame, got %v", calls)
	}

	// Stale IDR arriving during resync (>550 ms old) must ALSO be dropped!
	hardwareMonotonicNow = func() time.Duration { return 100*time.Second + 700*time.Millisecond }
	if err := s.writeVideoFrame(videoClockHardware, idrFrame, 100*time.Second+100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if s.videoSynced {
		t.Fatal("expected stale IDR during resync to be rejected")
	}

	// Fresh IDR (and moderately delayed WireGuard IDR within 550ms) re-syncs immediately
	hardwareMonotonicNow = func() time.Duration { return 100*time.Second + 760*time.Millisecond }
	if err := s.writeVideoFrame(videoClockHardware, idrFrame, 100*time.Second+550*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if !s.videoSynced {
		t.Fatal("expected IDR within 550ms WireGuard budget to restore sync")
	}
}

func TestCoalesceMouseHidMessages(t *testing.T) {
	// Same-button relative mouse deltas merge cleanly.
	a := hidQueueMessage{DataChannelMessage: webrtc.DataChannelMessage{Data: []byte{0x06, 0x0a, 0xf6, 0x01}}} // dx=+10, dy=-10, btn=1
	b := hidQueueMessage{DataChannelMessage: webrtc.DataChannelMessage{Data: []byte{0x06, 0x14, 0xfb, 0x01}}} // dx=+20, dy=-5, btn=1
	m, ok := coalesceMouseHidMessages(a, b)
	if !ok {
		t.Fatal("expected same-button MouseReports to coalesce")
	}
	if int8(m.Data[1]) != 30 || int8(m.Data[2]) != -15 || m.Data[3] != 1 {
		t.Fatalf("coalesced = %v, want dx=30 dy=-15 btn=1", m.Data)
	}

	// Button transition must NEVER coalesce.
	c := hidQueueMessage{DataChannelMessage: webrtc.DataChannelMessage{Data: []byte{0x06, 0x00, 0x00, 0x00}}}
	if _, ok := coalesceMouseHidMessages(m, c); ok {
		t.Fatal("must not coalesce across button transition")
	}

	// Overflow > 127 must not coalesce.
	big := hidQueueMessage{DataChannelMessage: webrtc.DataChannelMessage{Data: []byte{0x06, 120, 0, 0}}}
	if _, ok := coalesceMouseHidMessages(big, big); ok {
		t.Fatal("must not coalesce when delta overflows int8")
	}
}

func TestWriteVideoFrameDropsRegressingHardwarePTS(t *testing.T) {
	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265}, "video", "kvm")
	if err != nil {
		t.Fatal(err)
	}
	origClock := hardwareMonotonicNow
	t.Cleanup(func() { hardwareMonotonicNow = origClock })

	s := &Session{
		VideoTrack:    track,
		codecMimeType: webrtc.MimeTypeH265,
	}
	idr := []byte{
		0, 0, 0, 1, 0x40, 0x01,
		0, 0, 0, 1, 0x42, 0x01,
		0, 0, 0, 1, 0x44, 0x01,
		0, 0, 0, 1, 0x26, 0x01,
	}
	pFrame := []byte{0, 0, 0, 1, 0x02, 0x01, 0xd0}

	hardwareMonotonicNow = func() time.Duration { return 200*time.Second + 10*time.Millisecond }
	if err := s.writeVideoFrame(videoClockHardware, idr, 200*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.writeVideoFrame(videoClockHardware, pFrame, 200*time.Second+17*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if s.lastHardwarePTS != 200*time.Second+17*time.Millisecond {
		t.Fatalf("lastHardwarePTS = %v, want %v", s.lastHardwarePTS, 200*time.Second+17*time.Millisecond)
	}

	// Out-of-order/duplicate older hardware frame (within 150ms freshness window!)
	// must be silently dropped without moving lastHardwarePTS or videoClock.
	prevClock := s.videoClock
	if err := s.writeVideoFrame(videoClockHardware, pFrame, 200*time.Second+5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := s.writeVideoFrame(videoClockHardware, pFrame, 200*time.Second+17*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if s.videoClock != prevClock || s.lastHardwarePTS != 200*time.Second+17*time.Millisecond {
		t.Fatalf("regressing hardware PTS must not advance RTP clock: clock=%+v lastPTS=%v", s.videoClock, s.lastHardwarePTS)
	}

	// Strictly newer PTS advances normally.
	hardwareMonotonicNow = func() time.Duration { return 200*time.Second + 40*time.Millisecond }
	if err := s.writeVideoFrame(videoClockHardware, pFrame, 200*time.Second+34*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if s.lastHardwarePTS != 200*time.Second+34*time.Millisecond {
		t.Fatalf("newer hardware PTS did not advance: lastPTS=%v", s.lastHardwarePTS)
	}
}

func TestSelectH264Fmtp(t *testing.T) {
	chromiumOffer := "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=rtpmap:111 opus/48000/2\r\n" +
		"m=video 9 UDP/TLS/RTP/SAVPF 102 104 106 127 39\r\n" +
		"a=rtpmap:102 H264/90000\r\n" +
		"a=fmtp:102 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f\r\n" +
		"a=rtpmap:104 H264/90000\r\n" +
		"a=fmtp:104 level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42001f\r\n" +
		"a=rtpmap:106 H264/90000\r\n" +
		"a=fmtp:106 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f\r\n" +
		"a=rtpmap:127 H264/90000\r\n" +
		"a=fmtp:127 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d002a\r\n" +
		"a=rtpmap:39 H264/90000\r\n" +
		"a=fmtp:39 level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=4d001f\r\n"

	if got := selectH264Fmtp(chromiumOffer); got != "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f" {
		t.Fatalf("selectH264Fmtp(chromium) = %q, want Main 4d001f", got)
	}

	highOnly := "m=video 9 UDP/TLS/RTP/SAVPF 112\r\na=rtpmap:112 H264/90000\r\na=fmtp:112 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640028\r\n"
	if got := selectH264Fmtp(highOnly); got != "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f" {
		t.Fatalf("selectH264Fmtp(highOnly) = %q, want High 64001f", got)
	}

	mode0Only := "m=video 9 UDP/TLS/RTP/SAVPF 39\r\na=rtpmap:39 H264/90000\r\na=fmtp:39 level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=4d001f\r\n"
	if got := selectH264Fmtp(mode0Only); got != "" {
		t.Fatalf("selectH264Fmtp(mode0Only) = %q, want empty fallback", got)
	}
}
