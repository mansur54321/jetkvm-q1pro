package websecure

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"net"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/net/idna"
)

const selfSignerCAMagicName = "__ca__"

type SelfSigner struct {
	store *CertStore
	log   *zerolog.Logger

	caInfo pkix.Name

	DefaultDomain string
	DefaultOrg    string
	DefaultOU     string
}

func NewSelfSigner(
	store *CertStore,
	log *zerolog.Logger,
	defaultDomain,
	defaultOrg,
	defaultOU,
	caName string,
) *SelfSigner {
	return &SelfSigner{
		store:         store,
		log:           log,
		DefaultDomain: defaultDomain,
		DefaultOrg:    defaultOrg,
		DefaultOU:     defaultOU,
		caInfo: pkix.Name{
			CommonName:         caName,
			Organization:       []string{defaultOrg},
			OrganizationalUnit: []string{defaultOU},
		},
	}
}

func (s *SelfSigner) getCA() *tls.Certificate {
	return s.createSelfSignedCert(selfSignerCAMagicName)
}

func isCertExpired(tlsCert *tls.Certificate, now time.Time) bool {
	if tlsCert == nil || len(tlsCert.Certificate) == 0 {
		return true
	}
	if now.Year() < 2025 {
		return false
	}
	leaf := tlsCert.Leaf
	if leaf == nil {
		parsed, err := x509.ParseCertificate(tlsCert.Certificate[0])
		if err != nil {
			return true
		}
		leaf = parsed
		tlsCert.Leaf = parsed
	}
	return now.After(leaf.NotAfter)
}

func (s *SelfSigner) isAllowedSNI(hostname string, localHost string) bool {
	if hostname == "" || hostname == selfSignerCAMagicName {
		return false
	}
	if strings.EqualFold(hostname, s.DefaultDomain) || strings.EqualFold(hostname, "localhost") {
		return true
	}
	if localHost != "" && strings.EqualFold(hostname, localHost) {
		return true
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		if strings.EqualFold(hostname, host) ||
			strings.EqualFold(hostname, host+".local") ||
			strings.HasPrefix(strings.ToLower(hostname), strings.ToLower(host)+".") {
			return true
		}
	}
	if ip := net.ParseIP(hostname); ip != nil {
		if ip.IsLoopback() {
			return true
		}
		if addrs, err := net.InterfaceAddrs(); err == nil {
			for _, a := range addrs {
				if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.Equal(ip) {
					return true
				}
			}
		}
		return false
	}
	return false
}

func (s *SelfSigner) createSelfSignedCert(hostname string) *tls.Certificate {
	now := time.Now()
	s.store.certLock.Lock()
	if tlsCert := s.store.certificates[hostname]; tlsCert != nil && !isCertExpired(tlsCert, now) {
		s.store.certLock.Unlock()
		return tlsCert
	}
	s.store.certLock.Unlock()

	// check if hostname is the CA magic name
	var ca *tls.Certificate
	if hostname != selfSignerCAMagicName {
		ca = s.getCA()
		if ca == nil {
			s.log.Error().Msg("Failed to get CA certificate")
			return nil
		}
	}

	// lock the store while creating the certificate (re-check after acquiring lock
	// so concurrent handshakes over LAN and WireGuard never race or create dual CAs).
	s.store.certLock.Lock()
	defer s.store.certLock.Unlock()
	if tlsCert := s.store.certificates[hostname]; tlsCert != nil && !isCertExpired(tlsCert, now) {
		return tlsCert
	}

	s.log.Info().Str("hostname", hostname).Msg("Creating self-signed certificate")

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		s.log.Error().Err(err).Msg("Failed to generate private key")
		return nil
	}

	// Guard against RTC-less boards generating 1970-dated certs before NTP sync,
	// and backdate NotBefore slightly for minor LAN clock skew.
	baseTime := now
	if baseTime.Year() < 2025 {
		baseTime = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	notBefore := baseTime.Add(-24 * time.Hour)
	notAfter := baseTime.AddDate(2, 0, 0)

	serialNumber, err := generateSerialNumber()
	if err != nil {
		s.log.Error().Err(err).Msg("Failed to generate serial number")
		return nil
	}

	dnsName := hostname
	ip := net.ParseIP(hostname)
	if ip != nil {
		dnsName = s.DefaultDomain
	}

	// set up CSR
	isCA := hostname == selfSignerCAMagicName
	subject := pkix.Name{
		CommonName:         hostname,
		Organization:       []string{s.DefaultOrg},
		OrganizationalUnit: []string{s.DefaultOU},
	}
	keyUsage := x509.KeyUsageDigitalSignature
	extKeyUsage := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}

	// check if hostname is the CA magic name, and if so, set the subject to the CA info
	if isCA {
		subject = s.caInfo
		keyUsage |= x509.KeyUsageCertSign
		extKeyUsage = append(extKeyUsage, x509.ExtKeyUsageClientAuth)
		notAfter = notBefore.AddDate(10, 0, 0)
	}

	cert := x509.Certificate{
		SerialNumber:          serialNumber,
		Subject:               subject,
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  isCA,
		KeyUsage:              keyUsage,
		ExtKeyUsage:           extKeyUsage,
		BasicConstraintsValid: true,
	}

	// set up DNS names and IP addresses
	if !isCA {
		cert.DNSNames = []string{dnsName}
		if ip != nil {
			cert.IPAddresses = []net.IP{ip}
		}
	}

	// set up parent certificate
	parent := &cert
	parentPriv := priv
	if ca != nil {
		parent, err = x509.ParseCertificate(ca.Certificate[0])
		if err != nil {
			s.log.Error().Err(err).Msg("Failed to parse parent certificate")
			return nil
		}
		parentPriv = ca.PrivateKey.(*ecdsa.PrivateKey)
	}

	certBytes, err := x509.CreateCertificate(rand.Reader, &cert, parent, &priv.PublicKey, parentPriv)
	if err != nil {
		s.log.Error().Err(err).Msg("Failed to create certificate")
		return nil
	}

	tlsCert := &tls.Certificate{
		Certificate: [][]byte{certBytes},
		PrivateKey:  priv,
	}
	if ca != nil {
		tlsCert.Certificate = append(tlsCert.Certificate, ca.Certificate...)
	}

	s.store.certificates[hostname] = tlsCert
	s.store.saveCertificateLocked(hostname)

	return tlsCert
}

// GetCertificate returns the certificate for the given hostname
// returns nil if the certificate is not found
func (s *SelfSigner) GetCertificate(info *tls.ClientHelloInfo) (*tls.Certificate, error) {
	var localHost string
	if info.Conn != nil && info.Conn.LocalAddr() != nil {
		addr := info.Conn.LocalAddr().String()
		if host, _, err := net.SplitHostPort(addr); err == nil {
			localHost = host
		} else {
			localHost = strings.Split(addr, ":")[0]
		}
	}

	var hostname string
	if info.ServerName != "" && info.ServerName != selfSignerCAMagicName {
		hostname = info.ServerName
	} else {
		hostname = localHost
	}

	s.log.Info().Str("hostname", hostname).Strs("supported_protos", info.SupportedProtos).Msg("TLS handshake")

	if net.ParseIP(hostname) == nil {
		// convert DNS hostname to punycode
		h, err := idna.Lookup.ToASCII(hostname)
		if err != nil {
			s.log.Warn().Str("hostname", hostname).Err(err).Str("remote_addr", info.Conn.RemoteAddr().String()).Msg("Hostname is not valid")
			hostname = s.DefaultDomain
		} else {
			hostname = h
		}
	}

	// Refuse arbitrary client-supplied SNI names so an attacker cannot trigger
	// unbounded ECDSA keygen and UBIFS flash writes over LAN or WireGuard.
	if !s.isAllowedSNI(hostname, localHost) {
		hostname = s.DefaultDomain
	}

	cert := s.createSelfSignedCert(hostname)
	return cert, nil
}
