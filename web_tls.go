package kvm

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"

	"github.com/jetkvm/kvm/internal/sync"
	"github.com/jetkvm/kvm/internal/websecure"
)

var (
	tlsStorePath         = "/userdata/jetkvm/tls"
	tlsSupervisorRunning atomic.Bool
)

const (
	webSecureSelfSignedDefaultDomain = "jetkvm.local"
	webSecureSelfSignedCAName        = "JetKVM Self-Signed CA"
	webSecureSelfSignedOrganization  = "JetKVM"
	webSecureSelfSignedOU            = "JetKVM Self-Signed"
	webSecureCustomCertificateName   = "user-defined"
)

var (
	certStore  *websecure.CertStore
	certSigner *websecure.SelfSigner
)

type TLSState struct {
	Mode        string `json:"mode"`
	Certificate string `json:"certificate"`
	PrivateKey  string `json:"privateKey"`
}

func initCertStore() {
	if certStore != nil {
		websecureLogger.Warn().Msg("TLS store already initialized, it should not be initialized again")
		return
	}
	certStore = websecure.NewCertStore(tlsStorePath, websecureLogger)
	certStore.LoadCertificates()

	certSigner = websecure.NewSelfSigner(
		certStore,
		websecureLogger,
		webSecureSelfSignedDefaultDomain,
		webSecureSelfSignedOrganization,
		webSecureSelfSignedOU,
		webSecureSelfSignedCAName,
	)
}

func getCertificate(info *tls.ClientHelloInfo) (*tls.Certificate, error) {
	switch config.TLSMode {
	case "self-signed":
		// On Q1 Pro, rcS advances the clock to build_epoch before launch, so an
		// offline/airgapped LAN without NTP still has a valid certificate clock
		// once isTimeSyncNeeded() is false.
		if isTimeSyncNeeded() || (!isQ1Pro() && (timeSync == nil || !timeSync.IsSyncSuccess())) {
			return nil, fmt.Errorf("time is not synced")
		}
		return certSigner.GetCertificate(info)
	case "custom":
		return certStore.GetCertificate(webSecureCustomCertificateName), nil
	}

	websecureLogger.Info().Msg("TLS mode is disabled but WebSecure is running, returning nil")
	return nil, nil
}

func getTLSState() TLSState {
	s := TLSState{}
	switch config.TLSMode {
	case "disabled":
		s.Mode = "disabled"
	case "custom":
		s.Mode = "custom"
		cert := certStore.GetCertificate(webSecureCustomCertificateName)
		if cert != nil {
			var certPEM []byte
			// convert to pem format
			for _, c := range cert.Certificate {
				block := pem.Block{
					Type:  "CERTIFICATE",
					Bytes: c,
				}

				certPEM = append(certPEM, pem.EncodeToMemory(&block)...)
			}
			s.Certificate = string(certPEM)
		}
	case "self-signed":
		s.Mode = "self-signed"
	}

	return s
}

func setTLSState(s TLSState) error {
	var isChanged = false

	switch s.Mode {
	case "disabled":
		if config.TLSMode != "" {
			isChanged = true
		}
		config.TLSMode = ""
	case "custom":
		if config.TLSMode == "" {
			isChanged = true
		}
		// parse pem to cert and key
		if certStore == nil {
			initCertStore()
		}
		err, _ := certStore.ValidateAndSaveCertificate(webSecureCustomCertificateName, s.Certificate, s.PrivateKey, true)
		// warn doesn't matter as ... we don't know the hostname yet
		if err != nil {
			return fmt.Errorf("failed to save certificate: %w", err)
		}
		config.TLSMode = "custom"
	case "self-signed":
		if config.TLSMode == "" {
			isChanged = true
		}
		config.TLSMode = "self-signed"
	default:
		return fmt.Errorf("invalid TLS mode: %s", s.Mode)
	}

	if !isChanged {
		websecureLogger.Info().Msg("TLS enabled state is not changed, not starting/stopping websecure server")
		return nil
	}

	if config.TLSMode == "" {
		websecureLogger.Info().Msg("Stopping websecure server, as TLS mode is disabled")
		stopWebSecureServer()
	} else {
		websecureLogger.Info().Msg("Starting websecure server, as TLS mode is enabled")
		startWebSecureServer()
	}
	syncQ1WireGuardTLS()

	// The advertised Bonjour port follows TLS state (443 when on,
	// 80 when off), so refresh the mDNS service when it flips.
	restartMdns()

	return nil
}

var (
	startTLS       = make(chan struct{})
	stopTLS        = make(chan struct{})
	tlsServiceLock = sync.Mutex{}
	tlsStarted     = false
)

func syncQ1WireGuardTLS() {
	if !isQ1Pro() {
		return
	}
	var tlsCfg *tls.Config
	if config.TLSMode != "" {
		tlsCfg = &tls.Config{
			MaxVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{},
			GetCertificate:   getCertificate,
		}
	}
	if err := q1WireGuard.SetTLSConfig(tlsCfg); err != nil {
		websecureLogger.Warn().Err(err).Msg("failed to update WireGuard HTTPS listener")
	}
}

// RunWebSecureServer runs a web server with TLS.
func runWebSecureServer() {
	tlsServiceLock.Lock()
	defer tlsServiceLock.Unlock()

	tlsStarted = true
	defer func() {
		tlsStarted = false
	}()

	r := setupRouter()

	// Determine the binding address based on the config
	bindAddress := getBindAddress(443)

	server := &http.Server{
		Addr:              bindAddress,
		Handler:           r,
		ReadHeaderTimeout: webReadHeaderTimeout,
		TLSConfig: &tls.Config{
			MaxVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{},
			GetCertificate:   getCertificate,
		},
	}
	websecureLogger.Info().Str("bindAddress", bindAddress).Bool("loopbackOnly", config.LocalLoopbackOnly).Msg("Starting websecure server")

	go func() {
		for range stopTLS {
			websecureLogger.Info().Msg("Shutting down websecure server")
			err := server.Shutdown(context.Background())
			if err != nil {
				websecureLogger.Error().Err(err).Msg("failed to shutdown websecure server")
			}
		}
	}()

	err := server.ListenAndServeTLS("", "")
	if !errors.Is(err, http.ErrServerClosed) {
		panic(err)
	}
}

func stopWebSecureServer() {
	if !tlsStarted {
		websecureLogger.Info().Msg("Websecure server is not running, not stopping it")
		return
	}
	stopTLS <- struct{}{}
}

func startWebSecureServer() {
	if tlsStarted {
		websecureLogger.Info().Msg("Websecure server is already running, not starting it again")
		return
	}
	startTLS <- struct{}{}
}

func hasInstalledCustomTLSCertificate() bool {
	if certStore != nil {
		return certStore.GetCertificate(webSecureCustomCertificateName) != nil
	}
	store := websecure.NewCertStore(tlsStorePath, websecureLogger)
	store.LoadCertificates()
	return store.GetCertificate(webSecureCustomCertificateName) != nil
}

// applyImportedTLSMode restores a backed-up TLS mode safely without requiring
// private keys in the portable backup JSON. For "custom" mode, it verifies that
// the custom certificate is already installed on this device; otherwise it
// leaves TLS disabled and returns a human-readable warning.
func applyImportedTLSMode(mode string) (warning string) {
	prevMode := config.TLSMode
	switch mode {
	case "", "disabled":
		config.TLSMode = ""
	case "self-signed":
		config.TLSMode = "self-signed"
	case "custom", "user-defined":
		if !hasInstalledCustomTLSCertificate() {
			config.TLSMode = ""
			warning = "custom TLS certificate is not installed on this device; TLS was disabled until you upload a certificate"
		} else {
			config.TLSMode = "custom"
		}
	default:
		return ""
	}

	if !tlsSupervisorRunning.Load() || prevMode == config.TLSMode {
		return warning
	}
	if config.TLSMode == "" {
		stopWebSecureServer()
	} else if prevMode == "" {
		startWebSecureServer()
	}
	syncQ1WireGuardTLS()
	restartMdns()
	return warning
}

func RunWebSecureServer() {
	tlsSupervisorRunning.Store(true)
	for range startTLS {
		websecureLogger.Info().Msg("Starting websecure server, as we have received a start signal")
		if certStore == nil {
			initCertStore()
		}
		go runWebSecureServer()
	}
}
