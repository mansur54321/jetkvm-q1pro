package kvm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jetkvm/kvm/internal/audio"
	"github.com/jetkvm/kvm/internal/diagnostics"
	"github.com/jetkvm/kvm/internal/hidrpc"
	"github.com/jetkvm/kvm/internal/logging"
	"github.com/jetkvm/kvm/internal/osservices"
	"github.com/jetkvm/kvm/internal/playoutdelay"
	"github.com/jetkvm/kvm/internal/q1tailscale"
	"github.com/jetkvm/kvm/internal/rtpclock"
	"github.com/jetkvm/kvm/internal/sync"
	"github.com/jetkvm/kvm/internal/timinglog"
	"github.com/jetkvm/kvm/internal/usbgadget"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/gin-gonic/gin"
	"github.com/pion/dtls/v3"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/rs/zerolog"
)

type Session struct {
	peerConnection           *webrtc.PeerConnection
	VideoTrack               *webrtc.TrackLocalStaticSample
	videoTap                 *timinglog.VideoTap
	AudioTrack               *webrtc.TrackLocalStaticSample
	ControlChannel           *webrtc.DataChannel
	RPCChannel               *webrtc.DataChannel
	q1ControlChannel         *webrtc.DataChannel // guarded by sessionSwitchMu
	HidChannel               *webrtc.DataChannel
	shouldUmountVirtualMedia bool

	rpcQueue chan webrtc.DataChannelMessage

	hidRPCAvailable          bool
	lastKeepAliveArrivalTime time.Time  // Track when last keep-alive packet arrived
	lastTimerResetTime       time.Time  // Track when auto-release timer was last reset
	keepAliveJitterLock      sync.Mutex // Protect jitter compensation timing state
	hidQueue                 []chan hidQueueMessage
	mouseEnqMu               sync.Mutex
	lastEnqueuedMouseBtn     uint8
	hasLastEnqueuedMouseBtn  bool

	keysDownStateQueue chan usbgadget.KeysDownState
	done               chan struct{}
	closeOnce          sync.Once

	inputMu      sync.RWMutex
	inputRetired bool

	codecMimeType string

	local     bool
	signaling *websocket.Conn

	videoClockMu       sync.Mutex
	videoClock         rtpclock.Clock
	videoSource        videoClockSource
	videoSynced        bool
	videoSourceRestart bool
	lastHardwarePTS    time.Duration
	videoVPS           []byte
	videoSPS           []byte
	videoPPS           []byte
}

type videoClockSource int

const (
	videoClockHardware videoClockSource = iota
	videoClockService
)

type videoFrameNALInfo struct {
	hasKeyframe bool
	hasSlice    bool
	hasVPS      bool
	hasSPS      bool
	hasPPS      bool
	vps         []byte
	sps         []byte
	pps         []byte
}

var annexBStartCode3 = []byte{0, 0, 1}

// inspectVideoNALs classifies an Annex-B encoded buffer in a single zero-alloc
// pass and extracts individual VPS/SPS/PPS NAL units (with start codes) so a
// freshly connected or resyncing decoder always receives a complete
// parameter-set prefix before an IDR.
func inspectVideoNALs(codecMimeType string, frame []byte) videoFrameNALInfo {
	isH264 := strings.EqualFold(codecMimeType, webrtc.MimeTypeH264)
	isH265 := strings.EqualFold(codecMimeType, webrtc.MimeTypeH265)
	if !isH264 && !isH265 {
		return videoFrameNALInfo{hasKeyframe: true}
	}

	var info videoFrameNALInfo
	consume := func(prefixStart, nalStart, end int) {
		if nalStart >= end {
			return
		}
		nalUnit := frame[prefixStart:end]
		hdr := frame[nalStart]
		if isH264 {
			switch hdr & 0x1f {
			case 5:
				info.hasKeyframe = true
				info.hasSlice = true
			case 7:
				info.hasSPS = true
				if len(nalUnit) <= 2048 {
					info.sps = nalUnit
				}
			case 8:
				info.hasPPS = true
				if len(nalUnit) <= 2048 {
					info.pps = nalUnit
				}
			case 1, 2, 3, 4:
				info.hasSlice = true
			}
			return
		}
		nalType := (hdr >> 1) & 0x3f
		switch {
		case nalType == 19 || nalType == 20 || nalType == 21:
			info.hasKeyframe = true
			info.hasSlice = true
		case nalType == 32:
			info.hasVPS = true
			if len(nalUnit) <= 2048 {
				info.vps = nalUnit
			}
		case nalType == 33:
			info.hasSPS = true
			if len(nalUnit) <= 2048 {
				info.sps = nalUnit
			}
		case nalType == 34:
			info.hasPPS = true
			if len(nalUnit) <= 2048 {
				info.pps = nalUnit
			}
		case nalType <= 31:
			info.hasSlice = true
		}
	}

	prevPrefix, prevNal := -1, -1
	search := 0
	for search < len(frame) {
		rel := bytes.Index(frame[search:], annexBStartCode3)
		if rel < 0 {
			break
		}
		idx := search + rel
		prefixStart := idx
		if idx > search && frame[idx-1] == 0 {
			prefixStart = idx - 1
		}
		nalStart := idx + 3
		if prevNal >= 0 {
			consume(prevPrefix, prevNal, prefixStart)
		}
		prevPrefix, prevNal = prefixStart, nalStart
		search = nalStart
	}
	if prevNal >= 0 {
		consume(prevPrefix, prevNal, len(frame))
	}
	return info
}

func isVideoKeyframe(codecMimeType string, frame []byte) bool {
	return inspectVideoNALs(codecMimeType, frame).hasKeyframe
}

const (
	maxHardwareFrameAge     = 350 * time.Millisecond
	maxHardwareKeyframeAge  = 550 * time.Millisecond
	minMonotonicHardwarePTS = 5 * time.Second
	maxHardwareAgeSanityCap = time.Hour
)

var hardwareMonotonicNow = monotonicClockNow

func requestHWKeyframeThrottledWithInterval(minInterval time.Duration) {
	ni := nativeInstance
	if osServicesOwnsVideo() || ni == nil {
		return
	}
	now := time.Now().UnixNano()
	prev := lastHWKeyframeNs.Load()
	if now-prev >= int64(minInterval) && lastHWKeyframeNs.CompareAndSwap(prev, now) {
		go func() { _ = ni.VideoRequestKeyframe() }()
	}
}

func requestHWKeyframeThrottled() {
	requestHWKeyframeThrottledWithInterval(250 * time.Millisecond)
}

func (s *Session) resetVideoSync(clearParams bool) {
	if s == nil {
		return
	}
	s.videoClockMu.Lock()
	s.videoSynced = false
	if clearParams {
		s.videoVPS = nil
		s.videoSPS = nil
		s.videoPPS = nil
	}
	s.videoClockMu.Unlock()
	requestHWKeyframeThrottled()
}

// writeVideoFrame writes one frame with the capture time of its source. The
// hardware capture and service video have different capture clocks, so the
// first frame after a change of source moves the RTP clock by one nominal
// frame. Frames arriving before DTLS is established, stale hardware frames
// (>150 ms behind CLOCK_MONOTONIC), or P-frames before a complete keyframe are
// dropped so browsers never decode orphan or delayed frames.
func (s *Session) writeVideoFrame(source videoClockSource, frame []byte, pts time.Duration) error {
	if s.peerConnection != nil && s.peerConnection.ConnectionState() != webrtc.PeerConnectionStateConnected {
		return nil
	}

	s.videoClockMu.Lock()
	defer s.videoClockMu.Unlock()

	if source != s.videoSource {
		s.videoSource = source
		s.videoSynced = false
		s.videoSourceRestart = true
		s.lastHardwarePTS = 0
		s.videoVPS = nil
		s.videoSPS = nil
		s.videoPPS = nil
	}

	info := inspectVideoNALs(s.codecMimeType, frame)

	// Drop stale or out-of-order hardware slices/IDRs BEFORE updating cached
	// VPS/SPS/PPS so an old AU from a reconnecting socket can never overwrite
	// fresh parameter sets or replay stale frames. Keyframes get slightly more
	// headroom so an IDR delayed over userspace WireGuard does not self-loop.
	if source == videoClockHardware && info.hasSlice && pts > minMonotonicHardwarePTS {
		if s.lastHardwarePTS > 0 && pts <= s.lastHardwarePTS && (s.lastHardwarePTS-pts) < maxHardwareAgeSanityCap {
			return nil
		}
		if now := hardwareMonotonicNow(); now > pts {
			age := now - pts
			limit := maxHardwareFrameAge
			if info.hasKeyframe {
				limit = maxHardwareKeyframeAge
			}
			if age > limit && age < maxHardwareAgeSanityCap {
				s.videoSynced = false
				requestHWKeyframeThrottledWithInterval(time.Second)
				return nil
			}
		}
	}

	if len(info.vps) > 0 {
		s.videoVPS = append(s.videoVPS[:0], info.vps...)
	}
	if len(info.sps) > 0 {
		s.videoSPS = append(s.videoSPS[:0], info.sps...)
	}
	if len(info.pps) > 0 {
		s.videoPPS = append(s.videoPPS[:0], info.pps...)
	}

	// Never forward standalone VPS/SPS/PPS buffers directly into Pion's H.264
	// payloader (which retains slices across calls): cache them above and attach
	// any missing parameter sets onto the next keyframe AU instead.
	if !info.hasSlice {
		return nil
	}

	isH264 := strings.EqualFold(s.codecMimeType, webrtc.MimeTypeH264)
	isH265 := strings.EqualFold(s.codecMimeType, webrtc.MimeTypeH265)

	syncingNow := false
	if !s.videoSynced {
		if !info.hasKeyframe {
			if source == videoClockHardware {
				requestHWKeyframeThrottled()
			}
			return nil
		}
		// Require complete decoder configuration (SPS+PPS for H.264; VPS+SPS+PPS
		// for H.265) before declaring sync so a bare IDR never leaves the browser blank.
		haveSPS := info.hasSPS || len(s.videoSPS) > 0
		havePPS := info.hasPPS || len(s.videoPPS) > 0
		haveVPS := !isH265 || info.hasVPS || len(s.videoVPS) > 0
		if (isH264 || isH265) && (!haveVPS || !haveSPS || !havePPS) {
			if source == videoClockHardware {
				requestHWKeyframeThrottled()
			}
			return nil
		}
		syncingNow = true
	}

	if info.hasKeyframe && (isH264 || isH265) {
		var prefix []byte
		if isH265 && !info.hasVPS && len(s.videoVPS) > 0 {
			prefix = append(prefix, s.videoVPS...)
		}
		if !info.hasSPS && len(s.videoSPS) > 0 {
			prefix = append(prefix, s.videoSPS...)
		}
		if !info.hasPPS && len(s.videoPPS) > 0 {
			prefix = append(prefix, s.videoPPS...)
		}
		if len(prefix) > 0 {
			combined := make([]byte, len(prefix)+len(frame))
			copy(combined, prefix)
			copy(combined[len(prefix):], frame)
			frame = combined
		}
	}

	step := s.videoClock.Advance(pts)
	if s.videoSourceRestart {
		s.videoSourceRestart = false
		if step > 0 {
			step = rtpclock.RestartStep
		}
	}
	if step > 0 {
		if err := s.VideoTrack.WriteSample(media.Sample{Duration: step}); err != nil {
			s.videoSynced = false
			if source == videoClockHardware {
				requestHWKeyframeThrottled()
			}
			return err
		}
	}
	if err := s.VideoTrack.WriteSample(media.Sample{Data: frame}); err != nil {
		s.videoSynced = false
		if source == videoClockHardware {
			requestHWKeyframeThrottled()
		}
		return err
	}
	if source == videoClockHardware && pts > minMonotonicHardwarePTS {
		s.lastHardwarePTS = pts
	}
	if syncingNow {
		s.videoSynced = true
	}
	return nil
}

var (
	actionSessions      int = 0
	activeSessionsMutex     = &sync.Mutex{}
)

func incrActiveSessions() int {
	activeSessionsMutex.Lock()
	defer activeSessionsMutex.Unlock()

	actionSessions++
	return actionSessions
}

func decrActiveSessions() int {
	activeSessionsMutex.Lock()
	defer activeSessionsMutex.Unlock()

	actionSessions--
	return actionSessions
}

func getActiveSessions() int {
	activeSessionsMutex.Lock()
	defer activeSessionsMutex.Unlock()

	return actionSessions
}

// GetDiagnosticsInfo returns WebRTC diagnostic info for the diagnostics package.
func (s *Session) GetDiagnosticsInfo() diagnostics.SessionInfo {
	info := diagnostics.SessionInfo{
		HasCurrentSession: true,
	}

	if s.peerConnection != nil {
		pc := s.peerConnection
		info.ICEConnectionState = pc.ICEConnectionState().String()
		info.SignalingState = pc.SignalingState().String()
		info.ConnectionState = pc.ConnectionState().String()

		var channels []diagnostics.DataChannelInfo
		if s.ControlChannel != nil {
			channels = append(channels, diagnostics.DataChannelInfo{
				Label: s.ControlChannel.Label(),
				State: s.ControlChannel.ReadyState().String(),
			})
		}
		if s.RPCChannel != nil {
			channels = append(channels, diagnostics.DataChannelInfo{
				Label: s.RPCChannel.Label(),
				State: s.RPCChannel.ReadyState().String(),
			})
		}
		if s.HidChannel != nil {
			channels = append(channels, diagnostics.DataChannelInfo{
				Label: s.HidChannel.Label(),
				State: s.HidChannel.ReadyState().String(),
			})
		}
		info.DataChannels = channels
	}

	return info
}

func (s *Session) resetKeepAliveTime() {
	s.keepAliveJitterLock.Lock()
	defer s.keepAliveJitterLock.Unlock()
	s.lastKeepAliveArrivalTime = time.Time{} // Reset keep-alive timing tracking
	s.lastTimerResetTime = time.Time{}       // Reset auto-release timer tracking
}

type hidQueueMessage struct {
	webrtc.DataChannelMessage
	channel string
}

type SessionConfig struct {
	UserspaceTailscaleIP string
	TunnelMux            ice.UDPMux
	ICEServers           []string
	LocalIP              string
	IsCloud              bool
	ws                   *websocket.Conn
	Logger               *zerolog.Logger
	MDNSMode             string
}

// negotiateAudioCodec returns the audio MIME type to use, or "" if the browser
// offer advertises no supported audio codec. Full-band stereo Opus is preferred
// whenever libopus is available on the device, with G.722 and PCMU as fallbacks.
func negotiateAudioCodec(offerSDP string) string {
	upper := strings.ToUpper(offerSDP)
	switch {
	case audio.OpusAvailable() && strings.Contains(upper, "OPUS/48000"):
		return webrtc.MimeTypeOpus
	case strings.Contains(upper, "G722/8000"):
		return webrtc.MimeTypeG722
	case strings.Contains(upper, "PCMU/8000"):
		return webrtc.MimeTypePCMU
	}
	return ""
}

// Use RFC 7587 standard fmtp so offers with stereo=0 never fail Pion exact-match
// negotiation against G.722/PCMU; Opus still carries 48 kHz 2-channel stereo payload.
const opusStereoFmtp = "minptime=10;useinbandfec=1"

// attachAudioTrack adds an outgoing audio track when audio is enabled, the USB
// gadget allows audio, and the browser advertised a codec we support. No-op
// otherwise; the SDP answer just leaves the audio m-line inactive.
func (s *Session) attachAudioTrack(offerSDP string) error {
	if !effectiveAudioEnabled() {
		webrtcLogger.Debug().Msg("audio disabled by device config")
		return nil
	}
	audioMime := negotiateAudioCodec(offerSDP)
	if audioMime == "" {
		webrtcLogger.Warn().Msg("browser offer has no supported audio codec; audio disabled")
		return nil
	}
	cap := webrtc.RTPCodecCapability{MimeType: audioMime, ClockRate: 8000}
	if strings.EqualFold(audioMime, webrtc.MimeTypeOpus) {
		cap = webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   audio.OpusSampleRate,
			Channels:    audio.OpusChannels,
			SDPFmtpLine: opusStereoFmtp,
		}
	}
	// Give audio its own MediaStream ID ("kvm-audio") so Chromium's WebRTC
	// RtpStreamsSynchronizer never stalls video frames behind NetEQ's 45–60 ms
	// audio jitter buffer. The UI merges all tracks into one MediaStream in ontrack.
	track, err := webrtc.NewTrackLocalStaticSample(cap, "audio", "kvm-audio")
	if err != nil {
		return err
	}
	sender, err := s.peerConnection.AddTrack(track)
	if err != nil {
		return err
	}
	s.AudioTrack = track
	webrtcLogger.Info().Str("codec", audioMime).Msg("audio track enabled")
	go drainRTCP(sender)
	return nil
}

var lastHWKeyframeNs atomic.Int64

// drainRTCP reads and discards RTCP packets from a sender. Required for NACK
// handling on outgoing tracks; the sender stops on connection close.
func drainRTCP(sender *webrtc.RTPSender) {
	buf := make([]byte, 1500)
	for {
		n, _, err := sender.Read(buf)
		if err != nil {
			return
		}
		if packets, err := rtcp.Unmarshal(buf[:n]); err == nil {
			for _, packet := range packets {
				switch packet.(type) {
				case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
					osServicesKeyframeRequest()
					requestHWKeyframeThrottled()
				}
			}
		}
	}
}

// resolveCodec picks the video codec based on user preference and browser support.
// Always validates against the browser's SDP offer to prevent negotiation failure.
func resolveCodec(offerSDP string) string {
	browserSupportsH265 := strings.Contains(strings.ToUpper(offerSDP), "H265")

	// An OS Services sender that shows video without H.265 decides.
	if osServicesPrefersH264() {
		return webrtc.MimeTypeH264
	}

	switch config.VideoCodecPreference {
	case "h265":
		if browserSupportsH265 {
			return webrtc.MimeTypeH265
		}
		logger.Warn().Msg("H.265 preferred but browser does not support it, falling back to H.264")
		return webrtc.MimeTypeH264
	case "h264":
		return webrtc.MimeTypeH264
	default: // "auto" or ""
		if browserSupportsH265 {
			return webrtc.MimeTypeH265
		}
		return webrtc.MimeTypeH264
	}
}

// selectH264Fmtp picks the best packetization-mode=1 H.264 fmtp registered in
// Pion's default MediaEngine that matches the browser's SDP offer, preferring
// Main (4d00) to match RV1106 VENC H264E_PROFILE_MAIN over Baseline (4200).
func selectH264Fmtp(offerSDP string) string {
	h264PTs := make(map[string]struct{})
	fmtps := make(map[string]string)
	inVideo := false
	for _, rawLine := range strings.Split(offerSDP, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "m=") {
			inVideo = strings.HasPrefix(line, "m=video ")
			continue
		}
		if !inVideo {
			continue
		}
		if strings.HasPrefix(line, "a=rtpmap:") {
			rest := strings.TrimPrefix(line, "a=rtpmap:")
			fields := strings.Fields(rest)
			if len(fields) >= 2 && strings.HasPrefix(strings.ToUpper(fields[1]), "H264/") {
				h264PTs[fields[0]] = struct{}{}
			}
		} else if strings.HasPrefix(line, "a=fmtp:") {
			rest := strings.TrimPrefix(line, "a=fmtp:")
			if pt, params, ok := strings.Cut(rest, " "); ok {
				fmtps[pt] = strings.ToLower(strings.TrimSpace(params))
			}
		}
	}

	type candidate struct {
		prefix string
		fmtp   string
	}
	prefs := []candidate{
		{prefix: "4d00", fmtp: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f"},
		{prefix: "6400", fmtp: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f"},
		{prefix: "42e0", fmtp: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"},
		{prefix: "4200", fmtp: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f"},
	}
	for _, pref := range prefs {
		for pt := range h264PTs {
			params, ok := fmtps[pt]
			if !ok {
				continue
			}
			hasMode1 := false
			hasProfile := false
			for _, kv := range strings.Split(params, ";") {
				kv = strings.TrimSpace(kv)
				if kv == "packetization-mode=1" {
					hasMode1 = true
				} else if strings.HasPrefix(kv, "profile-level-id=") {
					val := strings.TrimPrefix(kv, "profile-level-id=")
					if strings.HasPrefix(val, pref.prefix) {
						hasProfile = true
					}
				}
			}
			if hasMode1 && hasProfile {
				return pref.fmtp
			}
		}
	}
	return ""
}

func (s *Session) ExchangeOffer(offerStr string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(offerStr)
	if err != nil {
		return "", err
	}
	offer := webrtc.SessionDescription{}
	err = json.Unmarshal(b, &offer)
	if err != nil {
		return "", err
	}

	codec := resolveCodec(offer.SDP)
	s.codecMimeType = codec

	videoCap := webrtc.RTPCodecCapability{MimeType: codec}
	if strings.EqualFold(codec, webrtc.MimeTypeH264) {
		videoCap.SDPFmtpLine = selectH264Fmtp(offer.SDP)
	}
	s.VideoTrack, err = webrtc.NewTrackLocalStaticSample(videoCap, "video", "kvm")
	if err != nil {
		return "", err
	}

	rtpSender, err := s.peerConnection.AddTrack(s.VideoTrack)
	if err != nil {
		return "", err
	}

	go drainRTCP(rtpSender)

	if err := s.attachAudioTrack(offer.SDP); err != nil {
		return "", err
	}

	// Set the remote SessionDescription
	if err = s.peerConnection.SetRemoteDescription(offer); err != nil {
		return "", err
	}

	// Create answer
	answer, err := s.peerConnection.CreateAnswer(nil)
	if err != nil {
		return "", err
	}

	// Sets the LocalDescription, and starts our UDP listeners
	if err = s.peerConnection.SetLocalDescription(answer); err != nil {
		return "", err
	}

	localDescription, err := json.Marshal(s.peerConnection.LocalDescription())
	if err != nil {
		return "", err
	}

	return base64.StdEncoding.EncodeToString(localDescription), nil
}

const mouseHidQueueIndex = 2

func (s *Session) initQueues() {
	s.hidQueue = make([]chan hidQueueMessage, 0, 4)
	for i := 0; i < 4; i++ {
		capSize := 256
		if i == mouseHidQueueIndex {
			capSize = 64
		}
		s.hidQueue = append(s.hidQueue, make(chan hidQueueMessage, capSize))
	}
}

func (s *Session) handleHidQueue(queueIndex int, queue <-chan hidQueueMessage) {
	for {
		select {
		case <-s.done:
			return
		default:
		}

		select {
		case <-s.done:
			return
		case msg := <-queue:
			if queueIndex == mouseHidQueueIndex {
				s.drainCoalescedMouse(msg, queue)
			} else {
				onHidMessage(msg, s)
			}
		}
	}
}

// drainCoalescedMouse merges backlogged same-button pointer/relative-mouse
// motion reports in the mouse HID queue so temporary USB HID write stalls
// never replay seconds of stale cursor trails while preserving every button
// transition and wheel event in strict order.
func (s *Session) drainCoalescedMouse(cur hidQueueMessage, queue <-chan hidQueueMessage) {
	for {
		var next hidQueueMessage
		hasNext := false
		select {
		case next = <-queue:
			hasNext = true
		default:
		}
		if !hasNext {
			onHidMessage(cur, s)
			return
		}
		if merged, ok := coalesceMouseHidMessages(cur, next); ok {
			cur = merged
			continue
		}
		onHidMessage(cur, s)
		cur = next
	}
}

func coalesceMouseHidMessages(a, b hidQueueMessage) (hidQueueMessage, bool) {
	if len(a.Data) == 0 || len(b.Data) == 0 || a.Data[0] != b.Data[0] {
		return hidQueueMessage{}, false
	}
	switch hidrpc.MessageType(a.Data[0]) {
	case hidrpc.TypePointerReport:
		// 1 type + 4 x + 4 y + 1 button = 10 bytes; keep latest position if buttons unchanged.
		if len(a.Data) == 10 && len(b.Data) == 10 && a.Data[9] == b.Data[9] {
			return b, true
		}
	case hidrpc.TypeMouseReport:
		// 1 type + 1 dx + 1 dy + 1 button = 4 bytes; sum deltas while within int8 bounds.
		if len(a.Data) == 4 && len(b.Data) == 4 && a.Data[3] == b.Data[3] {
			dx := int(int8(a.Data[1])) + int(int8(b.Data[1]))
			dy := int(int8(a.Data[2])) + int(int8(b.Data[2]))
			if dx >= -127 && dx <= 127 && dy >= -127 && dy <= 127 {
				out := b
				out.Data = []byte{a.Data[0], byte(int8(dx)), byte(int8(dy)), a.Data[3]}
				return out, true
			}
		}
	}
	return hidQueueMessage{}, false
}

func mouseReportButtonMask(data []byte) (uint8, bool) {
	if len(data) == 0 {
		return 0, false
	}
	switch hidrpc.MessageType(data[0]) {
	case hidrpc.TypeMouseReport:
		if len(data) == 4 {
			return data[3], true
		}
	case hidrpc.TypePointerReport:
		if len(data) == 10 {
			return data[9], true
		}
	}
	return 0, false
}

func (s *Session) enqueueHidMessage(queueIndex int, msg hidQueueMessage) bool {
	if s == nil || s.isClosed() {
		return false
	}

	if queueIndex >= len(s.hidQueue) || queueIndex < 0 {
		return false
	}

	queue := s.hidQueue[queueIndex]
	if queue == nil {
		return false
	}

	if queueIndex == mouseHidQueueIndex {
		// Reserve the top 8 slots of the 64-entry mouse queue strictly for button
		// transitions (press/release): both same-button motion and wheel events
		// yield at len >= cap-8, and lastEnqueuedMouseBtn is updated ONLY after a
		// button transition is actually queued so button-up can never be lost.
		btn, isMotion := mouseReportButtonMask(msg.Data)
		isWheel := len(msg.Data) > 0 && hidrpc.MessageType(msg.Data[0]) == hidrpc.TypeWheelReport

		s.mouseEnqMu.Lock()
		defer s.mouseEnqMu.Unlock()

		sameBtnMotion := isMotion && s.hasLastEnqueuedMouseBtn && btn == s.lastEnqueuedMouseBtn
		if sameBtnMotion || isWheel {
			if len(queue) >= cap(queue)-8 {
				return true
			}
			select {
			case queue <- msg:
				return true
			default:
				return true
			}
		}

		// Button transition (press or release): wait for space or session close;
		// drainCoalescedMouse merges queued motion rapidly so button-up always lands.
		select {
		case queue <- msg:
			if isMotion {
				s.lastEnqueuedMouseBtn = btn
				s.hasLastEnqueuedMouseBtn = true
			}
			return true
		case <-s.done:
			return false
		}
	}

	select {
	case queue <- msg:
		return true
	case <-s.done:
		return false
	}
}

const keysDownStateQueueSize = 64

func (s *Session) initKeysDownStateQueue() {
	// serialise outbound key state reports so unreliable links can't stall input handling
	queue := make(chan usbgadget.KeysDownState, keysDownStateQueueSize)
	s.keysDownStateQueue = queue
	go s.handleKeysDownStateQueue(queue)
}

func (s *Session) handleKeysDownStateQueue(queue <-chan usbgadget.KeysDownState) {
	for {
		select {
		case <-s.done:
			return
		default:
		}

		select {
		case <-s.done:
			return
		case state := <-queue:
			s.reportHidRPCKeysDownState(state)
		}
	}
}

func (s *Session) enqueueKeysDownState(state usbgadget.KeysDownState) {
	if s == nil || s.isClosed() {
		return
	}

	if s.keysDownStateQueue == nil {
		return
	}

	select {
	case s.keysDownStateQueue <- state:
	default:
		hidRPCLogger.Warn().Msg("dropping keys down state update; queue full")
	}
}

func (s *Session) enqueueRPCMessage(msg webrtc.DataChannelMessage) bool {
	if s == nil || s.rpcQueue == nil || s.isClosed() {
		return false
	}

	select {
	case s.rpcQueue <- msg:
		return true
	case <-s.done:
		return false
	}
}

func (s *Session) isClosed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *Session) close() {
	s.retireInput()
	s.closeOnce.Do(func() {
		close(s.done)
	})
}

func getOnHidMessageHandler(session *Session, scopedLogger *zerolog.Logger, channel string) func(msg webrtc.DataChannelMessage) {
	return func(msg webrtc.DataChannelMessage) {
		l := scopedLogger.With().
			Str("channel", channel).
			Int("length", len(msg.Data)).
			Logger()
		// only log data if the log level is debug or lower
		if scopedLogger.GetLevel() > zerolog.DebugLevel {
			l = l.With().Str("data", string(msg.Data)).Logger()
		}

		if msg.IsString {
			l.Warn().Msg("received string data in HID RPC message handler")
			return
		}

		if len(msg.Data) < 1 {
			l.Warn().Msg("received empty data in HID RPC message handler")
			return
		}

		l.Trace().Msg("received data in HID RPC message handler")

		if hidMessageCountsAsLocalAuthActivity(hidrpc.MessageType(msg.Data[0])) {
			session.recordLocalAuthActivity()
		}

		// Cancel before admitting the next message on this ordered channel.
		// A separate worker can process a late cancel after the old macro has
		// finished and its replacement has started, canceling the replacement.
		if hidrpc.MessageType(msg.Data[0]) == hidrpc.TypeCancelKeyboardMacroReport {
			if session.acceptsInput() {
				rpcCancelKeyboardMacro()
			}
			return
		}

		// Enqueue to ensure ordered processing
		queueIndex := hidrpc.GetQueueIndex(hidrpc.MessageType(msg.Data[0]))
		if queueIndex >= len(session.hidQueue) || queueIndex < 0 {
			l.Warn().Int("queueIndex", queueIndex).Msg("received data in HID RPC message handler, but queue index not found")
			queueIndex = 3
		}

		if ok := session.enqueueHidMessage(queueIndex, hidQueueMessage{
			DataChannelMessage: msg,
			channel:            channel,
		}); !ok {
			l.Warn().Int("queueIndex", queueIndex).Msg("received data in HID RPC message handler, but queue is nil")
			return
		}
	}
}

func newSession(config SessionConfig) (*Session, error) {
	webrtcSettingEngine := webrtc.SettingEngine{
		LoggerFactory: logging.GetPionDefaultLoggerFactory(),
	}
	// Prefer AES-128-CM-HMAC-SHA1-80 (RFC 5764/8827 MTI, fast ARMv7 asm SHA-1)
	// ahead of AES-GCM (software GHASH + AES-256 consume ~26% of single-core
	// RV1106 CPU during WireGuard streaming).
	webrtcSettingEngine.SetSRTPProtectionProfiles(
		dtls.SRTP_AES128_CM_HMAC_SHA1_80,
		dtls.SRTP_AEAD_AES_128_GCM,
		dtls.SRTP_AEAD_AES_256_GCM,
	)

	if config.TunnelMux != nil {
		webrtcSettingEngine.SetICEUDPMux(config.TunnelMux)
	}
	if config.TunnelMux == nil && config.MDNSMode != "" && config.MDNSMode != "disabled" {
		webrtcSettingEngine.SetICEMulticastDNSMode(ice.MulticastDNSModeQueryOnly)
	} else {
		webrtcSettingEngine.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	}

	iceServer := webrtc.ICEServer{}

	var scopedLogger *zerolog.Logger
	if config.Logger != nil {
		l := config.Logger.With().Str("component", "webrtc").Logger()
		scopedLogger = &l
	} else {
		scopedLogger = webrtcLogger
	}

	if config.IsCloud {
		if config.ICEServers == nil {
			scopedLogger.Info().Msg("ICE Servers not provided by cloud")
		} else {
			iceServer.URLs = config.ICEServers
			scopedLogger.Info().Interface("iceServers", iceServer.URLs).Msg("Using ICE Servers provided by cloud")
		}
	}

	if config.TunnelMux == nil && config.UserspaceTailscaleIP != "" {
		if err := q1tailscale.ConfigureICE(&webrtcSettingEngine, config.UserspaceTailscaleIP); err != nil {
			return nil, err
		}
	} else if config.TunnelMux != nil || config.LocalIP == "" || net.ParseIP(config.LocalIP) == nil {
		scopedLogger.Info().Str("localIP", config.LocalIP).Msg("Local IP address not provided or invalid, won't set ICEAddressRewriteRules")
	} else {
		err := webrtcSettingEngine.SetICEAddressRewriteRules(
			webrtc.ICEAddressRewriteRule{
				CIDR:            "0.0.0.0/0",
				External:        []string{config.LocalIP},
				Mode:            webrtc.ICEAddressRewriteAppend,
				AsCandidateType: webrtc.ICECandidateTypeSrflx,
			},
		)
		if err != nil {
			scopedLogger.Warn().Err(err).Str("localIP", config.LocalIP).Msg("Failed to set ICEAddressRewriteRules")
		} else {
			scopedLogger.Info().Str("localIP", config.LocalIP).Msg("Set ICEAddressRewriteRules for local IP")
		}
	}

	mediaEngine := &webrtc.MediaEngine{}
	if err := mediaEngine.RegisterDefaultCodecs(); err != nil {
		scopedLogger.Warn().Err(err).Msg("Failed to register default codecs")
		return nil, err
	}
	// Negotiate the playout-delay RTP header extension on both audio and
	// video. The interceptor below stamps min=max=0 on every outgoing
	// packet so Chrome's receive-side jitter buffer can't ratchet upward.
	// Audio is registered too because Chrome's AV-sync layer pulls video
	// up to whatever the audio jitter buffer is — pinning video alone
	// isn't enough when the USB UAC1 capture path has any inherent
	// latency.
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if err := mediaEngine.RegisterHeaderExtension(
			webrtc.RTPHeaderExtensionCapability{URI: playoutdelay.URI},
			kind,
		); err != nil {
			scopedLogger.Warn().Err(err).Msg("Failed to register playout-delay header extension")
			return nil, err
		}
	}
	interceptorRegistry := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(mediaEngine, interceptorRegistry); err != nil {
		scopedLogger.Warn().Err(err).Msg("Failed to register default interceptors")
		return nil, err
	}
	// On LAN/Wi-Fi, stamp min=max=0 so Chromium enables kZeroPlayoutDelay
	// (immediate decode & render with ~0 ms jitterBufferMinimumDelay instead
	// of VCMTiming's 50–95 ms floor). Over tunneled/WAN routes, allow 0..10 ms
	// ceiling without imposing a mandatory 10 ms minimum floor.
	isTunneled := config.TunnelMux != nil || config.IsCloud || config.UserspaceTailscaleIP != ""
	if isTunneled {
		interceptorRegistry.Add(playoutdelay.NewFactoryWithBounds(0, 1))
	} else {
		interceptorRegistry.Add(playoutdelay.NewFactory())
	}
	// The tap is the last interceptor: it sees each video packet of the
	// track one time, and no packet that is sent again.
	videoTap := &timinglog.VideoTap{}
	interceptorRegistry.Add(videoTap)

	api := webrtc.NewAPI(
		webrtc.WithSettingEngine(webrtcSettingEngine),
		webrtc.WithMediaEngine(mediaEngine),
		webrtc.WithInterceptorRegistry(interceptorRegistry),
	)
	peerConnection, err := api.NewPeerConnection(webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{iceServer},
	})
	if err != nil {
		scopedLogger.Warn().Err(err).Msg("Failed to create PeerConnection")
		return nil, err
	}

	session := &Session{
		peerConnection: peerConnection,
		videoTap:       videoTap,
		done:           make(chan struct{}),
		rpcQueue:       make(chan webrtc.DataChannelMessage, 256),
	}
	if !config.IsCloud {
		session.local = true
		session.signaling = config.ws
	}
	session.initQueues()
	session.initKeysDownStateQueue()

	rpcQueue := session.rpcQueue
	go func() {
		for {
			select {
			case <-session.done:
				return
			default:
			}

			select {
			case <-session.done:
				return
			case msg := <-rpcQueue:
				// TODO: only use goroutine if the task is asynchronous
				go onRPCMessage(msg, session)
			}
		}
	}()

	for idx, queue := range session.hidQueue {
		go session.handleHidQueue(idx, queue)
	}

	peerConnection.OnDataChannel(func(d *webrtc.DataChannel) {
		defer func() {
			if r := recover(); r != nil {
				scopedLogger.Error().Interface("error", r).Msg("Recovered from panic in DataChannel handler")
			}
		}()

		scopedLogger.Info().Str("label", d.Label()).Uint16("id", *d.ID()).Msg("New DataChannel")

		switch d.Label() {
		case "hidrpc":
			session.HidChannel = d
			d.OnMessage(getOnHidMessageHandler(session, scopedLogger, "hidrpc"))
		// we won't send anything over the unreliable channels
		case "hidrpc-unreliable-ordered":
			d.OnMessage(getOnHidMessageHandler(session, scopedLogger, "hidrpc-unreliable-ordered"))
		case "hidrpc-unreliable-nonordered":
			d.OnMessage(getOnHidMessageHandler(session, scopedLogger, "hidrpc-unreliable-nonordered"))
		case "rpc":
			session.RPCChannel = d
			d.OnMessage(func(msg webrtc.DataChannelMessage) {
				// Enqueue to ensure ordered processing
				session.enqueueRPCMessage(msg)
			})
			q1 := isQ1Pro()
			if q1 {
				session.refreshQ1ControlLED(d)
				d.OnClose(func() { session.refreshQ1ControlLED(nil) })
			}
			// Wait for channel to be open before sending initial state
			d.OnOpen(func() {
				if q1 {
					session.refreshQ1ControlLED(nil)
				}
				go reportLocalVersionAndCapabilities(session)
				triggerOTAStateUpdate(otaState.ToRPCState())
				triggerVideoStateUpdate()
				triggerUSBStateUpdate()
				notifyFailsafeMode(session)
			})
		case "terminal":
			if !isTerminalAccessAllowed() {
				scopedLogger.Warn().Msg("Rejected terminal DataChannel: developer mode is disabled")
				_ = d.Close()
				return
			}
			handleTerminalChannel(d)
		case "serial":
			handleSerialChannel(d)
		case "cdcacm":
			handleCDCACMChannel(d)
		case osservices.TerminalChannelLabel:
			handleGuestTerminalChannel(d)
		default:
			if strings.HasPrefix(d.Label(), uploadIdPrefix) {
				go handleUploadChannel(d)
			} else if strings.HasPrefix(d.Label(), osservices.FileChannelPrefix) {
				handleGuestFileChannel(d)
			}
		}
	})

	var isConnected bool

	peerConnection.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		scopedLogger.Info().Interface("candidate", candidate).Msg("WebRTC peerConnection has a new ICE candidate")
		if candidate != nil && config.ws != nil {
			err := wsjson.Write(context.Background(), config.ws, gin.H{"type": "new-ice-candidate", "data": candidate.ToJSON()})
			if err != nil {
				scopedLogger.Warn().Err(err).Msg("failed to write new-ice-candidate to WebRTC signaling channel")
			}
		}
	})

	peerConnection.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		scopedLogger.Info().Str("connectionState", state.String()).Msg("PeerConnection state has changed")
		if state == webrtc.PeerConnectionStateConnected {
			// Do not reset videoSynced if writeVideoFrame already synced on an IDR
			// after ConnectionState flipped to Connected before this callback ran.
			session.videoClockMu.Lock()
			alreadySynced := session.videoSynced
			session.videoClockMu.Unlock()
			if alreadySynced {
				return
			}
			go func() {
				osServicesKeyframeRequest()
				if !osServicesOwnsVideo() && nativeInstance != nil {
					_ = nativeInstance.VideoRequestKeyframe()
				}
				// Retry IDR requests while waiting for the first keyframe so a lost
				// PLI or busy VENC never leaves the browser blank for a full 10s GOP.
				for _, delay := range []time.Duration{
					250 * time.Millisecond,
					400 * time.Millisecond,
					700 * time.Millisecond,
					1000 * time.Millisecond,
				} {
					select {
					case <-session.done:
						return
					case <-time.After(delay):
					}
					session.videoClockMu.Lock()
					synced := session.videoSynced
					session.videoClockMu.Unlock()
					if synced {
						return
					}
					osServicesKeyframeRequest()
					if !osServicesOwnsVideo() && nativeInstance != nil {
						_ = nativeInstance.VideoRequestKeyframe()
					}
				}
			}()
		}
	})

	peerConnection.OnICEConnectionStateChange(func(connectionState webrtc.ICEConnectionState) {
		scopedLogger.Info().Str("connectionState", connectionState.String()).Msg("ICE Connection State has changed")
		if connectionState == webrtc.ICEConnectionStateConnected {
			if !isConnected {
				isConnected = true
				onActiveSessionsChanged()
				if incrActiveSessions() == 1 {
					onFirstSessionConnected(session)
				}
				onSessionConnected(session)
				if mqttManager != nil {
					mqttManager.publishSessionsState()
				}
			}
		}
		//state changes on closing browser tab disconnected->failed, we need to manually close it
		if connectionState == webrtc.ICEConnectionStateDisconnected ||
			connectionState == webrtc.ICEConnectionStateFailed {
			scopedLogger.Debug().Str("state", connectionState.String()).Msg("ICE connection lost, closing peerConnection")
			_ = peerConnection.Close()
		}
		if connectionState == webrtc.ICEConnectionStateClosed {
			scopedLogger.Debug().Msg("ICE Connection State is closed, unmounting virtual media")
			endSessionInput(session)
			session.close()
			releaseVideoPause(session)

			// Release audio capture if this session owned it; otherwise the
			// goroutine would keep writing samples to a now-dead track.
			stopAudioIfOwner(session.AudioTrack)

			if session.shouldUmountVirtualMedia {
				if err := rpcUnmountImage(); err != nil {
					scopedLogger.Warn().Err(err).Msg("unmount image failed on connection close")
				}
			}
			if isConnected {
				isConnected = false
				onActiveSessionsChanged()
				if decrActiveSessions() == 0 {
					scopedLogger.Info().Msg("last session disconnected, stopping video stream")
					onLastSessionDisconnected()
				}
				if mqttManager != nil {
					mqttManager.publishSessionsState()
				}
			}
		}
	})
	return session, nil
}

func onActiveSessionsChanged() {
	notifyFailsafeMode(currentSession)
	requestDisplayUpdate(false, "active_sessions_changed")
}

// onFirstSessionConnected runs once on the 0→1 active-session edge. Video
// capture is a shared pipeline; starting it again on a handoff connect (count
// 1→2) would issue redundant native start calls and re-run the sleep-mode
// re-lock wait while video is already streaming.
func sessionVideoCodecType(session *Session) int {
	if session.codecMimeType == webrtc.MimeTypeH265 {
		return 1
	}
	return 0
}

var (
	nativeVideoStarted bool
	nativeVideoCodec   int = -1
)

func startNativeVideoForSession(session *Session) {
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()
	startNativeVideoLocked(session)
}

// startNativeVideoLocked starts the pipeline unless a pause is held or the
// session has already been retired/superseded. The caller holds videoPauseMu.
func startNativeVideoLocked(session *Session) {
	if session == nil || videoPausedBy != nil || osServicesOwnsVideo() {
		return
	}
	if !session.acceptsInput() {
		return
	}
	if cur := getCurrentSession(); cur != nil && cur != session {
		return
	}
	codec := sessionVideoCodecType(session)
	_ = nativeInstance.VideoSetCodecType(codec)
	_ = nativeInstance.VideoStart()
	nativeVideoCodec = codec
	nativeVideoStarted = true
}

func resetNativeVideoState() {
	videoPauseMu.Lock()
	nativeVideoStarted = false
	nativeVideoCodec = -1
	videoPauseMu.Unlock()
	if sess := getCurrentSession(); sess != nil {
		sess.resetVideoSync(true)
	}
}

// ensureNativeVideoCodecForSession handles handoffs (1->2) where the replacement
// session negotiated a different video codec (e.g. H.265 -> H.264) or when an
// earlier stop/native restart raced with reconnect. A retired or non-current
// session must never hijack VENC away from the active owner's codec.
func ensureNativeVideoCodecForSession(session *Session) {
	if nativeInstance == nil || session == nil {
		return
	}
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()
	if videoPausedBy != nil || osServicesOwnsVideo() {
		return
	}
	if !session.acceptsInput() {
		return
	}
	if cur := getCurrentSession(); cur != nil && cur != session {
		return
	}
	wantCodec := sessionVideoCodecType(session)
	if !nativeVideoStarted {
		startNativeVideoLocked(session)
		return
	}
	if nativeVideoCodec != wantCodec {
		session.videoClockMu.Lock()
		session.videoSynced = false
		session.videoVPS = nil
		session.videoSPS = nil
		session.videoPPS = nil
		session.videoClockMu.Unlock()
		_ = nativeInstance.VideoStop()
		_ = nativeInstance.VideoSetCodecType(wantCodec)
		_ = nativeInstance.VideoStart()
		nativeVideoCodec = wantCodec
		nativeVideoStarted = true
	}
}

// stopNativeVideo stops the pipeline under the pause lock so it cannot
// interleave with a resume that is starting it.
func stopNativeVideo() {
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()
	nativeVideoStarted = false
	_ = nativeInstance.VideoStop()
}

// stopNativeVideoIfIdle re-checks active sessions under videoPauseMu so a
// delayed 1->0 teardown can never stop a replacement session's freshly started
// 0->1 video pipeline.
func stopNativeVideoIfIdle() {
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()
	if getActiveSessions() > 0 {
		return
	}
	nativeVideoStarted = false
	_ = nativeInstance.VideoStop()
}

// releaseVideoPause drops a pause held by a closing session and restarts video
// for the session that replaced it, if any.
func releaseVideoPause(session *Session) {
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()
	if videoPausedBy != session {
		return
	}
	videoPausedBy = nil
	if currentSession != nil && currentSession != session {
		startNativeVideoLocked(currentSession)
	}
}

func onFirstSessionConnected(session *Session) {
	stopVideoSleepModeTicker()
	_ = setHostDisplayAdvertised(true, "first_session_connected", false)
	startNativeVideoForSession(session)
}

// onSessionConnected runs per session when ICE reaches Connected. Uses the
// session parameter directly rather than the currentSession global — that
// global is assigned by the caller AFTER ExchangeOffer returns, and ICE
// connected can fire before then, racing the assignment.
func onSessionConnected(session *Session) {
	ensureNativeVideoCodecForSession(session)
	notifyFailsafeMode(session)
	go osServicesBrowserChanged(session)
	if session.AudioTrack != nil {
		startAudio(session.AudioTrack)
	}
}

func onLastSessionDisconnected() {
	// Safety net: ensure all keys are released when the last session disconnects
	_ = rpcKeyboardReport(0, keyboardClearStateKeys)
	// The closing session already released its own audio capture. A replacement
	// may have connected since the zero-session decision, so do not stop its audio
	// or its newly started native video pipeline.
	stopNativeVideoIfIdle()
	if getActiveSessions() > 0 {
		return
	}
	_ = applyHostDisplayAdvertisement("last_session_disconnected")
	startVideoSleepModeTicker()
}
