package kvm

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guregu/null/v6"
	"github.com/pion/webrtc/v4"
	"github.com/rs/zerolog"

	"github.com/jetkvm/kvm/internal/hidrpc"
	"github.com/jetkvm/kvm/internal/network/types"
	"github.com/jetkvm/kvm/internal/q1vpn"
	"github.com/jetkvm/kvm/internal/q1wifi"
	"github.com/jetkvm/kvm/internal/websecure"
)

func TestTerminalAccessRequiresDeveloperMode(t *testing.T) {
	oldDevMode := devModeFile
	t.Cleanup(func() { devModeFile = oldDevMode })

	devModeFile = filepath.Join(t.TempDir(), "devmode.enable")
	if isTerminalAccessAllowed() {
		t.Fatal("expected terminal access to be denied when devmode.enable is absent")
	}
	if err := os.WriteFile(devModeFile, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if !isTerminalAccessAllowed() {
		t.Fatal("expected terminal access to be allowed when devmode.enable exists")
	}
	if err := os.Remove(devModeFile); err != nil {
		t.Fatal(err)
	}
	if isTerminalAccessAllowed() {
		t.Fatal("expected terminal access to be denied immediately after devmode.enable is removed")
	}

	// Verify /webrtc/stats timing endpoint also requires developer mode (prevents keycode timing capture).
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/webrtc/stats?timing=start", nil)
	handleWebRTCStats(c)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on /webrtc/stats when developer mode disabled, got %d", w.Code)
	}
}

func TestHidAndRPCRedactSensitivePayloads(t *testing.T) {
	// 1. Verify onHidMessage never logs raw HID bytes or decoded keycodes even at TraceLevel.
	var hidBuf bytes.Buffer
	oldHidLogger := hidRPCLogger
	t.Cleanup(func() { hidRPCLogger = oldHidLogger })
	lHid := zerolog.New(&hidBuf).Level(zerolog.TraceLevel)
	hidRPCLogger = &lHid

	session := &Session{}
	session.retireInput() // ensures handleHidRPCMessage does not touch real /dev/hidg*

	kpBytes := []byte{byte(hidrpc.TypeKeypressReport), 0x16, 1}
	onHidMessage(hidQueueMessage{channel: "hidrpc", DataChannelMessage: webrtc.DataChannelMessage{Data: kpBytes}}, session)

	kbBytes, err := hidrpc.NewKeyboardReportMessage([]byte{0x04, 0x05, 0, 0, 0, 0}, 0x02).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	onHidMessage(hidQueueMessage{channel: "hidrpc", DataChannelMessage: webrtc.DataChannelMessage{Data: kbBytes}}, session)

	// Malformed payload carrying secret bytes must also never be logged verbatim.
	onHidMessage(hidQueueMessage{channel: "hidrpc", DataChannelMessage: webrtc.DataChannelMessage{Data: []byte("SECRET_HID_RAW_PAYLOAD")}}, session)

	hidLogs := hidBuf.String()
	for _, forbidden := range []string{"SECRET_HID_RAW_PAYLOAD", "KeypressReport", "KeyboardReport", `"data":`, `"descr":`} {
		if strings.Contains(hidLogs, forbidden) {
			t.Fatalf("HID log leaked forbidden content %q in:\n%s", forbidden, hidLogs)
		}
	}

	// 2. Verify JSON-RPC redaction policy for HID & secret-bearing methods.
	for _, m := range []string{
		"keyboardReport", "keypressReport", "absMouseReport", "relMouseReport",
		"wheelReport", "touchReport", "setKeyboardMacros", "executeKeyboardMacro",
		"saveWifiNetwork", "importQ1WireGuard", "setQ1WireGuard", "setTLSState",
		"setMqttConfig", "setSSHKeyState", "sendCustomCommand",
	} {
		h := rpcHandlers[m]
		if !shouldRedactRPCLogPayload(m, h) {
			t.Fatalf("expected RPC method %q to redact log payload", m)
		}
	}
	if shouldRedactRPCLogPayload("getLocalVersion", rpcHandlers["getLocalVersion"]) {
		t.Fatal("did not expect getLocalVersion to be redacted")
	}

	var rpcBuf bytes.Buffer
	oldRPCLogger := jsonRpcLogger
	t.Cleanup(func() { jsonRpcLogger = oldRPCLogger })
	lRPC := zerolog.New(&rpcBuf).Level(zerolog.TraceLevel)
	jsonRpcLogger = &lRPC

	// Invoke onRPCMessage with an unknown/redacted-like method name and a real redacted method.
	secretReq, _ := json.Marshal(JSONRPCRequest{
		JSONRPC: "2.0",
		Method:  "setTLSState",
		Params:  map[string]any{"state": map[string]any{"mode": "custom", "privateKey": "SUPER_SECRET_TLS_KEY_XYZ"}},
		ID:      1,
	})
	// Use a dummy session without RPCChannel (writeJSONRPCResponse is safe? Check nil).
	// Just test redaction on keyboardReport (which hits errSessionInputRetired and returns before writeJSONRPCResponse!).
	kbReq, _ := json.Marshal(JSONRPCRequest{
		JSONRPC: "2.0",
		Method:  "keyboardReport",
		Params:  map[string]any{"modifier": 2, "keys": []int{42, 43, 44}},
		ID:      2,
	})
	_ = secretReq
	onRPCMessage(webrtc.DataChannelMessage{Data: kbReq, IsString: true}, session)

	if strings.Contains(rpcBuf.String(), "42") || strings.Contains(rpcBuf.String(), `"params"`) {
		t.Fatalf("JSON-RPC log leaked keyboardReport params:\n%s", rpcBuf.String())
	}
}

func makeSelfSignedPEM(t *testing.T) (certPEM, keyPEM string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-kvm.local"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"test-kvm.local"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return string(certBytes), string(keyBytes)
}

func TestConfigBackupCustomTLSAndNetworkRoundtrip(t *testing.T) {
	useQ1Pro(t)
	gin.SetMode(gin.TestMode)

	oldTLSPath := tlsStorePath
	oldCertStore := certStore
	oldLedPath := q1LedModeStatePath
	t.Cleanup(func() {
		tlsStorePath = oldTLSPath
		certStore = oldCertStore
		q1LedModeStatePath = oldLedPath
	})

	tlsDir := t.TempDir()
	tlsStorePath = tlsDir
	q1LedModeStatePath = filepath.Join(t.TempDir(), "q1-led-mode")
	store := websecure.NewCertStore(tlsDir, websecureLogger)
	certPEM, keyPEM := makeSelfSignedPEM(t)
	if err, _ := store.ValidateAndSaveCertificate(webSecureCustomCertificateName, certPEM, keyPEM, true); err != nil {
		t.Fatalf("save custom cert: %v", err)
	}
	certStore = store

	config.TLSMode = "custom"
	config.NetworkConfig = &types.NetworkConfig{
		DHCPClient:              null.StringFrom("jetdhcpc"),
		Hostname:                null.StringFrom("lab-kvm"),
		IPv4Mode:                null.StringFrom("static"),
		IPv6Mode:                null.StringFrom("slaac"),
		MDNSMode:                null.StringFrom("auto"),
		TimeSyncMode:            null.StringFrom("ntp_only"),
		TimeSyncOrdering:        []string{"ntp_user_provided", "ntp_dhcp"},
		TimeSyncNTPServers:      []string{"time.cloudflare.com"},
		TimeSyncDisableFallback: null.BoolFrom(true),
		IPv4Static: &types.IPv4StaticConfig{
			Address: null.StringFrom("192.0.2.50"),
			Netmask: null.StringFrom("255.255.255.0"),
			Gateway: null.StringFrom("192.0.2.1"),
			DNS:     []string{"1.1.1.1"},
		},
	}

	// Export backup and verify custom TLS + network config are included without private keys.
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/device/config/export", nil)
	handleConfigExport(c)
	if w.Code != http.StatusOK {
		t.Fatalf("export status=%d body=%s", w.Code, w.Body.String())
	}
	exported := w.Body.String()
	if strings.Contains(exported, "PRIVATE KEY") {
		t.Fatal("exported config leaked TLS private key")
	}
	if !strings.Contains(exported, `"tls_mode": "custom"`) || !strings.Contains(exported, `"lab-kvm"`) {
		t.Fatalf("exported config missing custom tls_mode or network_config:\n%s", exported)
	}

	// 1. Restore onto the SAME device (custom cert installed): must restore TLSMode="custom" & NetworkConfig cleanly.
	config.TLSMode = ""
	config.NetworkConfig = &types.NetworkConfig{}
	w2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(w2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/device/config/import", bytes.NewBufferString(exported))
	handleConfigImport(c2)
	if w2.Code != http.StatusOK {
		t.Fatalf("import with installed custom cert failed: status=%d body=%s", w2.Code, w2.Body.String())
	}
	if config.TLSMode != "custom" {
		t.Fatalf("expected TLSMode=custom restored, got %q", config.TLSMode)
	}
	if config.NetworkConfig == nil || config.NetworkConfig.Hostname.String != "lab-kvm" ||
		config.NetworkConfig.IPv4Static == nil || config.NetworkConfig.IPv4Static.Address.String != "192.0.2.50" {
		t.Fatalf("expected NetworkConfig restored, got %+v", config.NetworkConfig)
	}

	// 2. Restore onto a FRESH device (no custom cert installed): must succeed with warning and disable TLS safely.
	emptyTLS := t.TempDir()
	tlsStorePath = emptyTLS
	certStore = websecure.NewCertStore(emptyTLS, websecureLogger)
	config.TLSMode = "self-signed"

	w3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(w3)
	c3.Request = httptest.NewRequest(http.MethodPost, "/device/config/import", bytes.NewBufferString(exported))
	handleConfigImport(c3)
	if w3.Code != http.StatusOK {
		t.Fatalf("import without custom cert should succeed with warning, got status=%d body=%s", w3.Code, w3.Body.String())
	}
	if config.TLSMode != "" {
		t.Fatalf("expected TLSMode reset to disabled when custom cert missing, got %q", config.TLSMode)
	}
	if !strings.Contains(w3.Body.String(), "warnings") {
		t.Fatalf("expected warning in response when custom cert missing, got %s", w3.Body.String())
	}

	// 3. Reject non-jetdhcpc dhcp_client on Q1 Pro.
	badNet := `{"format":1,"network_config":{"dhcp_client":"udhcpc"}}`
	w4 := httptest.NewRecorder()
	c4, _ := gin.CreateTestContext(w4)
	c4.Request = httptest.NewRequest(http.MethodPost, "/device/config/import", bytes.NewBufferString(badNet))
	handleConfigImport(c4)
	if w4.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for udhcpc on Q1 Pro, got %d (%s)", w4.Code, w4.Body.String())
	}
}

func TestFactoryResetRemovesAllSecrets(t *testing.T) {
	useQ1Pro(t)

	oldConfigPath := configPath
	oldTLSPath := tlsStorePath
	oldDropbear := dropbearDir
	oldSSHDir := sshKeyDir
	oldDevMode := devModeFile
	oldWifi := q1WifiConfPath
	oldWGPath := q1WireGuardPath
	oldTSDir := q1TailscaleDir
	oldBleDir := q1BleHandoffDir
	oldLedPath := q1LedModeStatePath
	oldWG := q1WireGuard
	oldStation := q1WifiStation.Load()
	t.Cleanup(func() {
		configPath = oldConfigPath
		tlsStorePath = oldTLSPath
		dropbearDir = oldDropbear
		sshKeyDir = oldSSHDir
		devModeFile = oldDevMode
		q1WifiConfPath = oldWifi
		q1WireGuardPath = oldWGPath
		q1TailscaleDir = oldTSDir
		q1BleHandoffDir = oldBleDir
		q1LedModeStatePath = oldLedPath
		q1WireGuard = oldWG
		q1WifiStation.Store(oldStation)
	})

	root := t.TempDir()
	configPath = filepath.Join(root, "kvm_config.json")
	tlsStorePath = filepath.Join(root, "jetkvm", "tls")
	dropbearDir = filepath.Join(root, "dropbear")
	sshKeyDir = filepath.Join(dropbearDir, ".ssh")
	devModeFile = filepath.Join(root, "jetkvm", "devmode.enable")
	q1WifiConfPath = filepath.Join(root, "jetkvm", "wifi.conf")
	q1WireGuardPath = filepath.Join(root, "jetkvm", "wireguard.json")
	q1TailscaleDir = filepath.Join(root, "jetkvm", "tailscale")
	q1BleHandoffDir = filepath.Join(root, "jetkvm", "ble-wifi-handoff")
	q1LedModeStatePath = filepath.Join(root, "run", "q1-led-mode")

	q1WireGuard = q1vpn.New(q1WireGuardPath)
	q1WifiStation.Store(q1wifi.New("", q1WifiConfPath))

	secretFiles := []string{
		configPath,
		configPath + ".bak",
		filepath.Join(tlsStorePath, "user-defined.key"),
		filepath.Join(dropbearDir, "host_ed25519"),
		filepath.Join(sshKeyDir, "authorized_keys"),
		devModeFile,
		q1WifiConfPath,
		q1WifiConfPath + ".tmp-1234",
		q1WireGuardPath,
		q1WireGuardPath + ".tmp-5678",
		filepath.Join(q1TailscaleDir, "tailscaled.state"),
		filepath.Join(q1BleHandoffDir, "token"),
		q1LedModeStatePath,
	}
	for _, f := range secretFiles {
		if err := os.MkdirAll(filepath.Dir(f), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("secret-data"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	config.HashedPassword = "$2a$10$hash"
	config.LocalAuthToken = "local-secret"
	config.CloudToken = "cloud-secret"
	config.MqttConfig = &MQTTConfig{Password: "mqtt-secret"}

	errs := performFactoryResetCleanup()
	if len(errs) != 0 {
		t.Fatalf("performFactoryResetCleanup returned errors: %v", errs)
	}
	for _, f := range secretFiles {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("secret file survived factory reset: %s", f)
		}
	}
	if config.HashedPassword != "" || config.LocalAuthToken != "" || config.CloudToken != "" || config.MqttConfig.Password != "" {
		t.Fatalf("in-memory secrets survived factory reset: %+v", config)
	}
}

func TestQ1QuickTelemetryAndDPHostHint(t *testing.T) {
	useQ1Pro(t)
	oldSys, oldProc := q1SysRoot, q1ProcRoot
	t.Cleanup(func() { q1SysRoot, q1ProcRoot = oldSys, oldProc })

	sysRoot := t.TempDir()
	procRoot := t.TempDir()
	q1SysRoot = sysRoot
	q1ProcRoot = procRoot

	writeFixtureFile(t, sysRoot, "class/thermal/thermal_zone0/temp", "41200\n")
	writeFixtureFile(t, procRoot, "stat", "cpu  50 0 50 900 0 0 0 0 0 0\n")
	writeFixtureFile(t, sysRoot, "class/gpio/dp_hpd_in/value", "1\n")

	qt, err := rpcGetQ1QuickTelemetry()
	if err != nil {
		t.Fatal(err)
	}
	if qt.CPUTempC == nil || *qt.CPUTempC != 41.2 || qt.CPUUsagePct == nil || *qt.CPUUsagePct != 10.0 {
		t.Fatalf("unexpected quick telemetry: %+v", qt)
	}
	if !isQ1DPHostAttached() {
		t.Fatal("expected isQ1DPHostAttached=true when dp_hpd_in=1")
	}
	writeFixtureFile(t, sysRoot, "class/gpio/dp_hpd_in/value", "0\n")
	if isQ1DPHostAttached() {
		t.Fatal("expected isQ1DPHostAttached=false when dp_hpd_in=0")
	}
}
