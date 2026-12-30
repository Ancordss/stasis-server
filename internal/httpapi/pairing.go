package httpapi

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultPairingCodeTTL  = 5 * time.Minute
	pairingCodeRandBytes   = 16
	maxPairingRequestBody  = 4096
	pairingCodeURIScheme   = "stasis"
	pairingCodeURIHost     = "pair"
	pairingCodeURIProtocol = "1"
)

type pairingCodeResponse struct {
	Code       string    `json:"code"`
	ExpiresAt  time.Time `json:"expires_at"`
	PairingURI string    `json:"pairing_uri"`
}

type pairingExchangeRequest struct {
	Code string `json:"code"`
}

type pairingExchangeResponse struct {
	Token string `json:"token"`
}

// pairingCodes holds at most one short-lived, single-use code. Issuing a new
// code invalidates the previous one.
type pairingCodes struct {
	mu      sync.Mutex
	code    string
	expires time.Time
	ttl     time.Duration
	now     func() time.Time
}

func newPairingCodes(ttl time.Duration, now func() time.Time) *pairingCodes {
	if ttl <= 0 {
		ttl = defaultPairingCodeTTL
	}
	if now == nil {
		now = time.Now
	}
	return &pairingCodes{ttl: ttl, now: now}
}

func (p *pairingCodes) issue() (string, time.Time, error) {
	raw := make([]byte, pairingCodeRandBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	now := p.now().UTC()
	expires := now.Add(p.ttl)
	p.mu.Lock()
	p.code = code
	p.expires = expires
	p.mu.Unlock()
	return code, expires, nil
}

func (p *pairingCodes) redeem(candidate string) bool {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.code == "" {
		return false
	}
	if p.now().UTC().After(p.expires) {
		p.code = ""
		p.expires = time.Time{}
		return false
	}
	if subtle.ConstantTimeCompare([]byte(candidate), []byte(p.code)) != 1 {
		return false
	}
	p.code = ""
	p.expires = time.Time{}
	return true
}

func (h *handler) handlePairingCodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if h.pairing == nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{
			Code:    "pairing_unavailable",
			Message: "pairing codes are not configured",
		})
		return
	}
	code, expires, err := h.pairing.issue()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{
			Code:    "pairing_unavailable",
			Message: "could not create pairing code",
		})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, pairingCodeResponse{
		Code:       code,
		ExpiresAt:  expires,
		PairingURI: buildPairingURI(r, code, h.deps.TLSFingerprint),
	})
}

func (h *handler) handlePairingCodeExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	req, err := decodePairingExchangeRequest(w, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{
			Code:    "invalid_json",
			Message: "invalid JSON body",
		})
		return
	}
	if h.pairing == nil || !h.pairing.redeem(req.Code) {
		writeJSON(w, http.StatusUnauthorized, errorResponse{
			Code:    "invalid_pairing_code",
			Message: "pairing code is invalid or expired",
		})
		return
	}
	if h.deps.Token == "" {
		writeJSON(w, http.StatusInternalServerError, errorResponse{
			Code:    "pairing_unavailable",
			Message: "server token is not configured",
		})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, pairingExchangeResponse{Token: h.deps.Token})
}

func decodePairingExchangeRequest(w http.ResponseWriter, r *http.Request) (pairingExchangeRequest, error) {
	if r.Body == nil {
		return pairingExchangeRequest{}, errors.New("missing body")
	}
	body := http.MaxBytesReader(w, r.Body, maxPairingRequestBody)
	data, err := io.ReadAll(body)
	if err != nil {
		return pairingExchangeRequest{}, err
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return pairingExchangeRequest{}, errors.New("request body must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var req pairingExchangeRequest
	if err := dec.Decode(&req); err != nil {
		return pairingExchangeRequest{}, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return pairingExchangeRequest{}, errors.New("request body must contain a single JSON object")
	}
	return req, nil
}

func buildPairingURI(r *http.Request, code, tlsFingerprint string) string {
	host := strings.TrimSpace(r.Host)
	if host == "" {
		host = "localhost"
	}
	base := url.URL{Scheme: "https", Host: host}
	query := url.Values{}
	query.Set("v", pairingCodeURIProtocol)
	query.Set("url", base.String())
	query.Set("code", code)
	if fp := strings.ToLower(strings.TrimSpace(tlsFingerprint)); fp != "" {
		query.Set("pin", fp)
	}
	uri := url.URL{
		Scheme:   pairingCodeURIScheme,
		Host:     pairingCodeURIHost,
		RawQuery: query.Encode(),
	}
	return uri.String()
}
