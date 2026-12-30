package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openSessionsTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestSessionsMigrationV3IdempotentAndPreservesRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stasis.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var applied int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 3`).Scan(&applied); err != nil {
		t.Fatalf("query migration v3: %v", err)
	}
	if applied != 1 {
		t.Fatalf("migration v3 applied = %d, want 1", applied)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != len(migrations) {
		t.Fatalf("applied migrations = %d, want %d", applied, len(migrations))
	}

	var objects int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE (type = 'table' AND name = 'sessions') OR (type = 'index' AND name IN ('sessions_instance','sessions_state'))`).Scan(&objects); err != nil {
		t.Fatalf("query schema v3: %v", err)
	}
	if objects != 3 {
		t.Fatalf("schema v3 objects = %d, want 3", objects)
	}

	instanceID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	session, err := s.CreateSession(ctx, instanceID, "com.example.stream", "secret")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen Open: %v", err)
	}
	defer s.Close()

	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 3`).Scan(&applied); err != nil {
		t.Fatalf("query migration v3 after reopen: %v", err)
	}
	if applied != 1 {
		t.Fatalf("migration v3 after reopen = %d, want 1", applied)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations after reopen: %v", err)
	}
	if applied != len(migrations) {
		t.Fatalf("migrations after reopen = %d, want %d", applied, len(migrations))
	}

	got, err := s.GetSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("GetSession after reopen: %v", err)
	}
	if got.ID != session.ID || got.InstanceID != instanceID || got.Package != "com.example.stream" || got.Secret != "secret" || got.State != SessionStatePreparing {
		t.Fatalf("session after reopen divergent: got=%+v want=%+v", got, session)
	}
}

func TestSessionCreateGetDefaultsAndMissing(t *testing.T) {
	ctx := context.Background()
	s := openSessionsTestStore(t)

	instanceID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}

	invalidCases := []struct {
		name       string
		instanceID string
		pkg        string
		secret     string
	}{
		{"all empty", "", "", ""},
		{"empty instance", "", "com.example.stream", "secret"},
		{"whitespace instance", "   ", "com.example.stream", "secret"},
		{"empty package", instanceID, "", "secret"},
		{"whitespace package", instanceID, " \t ", "secret"},
		{"empty secret", instanceID, "com.example.stream", ""},
		{"whitespace secret", instanceID, "com.example.stream", "  "},
	}
	for _, tc := range invalidCases {
		if _, err := s.CreateSession(ctx, tc.instanceID, tc.pkg, tc.secret); err == nil {
			t.Fatalf("CreateSession %s: want error", tc.name)
		}
	}

	if _, err := s.CreateSession(ctx, "does-not-exist", "com.example.stream", "secret"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateSession missing instance error = %v, want ErrNotFound", err)
	}

	before := time.Now().UTC()
	session, err := s.CreateSession(ctx, instanceID, "com.example.stream", "s3cr3t")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	after := time.Now().UTC()

	if !uuidV4Re.MatchString(session.ID) {
		t.Fatalf("CreateSession ID = %q, want UUID v4", session.ID)
	}
	if session.InstanceID != instanceID || session.Package != "com.example.stream" || session.Secret != "s3cr3t" {
		t.Fatalf("CreateSession fields divergent: %+v", session)
	}
	if session.State != SessionStatePreparing {
		t.Fatalf("CreateSession State = %q, want %q", session.State, SessionStatePreparing)
	}
	if session.Reason != "" || session.Width != 0 || session.Height != 0 || session.DPI != 0 || session.FPS != 0 || session.VideoCodec != "" || session.VideoBitrateKbps != 0 || session.AudioCodec != "" {
		t.Fatalf("CreateSession defaults divergent: %+v", session)
	}
	if session.CreatedAt.IsZero() || session.CreatedAt.Location() != time.UTC || session.CreatedAt.Before(before.Add(-time.Second)) || session.CreatedAt.After(after.Add(time.Second)) {
		t.Fatalf("CreateSession unexpected CreatedAt: %v", session.CreatedAt)
	}
	if session.UpdatedAt.IsZero() || session.UpdatedAt.Location() != time.UTC || session.UpdatedAt.Before(before.Add(-time.Second)) || session.UpdatedAt.After(after.Add(time.Second)) {
		t.Fatalf("CreateSession unexpected UpdatedAt: %v", session.UpdatedAt)
	}

	var reasonIsNull int
	if err := s.db.QueryRow(`SELECT reason IS NULL FROM sessions WHERE id = ?`, session.ID).Scan(&reasonIsNull); err != nil {
		t.Fatalf("query reason NULL: %v", err)
	}
	if reasonIsNull != 1 {
		t.Fatalf("reason NULL on creation = %d, want 1", reasonIsNull)
	}

	got, err := s.GetSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.ID != session.ID || got.InstanceID != session.InstanceID || got.Package != session.Package || got.State != session.State ||
		got.Secret != session.Secret || got.Reason != session.Reason || got.Width != session.Width || got.Height != session.Height ||
		got.DPI != session.DPI || got.FPS != session.FPS || got.VideoCodec != session.VideoCodec ||
		got.VideoBitrateKbps != session.VideoBitrateKbps || got.AudioCodec != session.AudioCodec {
		t.Fatalf("GetSession divergent: got=%+v want=%+v", got, session)
	}
	if !got.CreatedAt.Equal(session.CreatedAt) || !got.UpdatedAt.Equal(session.UpdatedAt) || got.CreatedAt.Location() != time.UTC || got.UpdatedAt.Location() != time.UTC {
		t.Fatalf("GetSession timestamps divergent: got=%v/%v want=%v/%v", got.CreatedAt, got.UpdatedAt, session.CreatedAt, session.UpdatedAt)
	}

	if _, err := s.GetSession(ctx, "does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSession missing error = %v, want ErrNotFound", err)
	}
}

func TestUpdateSessionStateTransitionsAndValidation(t *testing.T) {
	ctx := context.Background()
	s := openSessionsTestStore(t)

	instanceID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	session, err := s.CreateSession(ctx, instanceID, "com.example.stream", "secret")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	steps := []struct {
		state  string
		reason string
	}{
		{SessionStateActive, "streaming started"},
		{SessionStateSuspended, "user pause"},
		{SessionStateActive, ""},
		{SessionStateClosed, "normal end"},
	}
	lastUpdated := session.UpdatedAt
	for _, step := range steps {
		if err := s.UpdateSessionState(ctx, session.ID, step.state, step.reason); err != nil {
			t.Fatalf("UpdateSessionState %s: %v", step.state, err)
		}
		got, err := s.GetSession(ctx, session.ID)
		if err != nil {
			t.Fatalf("GetSession after %s: %v", step.state, err)
		}
		if got.State != step.state || got.Reason != step.reason {
			t.Fatalf("UpdateSessionState %s: state=%q reason=%q, want state=%q reason=%q", step.state, got.State, got.Reason, step.state, step.reason)
		}
		if got.UpdatedAt.Before(lastUpdated) {
			t.Fatalf("UpdatedAt regressed from %v to %v", lastUpdated, got.UpdatedAt)
		}
		lastUpdated = got.UpdatedAt

		var reasonIsNull int
		if err := s.db.QueryRow(`SELECT reason IS NULL FROM sessions WHERE id = ?`, session.ID).Scan(&reasonIsNull); err != nil {
			t.Fatalf("query reason NULL: %v", err)
		}
		wantNull := 0
		if step.reason == "" {
			wantNull = 1
		}
		if reasonIsNull != wantNull {
			t.Fatalf("UpdateSessionState %s: reason NULL = %d, want %d", step.state, reasonIsNull, wantNull)
		}
	}

	beforeInvalid, err := s.GetSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("GetSession before invalid state: %v", err)
	}
	for _, bad := range []string{"", "running", "unknown"} {
		if err := s.UpdateSessionState(ctx, session.ID, bad, "x"); err == nil {
			t.Fatalf("UpdateSessionState invalid state %q: want error", bad)
		}
	}
	afterInvalid, err := s.GetSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("GetSession after invalid state: %v", err)
	}
	if afterInvalid.State != beforeInvalid.State || afterInvalid.Reason != beforeInvalid.Reason {
		t.Fatalf("invalid state altered the session: got=%+v want=%+v", afterInvalid, beforeInvalid)
	}

	if err := s.UpdateSessionState(ctx, "does-not-exist", SessionStateActive, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateSessionState missing error = %v, want ErrNotFound", err)
	}
}

func TestUpdateSessionParamsValidationAndPersistence(t *testing.T) {
	ctx := context.Background()
	s := openSessionsTestStore(t)

	instanceID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	session, err := s.CreateSession(ctx, instanceID, "com.example.stream", "secret")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	valid := struct {
		width, height, dpi, fps, bitrate int
		videoCodec, audioCodec           string
	}{1080, 2400, 420, 60, 8000, "h264", "opus"}

	type params struct {
		width, height, dpi, fps, bitrate int
		videoCodec, audioCodec           string
	}
	invalid := []struct {
		name string
		p    params
	}{
		{"zero width", params{0, valid.height, valid.dpi, valid.fps, valid.bitrate, valid.videoCodec, valid.audioCodec}},
		{"negative width", params{-1, valid.height, valid.dpi, valid.fps, valid.bitrate, valid.videoCodec, valid.audioCodec}},
		{"zero height", params{valid.width, 0, valid.dpi, valid.fps, valid.bitrate, valid.videoCodec, valid.audioCodec}},
		{"negative height", params{valid.width, -10, valid.dpi, valid.fps, valid.bitrate, valid.videoCodec, valid.audioCodec}},
		{"zero dpi", params{valid.width, valid.height, 0, valid.fps, valid.bitrate, valid.videoCodec, valid.audioCodec}},
		{"zero fps", params{valid.width, valid.height, valid.dpi, 0, valid.bitrate, valid.videoCodec, valid.audioCodec}},
		{"zero bitrate", params{valid.width, valid.height, valid.dpi, valid.fps, 0, valid.videoCodec, valid.audioCodec}},
		{"negative bitrate", params{valid.width, valid.height, valid.dpi, valid.fps, -1, valid.videoCodec, valid.audioCodec}},
		{"empty videoCodec", params{valid.width, valid.height, valid.dpi, valid.fps, valid.bitrate, "", valid.audioCodec}},
		{"empty audioCodec", params{valid.width, valid.height, valid.dpi, valid.fps, valid.bitrate, valid.videoCodec, ""}},
		{"whitespace videoCodec", params{valid.width, valid.height, valid.dpi, valid.fps, valid.bitrate, "  ", valid.audioCodec}},
	}
	for _, tc := range invalid {
		if err := s.UpdateSessionParams(ctx, session.ID, tc.p.width, tc.p.height, tc.p.dpi, tc.p.fps, tc.p.bitrate, tc.p.videoCodec, tc.p.audioCodec); err == nil {
			t.Fatalf("UpdateSessionParams %s: want error", tc.name)
		}
	}

	untouched, err := s.GetSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("GetSession after invalid params: %v", err)
	}
	if untouched.Width != 0 || untouched.Height != 0 || untouched.DPI != 0 || untouched.FPS != 0 || untouched.VideoBitrateKbps != 0 || untouched.VideoCodec != "" || untouched.AudioCodec != "" {
		t.Fatalf("invalid params altered the session: %+v", untouched)
	}

	if err := s.UpdateSessionParams(ctx, session.ID, valid.width, valid.height, valid.dpi, valid.fps, valid.bitrate, valid.videoCodec, valid.audioCodec); err != nil {
		t.Fatalf("valid UpdateSessionParams: %v", err)
	}
	got, err := s.GetSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("GetSession after params: %v", err)
	}
	if got.Width != valid.width || got.Height != valid.height || got.DPI != valid.dpi || got.FPS != valid.fps ||
		got.VideoBitrateKbps != valid.bitrate || got.VideoCodec != valid.videoCodec || got.AudioCodec != valid.audioCodec {
		t.Fatalf("persisted params divergent: %+v", got)
	}
	if got.UpdatedAt.Before(session.UpdatedAt) {
		t.Fatalf("UpdatedAt regressed from %v to %v", session.UpdatedAt, got.UpdatedAt)
	}

	if err := s.UpdateSessionParams(ctx, "does-not-exist", valid.width, valid.height, valid.dpi, valid.fps, valid.bitrate, valid.videoCodec, valid.audioCodec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateSessionParams missing error = %v, want ErrNotFound", err)
	}
}

func TestListActiveSessionsFiltersOrdersAndExcludesClosed(t *testing.T) {
	ctx := context.Background()
	s := openSessionsTestStore(t)

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	second, err := s.CreateInstance(ctx, "secondary")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	empty, err := s.ListActiveSessions(ctx, defaultID)
	if err != nil {
		t.Fatalf("empty ListActiveSessions: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty ListActiveSessions = %#v, want non-nil empty slice", empty)
	}
	unknown, err := s.ListActiveSessions(ctx, "does-not-exist")
	if err != nil {
		t.Fatalf("ListActiveSessions missing instance: %v", err)
	}
	if unknown == nil || len(unknown) != 0 {
		t.Fatalf("ListActiveSessions missing instance = %#v, want non-nil empty slice", unknown)
	}

	newSession := func(instanceID string) Session {
		t.Helper()
		sess, err := s.CreateSession(ctx, instanceID, "com.example.stream", "secret")
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		return sess
	}
	preparing := newSession(defaultID)
	active := newSession(defaultID)
	suspended := newSession(defaultID)
	closed := newSession(defaultID)
	otherInstance := newSession(second.ID)

	if err := s.UpdateSessionState(ctx, active.ID, SessionStateActive, ""); err != nil {
		t.Fatalf("activate session: %v", err)
	}
	if err := s.UpdateSessionState(ctx, suspended.ID, SessionStateSuspended, "pause"); err != nil {
		t.Fatalf("suspend session: %v", err)
	}
	if err := s.UpdateSessionState(ctx, closed.ID, SessionStateClosed, "end"); err != nil {
		t.Fatalf("close session: %v", err)
	}
	if err := s.UpdateSessionState(ctx, otherInstance.ID, SessionStateActive, ""); err != nil {
		t.Fatalf("activate secondary session: %v", err)
	}

	tieTime := "2026-01-01T00:00:01Z"
	laterTime := "2026-01-01T00:00:02Z"
	closedEarlier := "2025-12-31T23:59:59Z"
	for id, ts := range map[string]string{
		preparing.ID: tieTime,
		suspended.ID: tieTime,
		active.ID:    laterTime,
		closed.ID:    closedEarlier,
	} {
		if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET created_at = ? WHERE id = ?`, ts, id); err != nil {
			t.Fatalf("adjust created_at of %s: %v", id, err)
		}
	}

	got, err := s.ListActiveSessions(ctx, defaultID)
	if err != nil {
		t.Fatalf("ListActiveSessions default: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("ListActiveSessions default = %d, want 3 (list=%+v)", len(got), got)
	}
	wantIDs := []string{preparing.ID, suspended.ID}
	if wantIDs[1] < wantIDs[0] {
		wantIDs[0], wantIDs[1] = wantIDs[1], wantIDs[0]
	}
	wantIDs = append(wantIDs, active.ID)
	for i, wantID := range wantIDs {
		if got[i].ID != wantID {
			t.Fatalf("ListActiveSessions[%d].ID = %q, want %q (order=%v)", i, got[i].ID, wantID, wantIDs)
		}
	}
	for _, sess := range got {
		if sess.InstanceID != defaultID {
			t.Fatalf("ListActiveSessions mixed instances: %+v", sess)
		}
		if sess.State == SessionStateClosed {
			t.Fatalf("ListActiveSessions included closed session: %+v", sess)
		}
	}

	other, err := s.ListActiveSessions(ctx, second.ID)
	if err != nil {
		t.Fatalf("ListActiveSessions secondary: %v", err)
	}
	if len(other) != 1 || other[0].ID != otherInstance.ID {
		t.Fatalf("ListActiveSessions secondary = %+v, want only %s", other, otherInstance.ID)
	}

	closedGot, err := s.GetSession(ctx, closed.ID)
	if err != nil {
		t.Fatalf("GetSession closed: %v", err)
	}
	if closedGot.State != SessionStateClosed {
		t.Fatalf("closed session State = %q, want %q", closedGot.State, SessionStateClosed)
	}
}

func TestCloseIncompleteSessions(t *testing.T) {
	ctx := context.Background()
	s := openSessionsTestStore(t)

	if err := s.CloseIncompleteSessions(ctx); err != nil {
		t.Fatalf("CloseIncompleteSessions with no sessions: %v", err)
	}

	instanceID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}

	newSession := func() Session {
		t.Helper()
		sess, err := s.CreateSession(ctx, instanceID, "com.example.stream", "secret")
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		return sess
	}
	preparing := newSession()
	active := newSession()
	suspended := newSession()
	closed := newSession()

	steps := []struct {
		id     string
		state  string
		reason string
	}{
		{active.ID, SessionStateActive, "running"},
		{suspended.ID, SessionStateSuspended, "paused"},
		{closed.ID, SessionStateClosed, "manual"},
	}
	for _, step := range steps {
		if err := s.UpdateSessionState(ctx, step.id, step.state, step.reason); err != nil {
			t.Fatalf("UpdateSessionState %s: %v", step.id, err)
		}
	}
	closedBefore, err := s.GetSession(ctx, closed.ID)
	if err != nil {
		t.Fatalf("GetSession closed before: %v", err)
	}

	if err := s.CloseIncompleteSessions(ctx); err != nil {
		t.Fatalf("CloseIncompleteSessions: %v", err)
	}

	for _, id := range []string{preparing.ID, active.ID, suspended.ID} {
		got, err := s.GetSession(ctx, id)
		if err != nil {
			t.Fatalf("GetSession %s: %v", id, err)
		}
		if got.State != SessionStateClosed || got.Reason != "server_restart" {
			t.Fatalf("incomplete session %s: state=%q reason=%q, want closed/server_restart", id, got.State, got.Reason)
		}
	}

	closedAfter, err := s.GetSession(ctx, closed.ID)
	if err != nil {
		t.Fatalf("GetSession closed after: %v", err)
	}
	if closedAfter.State != SessionStateClosed || closedAfter.Reason != "manual" {
		t.Fatalf("already-closed session was altered: %+v", closedAfter)
	}
	if closedAfter.UpdatedAt.Before(closedBefore.UpdatedAt) {
		t.Fatalf("closed session UpdatedAt regressed from %v to %v", closedBefore.UpdatedAt, closedAfter.UpdatedAt)
	}

	if err := s.CloseIncompleteSessions(ctx); err != nil {
		t.Fatalf("repeated CloseIncompleteSessions: %v", err)
	}
	closedAgain, err := s.GetSession(ctx, closed.ID)
	if err != nil {
		t.Fatalf("GetSession closed after repeat: %v", err)
	}
	if closedAgain.Reason != "manual" {
		t.Fatalf("repeated CloseIncompleteSessions altered reason: %q", closedAgain.Reason)
	}
}

func TestDeleteInstanceCascadesSessions(t *testing.T) {
	ctx := context.Background()
	s := openSessionsTestStore(t)

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	other, err := s.CreateInstance(ctx, "other")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	keep, err := s.CreateSession(ctx, defaultID, "com.example.keep", "secret-keep")
	if err != nil {
		t.Fatalf("CreateSession default: %v", err)
	}
	doomed, err := s.CreateSession(ctx, other.ID, "com.example.doomed", "secret-doomed")
	if err != nil {
		t.Fatalf("CreateSession other: %v", err)
	}

	if err := s.DeleteInstance(ctx, other.ID); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}

	if _, err := s.GetSession(ctx, doomed.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSession after deleting instance error = %v, want ErrNotFound", err)
	}
	var remaining int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE instance_id = ?`, other.ID).Scan(&remaining); err != nil {
		t.Fatalf("count deleted sessions: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("remaining sessions of deleted instance = %d, want 0", remaining)
	}

	if _, err := s.GetSession(ctx, keep.ID); err != nil {
		t.Fatalf("GetSession default after deleting another instance: %v", err)
	}
	keepList, err := s.ListActiveSessions(ctx, defaultID)
	if err != nil {
		t.Fatalf("ListActiveSessions default: %v", err)
	}
	if len(keepList) != 1 || keepList[0].ID != keep.ID {
		t.Fatalf("ListActiveSessions default = %+v, want only %s", keepList, keep.ID)
	}
	doomedList, err := s.ListActiveSessions(ctx, other.ID)
	if err != nil {
		t.Fatalf("ListActiveSessions deleted instance: %v", err)
	}
	if doomedList == nil || len(doomedList) != 0 {
		t.Fatalf("ListActiveSessions deleted instance = %#v, want non-nil empty slice", doomedList)
	}
}
