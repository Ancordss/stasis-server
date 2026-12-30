// Package identity manages the server's local authentication token and TLS
// material stored inside the data directory.
package identity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const TokenFileName = "token"

// TLSMaterial holds the PEM encoded certificate, private key, and the
// lowercase hex SHA-256 fingerprint of the leaf certificate DER.
type TLSMaterial struct {
	CertPEM     []byte
	KeyPEM      []byte
	Fingerprint string
}

const tokenSize = 32

// LoadOrCreateToken loads the server token from dataDir/token, generating and
// persisting a new one on first use. Existing invalid tokens are left
// untouched and reported as an error.
func LoadOrCreateToken(dataDir string) (token string, created bool, err error) {
	if dataDir == "" {
		return "", false, errors.New("identity: data directory must not be empty")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", false, fmt.Errorf("identity: create data directory: %w", err)
	}
	path := filepath.Join(dataDir, TokenFileName)
	raw, err := os.ReadFile(path)
	if err == nil {
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return "", false, errors.New("identity: token file is empty")
		}
		decoded, decErr := base64.RawURLEncoding.DecodeString(trimmed)
		if decErr != nil {
			return "", false, fmt.Errorf("identity: token file is not valid base64url: %w", decErr)
		}
		if len(decoded) < tokenSize {
			return "", false, fmt.Errorf("identity: token has %d bytes, want at least %d", len(decoded), tokenSize)
		}
		return trimmed, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", false, fmt.Errorf("identity: read token file: %w", err)
	}

	buf := make([]byte, tokenSize)
	if _, err := rand.Read(buf); err != nil {
		return "", false, fmt.Errorf("identity: generate token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(buf)
	if err := writeFileAtomic(path, []byte(token), 0o600); err != nil {
		return "", false, err
	}
	return token, true, nil
}

// LoadOrCreateTLS loads cert.pem/key.pem from dataDir/tls, generating a fresh
// self-signed ECDSA P-256 pair when neither file exists. Partial material is
// reported as an error rather than rotated.
func LoadOrCreateTLS(dataDir string) (TLSMaterial, error) {
	if dataDir == "" {
		return TLSMaterial{}, errors.New("identity: data directory must not be empty")
	}
	tlsDir := filepath.Join(dataDir, "tls")
	if err := os.MkdirAll(tlsDir, 0o700); err != nil {
		return TLSMaterial{}, fmt.Errorf("identity: create tls directory: %w", err)
	}
	certPath := filepath.Join(tlsDir, "cert.pem")
	keyPath := filepath.Join(tlsDir, "key.pem")

	certExists, err := fileExists(certPath)
	if err != nil {
		return TLSMaterial{}, err
	}
	keyExists, err := fileExists(keyPath)
	if err != nil {
		return TLSMaterial{}, err
	}

	switch {
	case certExists && keyExists:
		certPEM, err := os.ReadFile(certPath)
		if err != nil {
			return TLSMaterial{}, fmt.Errorf("identity: read certificate: %w", err)
		}
		keyPEM, err := os.ReadFile(keyPath)
		if err != nil {
			return TLSMaterial{}, fmt.Errorf("identity: read private key: %w", err)
		}
		tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return TLSMaterial{}, fmt.Errorf("identity: parse tls key pair: %w", err)
		}
		return TLSMaterial{
			CertPEM:     certPEM,
			KeyPEM:      keyPEM,
			Fingerprint: fingerprint(tlsCert.Certificate[0]),
		}, nil
	case certExists != keyExists:
		return TLSMaterial{}, errors.New("identity: incomplete TLS material; both cert.pem and key.pem are required")
	}

	certPEM, keyPEM, err := generateSelfSignedTLS()
	if err != nil {
		return TLSMaterial{}, err
	}
	if err := writeFileAtomic(certPath, certPEM, 0o644); err != nil {
		return TLSMaterial{}, err
	}
	if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		return TLSMaterial{}, err
	}
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return TLSMaterial{}, fmt.Errorf("identity: parse generated tls key pair: %w", err)
	}
	return TLSMaterial{
		CertPEM:     certPEM,
		KeyPEM:      keyPEM,
		Fingerprint: fingerprint(tlsCert.Certificate[0]),
	}, nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("identity: stat %s: %w", path, err)
}

func fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

func generateSelfSignedTLS() (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("identity: generate private key: %w", err)
	}

	serialBytes := make([]byte, 16)
	if _, err := rand.Read(serialBytes); err != nil {
		return nil, nil, fmt.Errorf("identity: generate serial: %w", err)
	}
	serialBytes[0] &= 0x7f // keep the 128-bit serial positive
	serial := new(big.Int).SetBytes(serialBytes)
	if serial.Sign() == 0 {
		serial.SetInt64(1)
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Stasis Server", Organization: []string{"Stasis"}},
		DNSNames:              []string{"localhost", "stasis"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("identity: create certificate: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("identity: marshal private key: %w", err)
	}

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	dir := filepath.Dir(path)
	var tmpPath string
	var f *os.File
	for range 100 {
		var suffixBytes [8]byte
		if _, err := rand.Read(suffixBytes[:]); err != nil {
			return fmt.Errorf("identity: generate temp name: %w", err)
		}
		tmpPath = filepath.Join(dir, "."+filepath.Base(path)+".tmp-"+hex.EncodeToString(suffixBytes[:]))
		f, err = os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("identity: create temp file: %w", err)
		}
		f = nil
	}
	if f == nil {
		return errors.New("identity: could not create unique temp file")
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("identity: write temp file: %w", err)
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("identity: sync temp file: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("identity: close temp file: %w", err)
	}
	if err = os.Chmod(tmpPath, perm); err != nil {
		return fmt.Errorf("identity: chmod temp file: %w", err)
	}
	if err = os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("identity: rename temp file: %w", err)
	}
	return nil
}
