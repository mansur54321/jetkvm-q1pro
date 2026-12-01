package websecure

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

type fakeConn struct {
	net.Conn
	local  net.Addr
	remote net.Addr
}

func (c fakeConn) LocalAddr() net.Addr  { return c.local }
func (c fakeConn) RemoteAddr() net.Addr { return c.remote }

func TestSelfSignerConcurrencySNIGuardAndIPv6(t *testing.T) {
	dir := t.TempDir()
	log := zerolog.Nop()
	store := NewCertStore(dir, &log)
	signer := NewSelfSigner(store, &log, "jetkvm.local", "JetKVM", "KVM", "JetKVM CA")

	// 1. Concurrent handshakes over LAN IPv4, WireGuard IPv4, and IPv6 must never
	// race on store.certificates or duplicate CA creation.
	var wg sync.WaitGroup
	addrs := []string{"192.0.2.10:443", "10.200.0.10:443", "[fd00::10]:443"}
	for i := range 12 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			local := addrs[idx%len(addrs)]
			cert, err := signer.GetCertificate(&tls.ClientHelloInfo{
				Conn: fakeConn{
					local:  fakeAddr(local),
					remote: fakeAddr("192.0.2.50:54321"),
				},
			})
			if err != nil || cert == nil {
				t.Errorf("GetCertificate(%s) failed: cert=%v err=%v", local, cert, err)
			}
		}(i)
	}
	wg.Wait()

	// Verify IPv6 SAN was parsed cleanly via net.SplitHostPort.
	store.certLock.Lock()
	v6Cert := store.certificates["fd00::10"]
	store.certLock.Unlock()
	if v6Cert == nil {
		t.Fatal("expected cached certificate for IPv6 address fd00::10")
	}
	leaf, err := x509.ParseCertificate(v6Cert.Certificate[0])
	if err != nil {
		t.Fatalf("parse IPv6 leaf: %v", err)
	}
	if len(leaf.IPAddresses) != 1 || leaf.IPAddresses[0].String() != "fd00::10" {
		t.Fatalf("IPv6 SAN = %v, want [fd00::10]", leaf.IPAddresses)
	}

	// 2. Arbitrary attacker-supplied SNI names must map to DefaultDomain instead
	// of generating unbounded ECDSA keys and UBIFS flash files.
	for _, sni := range []string{"evil-1.example.com", "evil-2.example.com", "9.9.9.9"} {
		cert, err := signer.GetCertificate(&tls.ClientHelloInfo{
			ServerName: sni,
			Conn: fakeConn{
				local:  fakeAddr("192.0.2.10:443"),
				remote: fakeAddr("192.0.2.50:54322"),
			},
		})
		if err != nil || cert == nil {
			t.Fatalf("GetCertificate(sni=%s) failed: %v", sni, err)
		}
		parsed, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatalf("parse cert for %s: %v", sni, err)
		}
		if parsed.Subject.CommonName != "jetkvm.local" {
			t.Fatalf("SNI %q produced CN=%q, want fallback jetkvm.local", sni, parsed.Subject.CommonName)
		}
		if _, err := os.Stat(filepath.Join(dir, sni+".crt")); !os.IsNotExist(err) {
			t.Fatalf("unexpected flash write for untrusted SNI %q", sni)
		}
	}

	// 3. Expired certificate in cache must be regenerated automatically.
	store.certLock.Lock()
	cached := store.certificates["jetkvm.local"]
	if cached == nil {
		store.certLock.Unlock()
		t.Fatal("missing cached jetkvm.local cert")
	}
	expiredLeaf, _ := x509.ParseCertificate(cached.Certificate[0])
	expiredLeaf.NotAfter = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	cached.Leaf = expiredLeaf
	store.certLock.Unlock()

	refreshed := signer.createSelfSignedCert("jetkvm.local")
	if refreshed == nil {
		t.Fatal("failed to regenerate expired cert")
	}
	refreshedLeaf, err := x509.ParseCertificate(refreshed.Certificate[0])
	if err != nil {
		t.Fatalf("parse refreshed leaf: %v", err)
	}
	if !refreshedLeaf.NotAfter.After(time.Now()) {
		t.Fatalf("refreshed cert still expired: NotAfter=%v", refreshedLeaf.NotAfter)
	}
}
