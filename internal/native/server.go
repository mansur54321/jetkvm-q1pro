package native

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/erikdubbelboer/gspt"
	"github.com/rs/zerolog"
)

// Native Process
// stdout - exchange messages with the parent process
// stderr - logging and error messages

var (
	procPrefix    string = "jetkvm: [native]"
	lastProcTitle string
)

const (
	DebugModeFile = "/userdata/jetkvm/.native-debug-mode"
)

func setProcTitle(status string) {
	lastProcTitle = status
	if status != "" {
		status = " " + status
	}
	title := fmt.Sprintf("%s%s", procPrefix, status)
	gspt.SetProcTitle(title)
}

func monitorCrashSignal(ctx context.Context, logger *zerolog.Logger, nativeInstance NativeInterface) {
	logger.Info().Msg("DEBUG mode: will crash the process on SIGHUP signal")

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGHUP)

	for {
		select {
		case sig := <-sigChan:
			logger.Info().Str("signal", sig.String()).Msg("received termination signal")
			nativeInstance.DoNotUseThisIsForCrashTestingOnly()
		case <-ctx.Done():
			logger.Info().Msg("context done, stopping monitor process")
			return
		}
	}
}

func updateProcessTitle(state *VideoState) {
	if state == nil {
		procPrefix = "jetkvm: [native]"
	} else {
		var status string
		if state.Streaming == VideoStreamingStatusInactive {
			status = "inactive"
		} else if !state.Ready {
			status = "not ready"
		} else if state.Error != "" {
			status = state.Error
		} else {
			status = fmt.Sprintf("%s,%dx%d,%.1ffps", state.Streaming.String(), state.Width, state.Height, state.FramePerSecond)
		}
		procPrefix = fmt.Sprintf("jetkvm: [native+video{%s}]", status)
	}
	setProcTitle(lastProcTitle)
}

type annexBInfo struct {
	hasKey   bool
	hasSlice bool
	hasVPS   bool
	hasSPS   bool
	hasPPS   bool
	vps      []byte
	sps      []byte
	pps      []byte
}

var serverAnnexBStartCode3 = []byte{0, 0, 1}

// classifyAnnexB inspects an Annex-B buffer in a single zero-alloc pass using
// ONLY the active VENC codec's NAL unit syntax (0 = H.264/AVC, 1 = H.265/HEVC)
// and extracts individual VPS/SPS/PPS units so standalone sets never overwrite
// each other.
func classifyAnnexB(codecType int, frame []byte) annexBInfo {
	isH265 := codecType == 1
	var info annexBInfo
	consume := func(prefixStart, nalStart, end int) {
		if nalStart >= end {
			return
		}
		unit := frame[prefixStart:end]
		b := frame[nalStart]
		if isH265 {
			nt := (b >> 1) & 0x3f
			switch {
			case nt == 19 || nt == 20 || nt == 21:
				info.hasKey = true
				info.hasSlice = true
			case nt == 32:
				info.hasVPS = true
				if len(unit) <= 2048 {
					info.vps = unit
				}
			case nt == 33:
				info.hasSPS = true
				if len(unit) <= 2048 {
					info.sps = unit
				}
			case nt == 34:
				info.hasPPS = true
				if len(unit) <= 2048 {
					info.pps = unit
				}
			case nt <= 31:
				info.hasSlice = true
			}
			return
		}
		switch b & 0x1f {
		case 5:
			info.hasKey = true
			info.hasSlice = true
		case 7:
			info.hasSPS = true
			if len(unit) <= 2048 {
				info.sps = unit
			}
		case 8:
			info.hasPPS = true
			if len(unit) <= 2048 {
				info.pps = unit
			}
		case 1, 2, 3, 4:
			info.hasSlice = true
		}
	}

	prevPrefix, prevNal := -1, -1
	search := 0
	for search < len(frame) {
		rel := bytes.Index(frame[search:], serverAnnexBStartCode3)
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

const serverVideoQueueDepth = 12

type queuedServerFrame struct {
	buf   []byte
	pts   time.Duration
	isKey bool
}

// asyncVideoWriter decouples VENC output release (RK_MPI_VENC_ReleaseStream)
// from Unix socket backpressure via a bounded 12-frame FIFO ring (~200 ms at
// 60 fps): normal IDR bursts over LAN, Wi-Fi, or WireGuard pass through at
// full 60 fps with zero P-frame drops, while sustained stalls (>12 frames)
// flush stale P-frames and resync on a fresh IDR.
type asyncVideoWriter struct {
	mu           sync.Mutex
	queue        []queuedServerFrame
	freeBufs     [][]byte
	droppedStale bool
	lastCodec    int
	vps          []byte
	sps          []byte
	pps          []byte
	codecFn      func() int
	notify       chan struct{}
	done         chan struct{}
}

func newAsyncVideoWriter(codecFn func() int) *asyncVideoWriter {
	return &asyncVideoWriter{
		queue:     make([]queuedServerFrame, 0, serverVideoQueueDepth),
		lastCodec: -1,
		codecFn:   codecFn,
		notify:    make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
}

func (w *asyncVideoWriter) putBufLocked(b []byte) {
	if b != nil && len(w.freeBufs) < serverVideoQueueDepth+2 {
		w.freeBufs = append(w.freeBufs, b[:0])
	}
}

func (w *asyncVideoWriter) getBufLocked(n int) []byte {
	if l := len(w.freeBufs); l > 0 {
		b := w.freeBufs[l-1]
		w.freeBufs = w.freeBufs[:l-1]
		if cap(b) >= n {
			return b[:n]
		}
	}
	return make([]byte, n)
}

func (w *asyncVideoWriter) enqueue(frame []byte, pts time.Duration) {
	codec := 0
	if w.codecFn != nil {
		codec = w.codecFn()
	}
	info := classifyAnnexB(codec, frame)

	w.mu.Lock()
	if w.lastCodec != codec {
		w.lastCodec = codec
		w.vps = nil
		w.sps = nil
		w.pps = nil
	}
	if len(info.vps) > 0 {
		w.vps = append(w.vps[:0], info.vps...)
	}
	if len(info.sps) > 0 {
		w.sps = append(w.sps[:0], info.sps...)
	}
	if len(info.pps) > 0 {
		w.pps = append(w.pps[:0], info.pps...)
	}

	// Standalone parameter sets are cached by type above and prepended to the next IDR.
	if !info.hasSlice {
		w.mu.Unlock()
		return
	}

	if len(w.queue) >= serverVideoQueueDepth {
		// Sustained IPC stall (>8 frames): drop stale queued frames and require IDR resync.
		for _, old := range w.queue {
			w.putBufLocked(old.buf)
		}
		w.queue = w.queue[:0]
		w.droppedStale = true
	}

	var prefix []byte
	if info.hasKey {
		if codec == 1 && !info.hasVPS && len(w.vps) > 0 {
			prefix = append(prefix, w.vps...)
		}
		if !info.hasSPS && len(w.sps) > 0 {
			prefix = append(prefix, w.sps...)
		}
		if !info.hasPPS && len(w.pps) > 0 {
			prefix = append(prefix, w.pps...)
		}
	}
	totalLen := len(prefix) + len(frame)
	buf := w.getBufLocked(totalLen)
	if len(prefix) > 0 {
		copy(buf, prefix)
		copy(buf[len(prefix):], frame)
	} else {
		copy(buf, frame)
	}
	w.queue = append(w.queue, queuedServerFrame{buf: buf, pts: pts, isKey: info.hasKey})
	w.mu.Unlock()

	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (w *asyncVideoWriter) run(ctx context.Context, socketPath string, initialConn net.Conn, reqKeyframe func(), logger *zerolog.Logger) {
	defer close(w.done)
	conn := initialConn
	defer func() {
		if conn != nil {
			_ = conn.Close()
		}
	}()
	waitIDR := false
	var lastReq time.Time
	var header [videoFrameHeaderSize]byte

	reconnect := func() bool {
		if conn != nil {
			_ = conn.Close()
			conn = nil
		}
		waitIDR = true
		for {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(200 * time.Millisecond):
			}
			c, err := net.Dial("unix", socketPath)
			if err != nil {
				logger.Warn().Err(err).Msg("reconnecting video stream socket failed")
				continue
			}
			if uc, ok := c.(*net.UnixConn); ok {
				_ = uc.SetWriteBuffer(131072)
			}
			conn = c
			if reqKeyframe != nil {
				lastReq = time.Now()
				reqKeyframe()
			}
			return true
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.notify:
		}

		for {
			w.mu.Lock()
			if len(w.queue) == 0 {
				w.mu.Unlock()
				break
			}
			item := w.queue[0]
			copy(w.queue, w.queue[1:])
			w.queue = w.queue[:len(w.queue)-1]
			dropped := w.droppedStale
			w.droppedStale = false
			w.mu.Unlock()

			if dropped {
				waitIDR = true
			}
			send := true
			if waitIDR {
				if item.isKey {
					waitIDR = false
				} else {
					send = false
					if reqKeyframe != nil && time.Since(lastReq) >= time.Second {
						lastReq = time.Now()
						reqKeyframe()
					}
				}
			}

			if send {
				if conn == nil && !reconnect() {
					return
				}
				binary.LittleEndian.PutUint32(header[:4], uint32(len(item.buf)))
				binary.LittleEndian.PutUint64(header[4:], uint64(item.pts/time.Microsecond))
				_ = conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
				bufs := net.Buffers{header[:], item.buf}
				if _, err := bufs.WriteTo(conn); err != nil {
					logger.Warn().Err(err).Msg("video stream socket write failed; reconnecting instead of terminating native process")
					if !reconnect() {
						return
					}
				}
			}

			w.mu.Lock()
			w.putBufLocked(item.buf)
			w.mu.Unlock()
		}
	}
}

// RunNativeProcess runs the native process mode
func RunNativeProcess(binaryName string) {
	appCtx, appCtxCancel := context.WithCancel(context.Background())
	defer appCtxCancel()

	logger := nativeLogger.With().Int("pid", os.Getpid()).Logger()
	setProcTitle("starting")

	// Parse native options
	var proxyOptions nativeProxyOptions
	if err := env.Parse(&proxyOptions); err != nil {
		logger.Fatal().Err(err).Msg("failed to parse native proxy options")
	}

	// Connect to video stream socket with a bounded buffer so a slow WebRTC
	// sender cannot accumulate dozens of stale P-frames inside the kernel pipe.
	conn, err := net.Dial("unix", proxyOptions.VideoStreamUnixSocket)
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to connect to video stream socket")
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.SetWriteBuffer(131072)
	}
	logger.Info().Str("videoStreamSocketPath", proxyOptions.VideoStreamUnixSocket).Msg("connected to video stream socket")

	var nativeInstance *Native
	videoWriter := newAsyncVideoWriter(func() int {
		if nativeInstance == nil {
			return 0
		}
		return nativeInstance.ActiveCodecType()
	})
	nativeOptions := proxyOptions.toNativeOptions()
	nativeOptions.OnVideoFrameReceived = func(frame []byte, pts time.Duration) {
		videoWriter.enqueue(frame, pts)
	}
	nativeOptions.OnVideoStateChange = func(state VideoState) {
		updateProcessTitle(&state)
	}

	// Create native instance
	nativeInstance = NewNative(*nativeOptions)
	go videoWriter.run(appCtx, proxyOptions.VideoStreamUnixSocket, conn, func() { _ = nativeInstance.VideoRequestKeyframe() }, &logger)
	grpcLogger := logger.With().Str("socketPath", fmt.Sprintf("@%v", proxyOptions.CtrlUnixSocket)).Logger()
	grpcServer := NewGRPCServer(nativeInstance, &grpcLogger)
	gspt.SetProcTitle("jetkvm: [native] initializing")

	// Start native instance
	if err := nativeInstance.Start(); err != nil {
		logger.Fatal().Err(err).Msg("failed to start native instance")
	}

	setProcTitle("starting gRPC server")

	logger.Info().Msg("starting gRPC server")
	// Start gRPC server
	server, lis, err := StartGRPCServer(grpcServer, fmt.Sprintf("@%v", proxyOptions.CtrlUnixSocket), &logger)
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to start gRPC server")
	}
	setProcTitle("ready")

	if _, err := os.Stat(DebugModeFile); err == nil {
		logger.Info().Msg("DEBUG mode: enabled")
		go monitorCrashSignal(appCtx, &logger, nativeInstance)
	}

	// Signal that we're ready by writing handshake message to stdout (for parent to read)
	// Stdout.Write is used to avoid buffering the message
	_, err = os.Stdout.Write([]byte(proxyOptions.HandshakeMessage + "\n"))
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to write handshake message to stdout")
	}

	// Set up signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)

	// Wait for signal
	sig := <-sigChan
	logger.Info().
		Str("signal", sig.String()).
		Msg("received termination signal")

	// Graceful shutdown might stuck forever,
	// we will use Stop() instead to force quit the gRPC server,
	// we can implement a graceful shutdown with a timeout in the future if needed
	server.Stop()
	lis.Close()

	logger.Info().Msg("native process exiting")
}
