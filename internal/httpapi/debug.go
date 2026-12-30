package httpapi

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"stasis.local/server/internal/logring"
)

type debugLogsResponse struct {
	Entries   []logring.Entry `json:"entries"`
	LatestSeq uint64          `json:"latest_seq"`
	Dropped   uint64          `json:"dropped"`
}

func (h *handler) handleDebugLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if !h.authorized(r) {
		unauthorized(w)
		return
	}
	limit := 200
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1000 {
			writeJSON(w, http.StatusBadRequest, errorResponse{
				Code:    "invalid_limit",
				Message: "limit must be an integer in 1..1000",
			})
			return
		}
		limit = n
	}
	var afterSeq uint64
	if raw := r.URL.Query().Get("after_seq"); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{
				Code:    "invalid_after_seq",
				Message: "after_seq must be a non-negative integer",
			})
			return
		}
		afterSeq = n
	}
	minLevel := slog.LevelDebug
	if raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("level"))); raw != "" {
		switch raw {
		case "debug":
			minLevel = slog.LevelDebug
		case "info":
			minLevel = slog.LevelInfo
		case "warn", "warning":
			minLevel = slog.LevelWarn
		case "error":
			minLevel = slog.LevelError
		default:
			writeJSON(w, http.StatusBadRequest, errorResponse{
				Code:    "invalid_level",
				Message: "level must be debug, info, warn or error",
			})
			return
		}
	}
	if h.deps.Logs == nil {
		writeJSON(w, http.StatusOK, debugLogsResponse{Entries: []logring.Entry{}})
		return
	}
	entries, latest, dropped := h.deps.Logs.Snapshot(limit, afterSeq, minLevel)
	if entries == nil {
		entries = []logring.Entry{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, debugLogsResponse{
		Entries:   entries,
		LatestSeq: latest,
		Dropped:   dropped,
	})
}
