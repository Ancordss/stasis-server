package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"stasis.local/server/internal/app"
	"stasis.local/server/internal/docker"
	"stasis.local/server/internal/instance"
	"stasis.local/server/internal/session"
	"stasis.local/server/internal/store"
)

func testDeps() Deps {
	return Deps{
		Version:           "0.1.0",
		TLSFingerprint:    "sha256:0123456789abcdef",
		UDPPort:           40000,
		DefaultInstanceID: "00000000-0000-0000-0000-000000000001",
		Limits: Limits{
			MaxConcurrentSessions:    2,
			SessionGraceSeconds:      45,
			InactivityTimeoutSeconds: 7,
			IdlePauseAfterSeconds:    300,
			IdleStopAfterSeconds:     3600,
			MaxUploadBytes:           4294967296,
		},
		Token: "secret-token-value",
	}
}

func serve(h http.Handler, method, target string, headers http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertJSONHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
}

func assertNoTokenLeak(t *testing.T, rec *httptest.ResponseRecorder, token string) {
	t.Helper()
	if token == "" {
		return
	}
	if strings.Contains(rec.Body.String(), token) {
		t.Fatalf("response body leaks token: %q", rec.Body.String())
	}
	for name, values := range rec.Header() {
		for _, value := range values {
			if strings.Contains(value, token) {
				t.Fatalf("response header %s leaks token: %q", name, value)
			}
		}
	}
}

func decodeJSON(t *testing.T, body string, target any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(body))
	if err := dec.Decode(target); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("body has trailing data: %q", body)
	}
}

func TestHealthzOK(t *testing.T) {
	h := New(testDeps())
	for _, token := range []string{"", testDeps().Token} {
		headers := http.Header{}
		if token != "" {
			headers.Set("Authorization", "Bearer "+token)
		}
		rec := serve(h, http.MethodGet, "/healthz", headers)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		assertJSONHeaders(t, rec)
		var body map[string]string
		decodeJSON(t, rec.Body.String(), &body)
		if len(body) != 1 || body["status"] != "ok" {
			t.Fatalf("body = %#v, want status ok only", body)
		}
	}
}

func TestHealthzMethodNotAllowed(t *testing.T) {
	h := New(testDeps())
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		rec := serve(h, method, "/healthz", http.Header{})
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /healthz status = %d, want 405", method, rec.Code)
		}
		assertJSONHeaders(t, rec)
		if got := rec.Header().Get("Allow"); got != http.MethodGet {
			t.Fatalf("%s /healthz Allow = %q, want GET", method, got)
		}
		var body errorResponse
		decodeJSON(t, rec.Body.String(), &body)
		if body.Code != "method_not_allowed" || body.Message != "method not allowed" {
			t.Fatalf("%s /healthz body = %#v", method, body)
		}
	}
}

func TestStatusAuthRejection(t *testing.T) {
	t.Run("configured token required", func(t *testing.T) {
		deps := testDeps()
		deps.Token = ""
		h := New(deps)
		for _, header := range []string{"", "Bearer ", "Bearer anything", "bearer anything"} {
			headers := http.Header{}
			if header != "" {
				headers.Set("Authorization", header)
			}
			rec := serve(h, http.MethodGet, "/v1/status", headers)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("Authorization %q: status = %d, want 401", header, rec.Code)
			}
			assertJSONHeaders(t, rec)
			if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Fatalf("WWW-Authenticate = %q, want Bearer", got)
			}
		}
	})

	token := testDeps().Token
	malformed := []struct {
		name    string
		headers http.Header
	}{
		{name: "missing header"},
		{name: "empty header", headers: http.Header{"Authorization": {""}}},
		{name: "wrong token", headers: http.Header{"Authorization": {"Bearer wrong-token"}}},
		{name: "token prefix", headers: http.Header{"Authorization": {"Bearer secret-token"}}},
		{name: "token suffix", headers: http.Header{"Authorization": {"Bearer secret-token-value-x"}}},
		{name: "lowercase wrong case token", headers: http.Header{"Authorization": {"Bearer SECRET-TOKEN-VALUE"}}},
		{name: "scheme only", headers: http.Header{"Authorization": {"Bearer"}}},
		{name: "empty token", headers: http.Header{"Authorization": {"Bearer "}}},
		{name: "no space", headers: http.Header{"Authorization": {"Bearersecret-token-value"}}},
		{name: "basic scheme", headers: http.Header{"Authorization": {"Basic secret-token-value"}}},
		{name: "token scheme", headers: http.Header{"Authorization": {"Token secret-token-value"}}},
		{name: "two spaces", headers: http.Header{"Authorization": {"Bearer  secret-token-value"}}},
		{name: "leading space", headers: http.Header{"Authorization": {" Bearer secret-token-value"}}},
		{name: "trailing space", headers: http.Header{"Authorization": {"Bearer secret-token-value "}}},
		{name: "extra value", headers: http.Header{"Authorization": {"Bearer secret-token-value extra"}}},
		{name: "tab separator", headers: http.Header{"Authorization": {"Bearer\tsecret-token-value"}}},
		{name: "tab inside", headers: http.Header{"Authorization": {"Bearer secret\ttoken-value"}}},
		{name: "duplicate headers", headers: http.Header{"Authorization": {"Bearer " + token, "Bearer " + token}}},
		{name: "duplicate headers one invalid", headers: http.Header{"Authorization": {"Bearer wrong", "Bearer " + token}}},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			h := New(testDeps())
			rec := serve(h, http.MethodGet, "/v1/status", tc.headers)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			assertJSONHeaders(t, rec)
			if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Fatalf("WWW-Authenticate = %q, want Bearer", got)
			}
			var body errorResponse
			decodeJSON(t, rec.Body.String(), &body)
			if body.Code != "unauthorized" || body.Message != "missing or invalid bearer token" {
				t.Fatalf("body = %#v", body)
			}
			assertNoTokenLeak(t, rec, token)
		})
	}
}

func TestStatusOK(t *testing.T) {
	deps := testDeps()
	h := New(deps)
	for _, header := range []string{
		"Bearer " + deps.Token,
		"bearer " + deps.Token,
		"BEARER " + deps.Token,
		"BeArEr " + deps.Token,
	} {
		t.Run(header[:6], func(t *testing.T) {
			rec := serve(h, http.MethodGet, "/v1/status", http.Header{"Authorization": {header}})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			assertJSONHeaders(t, rec)
			assertNoTokenLeak(t, rec, deps.Token)

			var raw map[string]json.RawMessage
			decodeJSON(t, rec.Body.String(), &raw)
			if len(raw) != 5 {
				t.Fatalf("status response keys = %v, want 5", keysOf(raw))
			}
			for _, key := range []string{"version", "tls_fingerprint", "udp_port", "default_instance_id", "limits"} {
				if _, ok := raw[key]; !ok {
					t.Fatalf("missing key %q", key)
				}
			}
			var version, fingerprint, instanceID string
			var udpPort int
			var limits Limits
			if err := json.Unmarshal(raw["version"], &version); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw["tls_fingerprint"], &fingerprint); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw["udp_port"], &udpPort); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw["default_instance_id"], &instanceID); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw["limits"], &limits); err != nil {
				t.Fatal(err)
			}
			if version != deps.Version || fingerprint != deps.TLSFingerprint || udpPort != deps.UDPPort || instanceID != deps.DefaultInstanceID {
				t.Fatalf("status fields = %q %q %d %q, want %+v", version, fingerprint, udpPort, instanceID, deps)
			}
			if limits != deps.Limits {
				t.Fatalf("limits = %+v, want %+v", limits, deps.Limits)
			}
			var rawLimits map[string]json.RawMessage
			if err := json.Unmarshal(raw["limits"], &rawLimits); err != nil {
				t.Fatal(err)
			}
			wantLimitKeys := map[string]bool{
				"max_concurrent_sessions":    true,
				"session_grace_seconds":      true,
				"inactivity_timeout_seconds": true,
				"idle_pause_after_seconds":   true,
				"idle_stop_after_seconds":    true,
				"max_upload_bytes":           true,
			}
			if len(rawLimits) != len(wantLimitKeys) {
				t.Fatalf("limits keys = %v, want %v", keysOf(rawLimits), wantLimitKeys)
			}
			for key := range wantLimitKeys {
				if _, ok := rawLimits[key]; !ok {
					t.Fatalf("missing limits key %q", key)
				}
			}
		})
	}
}

func TestStatusOmitsEmptyTLSFingerprintAndZeroLimits(t *testing.T) {
	deps := Deps{Token: "t"}
	h := New(deps)
	rec := serve(h, http.MethodGet, "/v1/status", http.Header{"Authorization": {"Bearer t"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	assertJSONHeaders(t, rec)

	var raw map[string]json.RawMessage
	decodeJSON(t, rec.Body.String(), &raw)
	if _, ok := raw["tls_fingerprint"]; ok {
		t.Fatalf("tls_fingerprint present despite empty value: %s", rec.Body.String())
	}
	if len(raw) != 4 {
		t.Fatalf("keys = %v, want 4 without tls_fingerprint", keysOf(raw))
	}
	for _, key := range []string{"version", "udp_port", "default_instance_id", "limits"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("missing key %q", key)
		}
	}
	var rawLimits map[string]json.RawMessage
	if err := json.Unmarshal(raw["limits"], &rawLimits); err != nil {
		t.Fatal(err)
	}
	if len(rawLimits) != 6 {
		t.Fatalf("limits keys = %v, want all 6 with zero values", keysOf(rawLimits))
	}
	for _, key := range []string{"max_concurrent_sessions", "session_grace_seconds", "inactivity_timeout_seconds", "idle_pause_after_seconds", "idle_stop_after_seconds", "max_upload_bytes"} {
		if got := strings.TrimSpace(string(rawLimits[key])); got != "0" {
			t.Fatalf("limits.%s = %q, want 0", key, got)
		}
	}
}

func TestStatusMethodNotAllowed(t *testing.T) {
	deps := testDeps()
	h := New(deps)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		for _, headers := range []http.Header{
			{},
			{"Authorization": {"Bearer " + deps.Token}},
		} {
			rec := serve(h, method, "/v1/status", headers)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s /v1/status status = %d, want 405", method, rec.Code)
			}
			assertJSONHeaders(t, rec)
			if got := rec.Header().Get("Allow"); got != http.MethodGet {
				t.Fatalf("%s /v1/status Allow = %q, want GET", method, got)
			}
			var body errorResponse
			decodeJSON(t, rec.Body.String(), &body)
			if body.Code != "method_not_allowed" || body.Message != "method not allowed" {
				t.Fatalf("%s /v1/status body = %#v", method, body)
			}
			assertNoTokenLeak(t, rec, deps.Token)
		}
	}
}

func TestUnknownPathNotFound(t *testing.T) {
	deps := testDeps()
	h := New(deps)
	paths := []string{"/", "/v1", "/v1/unknown", "/healthz/", "/v1/status/", "/v1/status/extra", "/v1/sessions"}
	for _, path := range paths {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, headers := range []http.Header{
				{},
				{"Authorization": {"Bearer " + deps.Token}},
			} {
				rec := serve(h, method, path, headers)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("%s %s status = %d, want 404", method, path, rec.Code)
				}
				assertJSONHeaders(t, rec)
				if got := rec.Header().Get("Allow"); got != "" {
					t.Fatalf("%s %s Allow = %q, want none", method, path, got)
				}
				var body errorResponse
				decodeJSON(t, rec.Body.String(), &body)
				if body.Code != "not_found" || body.Message != "not found" {
					t.Fatalf("%s %s body = %#v", method, path, body)
				}
				assertNoTokenLeak(t, rec, deps.Token)
			}
		}
	}
}

func TestOverHTTPServer(t *testing.T) {
	deps := testDeps()
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	client := srv.Client()
	resp, err := client.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" || strings.TrimSpace(string(body)) != `{"status":"ok"}` {
		t.Fatalf("healthz response = %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "bearer "+deps.Token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/status: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), deps.Token) {
		t.Fatalf("response leaks token: %s", body)
	}

	req, err = http.NewRequest(http.MethodGet, srv.URL+"/v1/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("unauthenticated GET /v1/status: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unauthenticated response = %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	if strings.Contains(string(body), deps.Token) {
		t.Fatalf("error response leaks token: %s", body)
	}
}

var (
	fakeInstanceCreatedAt = time.Date(2026, 1, 2, 3, 4, 5, 678900000, time.UTC)
	testInstanceCreatedAt = time.Date(2026, 2, 3, 4, 5, 6, 789000000, time.FixedZone("GT", -6*3600))
)

type serviceCall struct {
	method string
	id     string
	name   string
	ctx    context.Context
}

type fakeInstanceService struct {
	mu        sync.Mutex
	instances map[string]store.Instance
	order     []string
	calls     []serviceCall
	errs      map[string]error
	nextID    int
	createdAt time.Time
}

func newFakeInstanceService(instances ...store.Instance) *fakeInstanceService {
	f := &fakeInstanceService{
		instances: make(map[string]store.Instance, len(instances)),
		errs:      make(map[string]error),
		createdAt: fakeInstanceCreatedAt,
	}
	for _, inst := range instances {
		f.instances[inst.ID] = inst
		f.order = append(f.order, inst.ID)
	}
	return f
}

func (f *fakeInstanceService) fail(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[op] = err
}

func (f *fakeInstanceService) recordedCalls() []serviceCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := make([]serviceCall, len(f.calls))
	copy(calls, f.calls)
	return calls
}

func (f *fakeInstanceService) recordLocked(call serviceCall) error {
	f.calls = append(f.calls, call)
	return f.errs[call.method]
}

func (f *fakeInstanceService) ListInstances(ctx context.Context) ([]store.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked(serviceCall{method: "list", ctx: ctx}); err != nil {
		return nil, err
	}
	if len(f.order) == 0 {
		return nil, nil
	}
	out := make([]store.Instance, 0, len(f.order))
	for _, id := range f.order {
		if inst, ok := f.instances[id]; ok {
			out = append(out, inst)
		}
	}
	return out, nil
}

func (f *fakeInstanceService) GetInstance(ctx context.Context, id string) (store.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked(serviceCall{method: "get", id: id, ctx: ctx}); err != nil {
		return store.Instance{}, err
	}
	inst, ok := f.instances[id]
	if !ok {
		return store.Instance{}, store.ErrNotFound
	}
	return inst, nil
}

func (f *fakeInstanceService) CreateInstance(ctx context.Context, name string) (store.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked(serviceCall{method: "create", name: name, ctx: ctx}); err != nil {
		return store.Instance{}, err
	}
	f.nextID++
	inst := store.Instance{
		ID:        fmt.Sprintf("created-%d", f.nextID),
		Name:      name,
		State:     store.InstanceStateStopped,
		IsDefault: false,
		CreatedAt: f.createdAt,
		UpdatedAt: f.createdAt,
	}
	f.instances[inst.ID] = inst
	f.order = append(f.order, inst.ID)
	return inst, nil
}

func (f *fakeInstanceService) DeleteInstance(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked(serviceCall{method: "delete", id: id, ctx: ctx}); err != nil {
		return err
	}
	if _, ok := f.instances[id]; !ok {
		return store.ErrNotFound
	}
	delete(f.instances, id)
	for i, existing := range f.order {
		if existing == id {
			f.order = append(f.order[:i], f.order[i+1:]...)
			break
		}
	}
	return nil
}

func (f *fakeInstanceService) transition(ctx context.Context, op, id, state string) (store.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked(serviceCall{method: op, id: id, ctx: ctx}); err != nil {
		return store.Instance{}, err
	}
	inst, ok := f.instances[id]
	if !ok {
		return store.Instance{}, store.ErrNotFound
	}
	inst.State = state
	inst.UpdatedAt = f.createdAt
	f.instances[id] = inst
	return inst, nil
}

func (f *fakeInstanceService) PauseInstance(ctx context.Context, id string) (store.Instance, error) {
	return f.transition(ctx, "pause", id, store.InstanceStatePaused)
}

func (f *fakeInstanceService) ResumeInstance(ctx context.Context, id string) (store.Instance, error) {
	return f.transition(ctx, "resume", id, store.InstanceStateRunning)
}

func (f *fakeInstanceService) StopInstance(ctx context.Context, id string) (store.Instance, error) {
	return f.transition(ctx, "stop", id, store.InstanceStateStopped)
}

func instanceTestDeps(fake *fakeInstanceService) Deps {
	deps := testDeps()
	deps.Instances = fake
	return deps
}

func bearerHeaders(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

func serveBody(h http.Handler, method, target, body string, headers http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertErrorJSON(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) errorResponse {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, wantStatus, rec.Body.String())
	}
	assertJSONHeaders(t, rec)
	var body errorResponse
	decodeJSON(t, rec.Body.String(), &body)
	if body.Code != wantCode {
		t.Fatalf("error code = %q, want %q; body = %s", body.Code, wantCode, rec.Body.String())
	}
	if body.Message == "" {
		t.Fatalf("error message is empty for code %q", body.Code)
	}
	return body
}

func assertInstanceBody(t *testing.T, data []byte, want store.Instance) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode instance %q: %v", data, err)
	}
	wantKeys := map[string]bool{
		"id":         true,
		"name":       true,
		"state":      true,
		"is_default": true,
		"created_at": true,
	}
	if len(raw) != len(wantKeys) {
		t.Fatalf("instance keys = %v, want exactly id, name, state, is_default, created_at", keysOf(raw))
	}
	for key := range wantKeys {
		if _, ok := raw[key]; !ok {
			t.Fatalf("instance missing key %q: %s", key, data)
		}
	}
	var got struct {
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		State     string    `json:"state"`
		IsDefault bool      `json:"is_default"`
		CreatedAt time.Time `json:"created_at"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode instance fields %q: %v", data, err)
	}
	if got.ID != want.ID || got.Name != want.Name || got.State != want.State || got.IsDefault != want.IsDefault {
		t.Fatalf("instance = %+v, want %+v", got, want)
	}
	var createdAt string
	if err := json.Unmarshal(raw["created_at"], &createdAt); err != nil {
		t.Fatalf("created_at is not a JSON string: %s", raw["created_at"])
	}
	wantCreatedAt := want.CreatedAt.UTC().Format(time.RFC3339Nano)
	if createdAt != wantCreatedAt {
		t.Fatalf("created_at = %q, want %q (UTC RFC3339Nano)", createdAt, wantCreatedAt)
	}
	if !got.CreatedAt.Equal(want.CreatedAt) {
		t.Fatalf("created_at parsed = %v, want %v", got.CreatedAt, want.CreatedAt)
	}
}

func assertInstanceResponse(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, want store.Instance) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, wantStatus, rec.Body.String())
	}
	assertJSONHeaders(t, rec)
	assertInstanceBody(t, rec.Body.Bytes(), want)
}

func TestListInstances(t *testing.T) {
	t.Run("empty list encodes empty array", func(t *testing.T) {
		fake := newFakeInstanceService()
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances", bearerHeaders(deps.Token))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		assertJSONHeaders(t, rec)
		var raw map[string]json.RawMessage
		decodeJSON(t, rec.Body.String(), &raw)
		if len(raw) != 1 {
			t.Fatalf("keys = %v, want only instances", keysOf(raw))
		}
		instances, ok := raw["instances"]
		if !ok {
			t.Fatalf("missing instances key: %s", rec.Body.String())
		}
		if strings.TrimSpace(string(instances)) != "[]" {
			t.Fatalf("instances = %s, want empty JSON array", instances)
		}
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "list" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one list call with context", calls)
		}
	})

	t.Run("non-empty list serializes instances", func(t *testing.T) {
		first := store.Instance{
			ID:          "id-1",
			Name:        "Default",
			State:       store.InstanceStateRunning,
			IsDefault:   true,
			ContainerID: "ctr-secret-value",
			CreatedAt:   testInstanceCreatedAt,
			UpdatedAt:   testInstanceCreatedAt.Add(time.Minute),
		}
		second := store.Instance{
			ID:        "id-2",
			Name:      "Work",
			State:     store.InstanceStatePaused,
			IsDefault: false,
			CreatedAt: testInstanceCreatedAt.Add(time.Hour).UTC(),
		}
		fake := newFakeInstanceService(first, second)
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances", bearerHeaders(deps.Token))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		assertJSONHeaders(t, rec)
		if strings.Contains(rec.Body.String(), first.ContainerID) {
			t.Fatalf("list response leaks container id: %s", rec.Body.String())
		}
		var raw struct {
			Instances []json.RawMessage `json:"instances"`
		}
		decodeJSON(t, rec.Body.String(), &raw)
		if len(raw.Instances) != 2 {
			t.Fatalf("instances length = %d, want 2; body = %s", len(raw.Instances), rec.Body.String())
		}
		assertInstanceBody(t, raw.Instances[0], first)
		assertInstanceBody(t, raw.Instances[1], second)
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "list" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one list call with context", calls)
		}
	})

	t.Run("service error maps not found", func(t *testing.T) {
		fake := newFakeInstanceService()
		fake.fail("list", fmt.Errorf("list failed: %w", store.ErrNotFound))
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
	})
}

func TestCreateInstance(t *testing.T) {
	t.Run("with trimmed name", func(t *testing.T) {
		fake := newFakeInstanceService()
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serveBody(h, http.MethodPost, "/v1/instances", `{"name":"  Pixel  "}`, bearerHeaders(deps.Token))
		want := store.Instance{
			ID:        "created-1",
			Name:      "Pixel",
			State:     store.InstanceStateStopped,
			IsDefault: false,
			CreatedAt: fake.createdAt,
		}
		assertInstanceResponse(t, rec, http.StatusCreated, want)
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "create" || calls[0].name != "Pixel" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one create call with name Pixel and context", calls)
		}
	})

	t.Run("default name", func(t *testing.T) {
		cases := []struct {
			name    string
			body    string
			nilBody bool
		}{
			{name: "omitted body", nilBody: true},
			{name: "empty body", body: ""},
			{name: "empty object", body: "{}"},
			{name: "whitespace body", body: " \n\t "},
			{name: "empty name", body: `{"name":""}`},
			{name: "whitespace name", body: `{"name":"   "}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fake := newFakeInstanceService()
				deps := instanceTestDeps(fake)
				h := New(deps)
				var rec *httptest.ResponseRecorder
				if tc.nilBody {
					rec = serve(h, http.MethodPost, "/v1/instances", bearerHeaders(deps.Token))
				} else {
					rec = serveBody(h, http.MethodPost, "/v1/instances", tc.body, bearerHeaders(deps.Token))
				}
				want := store.Instance{
					ID:        "created-1",
					Name:      "Instance",
					State:     store.InstanceStateStopped,
					IsDefault: false,
					CreatedAt: fake.createdAt,
				}
				assertInstanceResponse(t, rec, http.StatusCreated, want)
				calls := fake.recordedCalls()
				if len(calls) != 1 || calls[0].method != "create" || calls[0].name != "Instance" || calls[0].ctx == nil {
					t.Fatalf("calls = %#v, want one create call with default name and context", calls)
				}
			})
		}
	})

	t.Run("passes cancelled request context", func(t *testing.T) {
		fake := newFakeInstanceService()
		deps := instanceTestDeps(fake)
		h := New(deps)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodPost, "/v1/instances", strings.NewReader(`{"name":"ctx"}`)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+deps.Token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body = %s", rec.Code, rec.Body.String())
		}
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].ctx == nil || !errors.Is(calls[0].ctx.Err(), context.Canceled) {
			t.Fatalf("calls = %#v, want service to receive cancelled request context", calls)
		}
	})
}

func TestCreateInstanceRejectsInvalidJSON(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "truncated", body: `{"name":"x"`},
		{name: "not json", body: "not-json"},
		{name: "wrong type", body: `{"name":42}`},
		{name: "array", body: `[]`},
		{name: "unknown field", body: `{"name":"x","unknown":true}`},
		{name: "trailing object", body: `{"name":"x"}{"name":"y"}`},
		{name: "trailing garbage", body: `{"name":"x"} trailing`},
		{name: "oversized body", body: `{"name":"` + strings.Repeat("a", maxRequestBodyBytes) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeInstanceService()
			deps := instanceTestDeps(fake)
			h := New(deps)
			rec := serveBody(h, http.MethodPost, "/v1/instances", tc.body, bearerHeaders(deps.Token))
			assertErrorJSON(t, rec, http.StatusBadRequest, "invalid_json")
			if calls := fake.recordedCalls(); len(calls) != 0 {
				t.Fatalf("calls = %#v, want no service calls", calls)
			}
		})
	}
}

func TestGetInstance(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		inst := store.Instance{
			ID:        "id-1",
			Name:      "Default",
			State:     store.InstanceStateRunning,
			IsDefault: true,
			CreatedAt: testInstanceCreatedAt,
		}
		fake := newFakeInstanceService(inst)
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1", bearerHeaders(deps.Token))
		assertInstanceResponse(t, rec, http.StatusOK, inst)
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "get" || calls[0].id != "id-1" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one get call with id and context", calls)
		}
	})

	t.Run("store not found", func(t *testing.T) {
		fake := newFakeInstanceService()
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/missing", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "get" || calls[0].id != "missing" {
			t.Fatalf("calls = %#v, want one get call for missing", calls)
		}
	})

	t.Run("docker not found", func(t *testing.T) {
		inst := store.Instance{ID: "id-1", Name: "Default", State: store.InstanceStateRunning, CreatedAt: testInstanceCreatedAt}
		fake := newFakeInstanceService(inst)
		fake.fail("get", fmt.Errorf("lookup container: %w", docker.ErrNotFound))
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
	})
}

func TestDeleteInstance(t *testing.T) {
	t.Run("deleted", func(t *testing.T) {
		inst := store.Instance{ID: "id-1", Name: "Work", State: store.InstanceStateStopped, CreatedAt: testInstanceCreatedAt}
		fake := newFakeInstanceService(inst)
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodDelete, "/v1/instances/id-1", bearerHeaders(deps.Token))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body = %s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("204 body = %q, want empty", rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got == "application/json" {
			t.Fatalf("204 Content-Type = %q, want no JSON content type", got)
		}
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "delete" || calls[0].id != "id-1" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one delete call with id and context", calls)
		}
	})

	t.Run("default instance conflict", func(t *testing.T) {
		inst := store.Instance{ID: "id-1", Name: "Default", State: store.InstanceStateStopped, IsDefault: true, CreatedAt: testInstanceCreatedAt}
		fake := newFakeInstanceService(inst)
		fake.fail("delete", fmt.Errorf("delete instance: %w", store.ErrDefaultInstance))
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodDelete, "/v1/instances/id-1", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusConflict, "default_instance")
		if calls := fake.recordedCalls(); len(calls) != 1 {
			t.Fatalf("calls = %#v, want one delete call", calls)
		}
	})

	t.Run("missing", func(t *testing.T) {
		fake := newFakeInstanceService()
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodDelete, "/v1/instances/missing", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "delete" || calls[0].id != "missing" {
			t.Fatalf("calls = %#v, want one delete call for missing", calls)
		}
	})

	t.Run("docker not found", func(t *testing.T) {
		inst := store.Instance{ID: "id-1", Name: "Work", State: store.InstanceStateStopped, CreatedAt: testInstanceCreatedAt}
		fake := newFakeInstanceService(inst)
		fake.fail("delete", fmt.Errorf("remove container: %w", docker.ErrNotFound))
		deps := instanceTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodDelete, "/v1/instances/id-1", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
	})
}

func TestInstanceActions(t *testing.T) {
	actions := []struct {
		action    string
		op        string
		wantState string
	}{
		{action: "pause", op: "pause", wantState: store.InstanceStatePaused},
		{action: "resume", op: "resume", wantState: store.InstanceStateRunning},
		{action: "stop", op: "stop", wantState: store.InstanceStateStopped},
	}
	for _, tc := range actions {
		t.Run(tc.action+" success", func(t *testing.T) {
			inst := store.Instance{
				ID:        "id-1",
				Name:      "Default",
				State:     store.InstanceStateRunning,
				IsDefault: true,
				CreatedAt: testInstanceCreatedAt,
			}
			fake := newFakeInstanceService(inst)
			deps := instanceTestDeps(fake)
			h := New(deps)
			rec := serve(h, http.MethodPost, "/v1/instances/id-1/"+tc.action, bearerHeaders(deps.Token))
			want := inst
			want.State = tc.wantState
			assertInstanceResponse(t, rec, http.StatusOK, want)
			calls := fake.recordedCalls()
			if len(calls) != 1 || calls[0].method != tc.op || calls[0].id != "id-1" || calls[0].ctx == nil {
				t.Fatalf("calls = %#v, want one %s call with id and context", calls, tc.op)
			}
		})

		t.Run(tc.action+" missing id", func(t *testing.T) {
			fake := newFakeInstanceService()
			deps := instanceTestDeps(fake)
			h := New(deps)
			rec := serve(h, http.MethodPost, "/v1/instances/missing/"+tc.action, bearerHeaders(deps.Token))
			assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
			calls := fake.recordedCalls()
			if len(calls) != 1 || calls[0].method != tc.op || calls[0].id != "missing" {
				t.Fatalf("calls = %#v, want one %s call for missing", calls, tc.op)
			}
		})

		t.Run(tc.action+" invalid state", func(t *testing.T) {
			inst := store.Instance{ID: "id-1", Name: "Work", State: store.InstanceStateStopped, CreatedAt: testInstanceCreatedAt}
			fake := newFakeInstanceService(inst)
			fake.fail(tc.op, fmt.Errorf("transition failed: %w", instance.ErrInvalidState))
			deps := instanceTestDeps(fake)
			h := New(deps)
			rec := serve(h, http.MethodPost, "/v1/instances/id-1/"+tc.action, bearerHeaders(deps.Token))
			assertErrorJSON(t, rec, http.StatusConflict, "invalid_state")
			if calls := fake.recordedCalls(); len(calls) != 1 || calls[0].method != tc.op {
				t.Fatalf("calls = %#v, want one %s call", calls, tc.op)
			}
		})
	}
}

func TestInstanceInternalErrors(t *testing.T) {
	const secret = "secret-backend-detail-do-not-leak"
	inst := store.Instance{
		ID:        "id-1",
		Name:      "Default",
		State:     store.InstanceStateRunning,
		IsDefault: true,
		CreatedAt: testInstanceCreatedAt,
	}
	routes := []struct {
		name   string
		op     string
		method string
		path   string
		body   string
	}{
		{name: "list", op: "list", method: http.MethodGet, path: "/v1/instances"},
		{name: "create", op: "create", method: http.MethodPost, path: "/v1/instances", body: `{"name":"x"}`},
		{name: "get", op: "get", method: http.MethodGet, path: "/v1/instances/id-1"},
		{name: "delete", op: "delete", method: http.MethodDelete, path: "/v1/instances/id-1"},
		{name: "pause", op: "pause", method: http.MethodPost, path: "/v1/instances/id-1/pause"},
		{name: "resume", op: "resume", method: http.MethodPost, path: "/v1/instances/id-1/resume"},
		{name: "stop", op: "stop", method: http.MethodPost, path: "/v1/instances/id-1/stop"},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			fake := newFakeInstanceService(inst)
			fake.fail(route.op, errors.New(secret))
			deps := instanceTestDeps(fake)
			h := New(deps)
			rec := serveBody(h, route.method, route.path, route.body, bearerHeaders(deps.Token))
			body := assertErrorJSON(t, rec, http.StatusInternalServerError, "internal_error")
			if body.Message != "internal server error" {
				t.Fatalf("message = %q, want generic internal server error", body.Message)
			}
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("response leaks underlying error: %s", rec.Body.String())
			}
			if calls := fake.recordedCalls(); len(calls) != 1 || calls[0].method != route.op {
				t.Fatalf("calls = %#v, want one %s call", calls, route.op)
			}
		})
	}
}

func TestInstanceServiceUnavailable(t *testing.T) {
	deps := testDeps()
	h := New(deps)
	routes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "list", method: http.MethodGet, path: "/v1/instances"},
		{name: "create", method: http.MethodPost, path: "/v1/instances", body: `{}`},
		{name: "get", method: http.MethodGet, path: "/v1/instances/id-1"},
		{name: "delete", method: http.MethodDelete, path: "/v1/instances/id-1"},
		{name: "pause", method: http.MethodPost, path: "/v1/instances/id-1/pause"},
		{name: "resume", method: http.MethodPost, path: "/v1/instances/id-1/resume"},
		{name: "stop", method: http.MethodPost, path: "/v1/instances/id-1/stop"},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			rec := serveBody(h, route.method, route.path, route.body, bearerHeaders(deps.Token))
			assertErrorJSON(t, rec, http.StatusServiceUnavailable, "service_unavailable")
		})
	}

	t.Run("auth checked before availability", func(t *testing.T) {
		rec := serve(h, http.MethodGet, "/v1/instances", http.Header{})
		assertErrorJSON(t, rec, http.StatusUnauthorized, "unauthorized")
	})
}

func TestInstanceRoutesRequireAuth(t *testing.T) {
	routes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "list", method: http.MethodGet, path: "/v1/instances"},
		{name: "create", method: http.MethodPost, path: "/v1/instances", body: `{"name":"x"}`},
		{name: "get", method: http.MethodGet, path: "/v1/instances/id-1"},
		{name: "delete", method: http.MethodDelete, path: "/v1/instances/id-1"},
		{name: "pause", method: http.MethodPost, path: "/v1/instances/id-1/pause"},
		{name: "resume", method: http.MethodPost, path: "/v1/instances/id-1/resume"},
		{name: "stop", method: http.MethodPost, path: "/v1/instances/id-1/stop"},
	}
	inst := store.Instance{ID: "id-1", Name: "Default", State: store.InstanceStateRunning, IsDefault: true, CreatedAt: testInstanceCreatedAt}
	fake := newFakeInstanceService(inst)
	deps := instanceTestDeps(fake)
	h := New(deps)
	malformed := []struct {
		name    string
		headers http.Header
	}{
		{name: "missing header"},
		{name: "wrong token", headers: http.Header{"Authorization": {"Bearer wrong-token"}}},
		{name: "wrong scheme", headers: http.Header{"Authorization": {"Basic " + deps.Token}}},
		{name: "empty bearer", headers: http.Header{"Authorization": {"Bearer "}}},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			for _, tc := range malformed {
				rec := serveBody(h, route.method, route.path, route.body, tc.headers)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("%s: status = %d, want 401; body = %s", tc.name, rec.Code, rec.Body.String())
				}
				assertJSONHeaders(t, rec)
				if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
					t.Fatalf("%s: WWW-Authenticate = %q, want Bearer", tc.name, got)
				}
				var body errorResponse
				decodeJSON(t, rec.Body.String(), &body)
				if body.Code != "unauthorized" || body.Message != "missing or invalid bearer token" {
					t.Fatalf("%s: body = %#v", tc.name, body)
				}
				assertNoTokenLeak(t, rec, deps.Token)
			}
			if calls := fake.recordedCalls(); len(calls) != 0 {
				t.Fatalf("unauthorized calls = %#v, want none", calls)
			}
		})
	}

	t.Run("unconfigured token rejects all routes", func(t *testing.T) {
		deps := instanceTestDeps(fake)
		deps.Token = ""
		h := New(deps)
		for _, route := range routes {
			rec := serveBody(h, route.method, route.path, route.body, http.Header{"Authorization": {"Bearer anything"}})
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s: status = %d, want 401; body = %s", route.method, route.path, rec.Code, rec.Body.String())
			}
			assertJSONHeaders(t, rec)
		}
		if calls := fake.recordedCalls(); len(calls) != 0 {
			t.Fatalf("unauthorized calls = %#v, want none", calls)
		}
	})
}

func TestInstanceMethodNotAllowed(t *testing.T) {
	inst := store.Instance{ID: "id-1", Name: "Default", State: store.InstanceStateRunning, IsDefault: true, CreatedAt: testInstanceCreatedAt}
	fake := newFakeInstanceService(inst)
	deps := instanceTestDeps(fake)
	h := New(deps)
	routes := []struct {
		name    string
		path    string
		allow   string
		methods []string
	}{
		{name: "collection", path: "/v1/instances", allow: "GET, POST", methods: []string{http.MethodPut, http.MethodPatch, http.MethodDelete}},
		{name: "item", path: "/v1/instances/id-1", allow: "GET, DELETE", methods: []string{http.MethodPost, http.MethodPut, http.MethodPatch}},
		{name: "pause", path: "/v1/instances/id-1/pause", allow: http.MethodPost, methods: []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch}},
		{name: "resume", path: "/v1/instances/id-1/resume", allow: http.MethodPost, methods: []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch}},
		{name: "stop", path: "/v1/instances/id-1/stop", allow: http.MethodPost, methods: []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch}},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			for _, method := range route.methods {
				for _, headers := range []http.Header{{}, bearerHeaders(deps.Token)} {
					rec := serveBody(h, method, route.path, "", headers)
					if rec.Code != http.StatusMethodNotAllowed {
						t.Fatalf("%s %s: status = %d, want 405; body = %s", method, route.path, rec.Code, rec.Body.String())
					}
					assertJSONHeaders(t, rec)
					if got := rec.Header().Get("Allow"); got != route.allow {
						t.Fatalf("%s %s: Allow = %q, want %q", method, route.path, got, route.allow)
					}
					var body errorResponse
					decodeJSON(t, rec.Body.String(), &body)
					if body.Code != "method_not_allowed" || body.Message != "method not allowed" {
						t.Fatalf("%s %s: body = %#v", method, route.path, body)
					}
					assertNoTokenLeak(t, rec, deps.Token)
				}
			}
		})
	}
	if calls := fake.recordedCalls(); len(calls) != 0 {
		t.Fatalf("method-not-allowed calls = %#v, want none", calls)
	}
}

func TestUnknownInstancePathsNotFound(t *testing.T) {
	inst := store.Instance{ID: "id-1", Name: "Default", State: store.InstanceStateRunning, IsDefault: true, CreatedAt: testInstanceCreatedAt}
	fake := newFakeInstanceService(inst)
	deps := instanceTestDeps(fake)
	h := New(deps)
	paths := []string{
		"/v1/instances/",
		"/v1/instances//pause",
		"/v1/instances//apps",
		"/v1/instances/id-1/",
		"/v1/instances/id-1/unknown",
		"/v1/instances/id-1/apps/",
		"/v1/instances/id-1/apps//icon",
		"/v1/instances/id-1/apps/com.example/unknown",
		"/v1/instances/id-1/apps/com.example/icon/",
		"/v1/instances/id-1/apps/com.example/icon/extra",
		"/v1/instances/id-1/apps/com.example%2Fsessions",
		"/v1/instances/id-1/app-installs",
		"/v1/instances/id-1/app-installs/",
		"/v1/instances/id-1/app-installs/install-1/extra",
		"/v1/instances/id-1/pause/",
		"/v1/instances/id-1/pause/extra",
		"/v1/instances/id-1/unknown/extra",
		"/v1/instancesX",
	}
	for _, path := range paths {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			for _, headers := range []http.Header{{}, bearerHeaders(deps.Token)} {
				rec := serveBody(h, method, path, "", headers)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("%s %s: status = %d, want 404; body = %s", method, path, rec.Code, rec.Body.String())
				}
				assertJSONHeaders(t, rec)
				if got := rec.Header().Get("Allow"); got != "" {
					t.Fatalf("%s %s: Allow = %q, want none", method, path, got)
				}
				var body errorResponse
				decodeJSON(t, rec.Body.String(), &body)
				if body.Code != "not_found" || body.Message != "not found" {
					t.Fatalf("%s %s: body = %#v", method, path, body)
				}
				assertNoTokenLeak(t, rec, deps.Token)
			}
		}
	}
	if calls := fake.recordedCalls(); len(calls) != 0 {
		t.Fatalf("unknown-path calls = %#v, want none", calls)
	}
}

var (
	fakeAppInstalledAt      = time.Date(2026, 3, 4, 5, 6, 7, 891234000, time.FixedZone("GT", -6*3600))
	fakeAppInstallCreatedAt = time.Date(2026, 3, 5, 6, 7, 8, 912345000, time.FixedZone("GT", -6*3600))
	fakeAppInstallUpdatedAt = fakeAppInstallCreatedAt.Add(2 * time.Minute)
)

type appServiceCall struct {
	method      string
	instanceID  string
	installID   string
	packageName string
	uploadDir   string
	files       []app.UploadFile
	obbs        []app.UploadFile
	ctx         context.Context
}

type fakeAppService struct {
	mu         sync.Mutex
	baseDir    string
	uploadDirs []string
	apps       map[string]store.App
	installs   map[string]store.AppInstall
	listApps   []store.App
	submit     store.AppInstall
	icon       []byte
	iconOK     bool
	errs       map[string]error
	calls      []appServiceCall
}

func newFakeAppService(t *testing.T) *fakeAppService {
	t.Helper()
	return &fakeAppService{
		baseDir:  t.TempDir(),
		apps:     make(map[string]store.App),
		installs: make(map[string]store.AppInstall),
		errs:     make(map[string]error),
	}
}

func appKey(instanceID, packageName string) string {
	return instanceID + "\x00" + packageName
}

func (f *fakeAppService) putApp(item store.App) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apps[appKey(item.InstanceID, item.Package)] = item
}

func (f *fakeAppService) putInstall(install store.AppInstall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installs[install.ID] = install
}

func (f *fakeAppService) fail(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[op] = err
}

func (f *fakeAppService) recordedCalls() []appServiceCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := make([]appServiceCall, len(f.calls))
	copy(calls, f.calls)
	return calls
}

func (f *fakeAppService) createdUploadDirs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	dirs := make([]string, len(f.uploadDirs))
	copy(dirs, f.uploadDirs)
	return dirs
}

func (f *fakeAppService) NewUploadDir() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs["newdir"]; err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(f.baseDir, "upload-")
	if err != nil {
		return "", err
	}
	f.uploadDirs = append(f.uploadDirs, dir)
	return dir, nil
}

func (f *fakeAppService) SubmitInstall(ctx context.Context, instanceID, uploadDir string, files []app.UploadFile, obbs []app.UploadFile) (store.AppInstall, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{
		method:     "submit",
		ctx:        ctx,
		instanceID: instanceID,
		uploadDir:  uploadDir,
		files:      append([]app.UploadFile(nil), files...),
		obbs:       append([]app.UploadFile(nil), obbs...),
	})
	if err := f.errs["submit"]; err != nil {
		return store.AppInstall{}, err
	}
	return f.submit, nil
}

func (f *fakeAppService) ListApps(ctx context.Context, instanceID string) ([]store.App, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "list", ctx: ctx, instanceID: instanceID})
	if err := f.errs["list"]; err != nil {
		return nil, err
	}
	if f.listApps == nil {
		return nil, nil
	}
	return append([]store.App(nil), f.listApps...), nil
}

func (f *fakeAppService) GetApp(ctx context.Context, instanceID, packageName string) (store.App, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "get", ctx: ctx, instanceID: instanceID, packageName: packageName})
	if err := f.errs["get"]; err != nil {
		return store.App{}, err
	}
	item, ok := f.apps[appKey(instanceID, packageName)]
	if !ok {
		return store.App{}, store.ErrNotFound
	}
	return item, nil
}

func (f *fakeAppService) DeleteApp(ctx context.Context, instanceID, packageName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "delete", ctx: ctx, instanceID: instanceID, packageName: packageName})
	if err := f.errs["delete"]; err != nil {
		return err
	}
	key := appKey(instanceID, packageName)
	if _, ok := f.apps[key]; !ok {
		return store.ErrNotFound
	}
	delete(f.apps, key)
	return nil
}

func (f *fakeAppService) GetAppInstall(ctx context.Context, instanceID, installID string) (store.AppInstall, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "install", ctx: ctx, instanceID: instanceID, installID: installID})
	if err := f.errs["install"]; err != nil {
		return store.AppInstall{}, err
	}
	install, ok := f.installs[installID]
	if !ok || install.InstanceID != instanceID {
		return store.AppInstall{}, store.ErrNotFound
	}
	return install, nil
}

func (f *fakeAppService) Icon(ctx context.Context, instanceID, packageName string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "icon", ctx: ctx, instanceID: instanceID, packageName: packageName})
	if err := f.errs["icon"]; err != nil {
		return nil, err
	}
	if !f.iconOK {
		return nil, app.ErrNoIcon
	}
	return append([]byte(nil), f.icon...), nil
}

func (f *fakeAppService) RestartInstance(ctx context.Context, instanceID string) (store.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "restart", ctx: ctx, instanceID: instanceID})
	if err := f.errs["restart"]; err != nil {
		return store.Instance{}, err
	}
	return store.Instance{ID: instanceID, State: store.InstanceStateRunning}, nil
}

func (f *fakeAppService) TrimInstanceMemory(ctx context.Context, instanceID string) (app.MemoryTrimResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "trim-memory", ctx: ctx, instanceID: instanceID})
	if err := f.errs["trim-memory"]; err != nil {
		return app.MemoryTrimResult{}, err
	}
	return app.MemoryTrimResult{MemAvailableBeforeKB: 1000, MemAvailableAfterKB: 1500, FreedKB: 500}, nil
}

func (f *fakeAppService) ForceStopApps(ctx context.Context, instanceID, packageName string) (app.ForceStopResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "force-stop", ctx: ctx, instanceID: instanceID, packageName: packageName})
	if err := f.errs["force-stop"]; err != nil {
		return app.ForceStopResult{}, err
	}
	packages := []string{packageName}
	if packageName == "" {
		packages = []string{"com.example.one", "com.example.two"}
	}
	return app.ForceStopResult{Packages: packages}, nil
}

func (f *fakeAppService) ClearAppData(ctx context.Context, instanceID, packageName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "clear-data", ctx: ctx, instanceID: instanceID, packageName: packageName})
	return f.errs["clear-data"]
}

func (f *fakeAppService) OpenAppSettings(ctx context.Context, instanceID, packageName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appServiceCall{method: "settings", ctx: ctx, instanceID: instanceID, packageName: packageName})
	return f.errs["settings"]
}

func appTestDeps(fake *fakeAppService) Deps {
	deps := testDeps()
	deps.Apps = fake
	return deps
}

func serveRequest(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type multipartPart struct {
	field    string
	filename string
	content  string
	plain    bool
}

func multipartRequest(t *testing.T, method, target string, parts []multipartPart, headers http.Header) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, part := range parts {
		var (
			partWriter io.Writer
			err        error
		)
		if part.plain {
			partWriter, err = mw.CreateFormField(part.field)
		} else {
			partWriter, err = mw.CreateFormFile(part.field, part.filename)
		}
		if err != nil {
			t.Fatalf("create part %q: %v", part.field, err)
		}
		if _, err := partWriter.Write([]byte(part.content)); err != nil {
			t.Fatalf("write part %q: %v", part.field, err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	return req
}

func assertAppBody(t *testing.T, data []byte, want store.App) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode app %q: %v", data, err)
	}
	wantKeys := map[string]bool{
		"instance_id":  true,
		"package":      true,
		"label":        true,
		"version_code": true,
		"version_name": true,
		"icon_url":     true,
		"size_bytes":   true,
		"installed_at": true,
	}
	if len(raw) != len(wantKeys) {
		t.Fatalf("app keys = %v, want exactly %v", keysOf(raw), wantKeys)
	}
	for key := range wantKeys {
		if _, ok := raw[key]; !ok {
			t.Fatalf("app missing key %q: %s", key, data)
		}
	}
	var got struct {
		InstanceID  string    `json:"instance_id"`
		Package     string    `json:"package"`
		Label       string    `json:"label"`
		VersionCode int64     `json:"version_code"`
		VersionName string    `json:"version_name"`
		IconURL     string    `json:"icon_url"`
		SizeBytes   int64     `json:"size_bytes"`
		InstalledAt time.Time `json:"installed_at"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode app fields %q: %v", data, err)
	}
	wantIconURL := "/v1/instances/" + url.PathEscape(want.InstanceID) + "/apps/" + url.PathEscape(want.Package) + "/icon"
	if got.InstanceID != want.InstanceID || got.Package != want.Package || got.Label != want.Label ||
		got.VersionCode != want.VersionCode || got.VersionName != want.VersionName ||
		got.IconURL != wantIconURL || got.SizeBytes != want.SizeBytes {
		t.Fatalf("app = %+v, want %+v with icon_url %q", got, want, wantIconURL)
	}
	var installedAt string
	if err := json.Unmarshal(raw["installed_at"], &installedAt); err != nil {
		t.Fatalf("installed_at is not a JSON string: %s", raw["installed_at"])
	}
	wantInstalledAt := want.InstalledAt.UTC().Format(time.RFC3339Nano)
	if installedAt != wantInstalledAt {
		t.Fatalf("installed_at = %q, want %q (UTC RFC3339Nano)", installedAt, wantInstalledAt)
	}
	if !got.InstalledAt.Equal(want.InstalledAt) {
		t.Fatalf("installed_at parsed = %v, want %v", got.InstalledAt, want.InstalledAt)
	}
}

func assertAppResponse(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, want store.App) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, wantStatus, rec.Body.String())
	}
	assertJSONHeaders(t, rec)
	assertAppBody(t, rec.Body.Bytes(), want)
}

func assertAppInstallBody(t *testing.T, data []byte, want store.AppInstall) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode app install %q: %v", data, err)
	}
	wantKeys := map[string]bool{
		"id":          true,
		"instance_id": true,
		"state":       true,
		"created_at":  true,
		"updated_at":  true,
	}
	if want.Package != "" {
		wantKeys["package"] = true
	}
	if want.Label != "" {
		wantKeys["label"] = true
	}
	if want.ErrorCode != "" {
		wantKeys["error"] = true
	}
	if len(raw) != len(wantKeys) {
		t.Fatalf("app install keys = %v, want exactly %v", keysOf(raw), wantKeys)
	}
	for key := range wantKeys {
		if _, ok := raw[key]; !ok {
			t.Fatalf("app install missing key %q: %s", key, data)
		}
	}
	var got struct {
		ID         string `json:"id"`
		InstanceID string `json:"instance_id"`
		State      string `json:"state"`
		Package    string `json:"package"`
		Label      string `json:"label"`
		Error      *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode app install fields %q: %v", data, err)
	}
	if got.ID != want.ID || got.InstanceID != want.InstanceID || got.State != want.State ||
		got.Package != want.Package || got.Label != want.Label {
		t.Fatalf("app install = %+v, want %+v", got, want)
	}
	if want.ErrorCode != "" {
		if got.Error == nil {
			t.Fatalf("app install missing error object: %s", data)
		}
		var errMap map[string]json.RawMessage
		if err := json.Unmarshal(raw["error"], &errMap); err != nil {
			t.Fatalf("decode app install error: %v", err)
		}
		if len(errMap) != 2 {
			t.Fatalf("app install error keys = %v, want code and message", keysOf(errMap))
		}
		if got.Error.Code != want.ErrorCode || got.Error.Message != want.ErrorMessage {
			t.Fatalf("app install error = %+v, want code=%q message=%q", got.Error, want.ErrorCode, want.ErrorMessage)
		}
	} else if got.Error != nil {
		t.Fatalf("app install unexpected error object: %s", data)
	}
	for field, wantTime := range map[string]time.Time{
		"created_at": want.CreatedAt,
		"updated_at": want.UpdatedAt,
	} {
		var gotString string
		if err := json.Unmarshal(raw[field], &gotString); err != nil {
			t.Fatalf("%s is not a JSON string: %s", field, raw[field])
		}
		wantString := wantTime.UTC().Format(time.RFC3339Nano)
		if gotString != wantString {
			t.Fatalf("%s = %q, want %q (UTC RFC3339Nano)", field, gotString, wantString)
		}
	}
	if !got.CreatedAt.Equal(want.CreatedAt) || !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("timestamps = %v/%v, want %v/%v", got.CreatedAt, got.UpdatedAt, want.CreatedAt, want.UpdatedAt)
	}
}

func assertAppInstallResponse(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, want store.AppInstall) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, wantStatus, rec.Body.String())
	}
	assertJSONHeaders(t, rec)
	assertAppInstallBody(t, rec.Body.Bytes(), want)
}

func assertNoUploadDirsLeft(t *testing.T, fake *fakeAppService) {
	t.Helper()
	for _, dir := range fake.createdUploadDirs() {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("upload dir %s still exists after error: err=%v", dir, err)
		}
	}
	entries, err := os.ReadDir(fake.baseDir)
	if err != nil {
		t.Fatalf("read upload base dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("upload base dir has leftover entries: %v", entries)
	}
}

func TestListApps(t *testing.T) {
	t.Run("empty list encodes empty array", func(t *testing.T) {
		fake := newFakeAppService(t)
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/apps", bearerHeaders(deps.Token))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		assertJSONHeaders(t, rec)
		var raw map[string]json.RawMessage
		decodeJSON(t, rec.Body.String(), &raw)
		if len(raw) != 1 {
			t.Fatalf("keys = %v, want only apps", keysOf(raw))
		}
		apps, ok := raw["apps"]
		if !ok {
			t.Fatalf("missing apps key: %s", rec.Body.String())
		}
		if strings.TrimSpace(string(apps)) != "[]" {
			t.Fatalf("apps = %s, want empty JSON array", apps)
		}
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "list" || calls[0].instanceID != "id-1" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one list call for id-1 with context", calls)
		}
	})

	t.Run("non-empty list serializes apps", func(t *testing.T) {
		first := store.App{
			InstanceID:  "id-1",
			Package:     "com.example.one",
			Label:       "One",
			VersionCode: 42,
			VersionName: "4.2",
			IconPath:    "/secret/icon/path.png",
			SizeBytes:   123456,
			InstalledAt: fakeAppInstalledAt,
		}
		second := store.App{
			InstanceID:  "id-1",
			Package:     "com.example.two",
			Label:       "Two",
			VersionCode: 7,
			VersionName: "0.7",
			SizeBytes:   98765,
			InstalledAt: fakeAppInstalledAt.Add(time.Hour).UTC(),
		}
		fake := newFakeAppService(t)
		fake.listApps = []store.App{first, second}
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/apps", bearerHeaders(deps.Token))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		assertJSONHeaders(t, rec)
		if strings.Contains(rec.Body.String(), first.IconPath) {
			t.Fatalf("list response leaks icon path: %s", rec.Body.String())
		}
		var body struct {
			Apps []json.RawMessage `json:"apps"`
		}
		decodeJSON(t, rec.Body.String(), &body)
		if len(body.Apps) != 2 {
			t.Fatalf("apps length = %d, want 2; body = %s", len(body.Apps), rec.Body.String())
		}
		assertAppBody(t, body.Apps[0], first)
		assertAppBody(t, body.Apps[1], second)
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "list" || calls[0].instanceID != "id-1" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one list call for id-1 with context", calls)
		}
	})
}

func TestGetApp(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		item := store.App{
			InstanceID:  "id-1",
			Package:     "com.example.app",
			Label:       "Example",
			VersionCode: 100,
			VersionName: "1.0.0",
			IconPath:    "/secret/icon/path.png",
			SizeBytes:   2048,
			InstalledAt: fakeAppInstalledAt,
		}
		fake := newFakeAppService(t)
		fake.putApp(item)
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/apps/com.example.app", bearerHeaders(deps.Token))
		assertAppResponse(t, rec, http.StatusOK, item)
		if strings.Contains(rec.Body.String(), item.IconPath) {
			t.Fatalf("get response leaks icon path: %s", rec.Body.String())
		}
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "get" || calls[0].instanceID != "id-1" || calls[0].packageName != "com.example.app" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one get call for id-1/com.example.app with context", calls)
		}
	})

	t.Run("decodes package and escapes icon URL", func(t *testing.T) {
		item := store.App{
			InstanceID:  "id-1",
			Package:     "com.example app",
			Label:       "Spaced",
			VersionCode: 1,
			VersionName: "1",
			SizeBytes:   10,
			InstalledAt: fakeAppInstalledAt.UTC(),
		}
		fake := newFakeAppService(t)
		fake.putApp(item)
		deps := appTestDeps(fake)
		h := New(deps)
		target := "/v1/instances/id-1/apps/" + url.PathEscape(item.Package)
		rec := serve(h, http.MethodGet, target, bearerHeaders(deps.Token))
		assertAppResponse(t, rec, http.StatusOK, item)
		if !strings.Contains(rec.Body.String(), `"icon_url":"/v1/instances/id-1/apps/com.example%20app/icon"`) {
			t.Fatalf("icon_url not escaped as expected: %s", rec.Body.String())
		}
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].packageName != item.Package {
			t.Fatalf("calls = %#v, want decoded package %q", calls, item.Package)
		}
	})

	t.Run("missing", func(t *testing.T) {
		fake := newFakeAppService(t)
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/apps/missing.package", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "get" || calls[0].packageName != "missing.package" {
			t.Fatalf("calls = %#v, want one get call for missing.package", calls)
		}
	})
}

func TestDeleteApp(t *testing.T) {
	t.Run("deleted", func(t *testing.T) {
		item := store.App{InstanceID: "id-1", Package: "com.example.app", Label: "Example", InstalledAt: fakeAppInstalledAt}
		fake := newFakeAppService(t)
		fake.putApp(item)
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodDelete, "/v1/instances/id-1/apps/com.example.app", bearerHeaders(deps.Token))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body = %s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("204 body = %q, want empty", rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got == "application/json" {
			t.Fatalf("204 Content-Type = %q, want no JSON content type", got)
		}
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "delete" || calls[0].instanceID != "id-1" || calls[0].packageName != "com.example.app" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one delete call for id-1/com.example.app with context", calls)
		}
	})

	t.Run("missing", func(t *testing.T) {
		fake := newFakeAppService(t)
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodDelete, "/v1/instances/id-1/apps/missing.package", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "delete" || calls[0].packageName != "missing.package" {
			t.Fatalf("calls = %#v, want one delete call for missing.package", calls)
		}
	})
}

func TestGetAppIcon(t *testing.T) {
	iconBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x01, 0x02, 0x03}

	t.Run("success returns raw PNG", func(t *testing.T) {
		fake := newFakeAppService(t)
		fake.icon = iconBytes
		fake.iconOK = true
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/apps/com.example.app/icon", bearerHeaders(deps.Token))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != "image/png" {
			t.Fatalf("Content-Type = %q, want image/png", got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "private, max-age=3600" {
			t.Fatalf("Cache-Control = %q, want private, max-age=3600", got)
		}
		if !bytes.Equal(rec.Body.Bytes(), iconBytes) {
			t.Fatalf("icon body = %v, want %v", rec.Body.Bytes(), iconBytes)
		}
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "icon" || calls[0].instanceID != "id-1" || calls[0].packageName != "com.example.app" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one icon call for id-1/com.example.app with context", calls)
		}
	})

	t.Run("no icon", func(t *testing.T) {
		fake := newFakeAppService(t)
		fake.fail("icon", fmt.Errorf("load icon: %w", app.ErrNoIcon))
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/apps/com.example.app/icon", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "icon" {
			t.Fatalf("calls = %#v, want one icon call", calls)
		}
	})

	t.Run("store not found", func(t *testing.T) {
		fake := newFakeAppService(t)
		fake.fail("icon", fmt.Errorf("lookup: %w", store.ErrNotFound))
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/apps/com.example.app/icon", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
	})
}

func TestGetAppInstall(t *testing.T) {
	t.Run("validating minimal projection", func(t *testing.T) {
		install := store.AppInstall{
			ID:         "install-1",
			InstanceID: "id-1",
			State:      store.AppInstallStateValidating,
			CreatedAt:  fakeAppInstallCreatedAt,
			UpdatedAt:  fakeAppInstallUpdatedAt,
		}
		fake := newFakeAppService(t)
		fake.putInstall(install)
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/app-installs/install-1", bearerHeaders(deps.Token))
		assertAppInstallResponse(t, rec, http.StatusOK, install)
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "install" || calls[0].instanceID != "id-1" || calls[0].installID != "install-1" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one install call for id-1/install-1 with context", calls)
		}
	})

	t.Run("failed projection includes metadata and error", func(t *testing.T) {
		install := store.AppInstall{
			ID:           "install-2",
			InstanceID:   "id-1",
			State:        store.AppInstallStateFailed,
			Package:      "com.example.app",
			Label:        "Example",
			ErrorCode:    "invalid_upload",
			ErrorMessage: "apk corrupt",
			CreatedAt:    fakeAppInstallCreatedAt,
			UpdatedAt:    fakeAppInstallUpdatedAt,
		}
		fake := newFakeAppService(t)
		fake.putInstall(install)
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/app-installs/install-2", bearerHeaders(deps.Token))
		assertAppInstallResponse(t, rec, http.StatusOK, install)
	})

	t.Run("missing", func(t *testing.T) {
		fake := newFakeAppService(t)
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-1/app-installs/missing", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "install" || calls[0].instanceID != "id-1" || calls[0].installID != "missing" {
			t.Fatalf("calls = %#v, want one install call for id-1/missing", calls)
		}
	})

	t.Run("wrong instance is not found", func(t *testing.T) {
		install := store.AppInstall{
			ID:         "install-1",
			InstanceID: "id-1",
			State:      store.AppInstallStateInstalled,
			CreatedAt:  fakeAppInstallCreatedAt,
			UpdatedAt:  fakeAppInstallUpdatedAt,
		}
		fake := newFakeAppService(t)
		fake.putInstall(install)
		deps := appTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/instances/id-other/app-installs/install-1", bearerHeaders(deps.Token))
		assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].instanceID != "id-other" || calls[0].installID != "install-1" {
			t.Fatalf("calls = %#v, want install call scoped to id-other", calls)
		}
	})
}

func TestSubmitAppInstall(t *testing.T) {
	t.Run("multipart files and obb accepted", func(t *testing.T) {
		accepted := store.AppInstall{
			ID:         "install-1",
			InstanceID: "id-1",
			State:      store.AppInstallStateInstalling,
			Package:    "com.example.app",
			Label:      "Example",
			CreatedAt:  fakeAppInstallCreatedAt,
			UpdatedAt:  fakeAppInstallUpdatedAt,
		}
		fake := newFakeAppService(t)
		fake.submit = accepted
		deps := appTestDeps(fake)
		deps.Limits.MaxUploadBytes = 1 << 20
		h := New(deps)
		parts := []multipartPart{
			{field: "files", filename: "dir/base.apk", content: "apk-base"},
			{field: "obb", filename: `C:\temp\main.obb`, content: "obb-main"},
			{field: "files", filename: "split.apk", content: "apk-split"},
			{field: "obb", filename: "patch.obb", content: "obb-patch"},
		}
		req := multipartRequest(t, http.MethodPost, "/v1/instances/id-1/apps", parts, bearerHeaders(deps.Token))
		rec := serveRequest(h, req)
		assertAppInstallResponse(t, rec, http.StatusAccepted, accepted)
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "submit" || calls[0].instanceID != "id-1" || calls[0].ctx == nil {
			t.Fatalf("calls = %#v, want one submit call for id-1 with context", calls)
		}
		call := calls[0]
		if call.uploadDir == "" {
			t.Fatal("submit call uploadDir is empty")
		}
		dirs := fake.createdUploadDirs()
		if len(dirs) != 1 || dirs[0] != call.uploadDir {
			t.Fatalf("upload dirs = %#v, want one dir matching %q", dirs, call.uploadDir)
		}
		wantFiles := []app.UploadFile{
			{Name: "base.apk", Path: filepath.Join(call.uploadDir, "base.apk")},
			{Name: "split.apk", Path: filepath.Join(call.uploadDir, "split.apk")},
		}
		wantObbs := []app.UploadFile{
			{Name: "main.obb", Path: filepath.Join(call.uploadDir, "main.obb")},
			{Name: "patch.obb", Path: filepath.Join(call.uploadDir, "patch.obb")},
		}
		if !reflect.DeepEqual(call.files, wantFiles) {
			t.Fatalf("files = %#v, want %#v", call.files, wantFiles)
		}
		if !reflect.DeepEqual(call.obbs, wantObbs) {
			t.Fatalf("obbs = %#v, want %#v", call.obbs, wantObbs)
		}
		for path, wantContent := range map[string]string{
			call.files[0].Path: "apk-base",
			call.files[1].Path: "apk-split",
			call.obbs[0].Path:  "obb-main",
			call.obbs[1].Path:  "obb-patch",
		} {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read uploaded file %s: %v", path, err)
			}
			if string(data) != wantContent {
				t.Fatalf("uploaded file %s content = %q, want %q", path, data, wantContent)
			}
		}
		if _, err := os.Stat(call.uploadDir); err != nil {
			t.Fatalf("upload dir removed after successful submit: %v", err)
		}
	})

	t.Run("invalid uploads are rejected and cleaned", func(t *testing.T) {
		tooManyFiles := make([]multipartPart, 0, maxUploadFiles+1)
		for i := 0; i <= maxUploadFiles; i++ {
			tooManyFiles = append(tooManyFiles, multipartPart{
				field:    "files",
				filename: fmt.Sprintf("file%d.apk", i),
				content:  "x",
			})
		}
		tooManyOBBs := []multipartPart{{field: "files", filename: "base.apk", content: "apk"}}
		for i := 0; i <= maxUploadOBBs; i++ {
			tooManyOBBs = append(tooManyOBBs, multipartPart{
				field:    "obb",
				filename: fmt.Sprintf("obb%d.obb", i),
				content:  "x",
			})
		}
		cases := []struct {
			name  string
			parts []multipartPart
		}{
			{
				name:  "missing files",
				parts: []multipartPart{{field: "obb", filename: "main.obb", content: "obb"}},
			},
			{
				name: "duplicate filename across files and obb",
				parts: []multipartPart{
					{field: "files", filename: "same.apk", content: "a"},
					{field: "obb", filename: "same.apk", content: "b"},
				},
			},
			{
				name:  "unknown field",
				parts: []multipartPart{{field: "extra", plain: true, content: "value"}},
			},
			{
				name:  "files field without filename",
				parts: []multipartPart{{field: "files", plain: true, content: "no filename"}},
			},
			{
				name:  "invalid dotdot filename",
				parts: []multipartPart{{field: "files", filename: "..", content: "x"}},
			},
			{
				name:  "too many files",
				parts: tooManyFiles,
			},
			{
				name:  "too many obb",
				parts: tooManyOBBs,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fake := newFakeAppService(t)
				deps := appTestDeps(fake)
				deps.Limits.MaxUploadBytes = 1 << 20
				h := New(deps)
				req := multipartRequest(t, http.MethodPost, "/v1/instances/id-1/apps", tc.parts, bearerHeaders(deps.Token))
				rec := serveRequest(h, req)
				assertErrorJSON(t, rec, http.StatusUnprocessableEntity, "invalid_upload")
				if calls := fake.recordedCalls(); len(calls) != 0 {
					t.Fatalf("calls = %#v, want no service calls", calls)
				}
				assertNoUploadDirsLeft(t, fake)
			})
		}
	})

	t.Run("non multipart is rejected", func(t *testing.T) {
		cases := []struct {
			name        string
			contentType string
			body        string
		}{
			{name: "missing content type", body: "not multipart"},
			{name: "json content type", contentType: "application/json", body: `{"files":[]}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fake := newFakeAppService(t)
				deps := appTestDeps(fake)
				h := New(deps)
				headers := bearerHeaders(deps.Token)
				if tc.contentType != "" {
					headers.Set("Content-Type", tc.contentType)
				}
				rec := serveBody(h, http.MethodPost, "/v1/instances/id-1/apps", tc.body, headers)
				assertErrorJSON(t, rec, http.StatusBadRequest, "invalid_multipart")
				if calls := fake.recordedCalls(); len(calls) != 0 {
					t.Fatalf("calls = %#v, want no service calls", calls)
				}
				if dirs := fake.createdUploadDirs(); len(dirs) != 0 {
					t.Fatalf("upload dirs = %#v, want none", dirs)
				}
			})
		}
	})

	t.Run("payload too large", func(t *testing.T) {
		fake := newFakeAppService(t)
		deps := appTestDeps(fake)
		deps.Limits.MaxUploadBytes = 256
		h := New(deps)
		req := multipartRequest(t, http.MethodPost, "/v1/instances/id-1/apps", []multipartPart{
			{field: "files", filename: "base.apk", content: strings.Repeat("a", 4096)},
		}, bearerHeaders(deps.Token))
		rec := serveRequest(h, req)
		assertErrorJSON(t, rec, http.StatusRequestEntityTooLarge, "payload_too_large")
		if calls := fake.recordedCalls(); len(calls) != 0 {
			t.Fatalf("calls = %#v, want no service calls", calls)
		}
		assertNoUploadDirsLeft(t, fake)
	})

	t.Run("submit invalid upload maps error and cleans dir", func(t *testing.T) {
		submitErr := fmt.Errorf("%w: corrupt archive", app.ErrInvalidUpload)
		fake := newFakeAppService(t)
		fake.fail("submit", submitErr)
		deps := appTestDeps(fake)
		deps.Limits.MaxUploadBytes = 1 << 20
		h := New(deps)
		req := multipartRequest(t, http.MethodPost, "/v1/instances/id-1/apps", []multipartPart{
			{field: "files", filename: "base.apk", content: "bad"},
		}, bearerHeaders(deps.Token))
		rec := serveRequest(h, req)
		body := assertErrorJSON(t, rec, http.StatusUnprocessableEntity, "invalid_upload")
		if body.Message != submitErr.Error() {
			t.Fatalf("message = %q, want %q", body.Message, submitErr.Error())
		}
		calls := fake.recordedCalls()
		if len(calls) != 1 || calls[0].method != "submit" || calls[0].uploadDir == "" {
			t.Fatalf("calls = %#v, want one submit call with upload dir", calls)
		}
		assertNoUploadDirsLeft(t, fake)
	})
}

func TestAppRoutesServiceUnavailable(t *testing.T) {
	deps := testDeps()
	h := New(deps)
	routes := []struct {
		name   string
		method string
		path   string
	}{
		{name: "list", method: http.MethodGet, path: "/v1/instances/id-1/apps"},
		{name: "submit", method: http.MethodPost, path: "/v1/instances/id-1/apps"},
		{name: "get app", method: http.MethodGet, path: "/v1/instances/id-1/apps/com.example.app"},
		{name: "delete app", method: http.MethodDelete, path: "/v1/instances/id-1/apps/com.example.app"},
		{name: "icon", method: http.MethodGet, path: "/v1/instances/id-1/apps/com.example.app/icon"},
		{name: "install", method: http.MethodGet, path: "/v1/instances/id-1/app-installs/install-1"},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			rec := serve(h, route.method, route.path, bearerHeaders(deps.Token))
			assertErrorJSON(t, rec, http.StatusServiceUnavailable, "service_unavailable")
		})
	}

	t.Run("auth checked before availability", func(t *testing.T) {
		for _, route := range routes {
			rec := serve(h, route.method, route.path, http.Header{})
			assertErrorJSON(t, rec, http.StatusUnauthorized, "unauthorized")
		}
	})
}

func TestAppRoutesRequireAuth(t *testing.T) {
	fake := newFakeAppService(t)
	item := store.App{InstanceID: "id-1", Package: "com.example.app", Label: "Example", InstalledAt: fakeAppInstalledAt}
	fake.putApp(item)
	deps := appTestDeps(fake)
	h := New(deps)
	routes := []struct {
		name   string
		method string
		path   string
	}{
		{name: "list", method: http.MethodGet, path: "/v1/instances/id-1/apps"},
		{name: "submit", method: http.MethodPost, path: "/v1/instances/id-1/apps"},
		{name: "get app", method: http.MethodGet, path: "/v1/instances/id-1/apps/com.example.app"},
		{name: "delete app", method: http.MethodDelete, path: "/v1/instances/id-1/apps/com.example.app"},
		{name: "icon", method: http.MethodGet, path: "/v1/instances/id-1/apps/com.example.app/icon"},
		{name: "install", method: http.MethodGet, path: "/v1/instances/id-1/app-installs/install-1"},
	}
	malformed := []struct {
		name    string
		headers http.Header
	}{
		{name: "missing header"},
		{name: "wrong token", headers: http.Header{"Authorization": {"Bearer wrong-token"}}},
		{name: "wrong scheme", headers: http.Header{"Authorization": {"Basic " + deps.Token}}},
		{name: "empty bearer", headers: http.Header{"Authorization": {"Bearer "}}},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			for _, tc := range malformed {
				rec := serve(h, route.method, route.path, tc.headers)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("%s: status = %d, want 401; body = %s", tc.name, rec.Code, rec.Body.String())
				}
				assertJSONHeaders(t, rec)
				if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
					t.Fatalf("%s: WWW-Authenticate = %q, want Bearer", tc.name, got)
				}
				var body errorResponse
				decodeJSON(t, rec.Body.String(), &body)
				if body.Code != "unauthorized" || body.Message != "missing or invalid bearer token" {
					t.Fatalf("%s: body = %#v", tc.name, body)
				}
				assertNoTokenLeak(t, rec, deps.Token)
			}
		})
	}
	if calls := fake.recordedCalls(); len(calls) != 0 {
		t.Fatalf("unauthorized calls = %#v, want none", calls)
	}
	if dirs := fake.createdUploadDirs(); len(dirs) != 0 {
		t.Fatalf("unauthorized upload dirs = %#v, want none", dirs)
	}

	t.Run("unconfigured token rejects all routes", func(t *testing.T) {
		deps := appTestDeps(fake)
		deps.Token = ""
		h := New(deps)
		for _, route := range routes {
			rec := serve(h, route.method, route.path, http.Header{"Authorization": {"Bearer anything"}})
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s: status = %d, want 401; body = %s", route.method, route.path, rec.Code, rec.Body.String())
			}
			assertJSONHeaders(t, rec)
		}
		if calls := fake.recordedCalls(); len(calls) != 0 {
			t.Fatalf("unauthorized calls = %#v, want none", calls)
		}
		if dirs := fake.createdUploadDirs(); len(dirs) != 0 {
			t.Fatalf("unauthorized upload dirs = %#v, want none", dirs)
		}
	})
}

func TestAppMethodNotAllowed(t *testing.T) {
	fake := newFakeAppService(t)
	deps := appTestDeps(fake)
	h := New(deps)
	routes := []struct {
		name    string
		path    string
		allow   string
		methods []string
	}{
		{name: "collection", path: "/v1/instances/id-1/apps", allow: "GET, POST", methods: []string{http.MethodPut, http.MethodPatch, http.MethodDelete}},
		{name: "app item", path: "/v1/instances/id-1/apps/com.example.app", allow: "GET, DELETE", methods: []string{http.MethodPost, http.MethodPut, http.MethodPatch}},
		{name: "icon", path: "/v1/instances/id-1/apps/com.example.app/icon", allow: http.MethodGet, methods: []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch}},
		{name: "install", path: "/v1/instances/id-1/app-installs/install-1", allow: http.MethodGet, methods: []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch}},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			for _, method := range route.methods {
				for _, headers := range []http.Header{{}, bearerHeaders(deps.Token)} {
					rec := serveBody(h, method, route.path, "", headers)
					if rec.Code != http.StatusMethodNotAllowed {
						t.Fatalf("%s %s: status = %d, want 405; body = %s", method, route.path, rec.Code, rec.Body.String())
					}
					assertJSONHeaders(t, rec)
					if got := rec.Header().Get("Allow"); got != route.allow {
						t.Fatalf("%s %s: Allow = %q, want %q", method, route.path, got, route.allow)
					}
					var body errorResponse
					decodeJSON(t, rec.Body.String(), &body)
					if body.Code != "method_not_allowed" || body.Message != "method not allowed" {
						t.Fatalf("%s %s: body = %#v", method, route.path, body)
					}
					assertNoTokenLeak(t, rec, deps.Token)
				}
			}
		})
	}
	if calls := fake.recordedCalls(); len(calls) != 0 {
		t.Fatalf("method-not-allowed calls = %#v, want none", calls)
	}
	if dirs := fake.createdUploadDirs(); len(dirs) != 0 {
		t.Fatalf("method-not-allowed upload dirs = %#v, want none", dirs)
	}
}

func TestAppServiceErrorMapping(t *testing.T) {
	appItem := store.App{
		InstanceID:  "id-1",
		Package:     "com.example.app",
		Label:       "Example",
		VersionCode: 1,
		VersionName: "1",
		InstalledAt: fakeAppInstalledAt,
	}
	cases := []struct {
		name       string
		op         string
		method     string
		path       string
		fail       error
		parts      []multipartPart
		wantStatus int
		wantCode   string
	}{
		{
			name:       "store not found",
			op:         "list",
			method:     http.MethodGet,
			path:       "/v1/instances/id-1/apps",
			fail:       fmt.Errorf("list wrapped: %w", store.ErrNotFound),
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "docker not found",
			op:         "get",
			method:     http.MethodGet,
			path:       "/v1/instances/id-1/apps/com.example.app",
			fail:       fmt.Errorf("get wrapped: %w", docker.ErrNotFound),
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "default instance conflict",
			op:         "delete",
			method:     http.MethodDelete,
			path:       "/v1/instances/id-1/apps/com.example.app",
			fail:       fmt.Errorf("delete wrapped: %w", store.ErrDefaultInstance),
			wantStatus: http.StatusConflict,
			wantCode:   "default_instance",
		},
		{
			name:       "invalid state conflict",
			op:         "delete",
			method:     http.MethodDelete,
			path:       "/v1/instances/id-1/apps/com.example.app",
			fail:       fmt.Errorf("delete wrapped: %w", instance.ErrInvalidState),
			wantStatus: http.StatusConflict,
			wantCode:   "invalid_state",
		},
		{
			name:       "no icon maps not found",
			op:         "icon",
			method:     http.MethodGet,
			path:       "/v1/instances/id-1/apps/com.example.app/icon",
			fail:       fmt.Errorf("icon wrapped: %w", app.ErrNoIcon),
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "install not found",
			op:         "install",
			method:     http.MethodGet,
			path:       "/v1/instances/id-1/app-installs/install-1",
			fail:       fmt.Errorf("install wrapped: %w", store.ErrNotFound),
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "invalid upload error",
			op:         "submit",
			method:     http.MethodPost,
			path:       "/v1/instances/id-1/apps",
			fail:       fmt.Errorf("%w: corrupt", app.ErrInvalidUpload),
			parts:      []multipartPart{{field: "files", filename: "base.apk", content: "bad"}},
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "invalid_upload",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeAppService(t)
			fake.putApp(appItem)
			fake.fail(tc.op, tc.fail)
			deps := appTestDeps(fake)
			deps.Limits.MaxUploadBytes = 1 << 20
			h := New(deps)
			var rec *httptest.ResponseRecorder
			if tc.parts != nil {
				req := multipartRequest(t, tc.method, tc.path, tc.parts, bearerHeaders(deps.Token))
				rec = serveRequest(h, req)
			} else {
				rec = serveBody(h, tc.method, tc.path, "", bearerHeaders(deps.Token))
			}
			body := assertErrorJSON(t, rec, tc.wantStatus, tc.wantCode)
			if tc.op == "submit" {
				if body.Message != tc.fail.Error() {
					t.Fatalf("message = %q, want %q", body.Message, tc.fail.Error())
				}
				assertNoUploadDirsLeft(t, fake)
			}
			calls := fake.recordedCalls()
			if len(calls) != 1 || calls[0].method != tc.op {
				t.Fatalf("calls = %#v, want one %s call", calls, tc.op)
			}
		})
	}

	t.Run("internal errors are generic and upload dirs cleaned", func(t *testing.T) {
		const secret = "secret-app-backend-detail-do-not-leak"
		routes := []struct {
			name   string
			op     string
			method string
			path   string
			parts  []multipartPart
		}{
			{name: "list", op: "list", method: http.MethodGet, path: "/v1/instances/id-1/apps"},
			{name: "get", op: "get", method: http.MethodGet, path: "/v1/instances/id-1/apps/com.example.app"},
			{name: "delete", op: "delete", method: http.MethodDelete, path: "/v1/instances/id-1/apps/com.example.app"},
			{name: "icon", op: "icon", method: http.MethodGet, path: "/v1/instances/id-1/apps/com.example.app/icon"},
			{name: "install", op: "install", method: http.MethodGet, path: "/v1/instances/id-1/app-installs/install-1"},
			{
				name:   "submit",
				op:     "submit",
				method: http.MethodPost,
				path:   "/v1/instances/id-1/apps",
				parts:  []multipartPart{{field: "files", filename: "base.apk", content: "apk"}},
			},
		}
		for _, route := range routes {
			t.Run(route.name, func(t *testing.T) {
				fake := newFakeAppService(t)
				fake.putApp(appItem)
				fake.fail(route.op, errors.New(secret))
				deps := appTestDeps(fake)
				deps.Limits.MaxUploadBytes = 1 << 20
				h := New(deps)
				var rec *httptest.ResponseRecorder
				if route.parts != nil {
					rec = serveRequest(h, multipartRequest(t, route.method, route.path, route.parts, bearerHeaders(deps.Token)))
				} else {
					rec = serveBody(h, route.method, route.path, "", bearerHeaders(deps.Token))
				}
				body := assertErrorJSON(t, rec, http.StatusInternalServerError, "internal_error")
				if body.Message != "internal server error" {
					t.Fatalf("message = %q, want generic internal server error", body.Message)
				}
				if strings.Contains(rec.Body.String(), secret) {
					t.Fatalf("response leaks underlying error: %s", rec.Body.String())
				}
				if route.op == "submit" {
					assertNoUploadDirsLeft(t, fake)
				}
				calls := fake.recordedCalls()
				if len(calls) != 1 || calls[0].method != route.op {
					t.Fatalf("calls = %#v, want one %s call", calls, route.op)
				}
			})
		}

		t.Run("new upload dir failure", func(t *testing.T) {
			fake := newFakeAppService(t)
			fake.fail("newdir", errors.New(secret))
			deps := appTestDeps(fake)
			h := New(deps)
			req := multipartRequest(t, http.MethodPost, "/v1/instances/id-1/apps", []multipartPart{
				{field: "files", filename: "base.apk", content: "apk"},
			}, bearerHeaders(deps.Token))
			rec := serveRequest(h, req)
			body := assertErrorJSON(t, rec, http.StatusInternalServerError, "internal_error")
			if body.Message != "internal server error" {
				t.Fatalf("message = %q, want generic internal server error", body.Message)
			}
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("response leaks underlying error: %s", rec.Body.String())
			}
			if calls := fake.recordedCalls(); len(calls) != 0 {
				t.Fatalf("calls = %#v, want none", calls)
			}
			assertNoUploadDirsLeft(t, fake)
		})
	})
}

var fakeSessionCreatedAt = time.Date(2026, 3, 4, 5, 6, 7, 123400000, time.UTC)

type sessionServiceCall struct {
	method      string
	ctx         context.Context
	instanceID  string
	packageName string
	id          string
	reason      string
	caps        session.Capabilities
}

type fakeSessionService struct {
	mu             sync.Mutex
	sessions       map[string]store.Session
	events         map[string]chan session.Event
	subscribeCalls map[string]int
	unsubCalls     map[string]int
	calls          []sessionServiceCall
	errs           map[string]error
	createResult   store.Session
}

func newFakeSessionService(sessions ...store.Session) *fakeSessionService {
	f := &fakeSessionService{
		sessions:       make(map[string]store.Session, len(sessions)),
		events:         make(map[string]chan session.Event),
		subscribeCalls: make(map[string]int),
		unsubCalls:     make(map[string]int),
		errs:           make(map[string]error),
	}
	for _, sess := range sessions {
		f.sessions[sess.ID] = sess
	}
	return f
}

func (f *fakeSessionService) fail(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[op] = err
}

func (f *fakeSessionService) clearFail(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.errs, op)
}

func (f *fakeSessionService) setCreateResult(sess store.Session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createResult = sess
}

func (f *fakeSessionService) recordedCalls() []sessionServiceCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := make([]sessionServiceCall, len(f.calls))
	copy(calls, f.calls)
	return calls
}

func (f *fakeSessionService) callsFor(method string) []sessionServiceCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var calls []sessionServiceCall
	for _, call := range f.calls {
		if call.method == method {
			calls = append(calls, call)
		}
	}
	return calls
}

func (f *fakeSessionService) subscribeCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subscribeCalls[id]
}

func (f *fakeSessionService) unsubscribeCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unsubCalls[id]
}

func (f *fakeSessionService) session(id string) (store.Session, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sess, ok := f.sessions[id]
	return sess, ok
}

func (f *fakeSessionService) pushEvent(id string, ev session.Event) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := f.events[id]
	if ch == nil {
		return false
	}
	select {
	case ch <- ev:
		return true
	default:
		return false
	}
}

func (f *fakeSessionService) CreateSession(ctx context.Context, instanceID, packageName string, caps session.Capabilities) (store.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sessionServiceCall{
		method:      "create",
		ctx:         ctx,
		instanceID:  instanceID,
		packageName: packageName,
		caps:        caps,
	})
	if err := f.errs["create"]; err != nil {
		return store.Session{}, err
	}
	sess := f.createResult
	if sess.ID == "" {
		sess.ID = "session-created"
	}
	if sess.InstanceID == "" {
		sess.InstanceID = instanceID
	}
	if sess.Package == "" {
		sess.Package = packageName
	}
	if sess.State == "" {
		sess.State = store.SessionStatePreparing
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = fakeSessionCreatedAt
	}
	f.sessions[sess.ID] = sess
	return sess, nil
}

func (f *fakeSessionService) GetSession(ctx context.Context, id string) (store.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sessionServiceCall{method: "get", ctx: ctx, id: id})
	if err := f.errs["get"]; err != nil {
		return store.Session{}, err
	}
	sess, ok := f.sessions[id]
	if !ok {
		return store.Session{}, store.ErrNotFound
	}
	return sess, nil
}

func (f *fakeSessionService) CloseSession(ctx context.Context, id, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sessionServiceCall{method: "close", ctx: ctx, id: id, reason: reason})
	if err := f.errs["close"]; err != nil {
		return err
	}
	sess, ok := f.sessions[id]
	if !ok {
		return store.ErrNotFound
	}
	if sess.State == store.SessionStateClosed {
		return nil
	}
	sess.State = store.SessionStateClosed
	sess.Reason = reason
	sess.UpdatedAt = fakeSessionCreatedAt
	f.sessions[id] = sess
	if ch := f.events[id]; ch != nil {
		select {
		case ch <- session.Event{Type: "state", State: store.SessionStateClosed, Reason: reason}:
		default:
		}
	}
	return nil
}

func (f *fakeSessionService) SuspendSession(ctx context.Context, id, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sessionServiceCall{method: "suspend", ctx: ctx, id: id, reason: reason})
	if err := f.errs["suspend"]; err != nil {
		return err
	}
	sess, ok := f.sessions[id]
	if !ok {
		return store.ErrNotFound
	}
	sess.State = store.SessionStateSuspended
	sess.Reason = reason
	sess.UpdatedAt = fakeSessionCreatedAt
	f.sessions[id] = sess
	if ch := f.events[id]; ch != nil {
		select {
		case ch <- session.Event{Type: "state", State: store.SessionStateSuspended, Reason: reason}:
		default:
		}
	}
	return nil
}

func (f *fakeSessionService) Subscribe(sessionID string) (<-chan session.Event, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribeCalls[sessionID]++
	ch := f.events[sessionID]
	if ch == nil {
		ch = make(chan session.Event, 64)
		f.events[sessionID] = ch
	}
	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.unsubCalls[sessionID]++
			if f.events[sessionID] == ch {
				delete(f.events, sessionID)
			}
		})
	}
	return ch, unsubscribe
}

func sessionTestDeps(sessions SessionService) Deps {
	deps := testDeps()
	deps.Sessions = sessions
	return deps
}

func sessionTestSession() store.Session {
	return store.Session{
		ID:               "sess-1",
		InstanceID:       "inst-1",
		Package:          "com.example.app",
		State:            store.SessionStateActive,
		Secret:           "session-secret-must-not-leak",
		Reason:           "started",
		Width:            1280,
		Height:           720,
		DPI:              320,
		FPS:              60,
		VideoCodec:       "h264",
		VideoBitrateKbps: 4000,
		AudioCodec:       "opus",
		CreatedAt:        time.Date(2026, 3, 4, 5, 6, 7, 123400000, time.FixedZone("GT", -6*3600)),
		UpdatedAt:        fakeSessionCreatedAt,
	}
}

func assertResponseKeys(t *testing.T, m map[string]json.RawMessage, want ...string) {
	t.Helper()
	if len(m) != len(want) {
		t.Fatalf("response keys = %v, want exactly %v", keysOf(m), want)
	}
	for _, key := range want {
		if _, ok := m[key]; !ok {
			t.Fatalf("response missing key %q; got keys %v", key, keysOf(m))
		}
	}
}

func waitForSessionCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

const signalTestTimeout = 5 * time.Second

func signalTestURL(serverURL, sessionID string) string {
	return "ws" + strings.TrimPrefix(serverURL, "http") + "/v1/sessions/" + url.PathEscape(sessionID) + "/signal"
}

func dialSignal(t *testing.T, serverURL, sessionID, token string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), signalTestTimeout)
	defer cancel()
	opts := &websocket.DialOptions{HTTPHeader: http.Header{}}
	if token != "" {
		opts.HTTPHeader.Set("Authorization", "Bearer "+token)
	}
	return websocket.Dial(ctx, signalTestURL(serverURL, sessionID), opts)
}

func readSignalMessage(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), signalTestTimeout)
	defer cancel()
	msgType, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read signal message: %v", err)
	}
	if msgType != websocket.MessageText {
		t.Fatalf("signal message type = %v, want text", msgType)
	}
	return data
}

func writeSignalMessage(t *testing.T, conn *websocket.Conn, body string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), signalTestTimeout)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, []byte(body)); err != nil {
		t.Fatalf("write signal message %q: %v", body, err)
	}
}

func closeSignalConn(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func TestCreateSession(t *testing.T) {
	sess := sessionTestSession()
	fake := newFakeSessionService()
	fake.setCreateResult(sess)
	deps := sessionTestDeps(fake)
	h := New(deps)
	body := `{"capabilities":{"max_width":1920,"max_height":1080,"max_fps":60,"video_codecs":["h264","vp8"],"audio_codecs":["aac"],"max_bitrate_kbps":8000,"orientation":"landscape"}}`
	rec := serveBody(h, http.MethodPost, "/v1/instances/inst-1/apps/com.example.app/sessions", body, bearerHeaders(deps.Token))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", rec.Code, rec.Body.String())
	}
	assertJSONHeaders(t, rec)
	assertNoTokenLeak(t, rec, deps.Token)
	var raw map[string]json.RawMessage
	decodeJSON(t, rec.Body.String(), &raw)
	assertResponseKeys(t, raw, "id", "instance_id", "package", "state", "signal_url", "udp_port", "params", "reason", "created_at", "session_secret")
	var resp sessionCreatedResponse
	decodeJSON(t, rec.Body.String(), &resp)
	if resp.ID != sess.ID || resp.InstanceID != sess.InstanceID || resp.Package != sess.Package || resp.State != sess.State {
		t.Fatalf("session identity = %#v", resp.sessionResponse)
	}
	if resp.SignalURL != "/v1/sessions/sess-1/signal" {
		t.Fatalf("signal_url = %q", resp.SignalURL)
	}
	if resp.UDPPort != deps.UDPPort {
		t.Fatalf("udp_port = %d, want %d", resp.UDPPort, deps.UDPPort)
	}
	if resp.SessionSecret != sess.Secret {
		t.Fatalf("session_secret = %q, want %q", resp.SessionSecret, sess.Secret)
	}
	if resp.Reason != sess.Reason {
		t.Fatalf("reason = %q, want %q", resp.Reason, sess.Reason)
	}
	wantParams := &sessionParamsResponse{
		Width:            1280,
		Height:           720,
		DPI:              320,
		FPS:              60,
		VideoCodec:       "h264",
		VideoBitrateKbps: 4000,
		AudioCodec:       "opus",
	}
	if !reflect.DeepEqual(resp.Params, wantParams) {
		t.Fatalf("params = %#v, want %#v", resp.Params, wantParams)
	}
	wantCreatedAt := sess.CreatedAt.UTC().Format(time.RFC3339Nano)
	if got := string(raw["created_at"]); got != `"`+wantCreatedAt+`"` {
		t.Fatalf("created_at = %s, want %q", got, wantCreatedAt)
	}
	calls := fake.recordedCalls()
	if len(calls) != 1 || calls[0].method != "create" || calls[0].instanceID != "inst-1" || calls[0].packageName != "com.example.app" {
		t.Fatalf("calls = %#v", calls)
	}
	wantCaps := session.Capabilities{
		MaxWidth:       1920,
		MaxHeight:      1080,
		MaxFPS:         60,
		VideoCodecs:    []string{"h264", "vp8"},
		AudioCodecs:    []string{"aac"},
		MaxBitrateKbps: 8000,
		Orientation:    "landscape",
	}
	if !reflect.DeepEqual(calls[0].caps, wantCaps) {
		t.Fatalf("forwarded capabilities = %#v, want %#v", calls[0].caps, wantCaps)
	}
}

func TestCreateSessionOmittedBodyUsesEmptyCapabilities(t *testing.T) {
	sess := store.Session{
		ID:         "sess-empty",
		InstanceID: "inst-1",
		Package:    "com.example.app",
		State:      store.SessionStatePreparing,
		Secret:     "empty-secret",
		Width:      0,
		CreatedAt:  fakeSessionCreatedAt,
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "empty string", body: ""},
		{name: "empty object", body: "{}"},
		{name: "whitespace", body: " \n\t"},
		{name: "empty capabilities", body: `{"capabilities":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeSessionService()
			fake.setCreateResult(sess)
			deps := sessionTestDeps(fake)
			h := New(deps)
			rec := serveBody(h, http.MethodPost, "/v1/instances/inst-1/apps/com.example.app/sessions", tc.body, bearerHeaders(deps.Token))
			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201; body = %s", rec.Code, rec.Body.String())
			}
			assertJSONHeaders(t, rec)
			var raw map[string]json.RawMessage
			decodeJSON(t, rec.Body.String(), &raw)
			assertResponseKeys(t, raw, "id", "instance_id", "package", "state", "signal_url", "udp_port", "created_at", "session_secret")
			calls := fake.recordedCalls()
			if len(calls) != 1 || calls[0].method != "create" {
				t.Fatalf("calls = %#v", calls)
			}
			if !reflect.DeepEqual(calls[0].caps, session.Capabilities{}) {
				t.Fatalf("caps = %#v, want empty capabilities", calls[0].caps)
			}
		})
	}
}

func TestCreateSessionRejectsInvalidJSON(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "truncated", body: `{"capabilities":`},
		{name: "unknown top-level field", body: `{"unknown":1}`},
		{name: "unknown capability field", body: `{"capabilities":{"unknown":1}}`},
		{name: "array", body: `[]`},
		{name: "null", body: `null`},
		{name: "string", body: `"hello"`},
		{name: "bool", body: `true`},
		{name: "trailing value", body: `{"capabilities":{}} {}`},
		{name: "trailing garbage", body: `{"capabilities":{}}garbage`},
		{name: "bad capability type", body: `{"capabilities":{"max_fps":"fast"}}`},
		{name: "body too large", body: `{"capabilities":{"orientation":"` + strings.Repeat("a", maxRequestBodyBytes+16) + `"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeSessionService()
			deps := sessionTestDeps(fake)
			h := New(deps)
			rec := serveBody(h, http.MethodPost, "/v1/instances/inst-1/apps/com.example.app/sessions", tc.body, bearerHeaders(deps.Token))
			body := assertErrorJSON(t, rec, http.StatusBadRequest, "invalid_json")
			if body.Message != "invalid JSON body" {
				t.Fatalf("message = %q, want invalid JSON body", body.Message)
			}
			if calls := fake.recordedCalls(); len(calls) != 0 {
				t.Fatalf("calls = %#v, want none", calls)
			}
		})
	}
}

func TestCreateSessionErrorMapping(t *testing.T) {
	const backendSecret = "secret-session-backend-detail-do-not-leak"
	exists := &session.SessionExistsError{ID: "existing-9"}
	cases := []struct {
		name        string
		fail        error
		wantStatus  int
		wantCode    string
		wantMessage string
		wantDetails map[string]string
		checkNoLeak bool
	}{
		{
			name:        "session exists with id",
			fail:        exists,
			wantStatus:  http.StatusConflict,
			wantCode:    "session_already_exists",
			wantMessage: exists.Error(),
			wantDetails: map[string]string{"session_id": "existing-9"},
		},
		{
			name:       "session exists without id",
			fail:       session.ErrAlreadyExists,
			wantStatus: http.StatusConflict,
			wantCode:   "session_already_exists",
		},
		{
			name:       "max concurrent",
			fail:       session.ErrMaxConcurrent,
			wantStatus: http.StatusConflict,
			wantCode:   "max_concurrent_sessions",
		},
		{
			name:        "invalid capabilities",
			fail:        fmt.Errorf("no profile matches: %w", session.ErrInvalidCapabilities),
			wantStatus:  http.StatusUnprocessableEntity,
			wantCode:    "invalid_capabilities",
			wantMessage: "no profile matches: " + session.ErrInvalidCapabilities.Error(),
		},
		{
			name:       "not started",
			fail:       fmt.Errorf("%w", session.ErrNotStarted),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "service_unavailable",
		},
		{
			name:        "not found",
			fail:        store.ErrNotFound,
			wantStatus:  http.StatusNotFound,
			wantCode:    "not_found",
			wantMessage: "not found",
		},
		{
			name:        "internal",
			fail:        errors.New(backendSecret),
			wantStatus:  http.StatusInternalServerError,
			wantCode:    "internal_error",
			wantMessage: "internal server error",
			checkNoLeak: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeSessionService()
			fake.fail("create", tc.fail)
			deps := sessionTestDeps(fake)
			h := New(deps)
			rec := serveBody(h, http.MethodPost, "/v1/instances/inst-1/apps/com.example.app/sessions", `{}`, bearerHeaders(deps.Token))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			assertJSONHeaders(t, rec)
			var raw map[string]json.RawMessage
			decodeJSON(t, rec.Body.String(), &raw)
			var body sessionErrorResponse
			decodeJSON(t, rec.Body.String(), &body)
			if body.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", body.Code, tc.wantCode)
			}
			if tc.wantMessage != "" && body.Message != tc.wantMessage {
				t.Fatalf("message = %q, want %q", body.Message, tc.wantMessage)
			}
			if tc.wantMessage == "" && body.Message == "" {
				t.Fatalf("message is empty")
			}
			if !reflect.DeepEqual(body.Details, tc.wantDetails) {
				t.Fatalf("details = %#v, want %#v", body.Details, tc.wantDetails)
			}
			if tc.wantDetails == nil {
				if _, ok := raw["details"]; ok {
					t.Fatalf("unexpected details key in %s", rec.Body.String())
				}
			}
			if tc.checkNoLeak && strings.Contains(rec.Body.String(), backendSecret) {
				t.Fatalf("response leaks backend error: %s", rec.Body.String())
			}
			assertNoTokenLeak(t, rec, deps.Token)
			if calls := fake.callsFor("create"); len(calls) != 1 {
				t.Fatalf("create calls = %#v, want one", calls)
			}
		})
	}
}

func TestGetSession(t *testing.T) {
	t.Run("full session omits secret", func(t *testing.T) {
		sess := sessionTestSession()
		fake := newFakeSessionService(sess)
		deps := sessionTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/sessions/sess-1", bearerHeaders(deps.Token))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		assertJSONHeaders(t, rec)
		assertNoTokenLeak(t, rec, deps.Token)
		if strings.Contains(rec.Body.String(), sess.Secret) || strings.Contains(rec.Body.String(), "session_secret") {
			t.Fatalf("GET session leaks secret: %s", rec.Body.String())
		}
		var raw map[string]json.RawMessage
		decodeJSON(t, rec.Body.String(), &raw)
		assertResponseKeys(t, raw, "id", "instance_id", "package", "state", "signal_url", "udp_port", "params", "reason", "created_at")
		var resp sessionResponse
		decodeJSON(t, rec.Body.String(), &resp)
		if resp.ID != sess.ID || resp.InstanceID != sess.InstanceID || resp.Package != sess.Package || resp.State != sess.State || resp.Reason != sess.Reason {
			t.Fatalf("session response = %#v", resp)
		}
		if resp.SignalURL != "/v1/sessions/sess-1/signal" || resp.UDPPort != deps.UDPPort {
			t.Fatalf("signal_url=%q udp_port=%d", resp.SignalURL, resp.UDPPort)
		}
		wantParams := &sessionParamsResponse{
			Width:            1280,
			Height:           720,
			DPI:              320,
			FPS:              60,
			VideoCodec:       "h264",
			VideoBitrateKbps: 4000,
			AudioCodec:       "opus",
		}
		if !reflect.DeepEqual(resp.Params, wantParams) {
			t.Fatalf("params = %#v, want %#v", resp.Params, wantParams)
		}
		if got, want := string(raw["created_at"]), `"`+sess.CreatedAt.UTC().Format(time.RFC3339Nano)+`"`; got != want {
			t.Fatalf("created_at = %s, want %s", got, want)
		}
	})

	t.Run("omits params without width and omits empty reason", func(t *testing.T) {
		sess := sessionTestSession()
		sess.ID = "sess-nowidth"
		sess.Width = 0
		sess.Height = 0
		sess.Reason = ""
		fake := newFakeSessionService(sess)
		deps := sessionTestDeps(fake)
		h := New(deps)
		rec := serve(h, http.MethodGet, "/v1/sessions/sess-nowidth", bearerHeaders(deps.Token))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		var raw map[string]json.RawMessage
		decodeJSON(t, rec.Body.String(), &raw)
		assertResponseKeys(t, raw, "id", "instance_id", "package", "state", "signal_url", "udp_port", "created_at")
	})

	t.Run("missing and errors", func(t *testing.T) {
		const backendSecret = "secret-session-get-detail-do-not-leak"
		cases := []struct {
			name       string
			fail       error
			wantStatus int
			wantCode   string
			wantLeak   bool
		}{
			{name: "missing", fail: nil, wantStatus: http.StatusNotFound, wantCode: "not_found"},
			{name: "not started", fail: session.ErrNotStarted, wantStatus: http.StatusServiceUnavailable, wantCode: "service_unavailable"},
			{name: "internal", fail: errors.New(backendSecret), wantStatus: http.StatusInternalServerError, wantCode: "internal_error", wantLeak: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fake := newFakeSessionService()
				if tc.fail != nil {
					fake.fail("get", tc.fail)
				}
				deps := sessionTestDeps(fake)
				h := New(deps)
				rec := serve(h, http.MethodGet, "/v1/sessions/sess-1", bearerHeaders(deps.Token))
				assertErrorJSON(t, rec, tc.wantStatus, tc.wantCode)
				if tc.wantLeak && strings.Contains(rec.Body.String(), backendSecret) {
					t.Fatalf("response leaks backend error: %s", rec.Body.String())
				}
				if calls := fake.callsFor("get"); len(calls) != 1 {
					t.Fatalf("get calls = %#v, want one", calls)
				}
			})
		}
	})
}

func TestDeleteSession(t *testing.T) {
	t.Run("closes idempotently", func(t *testing.T) {
		sess := sessionTestSession()
		fake := newFakeSessionService(sess)
		deps := sessionTestDeps(fake)
		h := New(deps)
		for i := 1; i <= 2; i++ {
			rec := serve(h, http.MethodDelete, "/v1/sessions/sess-1", bearerHeaders(deps.Token))
			if rec.Code != http.StatusNoContent {
				t.Fatalf("delete %d status = %d, want 204; body = %s", i, rec.Code, rec.Body.String())
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("delete %d body = %q, want empty", i, rec.Body.String())
			}
			assertNoTokenLeak(t, rec, deps.Token)
		}
		calls := fake.callsFor("close")
		if len(calls) != 2 {
			t.Fatalf("close calls = %#v, want two", calls)
		}
		for _, call := range calls {
			if call.id != "sess-1" || call.reason != "closed_by_client" {
				t.Fatalf("close call = %#v", call)
			}
		}
		got, ok := fake.session("sess-1")
		if !ok || got.State != store.SessionStateClosed {
			t.Fatalf("stored session = %#v, ok=%v", got, ok)
		}
	})

	t.Run("missing and internal errors", func(t *testing.T) {
		const backendSecret = "secret-session-close-detail-do-not-leak"
		for _, tc := range []struct {
			name       string
			fail       error
			wantStatus int
			wantCode   string
		}{
			{name: "missing", fail: nil, wantStatus: http.StatusNotFound, wantCode: "not_found"},
			{name: "not started", fail: session.ErrNotStarted, wantStatus: http.StatusServiceUnavailable, wantCode: "service_unavailable"},
			{name: "internal", fail: errors.New(backendSecret), wantStatus: http.StatusInternalServerError, wantCode: "internal_error"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fake := newFakeSessionService()
				if tc.fail != nil {
					fake.fail("close", tc.fail)
				}
				deps := sessionTestDeps(fake)
				h := New(deps)
				rec := serve(h, http.MethodDelete, "/v1/sessions/missing", bearerHeaders(deps.Token))
				assertErrorJSON(t, rec, tc.wantStatus, tc.wantCode)
				if tc.wantStatus == http.StatusInternalServerError && strings.Contains(rec.Body.String(), backendSecret) {
					t.Fatalf("response leaks backend error: %s", rec.Body.String())
				}
				if calls := fake.callsFor("close"); len(calls) != 1 {
					t.Fatalf("close calls = %#v, want one", calls)
				}
			})
		}
	})
}

func TestSessionRoutesRequireAuth(t *testing.T) {
	sess := sessionTestSession()
	fake := newFakeSessionService(sess)
	deps := sessionTestDeps(fake)
	h := New(deps)
	routes := []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodPost, path: "/v1/instances/inst-1/apps/com.example.app/sessions", body: `{}`},
		{method: http.MethodGet, path: "/v1/sessions/sess-1"},
		{method: http.MethodDelete, path: "/v1/sessions/sess-1"},
		{method: http.MethodGet, path: "/v1/sessions/sess-1/signal"},
	}
	headersList := []http.Header{
		{},
		bearerHeaders("wrong-token"),
		{"Authorization": {"Basic abc"}},
		{"Authorization": {"Bearer"}},
	}
	for _, route := range routes {
		for _, headers := range headersList {
			rec := serveBody(h, route.method, route.path, route.body, headers)
			assertErrorJSON(t, rec, http.StatusUnauthorized, "unauthorized")
			if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Fatalf("%s %s: WWW-Authenticate = %q, want Bearer", route.method, route.path, got)
			}
			assertNoTokenLeak(t, rec, deps.Token)
		}
	}
	if calls := fake.recordedCalls(); len(calls) != 0 {
		t.Fatalf("calls = %#v, want none", calls)
	}
	if got := fake.subscribeCount("sess-1"); got != 0 {
		t.Fatalf("subscribe calls = %d, want 0", got)
	}
}

func TestSessionRoutesMethodNotAllowed(t *testing.T) {
	fake := newFakeSessionService(sessionTestSession())
	deps := sessionTestDeps(fake)
	h := New(deps)
	routes := []struct {
		path   string
		method string
		allow  string
	}{
		{path: "/v1/instances/inst-1/apps/com.example.app/sessions", method: http.MethodGet, allow: http.MethodPost},
		{path: "/v1/instances/inst-1/apps/com.example.app/sessions", method: http.MethodPut, allow: http.MethodPost},
		{path: "/v1/instances/inst-1/apps/com.example.app/sessions", method: http.MethodPatch, allow: http.MethodPost},
		{path: "/v1/instances/inst-1/apps/com.example.app/sessions", method: http.MethodDelete, allow: http.MethodPost},
		{path: "/v1/sessions/sess-1", method: http.MethodPost, allow: "GET, DELETE"},
		{path: "/v1/sessions/sess-1", method: http.MethodPut, allow: "GET, DELETE"},
		{path: "/v1/sessions/sess-1", method: http.MethodPatch, allow: "GET, DELETE"},
		{path: "/v1/sessions/sess-1/signal", method: http.MethodPost, allow: http.MethodGet},
		{path: "/v1/sessions/sess-1/signal", method: http.MethodPut, allow: http.MethodGet},
		{path: "/v1/sessions/sess-1/signal", method: http.MethodDelete, allow: http.MethodGet},
		{path: "/v1/sessions/sess-1/signal", method: http.MethodPatch, allow: http.MethodGet},
	}
	for _, route := range routes {
		for _, headers := range []http.Header{{}, bearerHeaders(deps.Token)} {
			rec := serveBody(h, route.method, route.path, "", headers)
			assertErrorJSON(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
			if got := rec.Header().Get("Allow"); got != route.allow {
				t.Fatalf("%s %s: Allow = %q, want %q", route.method, route.path, got, route.allow)
			}
			assertJSONHeaders(t, rec)
			assertNoTokenLeak(t, rec, deps.Token)
		}
	}
	if calls := fake.recordedCalls(); len(calls) != 0 {
		t.Fatalf("calls = %#v, want none", calls)
	}
}

func TestSessionRoutesServiceUnavailable(t *testing.T) {
	deps := sessionTestDeps(nil)
	h := New(deps)
	routes := []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodPost, path: "/v1/instances/inst-1/apps/com.example.app/sessions", body: `{}`},
		{method: http.MethodGet, path: "/v1/sessions/sess-1"},
		{method: http.MethodDelete, path: "/v1/sessions/sess-1"},
		{method: http.MethodGet, path: "/v1/sessions/sess-1/signal"},
	}
	for _, route := range routes {
		rec := serveBody(h, route.method, route.path, route.body, bearerHeaders(deps.Token))
		body := assertErrorJSON(t, rec, http.StatusServiceUnavailable, "service_unavailable")
		if body.Message == "" {
			t.Fatalf("%s %s: empty message", route.method, route.path)
		}
		assertNoTokenLeak(t, rec, deps.Token)
	}
}

func TestUnknownSessionPathsNotFound(t *testing.T) {
	fake := newFakeSessionService(sessionTestSession())
	deps := sessionTestDeps(fake)
	h := New(deps)
	paths := []string{
		"/v1/sessions/",
		"/v1/sessions/sess-1/",
		"/v1/sessions/sess-1/extra",
		"/v1/sessions/sess-1/extra/more",
		"/v1/sessions/sess-1/signal/",
		"/v1/sessions/sess-1/signal/extra",
	}
	for _, path := range paths {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			for _, headers := range []http.Header{{}, bearerHeaders(deps.Token)} {
				rec := serveBody(h, method, path, "", headers)
				assertErrorJSON(t, rec, http.StatusNotFound, "not_found")
				if got := rec.Header().Get("Allow"); got != "" {
					t.Fatalf("%s %s: Allow = %q, want none", method, path, got)
				}
				assertNoTokenLeak(t, rec, deps.Token)
			}
		}
	}
	if calls := fake.recordedCalls(); len(calls) != 0 {
		t.Fatalf("calls = %#v, want none", calls)
	}
}

func TestSessionSignalInitialStateAndEvents(t *testing.T) {
	sess := sessionTestSession()
	fake := newFakeSessionService(sess)
	deps := sessionTestDeps(fake)
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	conn, _, err := dialSignal(t, srv.URL, sess.ID, deps.Token)
	if err != nil {
		t.Fatalf("dial signal: %v", err)
	}
	defer closeSignalConn(t, conn)

	initial := session.Event{}
	decodeJSON(t, string(readSignalMessage(t, conn)), &initial)
	if initial.Type != "state" || initial.State != sess.State || initial.Reason != sess.Reason {
		t.Fatalf("initial event = %#v", initial)
	}
	wantInitialParams := &session.Params{
		Width:            1280,
		Height:           720,
		DPI:              320,
		FPS:              60,
		VideoCodec:       "h264",
		VideoBitrateKbps: 4000,
		AudioCodec:       "opus",
	}
	if !reflect.DeepEqual(initial.Params, wantInitialParams) {
		t.Fatalf("initial params = %#v, want %#v", initial.Params, wantInitialParams)
	}

	waitForSessionCondition(t, "signal subscribe", func() bool {
		return fake.subscribeCount(sess.ID) == 1
	})

	pushed := session.Event{
		Type:   "state",
		State:  store.SessionStateSuspended,
		Reason: "idle",
		Params: &session.Params{
			Width:            640,
			Height:           360,
			DPI:              160,
			FPS:              30,
			VideoCodec:       "vp8",
			VideoBitrateKbps: 2000,
			AudioCodec:       "opus",
		},
	}
	if !fake.pushEvent(sess.ID, pushed) {
		t.Fatal("failed to push event: no subscriber channel")
	}
	got := session.Event{}
	decodeJSON(t, string(readSignalMessage(t, conn)), &got)
	if !reflect.DeepEqual(got, pushed) {
		t.Fatalf("event = %#v, want %#v", got, pushed)
	}
}

func TestSessionSignalPingPongPreservesRawID(t *testing.T) {
	sess := sessionTestSession()
	fake := newFakeSessionService(sess)
	deps := sessionTestDeps(fake)
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	conn, _, err := dialSignal(t, srv.URL, sess.ID, deps.Token)
	if err != nil {
		t.Fatalf("dial signal: %v", err)
	}
	defer closeSignalConn(t, conn)
	var initial session.Event
	decodeJSON(t, string(readSignalMessage(t, conn)), &initial)
	waitForSessionCondition(t, "signal subscribe", func() bool {
		return fake.subscribeCount(sess.ID) == 1
	})

	for _, tc := range []struct {
		name      string
		request   string
		wantIDRaw string
	}{
		{name: "numeric", request: `{"type":"ping","id":1}`, wantIDRaw: "1"},
		{name: "string", request: `{"type":"ping","id":"req-42"}`, wantIDRaw: `"req-42"`},
		{name: "boolean", request: `{"type":"ping","id":true}`, wantIDRaw: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeSignalMessage(t, conn, tc.request)
			var raw map[string]json.RawMessage
			decodeJSON(t, string(readSignalMessage(t, conn)), &raw)
			if got := string(raw["type"]); got != `"pong"` {
				t.Fatalf("type = %s, want \"pong\"", got)
			}
			if got := string(raw["id"]); got != tc.wantIDRaw {
				t.Fatalf("id = %s, want %s", got, tc.wantIDRaw)
			}
		})
	}

	t.Run("ping works concurrently with events", func(t *testing.T) {
		if !fake.pushEvent(sess.ID, session.Event{Type: "state", State: store.SessionStateActive, Reason: "busy"}) {
			t.Fatal("failed to push event")
		}
		writeSignalMessage(t, conn, `{"type":"ping","id":7}`)
		var gotEvent, gotPong bool
		for range 2 {
			var msg struct {
				Type  string          `json:"type"`
				State string          `json:"state"`
				ID    json.RawMessage `json:"id"`
			}
			decodeJSON(t, string(readSignalMessage(t, conn)), &msg)
			switch msg.Type {
			case "state":
				if msg.State != store.SessionStateActive {
					t.Fatalf("event state = %q", msg.State)
				}
				gotEvent = true
			case "pong":
				if string(msg.ID) != "7" {
					t.Fatalf("pong id = %s, want 7", msg.ID)
				}
				gotPong = true
			default:
				t.Fatalf("unexpected signal message type %q", msg.Type)
			}
		}
		if !gotEvent || !gotPong {
			t.Fatalf("event=%v pong=%v, want both", gotEvent, gotPong)
		}
	})
}

func TestSessionSignalSuspendAndClose(t *testing.T) {
	sess := sessionTestSession()
	fake := newFakeSessionService(sess)
	deps := sessionTestDeps(fake)
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	conn, _, err := dialSignal(t, srv.URL, sess.ID, deps.Token)
	if err != nil {
		t.Fatalf("dial signal: %v", err)
	}
	defer closeSignalConn(t, conn)
	var initial session.Event
	decodeJSON(t, string(readSignalMessage(t, conn)), &initial)

	writeSignalMessage(t, conn, `{"type":"suspend"}`)
	waitForSessionCondition(t, "suspend call", func() bool {
		return len(fake.callsFor("suspend")) == 1
	})
	suspendCalls := fake.callsFor("suspend")
	if suspendCalls[0].id != sess.ID || suspendCalls[0].reason != "client_suspend" {
		t.Fatalf("suspend call = %#v", suspendCalls[0])
	}
	got := session.Event{}
	decodeJSON(t, string(readSignalMessage(t, conn)), &got)
	if got.Type != "state" || got.State != store.SessionStateSuspended || got.Reason != "client_suspend" {
		t.Fatalf("suspended event = %#v", got)
	}

	writeSignalMessage(t, conn, `{"type":"close"}`)
	waitForSessionCondition(t, "close call", func() bool {
		return len(fake.callsFor("close")) == 1
	})
	closeCalls := fake.callsFor("close")
	if closeCalls[0].id != sess.ID || closeCalls[0].reason != "client_closed" {
		t.Fatalf("close call = %#v", closeCalls[0])
	}
	got = session.Event{}
	decodeJSON(t, string(readSignalMessage(t, conn)), &got)
	if got.Type != "state" || got.State != store.SessionStateClosed || got.Reason != "client_closed" {
		t.Fatalf("closed event = %#v", got)
	}

	writeSignalMessage(t, conn, `{"type":"ping","id":99}`)
	var pong signalPongResponse
	decodeJSON(t, string(readSignalMessage(t, conn)), &pong)
	if pong.Type != "pong" || string(pong.ID) != "99" {
		t.Fatalf("pong after close = %#v", pong)
	}
}

func TestSessionSignalServiceErrorsKeepConnectionOpen(t *testing.T) {
	const backendSecret = "secret-session-signal-detail-do-not-leak"
	sess := sessionTestSession()
	fake := newFakeSessionService(sess)
	deps := sessionTestDeps(fake)
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	fake.fail("suspend", fmt.Errorf("%w: already suspended", session.ErrInvalidState))
	fake.fail("close", store.ErrNotFound)
	conn, _, err := dialSignal(t, srv.URL, sess.ID, deps.Token)
	if err != nil {
		t.Fatalf("dial signal: %v", err)
	}
	defer closeSignalConn(t, conn)
	var initial session.Event
	decodeJSON(t, string(readSignalMessage(t, conn)), &initial)

	checkErrorEvent := func(t *testing.T, wantCode string) {
		t.Helper()
		var msg signalErrorResponse
		decodeJSON(t, string(readSignalMessage(t, conn)), &msg)
		if msg.Type != "error" || msg.Code != wantCode || msg.Message == "" {
			t.Fatalf("error event = %#v, want code %q", msg, wantCode)
		}
	}
	checkPing := func(t *testing.T, id string) {
		t.Helper()
		writeSignalMessage(t, conn, `{"type":"ping","id":`+id+`}`)
		var pong signalPongResponse
		decodeJSON(t, string(readSignalMessage(t, conn)), &pong)
		if pong.Type != "pong" || string(pong.ID) != id {
			t.Fatalf("pong = %#v, want id %s", pong, id)
		}
	}

	writeSignalMessage(t, conn, `{"type":"suspend"}`)
	checkErrorEvent(t, "invalid_state")
	checkPing(t, "1")

	writeSignalMessage(t, conn, `{"type":"close"}`)
	checkErrorEvent(t, "not_found")
	checkPing(t, "2")

	fake.fail("suspend", errors.New(backendSecret))
	writeSignalMessage(t, conn, `{"type":"suspend"}`)
	var msg signalErrorResponse
	decodeJSON(t, string(readSignalMessage(t, conn)), &msg)
	if msg.Type != "error" || msg.Code != "internal_error" || msg.Message == "" {
		t.Fatalf("internal error event = %#v", msg)
	}
	if strings.Contains(msg.Message, backendSecret) {
		t.Fatalf("internal error message leaks backend error: %q", msg.Message)
	}
	checkPing(t, "3")
}

func TestSessionSignalBadMessagesAndBitrate(t *testing.T) {
	sess := sessionTestSession()
	fake := newFakeSessionService(sess)
	deps := sessionTestDeps(fake)
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	conn, _, err := dialSignal(t, srv.URL, sess.ID, deps.Token)
	if err != nil {
		t.Fatalf("dial signal: %v", err)
	}
	defer closeSignalConn(t, conn)
	var initial session.Event
	decodeJSON(t, string(readSignalMessage(t, conn)), &initial)

	for _, payload := range []string{`{`, `[]`, `"ping"`, `null`, `{"type":"unknown"}`, `{"type":"ping",`} {
		writeSignalMessage(t, conn, payload)
		var msg signalErrorResponse
		decodeJSON(t, string(readSignalMessage(t, conn)), &msg)
		if msg.Type != "error" || msg.Code != "bad_message" || msg.Message != "invalid message" {
			t.Fatalf("payload %q: error event = %#v", payload, msg)
		}
	}

	writeSignalMessage(t, conn, `{"type":"bitrate_request","id":1}`)
	var msg signalErrorResponse
	decodeJSON(t, string(readSignalMessage(t, conn)), &msg)
	if msg.Type != "error" || msg.Code != "bitrate_not_supported" || msg.Message != "manual bitrate not available in this build" {
		t.Fatalf("bitrate error event = %#v", msg)
	}

	writeSignalMessage(t, conn, `{"type":"ping","id":5}`)
	var pong signalPongResponse
	decodeJSON(t, string(readSignalMessage(t, conn)), &pong)
	if pong.Type != "pong" || string(pong.ID) != "5" {
		t.Fatalf("pong after errors = %#v", pong)
	}
	if calls := append(fake.callsFor("suspend"), fake.callsFor("close")...); len(calls) != 0 {
		t.Fatalf("unexpected suspend/close calls = %#v", calls)
	}
}

func TestSessionSignalClientCloseUnsubscribesWithoutServiceCalls(t *testing.T) {
	sess := sessionTestSession()
	fake := newFakeSessionService(sess)
	deps := sessionTestDeps(fake)
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	conn, _, err := dialSignal(t, srv.URL, sess.ID, deps.Token)
	if err != nil {
		t.Fatalf("dial signal: %v", err)
	}
	var initial session.Event
	decodeJSON(t, string(readSignalMessage(t, conn)), &initial)
	waitForSessionCondition(t, "signal subscribe", func() bool {
		return fake.subscribeCount(sess.ID) == 1
	})

	closeSignalConn(t, conn)
	waitForSessionCondition(t, "signal unsubscribe", func() bool {
		return fake.unsubscribeCount(sess.ID) == 1
	})
	time.Sleep(20 * time.Millisecond)
	if got := fake.unsubscribeCount(sess.ID); got != 1 {
		t.Fatalf("unsubscribe calls = %d, want 1", got)
	}
	if got := len(fake.callsFor("suspend")) + len(fake.callsFor("close")); got != 0 {
		t.Fatalf("suspend/close calls = %d, want 0", got)
	}
	if calls := fake.recordedCalls(); len(calls) != 1 || calls[0].method != "get" {
		t.Fatalf("calls = %#v, want only initial get", calls)
	}
}

func TestSessionSignalHandshakeFailures(t *testing.T) {
	sess := sessionTestSession()
	fake := newFakeSessionService(sess)
	deps := sessionTestDeps(fake)
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	t.Run("missing auth", func(t *testing.T) {
		conn, resp, err := dialSignal(t, srv.URL, sess.ID, "")
		if err == nil {
			conn.CloseNow()
			t.Fatal("dial succeeded without auth, want failure")
		}
		if conn != nil {
			conn.CloseNow()
		}
		if resp == nil {
			t.Fatalf("dial error without HTTP response: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
		if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Fatalf("WWW-Authenticate = %q, want Bearer", got)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		var body errorResponse
		decodeJSON(t, string(mustReadAll(t, resp.Body)), &body)
		if body.Code != "unauthorized" {
			t.Fatalf("body = %#v", body)
		}
	})

	t.Run("wrong token", func(t *testing.T) {
		conn, resp, err := dialSignal(t, srv.URL, sess.ID, "wrong-token")
		if err == nil {
			conn.CloseNow()
			t.Fatal("dial succeeded with wrong token, want failure")
		}
		if resp == nil {
			t.Fatalf("dial error without HTTP response: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("unknown session", func(t *testing.T) {
		conn, resp, err := dialSignal(t, srv.URL, "missing-session", deps.Token)
		if err == nil {
			conn.CloseNow()
			t.Fatal("dial succeeded for unknown session, want failure")
		}
		if resp == nil {
			t.Fatalf("dial error without HTTP response: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		var body errorResponse
		decodeJSON(t, string(mustReadAll(t, resp.Body)), &body)
		if body.Code != "not_found" {
			t.Fatalf("body = %#v", body)
		}
	})

	if got := fake.subscribeCount(sess.ID); got != 0 {
		t.Fatalf("subscribe calls = %d, want 0", got)
	}
}

func TestSessionSignalClosedInitialState(t *testing.T) {
	sess := sessionTestSession()
	sess.State = store.SessionStateClosed
	sess.Reason = "closed_by_client"
	fake := newFakeSessionService(sess)
	deps := sessionTestDeps(fake)
	srv := httptest.NewServer(New(deps))
	defer srv.Close()

	conn, _, err := dialSignal(t, srv.URL, sess.ID, deps.Token)
	if err != nil {
		t.Fatalf("dial signal: %v", err)
	}
	defer closeSignalConn(t, conn)
	var initial session.Event
	decodeJSON(t, string(readSignalMessage(t, conn)), &initial)
	if initial.Type != "state" || initial.State != store.SessionStateClosed || initial.Reason != "closed_by_client" {
		t.Fatalf("initial closed event = %#v", initial)
	}
}

func mustReadAll(t *testing.T, reader io.Reader) []byte {
	t.Helper()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return data
}

func keysOf(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}
