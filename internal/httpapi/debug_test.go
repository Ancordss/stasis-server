package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"stasis.local/server/internal/logring"
)

func TestDebugLogsRequiresAuthAndReturnsFilteredTail(t *testing.T) {
	buf := logring.New(8)
	buf.Append(logring.Entry{Time: time.Now(), Level: "INFO", Message: "first", Attrs: map[string]string{"session_id": "s1"}})
	buf.Append(logring.Entry{Time: time.Now(), Level: "DEBUG", Message: "detail", Attrs: map[string]string{"token": "[redacted]"}})
	buf.Append(logring.Entry{Time: time.Now(), Level: "ERROR", Message: "boom"})

	h, ok := New(Deps{
		Version: "test",
		Token:   "secret",
		Logs:    buf,
	}).(*handler)
	if !ok {
		t.Fatal("New did not return *handler")
	}

	unauth := httptest.NewRequest(http.MethodGet, "https://example.test/v1/debug/logs", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, unauth)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "https://example.test/v1/debug/logs?limit=10&level=info&after_seq=1", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var payload debugLogsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Entries) != 1 || payload.Entries[0].Message != "boom" {
		t.Fatalf("entries = %+v", payload.Entries)
	}
	if payload.LatestSeq != 3 {
		t.Fatalf("latest_seq = %d, want 3", payload.LatestSeq)
	}
}

func TestDebugLogsValidatesQuery(t *testing.T) {
	h := pairingTestHandler(t)
	h.deps.Logs = logring.New(4)
	req := httptest.NewRequest(http.MethodGet, "https://example.test/v1/debug/logs?level=noisy", nil)
	req.Header.Set("Authorization", "Bearer server-secret-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid level status = %d, want 400", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "https://example.test/v1/debug/logs?limit=0", nil)
	req.Header.Set("Authorization", "Bearer server-secret-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid limit status = %d, want 400", rec.Code)
	}
}

func TestLogRingHandlerRedactsSecrets(t *testing.T) {
	buf := logring.New(4)
	base := slog.NewTextHandler(testWriter{}, &slog.HandlerOptions{Level: slog.LevelDebug})
	logger := slog.New(logring.NewHandler(base, buf))
	logger.Info("hello", "token", "should-not-leak", "pairing_code", "also-secret", "session_id", "s1")
	entries, _, _ := buf.Snapshot(10, 0, slog.LevelDebug)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if entries[0].Attrs["token"] != "[redacted]" || entries[0].Attrs["pairing_code"] != "[redacted]" {
		t.Fatalf("attrs = %+v", entries[0].Attrs)
	}
	if entries[0].Attrs["session_id"] != "s1" {
		t.Fatalf("session_id = %q", entries[0].Attrs["session_id"])
	}
}

type testWriter struct{}

func (testWriter) Write(p []byte) (int, error) { return len(p), nil }
