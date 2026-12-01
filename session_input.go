package kvm

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/jetkvm/kvm/internal/sync"
)

var errSessionInputRetired = errors.New("session input is retired")

var (
	sessionSwitchMu   sync.Mutex
	currentSessionPtr atomic.Pointer[Session]
)

func (s *Session) input(fn func() error) error {
	if s == nil {
		return fn()
	}
	s.inputMu.RLock()
	defer s.inputMu.RUnlock()
	if s.inputRetired {
		return errSessionInputRetired
	}
	return fn()
}

func (s *Session) acceptsInput() bool {
	s.inputMu.RLock()
	defer s.inputMu.RUnlock()
	return !s.inputRetired
}

func (s *Session) retireInput() {
	s.inputMu.Lock()
	s.inputRetired = true
	s.inputMu.Unlock()
}

var releaseHeldInput = func() {
	touchRightClickForwarded.Store(false)
	gadget.CancelAllAutoReleaseTimers()
	_ = rpcKeyboardReport(0, keyboardClearStateKeys)
	_ = rpcHidReport(gadget.ReleaseMouseButtons)
}

func getCurrentSession() *Session {
	return currentSessionPtr.Load()
}

func takeOverCurrentSession(next *Session) {
	sessionSwitchMu.Lock()
	defer sessionSwitchMu.Unlock()

	prev := currentSession
	currentSession = next
	currentSessionPtr.Store(next)
	syncQ1ControlLED(next)
	cancelKeyboardMacro()
	// Always reconcile VENC codec for the newly accepted owner (even if prev
	// already closed so prev == nil, or next reached ICE Connected before takeover).
	go func(s *Session) {
		if getActiveSessions() > 0 {
			ensureNativeVideoCodecForSession(s)
		}
	}(next)
	if prev == nil {
		return
	}
	writeJSONRPCEvent("otherSessionConnected", nil, prev)
	prev.retireInput()
	releaseHeldInput()
	peerConn := prev.peerConnection
	go func() {
		time.Sleep(1 * time.Second)
		_ = peerConn.Close()
	}()
}

func endSessionInput(s *Session) {
	sessionSwitchMu.Lock()
	defer sessionSwitchMu.Unlock()

	s.retireInput()
	if s != currentSession {
		return
	}
	cancelKeyboardMacro()
	releaseHeldInput()
	currentSession = nil
	currentSessionPtr.Store(nil)
	syncQ1ControlLED(nil)
}
