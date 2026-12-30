package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func pairingTestHandler(t *testing.T) *handler {
	t.Helper()
	h, ok := New(Deps{
		Version:        "0.1.0",
		TLSFingerprint: "ABCDEF0123456789",
		UDPPort:        40000,
		Token:          "server-secret-token",
	}).(*handler)
	if !ok {
		t.Fatal("New did not return *handler")
	}
	return h
}

func issuePairingCode(t *testing.T, h *handler) pairingCodeResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "https://stasis.example.com/v1/pairing-codes", nil)
	req.Host = "stasis.example.com"
	req.Header.Set("Authorization", "Bearer server-secret-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue status = %d, want 201, body=%s", rec.Code, rec.Body.String())
	}
	var payload pairingCodeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode issue response: %v", err)
	}
	return payload
}

func exchangePairingCode(t *testing.T, h *handler, code string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(pairingExchangeRequest{Code: code})
	req := httptest.NewRequest(http.MethodPost, "https://stasis.example.com/v1/pairing-codes/exchange", bytes.NewReader(body))
	req.Host = "stasis.example.com"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPairingCodeIssueRequiresBearer(t *testing.T) {
	h := pairingTestHandler(t)
	req := httptest.NewRequest(http.MethodPost, "https://stasis.example.com/v1/pairing-codes", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestPairingCodeIssueAndSingleUseExchange(t *testing.T) {
	h := pairingTestHandler(t)
	issued := issuePairingCode(t, h)
	if len(issued.Code) < 16 {
		t.Fatalf("code too short: %q", issued.Code)
	}
	if issued.ExpiresAt.Before(time.Now().UTC()) {
		t.Fatalf("expires_at = %v, want future", issued.ExpiresAt)
	}
	uri, err := url.Parse(issued.PairingURI)
	if err != nil {
		t.Fatalf("parse pairing_uri: %v", err)
	}
	if uri.Scheme != "stasis" || uri.Host != "pair" {
		t.Fatalf("pairing_uri = %q", issued.PairingURI)
	}
	q := uri.Query()
	if q.Get("v") != "1" || q.Get("url") != "https://stasis.example.com" ||
		q.Get("code") != issued.Code || q.Get("pin") != "abcdef0123456789" {
		t.Fatalf("pairing_uri query = %v", q)
	}

	rec := exchangePairingCode(t, h, issued.Code)
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	var exchanged pairingExchangeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &exchanged); err != nil {
		t.Fatalf("decode exchange: %v", err)
	}
	if exchanged.Token != "server-secret-token" {
		t.Fatalf("token = %q", exchanged.Token)
	}

	replay := exchangePairingCode(t, h, issued.Code)
	if replay.Code != http.StatusUnauthorized {
		t.Fatalf("replay status = %d, want 401", replay.Code)
	}
	if !strings.Contains(replay.Body.String(), "invalid_pairing_code") {
		t.Fatalf("replay body = %s", replay.Body.String())
	}
}

func TestPairingCodeWrongOrExpiredRejected(t *testing.T) {
	h := pairingTestHandler(t)
	now := time.Date(2026, 12, 29, 19, 0, 0, 0, time.UTC)
	h.pairing.now = func() time.Time { return now }

	issued := issuePairingCode(t, h)
	if rec := exchangePairingCode(t, h, "not-the-code"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong code status = %d, want 401", rec.Code)
	}

	now = now.Add(defaultPairingCodeTTL + time.Second)
	if rec := exchangePairingCode(t, h, issued.Code); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired code status = %d, want 401", rec.Code)
	}
}

func TestPairingCodeIssueInvalidatesPrevious(t *testing.T) {
	h := pairingTestHandler(t)
	first := issuePairingCode(t, h)
	second := issuePairingCode(t, h)
	if first.Code == second.Code {
		t.Fatal("expected distinct pairing codes")
	}
	if rec := exchangePairingCode(t, h, first.Code); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old code status = %d, want 401", rec.Code)
	}
	if rec := exchangePairingCode(t, h, second.Code); rec.Code != http.StatusOK {
		t.Fatalf("new code status = %d, want 200", rec.Code)
	}
}

func TestPairingCodeExchangeRejectsInvalidJSON(t *testing.T) {
	h := pairingTestHandler(t)
	req := httptest.NewRequest(http.MethodPost, "https://stasis.example.com/v1/pairing-codes/exchange", strings.NewReader(`{"code":`))
	req.Host = "stasis.example.com"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
