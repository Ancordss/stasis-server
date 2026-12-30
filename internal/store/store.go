// Package store persists Stasis Server state in SQLite.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound indicates that the requested instance does not exist.
var ErrNotFound = errors.New("not found")

// ErrDefaultInstance indicates that the default instance cannot be deleted.
var ErrDefaultInstance = errors.New("cannot delete default instance")

// Possible states of an instance.
const (
	InstanceStateStopped  = "stopped"
	InstanceStateStarting = "starting"
	InstanceStateRunning  = "running"
	InstanceStatePaused   = "paused"
	InstanceStateStopping = "stopping"
)

// Instance represents an instance persisted in the database.
type Instance struct {
	ID          string
	Name        string
	State       string
	IsDefault   bool
	ContainerID string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Possible states of an app installation.
const (
	AppInstallStateValidating = "validating"
	AppInstallStateInstalling = "installing"
	AppInstallStateInstalled  = "installed"
	AppInstallStateFailed     = "failed"
)

// App represents an app installed in an instance.
type App struct {
	InstanceID  string
	Package     string
	Label       string
	VersionCode int64
	VersionName string
	IconPath    string
	SizeBytes   int64
	InstalledAt time.Time
}

// AppInstall represents the progress of an app installation.
type AppInstall struct {
	ID           string
	InstanceID   string
	State        string
	Package      string
	Label        string
	ErrorCode    string
	ErrorMessage string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Possible states of a streaming session.
const (
	SessionStatePreparing = "preparing"
	SessionStateActive    = "active"
	SessionStateSuspended = "suspended"
	SessionStateClosed    = "closed"
)

// Session represents a streaming session persisted in the database.
type Session struct {
	ID               string
	InstanceID       string
	Package          string
	State            string
	Secret           string
	Reason           string
	Width            int
	Height           int
	DPI              int
	FPS              int
	VideoCodec       string
	VideoBitrateKbps int
	AudioCodec       string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Store wraps the SQLite database and exposes persistence operations.
type Store struct {
	db *sql.DB
}

type migration struct {
	version    int
	statements []string
}

// migrations defines the schema versions in ascending order.
var migrations = []migration{
	{
		version: 1,
		statements: []string{
			`CREATE TABLE instances (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('stopped','starting','running','paused','stopping')),
  is_default INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0,1)),
  container_id TEXT,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
)`,
			`CREATE UNIQUE INDEX instances_one_default ON instances(is_default) WHERE is_default = 1`,
		},
	},
	{
		version: 2,
		statements: []string{
			`CREATE TABLE apps (
  instance_id TEXT NOT NULL,
  package TEXT NOT NULL,
  label TEXT NOT NULL,
  version_code INTEGER NOT NULL,
  version_name TEXT NOT NULL,
  icon_path TEXT,
  size_bytes INTEGER NOT NULL DEFAULT 0,
  installed_at TEXT NOT NULL,
  PRIMARY KEY (instance_id, package),
  FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE
)`,
			`CREATE INDEX apps_instance ON apps(instance_id)`,
			`CREATE TABLE app_installs (
  id TEXT PRIMARY KEY,
  instance_id TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('validating','installing','installed','failed')),
  package TEXT,
  label TEXT,
  error_code TEXT,
  error_message TEXT,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE
)`,
			`CREATE INDEX app_installs_instance ON app_installs(instance_id)`,
		},
	},
	{
		version: 3,
		statements: []string{
			`CREATE TABLE sessions (
  id TEXT PRIMARY KEY,
  instance_id TEXT NOT NULL,
  package TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('preparing','active','suspended','closed')),
  secret TEXT NOT NULL,
  reason TEXT,
  width INTEGER NOT NULL DEFAULT 0,
  height INTEGER NOT NULL DEFAULT 0,
  dpi INTEGER NOT NULL DEFAULT 0,
  fps INTEGER NOT NULL DEFAULT 0,
  video_codec TEXT NOT NULL DEFAULT '',
  video_bitrate_kbps INTEGER NOT NULL DEFAULT 0,
  audio_codec TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE
)`,
			`CREATE INDEX sessions_instance ON sessions(instance_id)`,
			`CREATE INDEX sessions_state ON sessions(state)`,
		},
	},
}

// Open creates the parent directory, opens the SQLite database and applies migrations.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect sqlite: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// migrate applies pending migrations, each in its own transaction.
func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
  version INTEGER PRIMARY KEY,
  applied_at TEXT NOT NULL
)`); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}

	for _, m := range migrations {
		if err := s.applyMigration(m); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applyMigration(m migration) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin migration %d: %w", m.version, err)
	}
	defer tx.Rollback()

	var applied int
	err = tx.QueryRow(`SELECT 1 FROM schema_migrations WHERE version = ?`, m.version).Scan(&applied)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("query migration %d: %w", m.version, err)
	}

	for _, stmt := range m.statements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("apply migration %d: %w", m.version, err)
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		m.version, time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		return fmt.Errorf("record migration %d: %w", m.version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %d: %w", m.version, err)
	}
	return nil
}

// EnsureDefaultInstance guarantees the existence of the default instance and
// returns its identifier. It is safe against repeated calls or reopenings.
func (s *Store) EnsureDefaultInstance(ctx context.Context) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin default instance transaction: %w", err)
	}
	defer tx.Rollback()

	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM instances WHERE is_default = 1 LIMIT 1`).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("query default instance: %w", err)
	}

	id, err = newUUIDv4()
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err = tx.ExecContext(ctx, `INSERT INTO instances (id, name, state, is_default, container_id, created_at, updated_at) VALUES (?, 'Default', 'stopped', 1, NULL, ?, ?)`, id, now, now); err != nil {
		return "", fmt.Errorf("create default instance: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return "", fmt.Errorf("commit default instance: %w", err)
	}
	return id, nil
}

func validInstanceState(state string) bool {
	switch state {
	case InstanceStateStopped, InstanceStateStarting, InstanceStateRunning, InstanceStatePaused, InstanceStateStopping:
		return true
	default:
		return false
	}
}

func scanInstance(row interface{ Scan(dest ...any) error }) (Instance, error) {
	var (
		inst                 Instance
		isDefault            int
		createdAt, updatedAt string
	)
	if err := row.Scan(&inst.ID, &inst.Name, &inst.State, &isDefault, &inst.ContainerID, &createdAt, &updatedAt); err != nil {
		return Instance{}, err
	}
	inst.IsDefault = isDefault == 1

	created, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return Instance{}, fmt.Errorf("parse instance created_at %s: %w", inst.ID, err)
	}
	updated, err := time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return Instance{}, fmt.Errorf("parse instance updated_at %s: %w", inst.ID, err)
	}
	inst.CreatedAt = created.UTC()
	inst.UpdatedAt = updated.UTC()
	return inst, nil
}

// ListInstances returns all instances, default first and then by ascending
// creation date.
func (s *Store) ListInstances(ctx context.Context) ([]Instance, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, state, is_default, COALESCE(container_id, ''), created_at, updated_at FROM instances ORDER BY is_default DESC, created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	defer rows.Close()

	instances := make([]Instance, 0)
	for rows.Next() {
		inst, err := scanInstance(rows)
		if err != nil {
			return nil, fmt.Errorf("read instance: %w", err)
		}
		instances = append(instances, inst)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	return instances, nil
}

// GetInstance returns an instance by its identifier.
func (s *Store) GetInstance(ctx context.Context, id string) (Instance, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, name, state, is_default, COALESCE(container_id, ''), created_at, updated_at FROM instances WHERE id = ?`, id)
	inst, err := scanInstance(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Instance{}, fmt.Errorf("%w: instance %s", ErrNotFound, id)
		}
		return Instance{}, fmt.Errorf("get instance %s: %w", id, err)
	}
	return inst, nil
}

// CreateInstance creates a non-default instance in stopped state.
func (s *Store) CreateInstance(ctx context.Context, name string) (Instance, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Instance{}, errors.New("instance name must not be empty")
	}

	id, err := newUUIDv4()
	if err != nil {
		return Instance{}, err
	}
	now := time.Now().UTC()
	nowText := now.Format(time.RFC3339Nano)

	if _, err := s.db.ExecContext(ctx, `INSERT INTO instances (id, name, state, is_default, container_id, created_at, updated_at) VALUES (?, ?, ?, 0, NULL, ?, ?)`,
		id, name, InstanceStateStopped, nowText, nowText); err != nil {
		return Instance{}, fmt.Errorf("create instance: %w", err)
	}

	return Instance{
		ID:        id,
		Name:      name,
		State:     InstanceStateStopped,
		IsDefault: false,
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}

// DeleteInstance deletes a non-default instance.
func (s *Store) DeleteInstance(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete instance transaction: %w", err)
	}
	defer tx.Rollback()

	var isDefault int
	err = tx.QueryRowContext(ctx, `SELECT is_default FROM instances WHERE id = ?`, id).Scan(&isDefault)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: instance %s", ErrNotFound, id)
		}
		return fmt.Errorf("query instance %s: %w", id, err)
	}
	if isDefault == 1 {
		return ErrDefaultInstance
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM instances WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete instance %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit instance deletion %s: %w", id, err)
	}
	return nil
}

// UpdateInstanceState updates an instance state.
func (s *Store) UpdateInstanceState(ctx context.Context, id, state string) error {
	if !validInstanceState(state) {
		return fmt.Errorf("invalid instance state: %q", state)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE instances SET state = ?, updated_at = ? WHERE id = ?`, state, now, id)
	if err != nil {
		return fmt.Errorf("update instance state %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify instance update %s: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: instance %s", ErrNotFound, id)
	}
	return nil
}

// UpdateInstanceContainer updates (or clears) an instance container.
func (s *Store) UpdateInstanceContainer(ctx context.Context, id, containerID string) error {
	var container any
	if containerID == "" {
		container = nil
	} else {
		container = containerID
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE instances SET container_id = ?, updated_at = ? WHERE id = ?`, container, now, id)
	if err != nil {
		return fmt.Errorf("update instance container %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify instance update %s: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: instance %s", ErrNotFound, id)
	}
	return nil
}

// DefaultInstanceID returns the identifier of the default instance.
func (s *Store) DefaultInstanceID(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM instances WHERE is_default = 1 LIMIT 1`).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("default instance: %w", sql.ErrNoRows)
		}
		return "", fmt.Errorf("default instance: %w", err)
	}
	return id, nil
}

func validAppInstallState(state string) bool {
	switch state {
	case AppInstallStateValidating, AppInstallStateInstalling, AppInstallStateInstalled, AppInstallStateFailed:
		return true
	default:
		return false
	}
}

func nullableString(v string) sql.NullString {
	if v == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: v, Valid: true}
}

func scanApp(row interface{ Scan(dest ...any) error }) (App, error) {
	var (
		app         App
		iconPath    sql.NullString
		installedAt string
	)
	if err := row.Scan(&app.InstanceID, &app.Package, &app.Label, &app.VersionCode, &app.VersionName, &iconPath, &app.SizeBytes, &installedAt); err != nil {
		return App{}, err
	}
	app.IconPath = iconPath.String

	installed, err := time.Parse(time.RFC3339Nano, installedAt)
	if err != nil {
		return App{}, fmt.Errorf("parse app installed_at %s/%s: %w", app.InstanceID, app.Package, err)
	}
	app.InstalledAt = installed.UTC()
	return app, nil
}

func scanAppInstall(row interface{ Scan(dest ...any) error }) (AppInstall, error) {
	var (
		install      AppInstall
		pkg          sql.NullString
		label        sql.NullString
		errorCode    sql.NullString
		errorMessage sql.NullString
		createdAt    string
		updatedAt    string
	)
	if err := row.Scan(&install.ID, &install.InstanceID, &install.State, &pkg, &label, &errorCode, &errorMessage, &createdAt, &updatedAt); err != nil {
		return AppInstall{}, err
	}
	install.Package = pkg.String
	install.Label = label.String
	install.ErrorCode = errorCode.String
	install.ErrorMessage = errorMessage.String

	created, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return AppInstall{}, fmt.Errorf("parse install created_at %s: %w", install.ID, err)
	}
	updated, err := time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return AppInstall{}, fmt.Errorf("parse install updated_at %s: %w", install.ID, err)
	}
	install.CreatedAt = created.UTC()
	install.UpdatedAt = updated.UTC()
	return install, nil
}

// ListApps returns an instance's apps ordered by label and package.
func (s *Store) ListApps(ctx context.Context, instanceID string) ([]App, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT instance_id, package, label, version_code, version_name, icon_path, size_bytes, installed_at FROM apps WHERE instance_id = ? ORDER BY label COLLATE NOCASE, package`, instanceID)
	if err != nil {
		return nil, fmt.Errorf("list apps for instance %s: %w", instanceID, err)
	}
	defer rows.Close()

	apps := make([]App, 0)
	for rows.Next() {
		app, err := scanApp(rows)
		if err != nil {
			return nil, fmt.Errorf("read app: %w", err)
		}
		apps = append(apps, app)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list apps for instance %s: %w", instanceID, err)
	}
	return apps, nil
}

// GetApp returns an instance app by package.
func (s *Store) GetApp(ctx context.Context, instanceID, packageName string) (App, error) {
	row := s.db.QueryRowContext(ctx, `SELECT instance_id, package, label, version_code, version_name, icon_path, size_bytes, installed_at FROM apps WHERE instance_id = ? AND package = ?`, instanceID, packageName)
	app, err := scanApp(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return App{}, fmt.Errorf("%w: app %s/%s", ErrNotFound, instanceID, packageName)
		}
		return App{}, fmt.Errorf("get app %s/%s: %w", instanceID, packageName, err)
	}
	return app, nil
}

// UpsertApp creates or updates an instance app.
func (s *Store) UpsertApp(ctx context.Context, app App) (App, error) {
	if strings.TrimSpace(app.InstanceID) == "" {
		return App{}, errors.New("app instance_id must not be empty")
	}
	if strings.TrimSpace(app.Package) == "" {
		return App{}, errors.New("app package must not be empty")
	}
	if app.Label == "" {
		app.Label = app.Package
	}
	if app.InstalledAt.IsZero() {
		app.InstalledAt = time.Now().UTC()
	} else {
		app.InstalledAt = app.InstalledAt.UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return App{}, fmt.Errorf("begin app transaction: %w", err)
	}
	defer tx.Rollback()

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM instances WHERE id = ?`, app.InstanceID).Scan(&exists)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return App{}, fmt.Errorf("%w: instance %s", ErrNotFound, app.InstanceID)
		}
		return App{}, fmt.Errorf("query instance %s: %w", app.InstanceID, err)
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO apps (instance_id, package, label, version_code, version_name, icon_path, size_bytes, installed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(instance_id, package) DO UPDATE SET
  label = excluded.label,
  version_code = excluded.version_code,
  version_name = excluded.version_name,
  icon_path = excluded.icon_path,
  size_bytes = excluded.size_bytes,
  installed_at = excluded.installed_at`,
		app.InstanceID, app.Package, app.Label, app.VersionCode, app.VersionName, nullableString(app.IconPath), app.SizeBytes, app.InstalledAt.Format(time.RFC3339Nano)); err != nil {
		return App{}, fmt.Errorf("save app %s/%s: %w", app.InstanceID, app.Package, err)
	}
	if err := tx.Commit(); err != nil {
		return App{}, fmt.Errorf("commit app %s/%s: %w", app.InstanceID, app.Package, err)
	}
	return app, nil
}

// DeleteApp deletes an instance app.
func (s *Store) DeleteApp(ctx context.Context, instanceID, packageName string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM apps WHERE instance_id = ? AND package = ?`, instanceID, packageName)
	if err != nil {
		return fmt.Errorf("delete app %s/%s: %w", instanceID, packageName, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify app deletion %s/%s: %w", instanceID, packageName, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: app %s/%s", ErrNotFound, instanceID, packageName)
	}
	return nil
}

// CreateAppInstall starts an app installation in validating state.
func (s *Store) CreateAppInstall(ctx context.Context, instanceID string) (AppInstall, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AppInstall{}, fmt.Errorf("begin install transaction: %w", err)
	}
	defer tx.Rollback()

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM instances WHERE id = ?`, instanceID).Scan(&exists)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AppInstall{}, fmt.Errorf("%w: instance %s", ErrNotFound, instanceID)
		}
		return AppInstall{}, fmt.Errorf("query instance %s: %w", instanceID, err)
	}

	id, err := newUUIDv4()
	if err != nil {
		return AppInstall{}, err
	}
	now := time.Now().UTC()
	nowText := now.Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `INSERT INTO app_installs (id, instance_id, state, package, label, error_code, error_message, created_at, updated_at)
VALUES (?, ?, ?, NULL, NULL, NULL, NULL, ?, ?)`,
		id, instanceID, AppInstallStateValidating, nowText, nowText); err != nil {
		return AppInstall{}, fmt.Errorf("create app install: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return AppInstall{}, fmt.Errorf("commit app install: %w", err)
	}
	return AppInstall{
		ID:         id,
		InstanceID: instanceID,
		State:      AppInstallStateValidating,
		CreatedAt:  now,
		UpdatedAt:  now,
	}, nil
}

// GetAppInstall returns an app installation by identifier.
func (s *Store) GetAppInstall(ctx context.Context, id string) (AppInstall, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, instance_id, state, package, label, error_code, error_message, created_at, updated_at FROM app_installs WHERE id = ?`, id)
	install, err := scanAppInstall(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AppInstall{}, fmt.Errorf("%w: app install %s", ErrNotFound, id)
		}
		return AppInstall{}, fmt.Errorf("get app install %s: %w", id, err)
	}
	return install, nil
}

// UpdateAppInstall updates an app installation state and data.
func (s *Store) UpdateAppInstall(ctx context.Context, id, state, packageName, label, errorCode, errorMessage string) error {
	if !validAppInstallState(state) {
		return fmt.Errorf("invalid app install state: %q", state)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE app_installs SET state = ?, package = ?, label = ?, error_code = ?, error_message = ?, updated_at = ? WHERE id = ?`,
		state, nullableString(packageName), nullableString(label), nullableString(errorCode), nullableString(errorMessage), now, id)
	if err != nil {
		return fmt.Errorf("update app install %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify app install update %s: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: app install %s", ErrNotFound, id)
	}
	return nil
}

// FailIncompleteAppInstalls marks in-progress installations as failed.
func (s *Store) FailIncompleteAppInstalls(ctx context.Context) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `UPDATE app_installs SET state = ?, error_code = ?, error_message = ?, updated_at = ? WHERE state IN (?, ?)`,
		AppInstallStateFailed, "interrupted", "server restarted before install finished", now, AppInstallStateValidating, AppInstallStateInstalling); err != nil {
		return fmt.Errorf("mark incomplete installs failed: %w", err)
	}
	return nil
}

func validSessionState(state string) bool {
	switch state {
	case SessionStatePreparing, SessionStateActive, SessionStateSuspended, SessionStateClosed:
		return true
	default:
		return false
	}
}

func scanSession(row interface{ Scan(dest ...any) error }) (Session, error) {
	var (
		session              Session
		createdAt, updatedAt string
	)
	if err := row.Scan(&session.ID, &session.InstanceID, &session.Package, &session.State, &session.Secret, &session.Reason,
		&session.Width, &session.Height, &session.DPI, &session.FPS,
		&session.VideoCodec, &session.VideoBitrateKbps, &session.AudioCodec,
		&createdAt, &updatedAt); err != nil {
		return Session{}, err
	}

	created, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return Session{}, fmt.Errorf("parse session created_at %s: %w", session.ID, err)
	}
	updated, err := time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return Session{}, fmt.Errorf("parse session updated_at %s: %w", session.ID, err)
	}
	session.CreatedAt = created.UTC()
	session.UpdatedAt = updated.UTC()
	return session, nil
}

// CreateSession creates a session in preparing state for an instance.
func (s *Store) CreateSession(ctx context.Context, instanceID, packageName, secret string) (Session, error) {
	if strings.TrimSpace(instanceID) == "" {
		return Session{}, errors.New("session instance_id must not be empty")
	}
	if strings.TrimSpace(packageName) == "" {
		return Session{}, errors.New("session package must not be empty")
	}
	if strings.TrimSpace(secret) == "" {
		return Session{}, errors.New("session secret must not be empty")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, fmt.Errorf("begin session transaction: %w", err)
	}
	defer tx.Rollback()

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM instances WHERE id = ?`, instanceID).Scan(&exists)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, fmt.Errorf("%w: instance %s", ErrNotFound, instanceID)
		}
		return Session{}, fmt.Errorf("query instance %s: %w", instanceID, err)
	}

	id, err := newUUIDv4()
	if err != nil {
		return Session{}, err
	}
	now := time.Now().UTC()
	nowText := now.Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, instance_id, package, state, secret, reason, width, height, dpi, fps, video_codec, video_bitrate_kbps, audio_codec, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, NULL, 0, 0, 0, 0, '', 0, '', ?, ?)`,
		id, instanceID, packageName, SessionStatePreparing, secret, nowText, nowText); err != nil {
		return Session{}, fmt.Errorf("create session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit session %s: %w", id, err)
	}
	return Session{
		ID:         id,
		InstanceID: instanceID,
		Package:    packageName,
		State:      SessionStatePreparing,
		Secret:     secret,
		CreatedAt:  now,
		UpdatedAt:  now,
	}, nil
}

// GetSession returns a session by its identifier.
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, instance_id, package, state, secret, COALESCE(reason, ''), width, height, dpi, fps, video_codec, video_bitrate_kbps, audio_codec, created_at, updated_at FROM sessions WHERE id = ?`, id)
	session, err := scanSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, fmt.Errorf("%w: session %s", ErrNotFound, id)
		}
		return Session{}, fmt.Errorf("get session %s: %w", id, err)
	}
	return session, nil
}

// UpdateSessionState updates a session state and reason.
func (s *Store) UpdateSessionState(ctx context.Context, id, state, reason string) error {
	if !validSessionState(state) {
		return fmt.Errorf("invalid session state: %q", state)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET state = ?, reason = ?, updated_at = ? WHERE id = ?`,
		state, nullableString(reason), now, id)
	if err != nil {
		return fmt.Errorf("update session state %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify session update %s: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: session %s", ErrNotFound, id)
	}
	return nil
}

// UpdateSessionParams updates a session streaming parameters.
func (s *Store) UpdateSessionParams(ctx context.Context, id string, width, height, dpi, fps, videoBitrateKbps int, videoCodec, audioCodec string) error {
	if width <= 0 || height <= 0 || dpi <= 0 || fps <= 0 {
		return fmt.Errorf("invalid session dimensions: width=%d height=%d dpi=%d fps=%d", width, height, dpi, fps)
	}
	if videoBitrateKbps <= 0 {
		return fmt.Errorf("invalid session video bitrate: %d", videoBitrateKbps)
	}
	if strings.TrimSpace(videoCodec) == "" || strings.TrimSpace(audioCodec) == "" {
		return fmt.Errorf("invalid session codecs: video=%q audio=%q", videoCodec, audioCodec)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET width = ?, height = ?, dpi = ?, fps = ?, video_codec = ?, video_bitrate_kbps = ?, audio_codec = ?, updated_at = ? WHERE id = ?`,
		width, height, dpi, fps, videoCodec, videoBitrateKbps, audioCodec, now, id)
	if err != nil {
		return fmt.Errorf("update session params %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify session params update %s: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: session %s", ErrNotFound, id)
	}
	return nil
}

// ListActiveSessions returns an instance's non-closed sessions ordered by creation and id.
func (s *Store) ListActiveSessions(ctx context.Context, instanceID string) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, instance_id, package, state, secret, COALESCE(reason, ''), width, height, dpi, fps, video_codec, video_bitrate_kbps, audio_codec, created_at, updated_at
FROM sessions
WHERE instance_id = ? AND state IN (?, ?, ?)
ORDER BY created_at ASC, id ASC`,
		instanceID, SessionStatePreparing, SessionStateActive, SessionStateSuspended)
	if err != nil {
		return nil, fmt.Errorf("list sessions for instance %s: %w", instanceID, err)
	}
	defer rows.Close()

	sessions := make([]Session, 0)
	for rows.Next() {
		session, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("read session: %w", err)
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sessions for instance %s: %w", instanceID, err)
	}
	return sessions, nil
}

// CloseIncompleteSessions closes sessions that did not finish normally.
func (s *Store) CloseIncompleteSessions(ctx context.Context) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET state = ?, reason = ?, updated_at = ? WHERE state IN (?, ?, ?)`,
		SessionStateClosed, "server_restart", now, SessionStatePreparing, SessionStateActive, SessionStateSuspended); err != nil {
		return fmt.Errorf("close incomplete sessions: %w", err)
	}
	return nil
}

// newUUIDv4 generates a version 4 UUID in lowercase 8-4-4-4-12 format.
func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
