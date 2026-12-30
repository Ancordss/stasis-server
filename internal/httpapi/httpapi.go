// Package httpapi exposes the Stasis Server control HTTP API.
package httpapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/coder/websocket"

	"stasis.local/server/internal/app"
	"stasis.local/server/internal/docker"
	"stasis.local/server/internal/instance"
	"stasis.local/server/internal/logring"
	"stasis.local/server/internal/session"
	"stasis.local/server/internal/store"
)

// Limits are the configured limits that the Server publishes in /v1/status.
type Limits struct {
	MaxConcurrentSessions    int   `json:"max_concurrent_sessions"`
	SessionGraceSeconds      int64 `json:"session_grace_seconds"`
	InactivityTimeoutSeconds int64 `json:"inactivity_timeout_seconds"`
	IdlePauseAfterSeconds    int64 `json:"idle_pause_after_seconds"`
	IdleStopAfterSeconds     int64 `json:"idle_stop_after_seconds"`
	MaxUploadBytes           int64 `json:"max_upload_bytes"`
}

// InstanceService exposes the instance operations used by the HTTP API.
type InstanceService interface {
	ListInstances(ctx context.Context) ([]store.Instance, error)
	GetInstance(ctx context.Context, id string) (store.Instance, error)
	CreateInstance(ctx context.Context, name string) (store.Instance, error)
	DeleteInstance(ctx context.Context, id string) error
	PauseInstance(ctx context.Context, id string) (store.Instance, error)
	ResumeInstance(ctx context.Context, id string) (store.Instance, error)
	StopInstance(ctx context.Context, id string) (store.Instance, error)
}

// AppService exposes the app operations used by the HTTP API.
type AppService interface {
	NewUploadDir() (string, error)
	SubmitInstall(ctx context.Context, instanceID, uploadDir string, files []app.UploadFile, obbs []app.UploadFile) (store.AppInstall, error)
	ListApps(ctx context.Context, instanceID string) ([]store.App, error)
	GetApp(ctx context.Context, instanceID, packageName string) (store.App, error)
	DeleteApp(ctx context.Context, instanceID, packageName string) error
	GetAppInstall(ctx context.Context, instanceID, installID string) (store.AppInstall, error)
	Icon(ctx context.Context, instanceID, packageName string) ([]byte, error)
	RestartInstance(ctx context.Context, instanceID string) (store.Instance, error)
	TrimInstanceMemory(ctx context.Context, instanceID string) (app.MemoryTrimResult, error)
	ForceStopApps(ctx context.Context, instanceID, packageName string) (app.ForceStopResult, error)
	ClearAppData(ctx context.Context, instanceID, packageName string) error
	OpenAppSettings(ctx context.Context, instanceID, packageName string) error
}

// SessionService exposes the App Session operations used by the HTTP API.
type SessionService interface {
	CreateSession(ctx context.Context, instanceID, packageName string, caps session.Capabilities) (store.Session, error)
	GetSession(ctx context.Context, id string) (store.Session, error)
	CloseSession(ctx context.Context, id, reason string) error
	SuspendSession(ctx context.Context, id, reason string) error
	Subscribe(sessionID string) (<-chan session.Event, func())
}

// Deps groups the read-only configuration the API exposes.
type Deps struct {
	Version           string
	TLSFingerprint    string
	UDPPort           int
	UDPHost           string
	DefaultInstanceID string
	Limits            Limits
	Token             string
	Instances         InstanceService
	Apps              AppService
	Sessions          SessionService
	Logs              *logring.Buffer
}

const (
	maxRequestBodyBytes   = 1 << 20
	defaultInstanceName   = "Instance"
	maxUploadFiles        = 64
	maxUploadOBBs         = 64
	uploadCopyBufferBytes = 32 * 1024
	iconCacheControl      = "private, max-age=3600"
	wsWriteTimeout        = 10 * time.Second
	wsOutboundBuffer      = 32
)

type createInstanceRequest struct {
	Name string `json:"name"`
}

type instanceResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	State     string    `json:"state"`
	IsDefault bool      `json:"is_default"`
	CreatedAt time.Time `json:"created_at"`
}

type instanceListResponse struct {
	Instances []instanceResponse `json:"instances"`
}

type appResponse struct {
	InstanceID  string    `json:"instance_id"`
	Package     string    `json:"package"`
	Label       string    `json:"label"`
	VersionCode int64     `json:"version_code"`
	VersionName string    `json:"version_name"`
	IconURL     string    `json:"icon_url"`
	SizeBytes   int64     `json:"size_bytes"`
	InstalledAt time.Time `json:"installed_at"`
}

type appListResponse struct {
	Apps []appResponse `json:"apps"`
}

type appInstallErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type appInstallResponse struct {
	ID         string                   `json:"id"`
	InstanceID string                   `json:"instance_id"`
	State      string                   `json:"state"`
	Package    string                   `json:"package,omitempty"`
	Label      string                   `json:"label,omitempty"`
	Error      *appInstallErrorResponse `json:"error,omitempty"`
	CreatedAt  time.Time                `json:"created_at"`
	UpdatedAt  time.Time                `json:"updated_at"`
}

type statusResponse struct {
	Version           string `json:"version"`
	TLSFingerprint    string `json:"tls_fingerprint,omitempty"`
	UDPPort           int    `json:"udp_port"`
	DefaultInstanceID string `json:"default_instance_id"`
	Limits            Limits `json:"limits"`
}

type healthResponse struct {
	Status string `json:"status"`
}

type errorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type trimMemoryResponse struct {
	MemAvailableBeforeKB int64 `json:"mem_available_before_kb"`
	MemAvailableAfterKB  int64 `json:"mem_available_after_kb"`
	FreedKB              int64 `json:"freed_kb"`
}

type forceStopRequest struct {
	Package string `json:"package"`
}

type forceStopResponse struct {
	Packages []string `json:"packages"`
}

type sessionParamsResponse struct {
	Width            int    `json:"width"`
	Height           int    `json:"height"`
	DPI              int    `json:"dpi"`
	FPS              int    `json:"fps"`
	VideoCodec       string `json:"video_codec"`
	VideoBitrateKbps int    `json:"video_bitrate_kbps"`
	AudioCodec       string `json:"audio_codec"`
}

type sessionResponse struct {
	ID         string                 `json:"id"`
	InstanceID string                 `json:"instance_id"`
	Package    string                 `json:"package"`
	State      string                 `json:"state"`
	SignalURL  string                 `json:"signal_url"`
	UDPPort    int                    `json:"udp_port"`
	UDPHost    string                 `json:"udp_host,omitempty"`
	Params     *sessionParamsResponse `json:"params,omitempty"`
	Reason     string                 `json:"reason,omitempty"`
	CreatedAt  time.Time              `json:"created_at"`
}

type sessionCreatedResponse struct {
	sessionResponse
	SessionSecret string `json:"session_secret"`
}

type sessionErrorResponse struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Details map[string]string `json:"details,omitempty"`
}

type createSessionRequest struct {
	Capabilities session.Capabilities `json:"capabilities"`
}

type signalRequest struct {
	Type string          `json:"type"`
	ID   json.RawMessage `json:"id,omitempty"`
}

type signalPongResponse struct {
	Type string          `json:"type"`
	ID   json.RawMessage `json:"id"`
}

type signalErrorResponse struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type handler struct {
	deps    Deps
	pairing *pairingCodes
}

// New builds the API HTTP handler with the given dependencies.
func New(deps Deps) http.Handler {
	return &handler{
		deps:    deps,
		pairing: newPairingCodes(defaultPairingCodeTTL, time.Now),
	}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/healthz":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
	case "/v1/status":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		if !h.authorized(r) {
			unauthorized(w)
			return
		}
		writeJSON(w, http.StatusOK, statusResponse{
			Version:           h.deps.Version,
			TLSFingerprint:    h.deps.TLSFingerprint,
			UDPPort:           h.deps.UDPPort,
			DefaultInstanceID: h.deps.DefaultInstanceID,
			Limits:            h.deps.Limits,
		})
	case "/v1/instances":
		h.handleInstanceCollection(w, r)
	case "/v1/pairing-codes":
		h.handlePairingCodes(w, r)
	case "/v1/pairing-codes/exchange":
		h.handlePairingCodeExchange(w, r)
	case "/v1/debug/logs":
		h.handleDebugLogs(w, r)
	default:
		if strings.HasPrefix(r.URL.Path, "/v1/instances/") {
			h.handleInstanceResource(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/sessions/") {
			h.handleSessionResource(w, r)
			return
		}
		notFound(w)
	}
}

func (h *handler) handleInstanceCollection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w, "GET, POST")
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireInstanceService(w) {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodGet {
		instances, err := h.deps.Instances.ListInstances(ctx)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		body := instanceListResponse{Instances: make([]instanceResponse, 0, len(instances))}
		for _, inst := range instances {
			body.Instances = append(body.Instances, toInstanceResponse(inst))
		}
		writeJSON(w, http.StatusOK, body)
		return
	}

	req, err := decodeCreateInstanceRequest(w, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{
			Code:    "invalid_json",
			Message: "invalid JSON body",
		})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = defaultInstanceName
	}
	inst, err := h.deps.Instances.CreateInstance(ctx, name)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toInstanceResponse(inst))
}

func (h *handler) handleInstanceResource(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/instances/")
	segments := strings.Split(rest, "/")
	if len(segments) == 0 || segments[0] == "" {
		notFound(w)
		return
	}
	id := segments[0]
	switch len(segments) {
	case 1:
		h.handleInstanceItem(w, r, id)
	case 2:
		switch segments[1] {
		case "pause", "resume", "stop":
			h.handleInstanceAction(w, r, id, segments[1])
		case "restart", "trim-memory", "force-stop":
			h.handleInstanceControl(w, r, id, segments[1])
		case "apps":
			h.handleAppCollection(w, r, id)
		default:
			notFound(w)
		}
	case 3:
		switch segments[1] {
		case "apps":
			if segments[2] == "" {
				notFound(w)
				return
			}
			h.handleAppItem(w, r, id, segments[2])
		case "app-installs":
			if segments[2] == "" {
				notFound(w)
				return
			}
			h.handleAppInstallItem(w, r, id, segments[2])
		default:
			notFound(w)
		}
	case 4:
		if segments[1] == "apps" && segments[2] != "" {
			switch segments[3] {
			case "icon":
				h.handleAppIcon(w, r, id, segments[2])
				return
			case "sessions":
				h.handleSessionCreate(w, r, id, segments[2])
				return
			case "clear-data", "settings":
				h.handleAppControl(w, r, id, segments[2], segments[3])
				return
			}
		}
		notFound(w)
	default:
		notFound(w)
	}
}

func (h *handler) handleInstanceItem(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		methodNotAllowed(w, "GET, DELETE")
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireInstanceService(w) {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodDelete {
		if err := h.deps.Instances.DeleteInstance(ctx, id); err != nil {
			writeServiceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	inst, err := h.deps.Instances.GetInstance(ctx, id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toInstanceResponse(inst))
}

func (h *handler) handleInstanceAction(w http.ResponseWriter, r *http.Request, id, action string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireInstanceService(w) {
		return
	}
	ctx := r.Context()
	var (
		inst store.Instance
		err  error
	)
	switch action {
	case "pause":
		inst, err = h.deps.Instances.PauseInstance(ctx, id)
	case "resume":
		inst, err = h.deps.Instances.ResumeInstance(ctx, id)
	case "stop":
		inst, err = h.deps.Instances.StopInstance(ctx, id)
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toInstanceResponse(inst))
}

func (h *handler) handleInstanceControl(w http.ResponseWriter, r *http.Request, id, action string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireAppService(w) {
		return
	}
	ctx := r.Context()
	switch action {
	case "restart":
		inst, err := h.deps.Apps.RestartInstance(ctx, id)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toInstanceResponse(inst))
	case "trim-memory":
		result, err := h.deps.Apps.TrimInstanceMemory(ctx, id)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, trimMemoryResponse{
			MemAvailableBeforeKB: result.MemAvailableBeforeKB,
			MemAvailableAfterKB:  result.MemAvailableAfterKB,
			FreedKB:              result.FreedKB,
		})
	case "force-stop":
		var req forceStopRequest
		if r.Body != nil && r.ContentLength != 0 {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, errorResponse{
					Code:    "invalid_json",
					Message: "invalid JSON body",
				})
				return
			}
		}
		result, err := h.deps.Apps.ForceStopApps(ctx, id, strings.TrimSpace(req.Package))
		if err != nil {
			writeServiceError(w, err)
			return
		}
		packages := result.Packages
		if packages == nil {
			packages = []string{}
		}
		writeJSON(w, http.StatusOK, forceStopResponse{Packages: packages})
	}
}

func (h *handler) handleAppControl(w http.ResponseWriter, r *http.Request, instanceID, packageName, action string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireAppService(w) {
		return
	}
	ctx := r.Context()
	var err error
	switch action {
	case "clear-data":
		err = h.deps.Apps.ClearAppData(ctx, instanceID, packageName)
	case "settings":
		err = h.deps.Apps.OpenAppSettings(ctx, instanceID, packageName)
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) handleAppCollection(w http.ResponseWriter, r *http.Request, instanceID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w, "GET, POST")
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireAppService(w) {
		return
	}
	if r.Method == http.MethodPost {
		h.handleSubmitInstall(w, r, instanceID)
		return
	}
	apps, err := h.deps.Apps.ListApps(r.Context(), instanceID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	body := appListResponse{Apps: make([]appResponse, 0, len(apps))}
	for _, item := range apps {
		body.Apps = append(body.Apps, toAppResponse(item))
	}
	writeJSON(w, http.StatusOK, body)
}

func (h *handler) handleSubmitInstall(w http.ResponseWriter, r *http.Request, instanceID string) {
	body := r.Body
	if body == nil {
		body = http.NoBody
	}
	r.Body = http.MaxBytesReader(w, body, h.deps.Limits.MaxUploadBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{
			Code:    "invalid_multipart",
			Message: "request must be multipart/form-data",
		})
		return
	}
	uploadDir, err := h.deps.Apps.NewUploadDir()
	if err != nil {
		removeUploadDir(uploadDir)
		writeServiceError(w, err)
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			removeUploadDir(uploadDir)
		}
	}()
	var (
		files []app.UploadFile
		obbs  []app.UploadFile
	)
	seen := make(map[string]struct{})
	buf := make([]byte, uploadCopyBufferBytes)
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if isMaxBytesError(err) {
				writePayloadTooLarge(w)
				return
			}
			writeJSON(w, http.StatusBadRequest, errorResponse{
				Code:    "invalid_multipart",
				Message: "invalid multipart body",
			})
			return
		}
		field := part.FormName()
		if field != "files" && field != "obb" {
			_ = part.Close()
			writeInvalidUpload(w, "unknown multipart field")
			return
		}
		filename := part.FileName()
		if filename == "" {
			_ = part.Close()
			writeInvalidUpload(w, "file part must include a filename")
			return
		}
		name, ok := safeUploadName(filename)
		if !ok {
			_ = part.Close()
			writeInvalidUpload(w, "invalid upload filename")
			return
		}
		if _, dup := seen[name]; dup {
			_ = part.Close()
			writeInvalidUpload(w, "duplicate upload filename")
			return
		}
		if field == "files" && len(files) >= maxUploadFiles {
			_ = part.Close()
			writeInvalidUpload(w, "too many files")
			return
		}
		if field == "obb" && len(obbs) >= maxUploadOBBs {
			_ = part.Close()
			writeInvalidUpload(w, "too many obb files")
			return
		}
		seen[name] = struct{}{}
		dstPath := filepath.Join(uploadDir, name)
		dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			_ = part.Close()
			writeServiceError(w, err)
			return
		}
		_, copyErr := io.CopyBuffer(dst, part, buf)
		closeErr := dst.Close()
		_ = part.Close()
		if copyErr != nil {
			if isMaxBytesError(copyErr) {
				writePayloadTooLarge(w)
				return
			}
			writeServiceError(w, copyErr)
			return
		}
		if closeErr != nil {
			writeServiceError(w, closeErr)
			return
		}
		upload := app.UploadFile{Name: name, Path: dstPath}
		if field == "files" {
			files = append(files, upload)
		} else {
			obbs = append(obbs, upload)
		}
	}
	if len(files) == 0 {
		writeInvalidUpload(w, "at least one files upload is required")
		return
	}
	install, err := h.deps.Apps.SubmitInstall(r.Context(), instanceID, uploadDir, files, obbs)
	if err != nil {
		removeUploadDir(uploadDir)
		writeServiceError(w, err)
		return
	}
	handedOff = true
	writeJSON(w, http.StatusAccepted, toAppInstallResponse(install))
}

func (h *handler) handleAppItem(w http.ResponseWriter, r *http.Request, instanceID, packageName string) {
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		methodNotAllowed(w, "GET, DELETE")
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireAppService(w) {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodDelete {
		if err := h.deps.Apps.DeleteApp(ctx, instanceID, packageName); err != nil {
			writeServiceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	item, err := h.deps.Apps.GetApp(ctx, instanceID, packageName)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toAppResponse(item))
}

func (h *handler) handleAppIcon(w http.ResponseWriter, r *http.Request, instanceID, packageName string) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireAppService(w) {
		return
	}
	data, err := h.deps.Apps.Icon(r.Context(), instanceID, packageName)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", iconCacheControl)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *handler) handleAppInstallItem(w http.ResponseWriter, r *http.Request, instanceID, installID string) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireAppService(w) {
		return
	}
	install, err := h.deps.Apps.GetAppInstall(r.Context(), instanceID, installID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toAppInstallResponse(install))
}

func (h *handler) handleSessionResource(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/sessions/")
	segments := strings.Split(rest, "/")
	if len(segments) == 0 || segments[0] == "" {
		notFound(w)
		return
	}
	id := segments[0]
	switch len(segments) {
	case 1:
		h.handleSessionItem(w, r, id)
	case 2:
		if segments[1] == "signal" {
			h.handleSessionSignal(w, r, id)
			return
		}
		notFound(w)
	default:
		notFound(w)
	}
}

func (h *handler) handleSessionCreate(w http.ResponseWriter, r *http.Request, instanceID, packageName string) {
	if strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f") {
		notFound(w)
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireSessionService(w) {
		return
	}
	caps, err := decodeCreateSessionRequest(w, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{
			Code:    "invalid_json",
			Message: "invalid JSON body",
		})
		return
	}
	sess, err := h.deps.Sessions.CreateSession(r.Context(), instanceID, packageName, caps)
	if err != nil {
		writeSessionError(w, err)
		return
	}
	resp := sessionCreatedResponse{
		sessionResponse: toSessionResponse(sess, h.deps.UDPPort, h.deps.UDPHost),
		SessionSecret:   sess.Secret,
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (h *handler) handleSessionItem(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		methodNotAllowed(w, "GET, DELETE")
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireSessionService(w) {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodDelete {
		if err := h.deps.Sessions.CloseSession(ctx, id, "closed_by_client"); err != nil {
			writeSessionError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	sess, err := h.deps.Sessions.GetSession(ctx, id)
	if err != nil {
		writeSessionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toSessionResponse(sess, h.deps.UDPPort, h.deps.UDPHost))
}

func (h *handler) handleSessionSignal(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	if !h.requireSessionService(w) {
		return
	}
	// Subscribe before taking the initial snapshot so a state transition
	// (for example a UDP HELLO reactivating a suspended session) that races
	// with the WebSocket upgrade is either reflected in the snapshot or queued
	// as an event, never dropped in the gap between them.
	events, unsub := h.deps.Sessions.Subscribe(id)
	sess, err := h.deps.Sessions.GetSession(r.Context(), id)
	if err != nil {
		if unsub != nil {
			unsub()
		}
		writeSessionError(w, err)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		if unsub != nil {
			unsub()
		}
		slog.Default().Error("httpapi: websocket accept failed", "err", err)
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	h.runSessionSignal(r, conn, id, sess, events, unsub)
}

func (h *handler) runSessionSignal(
	r *http.Request,
	conn *websocket.Conn,
	id string,
	sess store.Session,
	events <-chan session.Event,
	unsub func(),
) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	if unsub != nil {
		defer unsub()
	}

	initial := session.Event{
		Type:   "state",
		State:  sess.State,
		Reason: sess.Reason,
		Params: sessionParamsToSession(sessionParamsFromStore(sess)),
	}
	initialJSON, err := json.Marshal(initial)
	if err != nil {
		slog.Default().Error("httpapi: encode initial session state failed", "err", err)
		return
	}

	outbound := make(chan []byte, wsOutboundBuffer)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		if !writeWSMessage(ctx, conn, initialJSON) {
			cancel()
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-outbound:
				if !writeWSMessage(ctx, conn, msg) {
					cancel()
					return
				}
			case ev, ok := <-events:
				if !ok {
					events = nil
					continue
				}
				data, err := json.Marshal(ev)
				if err != nil {
					slog.Default().Error("httpapi: encode session event failed", "err", err)
					continue
				}
				if !writeWSMessage(ctx, conn, data) {
					cancel()
					return
				}
			}
		}
	}()

	for {
		msgType, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		if msgType != websocket.MessageText {
			h.sendSignalError(ctx, outbound, "bad_message", "invalid message")
			continue
		}
		h.handleSignalMessage(ctx, outbound, id, data)
	}

	cancel()
	<-writerDone
}

func (h *handler) requireAppService(w http.ResponseWriter) bool {
	if h.deps.Apps == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{
			Code:    "service_unavailable",
			Message: "app service unavailable",
		})
		return false
	}
	return true
}

func (h *handler) requireSessionService(w http.ResponseWriter) bool {
	if h.deps.Sessions == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{
			Code:    "service_unavailable",
			Message: "session service unavailable",
		})
		return false
	}
	return true
}

func (h *handler) handleSignalMessage(ctx context.Context, outbound chan<- []byte, id string, data []byte) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		h.sendSignalError(ctx, outbound, "bad_message", "invalid message")
		return
	}
	var req signalRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		h.sendSignalError(ctx, outbound, "bad_message", "invalid message")
		return
	}
	switch req.Type {
	case "ping":
		h.sendSignalMessage(ctx, outbound, signalPongResponse{Type: "pong", ID: req.ID})
	case "suspend":
		if err := h.deps.Sessions.SuspendSession(ctx, id, "client_suspend"); err != nil {
			h.sendSignalServiceError(ctx, outbound, err)
		}
	case "close":
		if err := h.deps.Sessions.CloseSession(ctx, id, "client_closed"); err != nil {
			h.sendSignalServiceError(ctx, outbound, err)
		}
	case "bitrate_request":
		h.sendSignalError(ctx, outbound, "bitrate_not_supported", "manual bitrate not available in this build")
	default:
		h.sendSignalError(ctx, outbound, "bad_message", "invalid message")
	}
}

func (h *handler) sendSignalServiceError(ctx context.Context, outbound chan<- []byte, err error) {
	code := "internal_error"
	message := err.Error()
	switch {
	case errors.Is(err, session.ErrInvalidState):
		code = "invalid_state"
	case errors.Is(err, store.ErrNotFound):
		code = "not_found"
	default:
		slog.Default().Error("httpapi: session signal operation failed", "err", err)
		message = "internal server error"
	}
	h.sendSignalError(ctx, outbound, code, message)
}

func (h *handler) sendSignalError(ctx context.Context, outbound chan<- []byte, code, message string) {
	h.sendSignalMessage(ctx, outbound, signalErrorResponse{
		Type:    "error",
		Code:    code,
		Message: message,
	})
}

func (h *handler) sendSignalMessage(ctx context.Context, outbound chan<- []byte, msg any) {
	data, err := json.Marshal(msg)
	if err != nil {
		slog.Default().Error("httpapi: encode session signal message failed", "err", err)
		return
	}
	select {
	case outbound <- data:
	case <-ctx.Done():
	}
}

func writeWSMessage(ctx context.Context, conn *websocket.Conn, msg []byte) bool {
	writeCtx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, msg) == nil
}

func (h *handler) requireInstanceService(w http.ResponseWriter) bool {
	if h.deps.Instances == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{
			Code:    "service_unavailable",
			Message: "instance service unavailable",
		})
		return false
	}
	return true
}

func decodeCreateSessionRequest(w http.ResponseWriter, r *http.Request) (session.Capabilities, error) {
	if r.Body == nil {
		return session.Capabilities{}, nil
	}
	body := http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	data, err := io.ReadAll(body)
	if err != nil {
		return session.Capabilities{}, err
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return session.Capabilities{}, nil
	}
	if trimmed[0] != '{' {
		return session.Capabilities{}, errors.New("request body must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var req createSessionRequest
	if err := dec.Decode(&req); err != nil {
		return session.Capabilities{}, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return session.Capabilities{}, errors.New("request body must contain a single JSON object")
	}
	return req.Capabilities, nil
}

func toSessionResponse(sess store.Session, udpPort int, udpHost string) sessionResponse {
	return sessionResponse{
		ID:         sess.ID,
		InstanceID: sess.InstanceID,
		Package:    sess.Package,
		State:      sess.State,
		SignalURL:  "/v1/sessions/" + url.PathEscape(sess.ID) + "/signal",
		UDPPort:    udpPort,
		UDPHost:    udpHost,
		Params:     sessionParamsFromStore(sess),
		Reason:     sess.Reason,
		CreatedAt:  sess.CreatedAt.UTC(),
	}
}

func sessionParamsFromStore(sess store.Session) *sessionParamsResponse {
	if sess.Width <= 0 {
		return nil
	}
	return &sessionParamsResponse{
		Width:            sess.Width,
		Height:           sess.Height,
		DPI:              sess.DPI,
		FPS:              sess.FPS,
		VideoCodec:       sess.VideoCodec,
		VideoBitrateKbps: sess.VideoBitrateKbps,
		AudioCodec:       sess.AudioCodec,
	}
}

func sessionParamsToSession(params *sessionParamsResponse) *session.Params {
	if params == nil {
		return nil
	}
	return &session.Params{
		Width:            params.Width,
		Height:           params.Height,
		DPI:              params.DPI,
		FPS:              params.FPS,
		VideoCodec:       params.VideoCodec,
		VideoBitrateKbps: params.VideoBitrateKbps,
		AudioCodec:       params.AudioCodec,
	}
}

func writeSessionError(w http.ResponseWriter, err error) {
	var exists *session.SessionExistsError
	switch {
	case errors.As(err, &exists):
		resp := sessionErrorResponse{
			Code:    "session_already_exists",
			Message: err.Error(),
		}
		if exists.ID != "" {
			resp.Details = map[string]string{"session_id": exists.ID}
		}
		writeJSON(w, http.StatusConflict, resp)
	case errors.Is(err, session.ErrAlreadyExists):
		writeJSON(w, http.StatusConflict, sessionErrorResponse{
			Code:    "session_already_exists",
			Message: "session already exists",
		})
	case errors.Is(err, session.ErrMaxConcurrent):
		writeJSON(w, http.StatusConflict, sessionErrorResponse{
			Code:    "max_concurrent_sessions",
			Message: err.Error(),
		})
	case errors.Is(err, session.ErrInvalidCapabilities):
		writeJSON(w, http.StatusUnprocessableEntity, sessionErrorResponse{
			Code:    "invalid_capabilities",
			Message: err.Error(),
		})
	case errors.Is(err, session.ErrNotStarted):
		writeJSON(w, http.StatusServiceUnavailable, sessionErrorResponse{
			Code:    "service_unavailable",
			Message: err.Error(),
		})
	case errors.Is(err, store.ErrNotFound):
		notFound(w)
	default:
		slog.Default().Error("httpapi: session operation failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{
			Code:    "internal_error",
			Message: "internal server error",
		})
	}
}

func decodeCreateInstanceRequest(w http.ResponseWriter, r *http.Request) (createInstanceRequest, error) {
	var req createInstanceRequest
	if r.Body == nil {
		return req, nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			return req, nil
		}
		return createInstanceRequest{}, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return createInstanceRequest{}, errors.New("request body must contain a single JSON object")
	}
	return req, nil
}

func toInstanceResponse(inst store.Instance) instanceResponse {
	return instanceResponse{
		ID:        inst.ID,
		Name:      inst.Name,
		State:     inst.State,
		IsDefault: inst.IsDefault,
		CreatedAt: inst.CreatedAt.UTC(),
	}
}

func toAppResponse(item store.App) appResponse {
	return appResponse{
		InstanceID:  item.InstanceID,
		Package:     item.Package,
		Label:       item.Label,
		VersionCode: item.VersionCode,
		VersionName: item.VersionName,
		IconURL:     "/v1/instances/" + url.PathEscape(item.InstanceID) + "/apps/" + url.PathEscape(item.Package) + "/icon",
		SizeBytes:   item.SizeBytes,
		InstalledAt: item.InstalledAt.UTC(),
	}
}

func toAppInstallResponse(install store.AppInstall) appInstallResponse {
	resp := appInstallResponse{
		ID:         install.ID,
		InstanceID: install.InstanceID,
		State:      install.State,
		Package:    install.Package,
		Label:      install.Label,
		CreatedAt:  install.CreatedAt.UTC(),
		UpdatedAt:  install.UpdatedAt.UTC(),
	}
	if install.ErrorCode != "" {
		resp.Error = &appInstallErrorResponse{
			Code:    install.ErrorCode,
			Message: install.ErrorMessage,
		}
	}
	return resp
}

func safeUploadName(filename string) (string, bool) {
	normalized := strings.ReplaceAll(filename, "\\", "/")
	name := path.Base(normalized)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return "", false
	}
	return name, true
}

func removeUploadDir(dir string) {
	if dir == "" {
		return
	}
	cleaned := filepath.Clean(dir)
	if cleaned == "." || cleaned == string(filepath.Separator) || cleaned == filepath.VolumeName(cleaned)+string(filepath.Separator) {
		return
	}
	_ = os.RemoveAll(cleaned)
}

func isMaxBytesError(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

func writePayloadTooLarge(w http.ResponseWriter) {
	writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{
		Code:    "payload_too_large",
		Message: "upload exceeds maximum allowed size",
	})
}

func writeInvalidUpload(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusUnprocessableEntity, errorResponse{
		Code:    "invalid_upload",
		Message: message,
	})
}

func writeServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, app.ErrInvalidUpload):
		writeJSON(w, http.StatusUnprocessableEntity, errorResponse{
			Code:    "invalid_upload",
			Message: err.Error(),
		})
	case errors.Is(err, app.ErrNoIcon):
		notFound(w)
	case errors.Is(err, store.ErrNotFound), errors.Is(err, docker.ErrNotFound):
		notFound(w)
	case errors.Is(err, store.ErrDefaultInstance):
		writeJSON(w, http.StatusConflict, errorResponse{
			Code:    "default_instance",
			Message: "cannot delete default instance",
		})
	case errors.Is(err, instance.ErrInvalidState):
		writeJSON(w, http.StatusConflict, errorResponse{
			Code:    "invalid_state",
			Message: "instance is not in a valid state for this operation",
		})
	default:
		slog.Default().Error("httpapi: instance operation failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{
			Code:    "internal_error",
			Message: "internal server error",
		})
	}
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, errorResponse{
		Code:    "not_found",
		Message: "not found",
	})
}

func (h *handler) authorized(r *http.Request) bool {
	if h.deps.Token == "" {
		return false
	}
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	header := values[0]
	const scheme = "bearer"
	if len(header) <= len(scheme) || header[len(scheme)] != ' ' {
		return false
	}
	if !strings.EqualFold(header[:len(scheme)], scheme) {
		return false
	}
	token := header[len(scheme)+1:]
	if token == "" || strings.IndexFunc(token, unicode.IsSpace) >= 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(h.deps.Token)) == 1
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSON(w, http.StatusMethodNotAllowed, errorResponse{
		Code:    "method_not_allowed",
		Message: "method not allowed",
	})
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeJSON(w, http.StatusUnauthorized, errorResponse{
		Code:    "unauthorized",
		Message: "missing or invalid bearer token",
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
