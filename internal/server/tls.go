package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/alekseybb197/regpanel/internal/config"
)

// loadCertificate загружает сертификат из файлов или создаёт самоподписанный.
// Возвращает сертификат и SHA-256 отпечаток листового сертификата.
func loadCertificate(t config.TLS) (*tls.Certificate, string, error) {
	if !t.UsesSelfSigned() {
		cert, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
		if err != nil {
			return nil, "", err
		}
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return nil, "", err
		}
		cert.Leaf = leaf
		if time.Now().After(leaf.NotAfter) {
			return nil, "", fmt.Errorf("certificate %s expired at %s", t.CertFile, leaf.NotAfter.Format(time.RFC3339))
		}
		return &cert, fingerprint(leaf.Raw), nil
	}
	hosts := selfSignedHosts(t.SelfSigned.Hosts)
	if dir := t.SelfSigned.CacheDir; dir != "" {
		certPath, keyPath := filepath.Join(dir, "selfsigned.crt"), filepath.Join(dir, "selfsigned.key")
		if cert, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
			if leaf, err := x509.ParseCertificate(cert.Certificate[0]); err == nil && reusable(leaf, hosts) {
				cert.Leaf = leaf
				return &cert, fingerprint(leaf.Raw), nil
			}
		}
		certPEM, keyPEM, err := generateSelfSigned(hosts, t.SelfSigned.ValidFor)
		if err != nil {
			return nil, "", err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, "", err
		}
		if err := writeAtomic(keyPath, keyPEM, 0o600); err != nil {
			return nil, "", err
		}
		if err := writeAtomic(certPath, certPEM, 0o644); err != nil {
			return nil, "", err
		}
		return parsePair(certPEM, keyPEM)
	}
	certPEM, keyPEM, err := generateSelfSigned(hosts, t.SelfSigned.ValidFor)
	if err != nil {
		return nil, "", err
	}
	return parsePair(certPEM, keyPEM)
}

func parsePair(certPEM, keyPEM []byte) (*tls.Certificate, string, error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, "", err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, "", err
	}
	cert.Leaf = leaf
	return &cert, fingerprint(leaf.Raw), nil
}

func fingerprint(der []byte) string {
	s := sha256.Sum256(der)
	return strings.ToUpper(hex.EncodeToString(s[:]))
}

func selfSignedHosts(h []string) []string {
	if len(h) > 0 {
		return h
	}
	out := []string{"localhost", "127.0.0.1", "::1"}
	if hn, err := os.Hostname(); err == nil && hn != "" && hn != "localhost" {
		out = append(out, hn)
	}
	return out
}

// reusable — сертификат из кеша ещё действует не менее суток и покрывает все хосты.
func reusable(leaf *x509.Certificate, hosts []string) bool {
	if time.Until(leaf.NotAfter) < 24*time.Hour {
		return false
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			if !slices.ContainsFunc(leaf.IPAddresses, ip.Equal) {
				return false
			}
		} else if !slices.Contains(leaf.DNSNames, h) {
			return false
		}
	}
	return true
}

func generateSelfSigned(hosts []string, validFor time.Duration) (certPEM, keyPEM []byte, err error) {
	if len(hosts) == 0 {
		return nil, nil, errors.New("no hosts for self-signed certificate")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: hosts[0], Organization: []string{"regpanel self-signed"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(validFor),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), nil
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
