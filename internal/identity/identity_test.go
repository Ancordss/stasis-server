package identity

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadOrCreateTokenCreatesThenReuses(t *testing.T) {
	dir := t.TempDir()

	token, created, err := LoadOrCreateToken(dir)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	if !created {
		t.Fatal("first call: created = false, want true")
	}
	if token == "" || len(token) != 43 {
		t.Fatalf("token = %q (len %d), want 43-char base64url", token, len(token))
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("token is not raw base64url: %v", err)
	}
	if len(decoded) != 32 {
		t.Fatalf("decoded token length = %d, want 32", len(decoded))
	}

	path := filepath.Join(dir, TokenFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat token: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file perm = %04o, want 0600", perm)
	}

	again, created, err := LoadOrCreateToken(dir)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created {
		t.Fatal("second call: created = true, want false")
	}
	if again != token {
		t.Fatalf("second call token = %q, want %q", again, token)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != TokenFileName {
		t.Fatalf("unexpected files left in data dir: %v", entries)
	}
}

func TestLoadOrCreateTokenRejectsInvalidFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"not base64", "not base64!"},
		{"empty", "   \n"},
		{"too short", base64.RawURLEncoding.EncodeToString(make([]byte, 16))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, TokenFileName)
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write token: %v", err)
			}
			if _, _, err := LoadOrCreateToken(dir); err == nil {
				t.Fatalf("expected error for invalid token %q", tc.content)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reread token: %v", err)
			}
			if string(got) != tc.content {
				t.Fatalf("invalid token file was modified: got %q, want %q", got, tc.content)
			}
		})
	}
}

func TestLoadOrCreateTLSGeneratesAndReuses(t *testing.T) {
	dir := t.TempDir()

	mat, err := LoadOrCreateTLS(dir)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	if len(mat.Fingerprint) != 64 {
		t.Fatalf("fingerprint length = %d, want 64", len(mat.Fingerprint))
	}
	for _, r := range mat.Fingerprint {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			t.Fatalf("fingerprint %q is not lowercase hex", mat.Fingerprint)
		}
	}

	tlsDir := filepath.Join(dir, "tls")
	certPath := filepath.Join(tlsDir, "cert.pem")
	keyPath := filepath.Join(tlsDir, "key.pem")
	dirInfo, err := os.Stat(tlsDir)
	if err != nil {
		t.Fatalf("stat tls dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("tls dir perm = %04o, want 0700", perm)
	}
	for _, tc := range []struct {
		path string
		want os.FileMode
	}{
		{certPath, 0o644},
		{keyPath, 0o600},
	} {
		info, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("stat %s: %v", tc.path, err)
		}
		if perm := info.Mode().Perm(); perm != tc.want {
			t.Fatalf("%s perm = %04o, want %04o", filepath.Base(tc.path), perm, tc.want)
		}
	}

	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatalf("read cert: %v", err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	sum := sha256.Sum256(leaf.Raw)
	if got, want := mat.Fingerprint, hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("fingerprint = %s, want %s", got, want)
	}
	if leaf.Subject.CommonName != "Stasis Server" {
		t.Fatalf("CN = %q, want Stasis Server", leaf.Subject.CommonName)
	}
	if len(leaf.Subject.Organization) != 1 || leaf.Subject.Organization[0] != "Stasis" {
		t.Fatalf("Organization = %v, want [Stasis]", leaf.Subject.Organization)
	}
	if leaf.IsCA {
		t.Fatal("leaf certificate must not be a CA")
	}
	if !leaf.BasicConstraintsValid {
		t.Fatal("BasicConstraintsValid = false, want true")
	}
	if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		t.Fatal("certificate missing DigitalSignature key usage")
	}
	hasServerAuth := false
	for _, eku := range leaf.ExtKeyUsage {
		if eku == x509.ExtKeyUsageServerAuth {
			hasServerAuth = true
		}
	}
	if !hasServerAuth {
		t.Fatalf("ExtKeyUsage = %v, want ServerAuth", leaf.ExtKeyUsage)
	}
	hasLocalhost := false
	for _, name := range leaf.DNSNames {
		if name == "localhost" {
			hasLocalhost = true
		}
	}
	if !hasLocalhost {
		t.Fatalf("DNSNames = %v, want localhost", leaf.DNSNames)
	}

	now := time.Now()
	if leaf.NotBefore.After(now) {
		t.Fatalf("NotBefore %v is in the future", leaf.NotBefore)
	}
	if leaf.NotAfter.Before(now.AddDate(10, 0, -1)) {
		t.Fatalf("NotAfter %v is less than 10 years out", leaf.NotAfter)
	}
	if !leaf.NotBefore.Before(now) || leaf.NotBefore.Before(now.Add(-10*time.Minute)) {
		t.Fatalf("NotBefore %v should be roughly now-5m", leaf.NotBefore)
	}
	if leaf.SerialNumber.Sign() <= 0 {
		t.Fatalf("SerialNumber %v must be positive", leaf.SerialNumber)
	}

	// Verify the PEM key parses as an EC private key.
	block, _ := pem.Decode(keyPEM)
	if block == nil || block.Type != "EC PRIVATE KEY" {
		t.Fatalf("key PEM block = %v, want EC PRIVATE KEY", block)
	}
	if _, err := x509.ParseECPrivateKey(block.Bytes); err != nil {
		t.Fatalf("ParseECPrivateKey: %v", err)
	}

	second, err := LoadOrCreateTLS(dir)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if second.Fingerprint != mat.Fingerprint {
		t.Fatalf("second fingerprint = %s, want %s", second.Fingerprint, mat.Fingerprint)
	}
	if string(second.CertPEM) != string(mat.CertPEM) || string(second.KeyPEM) != string(mat.KeyPEM) {
		t.Fatal("second call returned different PEM material")
	}

	entries, err := os.ReadDir(tlsDir)
	if err != nil {
		t.Fatalf("read tls dir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("unexpected temp files left in tls dir: %v", entries)
	}
}

func TestLoadOrCreateTLSPartialMaterialErrors(t *testing.T) {
	for _, missing := range []string{"key.pem", "cert.pem"} {
		t.Run("missing "+missing, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := LoadOrCreateTLS(dir); err != nil {
				t.Fatalf("generate: %v", err)
			}
			other := "cert.pem"
			if missing == "cert.pem" {
				other = "key.pem"
			}
			path := filepath.Join(dir, "tls", missing)
			remainingPath := filepath.Join(dir, "tls", other)
			before, err := os.ReadFile(remainingPath)
			if err != nil {
				t.Fatalf("read %s: %v", other, err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatalf("remove %s: %v", missing, err)
			}
			if _, err := LoadOrCreateTLS(dir); err == nil {
				t.Fatal("expected error for incomplete TLS material")
			}
			// The remaining file must not be rotated or replaced.
			after, err := os.ReadFile(remainingPath)
			if err != nil {
				t.Fatalf("reread %s: %v", other, err)
			}
			if string(after) != string(before) {
				t.Fatalf("remaining %s was modified", other)
			}
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("%s should not have been recreated, stat err = %v", missing, statErr)
			}
		})
	}
}

func TestLoadOrCreateTLSRejectsBrokenPair(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadOrCreateTLS(dir); err != nil {
		t.Fatalf("generate: %v", err)
	}
	keyPath := filepath.Join(dir, "tls", "key.pem")
	if err := os.WriteFile(keyPath, []byte("garbage"), 0o600); err != nil {
		t.Fatalf("corrupt key: %v", err)
	}
	_, err := LoadOrCreateTLS(dir)
	if err == nil {
		t.Fatal("expected error for mismatched/invalid key material")
	}
	got, readErr := os.ReadFile(keyPath)
	if readErr != nil || string(got) != "garbage" {
		t.Fatalf("broken key file was overwritten: %q, err %v", got, readErr)
	}
}

func TestLoadOrCreateEmptyDataDirErrors(t *testing.T) {
	if _, _, err := LoadOrCreateToken(""); err == nil {
		t.Fatal("token: expected error for empty dataDir")
	}
	if _, err := LoadOrCreateTLS(""); err == nil {
		t.Fatal("tls: expected error for empty dataDir")
	}
}
