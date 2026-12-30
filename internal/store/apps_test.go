package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openAppsTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestAppsMigrationV2IdempotentAndPreservesRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stasis.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var applied int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 2`).Scan(&applied); err != nil {
		t.Fatalf("query migration v2: %v", err)
	}
	if applied != 1 {
		t.Fatalf("migration v2 applied = %d, want 1", applied)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != len(migrations) {
		t.Fatalf("applied migrations = %d, want %d", applied, len(migrations))
	}

	var objects int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE (type = 'table' AND name IN ('apps','app_installs')) OR (type = 'index' AND name IN ('apps_instance','app_installs_instance'))`).Scan(&objects); err != nil {
		t.Fatalf("query schema v2: %v", err)
	}
	if objects != 4 {
		t.Fatalf("schema v2 objects = %d, want 4", objects)
	}

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	app, err := s.UpsertApp(ctx, App{
		InstanceID:  defaultID,
		Package:     "com.example.app",
		VersionCode: 3,
		VersionName: "1.2.0",
	})
	if err != nil {
		t.Fatalf("UpsertApp: %v", err)
	}
	install, err := s.CreateAppInstall(ctx, defaultID)
	if err != nil {
		t.Fatalf("CreateAppInstall: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reabrir Open: %v", err)
	}
	defer s.Close()

	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 2`).Scan(&applied); err != nil {
		t.Fatalf("query migration v2 after reopen: %v", err)
	}
	if applied != 1 {
		t.Fatalf("migration v2 after reopen = %d, want 1", applied)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations after reopen: %v", err)
	}
	if applied != len(migrations) {
		t.Fatalf("migrations after reopen = %d, want %d", applied, len(migrations))
	}

	gotApp, err := s.GetApp(ctx, defaultID, app.Package)
	if err != nil {
		t.Fatalf("GetApp after reopen: %v", err)
	}
	if gotApp.Label != app.Package || gotApp.VersionCode != app.VersionCode || gotApp.VersionName != app.VersionName {
		t.Fatalf("app after reopen divergent: got=%+v want=%+v", gotApp, app)
	}
	gotInstall, err := s.GetAppInstall(ctx, install.ID)
	if err != nil {
		t.Fatalf("GetAppInstall after reopen: %v", err)
	}
	if gotInstall.State != AppInstallStateValidating || gotInstall.InstanceID != defaultID {
		t.Fatalf("install after reopen divergent: %+v", gotInstall)
	}
}

func TestListAppsEmptyAndOrdering(t *testing.T) {
	ctx := context.Background()
	s := openAppsTestStore(t)

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}

	empty, err := s.ListApps(ctx, defaultID)
	if err != nil {
		t.Fatalf("empty ListApps: %v", err)
	}
	if empty == nil {
		t.Fatal("empty ListApps returned nil, want empty slice")
	}
	if len(empty) != 0 {
		t.Fatalf("empty ListApps = %d, want 0", len(empty))
	}

	unknown, err := s.ListApps(ctx, "does-not-exist")
	if err != nil {
		t.Fatalf("ListApps missing instance: %v", err)
	}
	if unknown == nil {
		t.Fatal("ListApps missing instance returned nil, want empty slice")
	}
	if len(unknown) != 0 {
		t.Fatalf("ListApps missing instance = %d, want 0", len(unknown))
	}

	explicitTime := time.Date(2026, 5, 10, 12, 30, 15, 123456789, time.FixedZone("GT", -6*3600))
	appsToWrite := []App{
		{
			InstanceID:  defaultID,
			Package:     "com.zeta",
			Label:       "Alpha",
			VersionCode: 2,
			VersionName: "2.0",
			IconPath:    "/icons/zeta.png",
			SizeBytes:   2048,
			InstalledAt: explicitTime,
		},
		{
			InstanceID:  defaultID,
			Package:     "com.beta",
			VersionCode: 1,
			VersionName: "1.0",
		},
		{
			InstanceID:  defaultID,
			Package:     "com.alpha",
			Label:       "alpha",
			VersionCode: 3,
			VersionName: "3.0",
		},
	}

	for _, want := range appsToWrite {
		got, err := s.UpsertApp(ctx, want)
		if err != nil {
			t.Fatalf("UpsertApp %s: %v", want.Package, err)
		}
		wantLabel := want.Label
		if wantLabel == "" {
			wantLabel = want.Package
		}
		if got.Label != wantLabel {
			t.Fatalf("UpsertApp %s Label = %q, want %q", want.Package, got.Label, wantLabel)
		}
		if got.IconPath != want.IconPath {
			t.Fatalf("UpsertApp %s IconPath = %q, want %q", want.Package, got.IconPath, want.IconPath)
		}
		if got.InstalledAt.Location() != time.UTC {
			t.Fatalf("UpsertApp %s InstalledAt not UTC: %v", want.Package, got.InstalledAt.Location())
		}
		if want.InstalledAt.IsZero() {
			if got.InstalledAt.IsZero() {
				t.Fatalf("UpsertApp %s InstalledAt is still zero", want.Package)
			}
			if time.Since(got.InstalledAt) > time.Minute || time.Until(got.InstalledAt) > time.Minute {
				t.Fatalf("UpsertApp %s unexpected InstalledAt: %v", want.Package, got.InstalledAt)
			}
		} else if !got.InstalledAt.Equal(want.InstalledAt) {
			t.Fatalf("UpsertApp %s InstalledAt = %v, want %v", want.Package, got.InstalledAt, want.InstalledAt)
		}
	}

	list, err := s.ListApps(ctx, defaultID)
	if err != nil {
		t.Fatalf("ListApps: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("ListApps = %d, want 3", len(list))
	}
	wantOrder := []string{"com.alpha", "com.zeta", "com.beta"}
	for i, pkg := range wantOrder {
		if list[i].Package != pkg {
			t.Fatalf("ListApps[%d].Package = %q, want %q (list=%+v)", i, list[i].Package, pkg, list)
		}
	}

	zeta, err := s.GetApp(ctx, defaultID, "com.zeta")
	if err != nil {
		t.Fatalf("GetApp com.zeta: %v", err)
	}
	if zeta.Label != "Alpha" || zeta.VersionCode != 2 || zeta.VersionName != "2.0" || zeta.IconPath != "/icons/zeta.png" || zeta.SizeBytes != 2048 {
		t.Fatalf("GetApp com.zeta divergent: %+v", zeta)
	}
	if zeta.InstalledAt.Location() != time.UTC || !zeta.InstalledAt.Equal(explicitTime) {
		t.Fatalf("GetApp com.zeta InstalledAt = %v, want %v UTC", zeta.InstalledAt, explicitTime.UTC())
	}

	beta, err := s.GetApp(ctx, defaultID, "com.beta")
	if err != nil {
		t.Fatalf("GetApp com.beta: %v", err)
	}
	if beta.Label != "com.beta" {
		t.Fatalf("GetApp com.beta Label = %q, want %q", beta.Label, "com.beta")
	}
	if beta.IconPath != "" {
		t.Fatalf("GetApp com.beta IconPath = %q, want empty", beta.IconPath)
	}
}

func TestUpsertAppValidationDuplicateAndDelete(t *testing.T) {
	ctx := context.Background()
	s := openAppsTestStore(t)

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}

	if _, err := s.UpsertApp(ctx, App{InstanceID: "", Package: "com.example"}); err == nil {
		t.Fatal("UpsertApp without instance_id should fail")
	}
	if _, err := s.UpsertApp(ctx, App{InstanceID: defaultID, Package: "  "}); err == nil {
		t.Fatal("UpsertApp with empty package should fail")
	}
	if _, err := s.UpsertApp(ctx, App{InstanceID: "does-not-exist", Package: "com.example"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpsertApp missing instance error = %v, want ErrNotFound", err)
	}

	firstAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	created, err := s.UpsertApp(ctx, App{
		InstanceID:  defaultID,
		Package:     "com.example",
		Label:       "Example",
		VersionCode: 1,
		VersionName: "1.0",
		IconPath:    "/old.png",
		SizeBytes:   100,
		InstalledAt: firstAt,
	})
	if err != nil {
		t.Fatalf("UpsertApp create: %v", err)
	}
	if created.Label != "Example" || created.VersionCode != 1 || created.IconPath != "/old.png" {
		t.Fatalf("UpsertApp create divergent: %+v", created)
	}

	updatedAt := firstAt.Add(24 * time.Hour)
	updated, err := s.UpsertApp(ctx, App{
		InstanceID:  defaultID,
		Package:     "com.example",
		Label:       "Example 2",
		VersionCode: 7,
		VersionName: "2.0",
		IconPath:    "",
		SizeBytes:   500,
		InstalledAt: updatedAt,
	})
	if err != nil {
		t.Fatalf("UpsertApp update: %v", err)
	}
	if updated.Label != "Example 2" || updated.IconPath != "" {
		t.Fatalf("UpsertApp update normalization divergent: %+v", updated)
	}

	got, err := s.GetApp(ctx, defaultID, "com.example")
	if err != nil {
		t.Fatalf("GetApp updated: %v", err)
	}
	if got.Label != "Example 2" || got.VersionCode != 7 || got.VersionName != "2.0" || got.IconPath != "" || got.SizeBytes != 500 || !got.InstalledAt.Equal(updatedAt) {
		t.Fatalf("GetApp updated divergent: %+v", got)
	}

	list, err := s.ListApps(ctx, defaultID)
	if err != nil {
		t.Fatalf("ListApps after duplicate upsert: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("ListApps after duplicate upsert = %d, want 1", len(list))
	}

	var icon sql.NullString
	if err := s.db.QueryRow(`SELECT icon_path FROM apps WHERE instance_id = ? AND package = ?`, defaultID, "com.example").Scan(&icon); err != nil {
		t.Fatalf("query icon_path: %v", err)
	}
	if icon.Valid {
		t.Fatalf("icon_path = %q, want NULL", icon.String)
	}

	if _, err := s.GetApp(ctx, defaultID, "com.missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetApp missing error = %v, want ErrNotFound", err)
	}
	if err := s.DeleteApp(ctx, defaultID, "com.missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteApp missing error = %v, want ErrNotFound", err)
	}
	if err := s.DeleteApp(ctx, defaultID, "com.example"); err != nil {
		t.Fatalf("DeleteApp existing: %v", err)
	}
	if _, err := s.GetApp(ctx, defaultID, "com.example"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetApp after delete error = %v, want ErrNotFound", err)
	}
	if err := s.DeleteApp(ctx, defaultID, "com.example"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteApp after delete error = %v, want ErrNotFound", err)
	}
}

func TestAppInstallLifecycleAndValidation(t *testing.T) {
	ctx := context.Background()
	s := openAppsTestStore(t)

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}

	if _, err := s.CreateAppInstall(ctx, "does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateAppInstall missing instance error = %v, want ErrNotFound", err)
	}

	install, err := s.CreateAppInstall(ctx, defaultID)
	if err != nil {
		t.Fatalf("CreateAppInstall: %v", err)
	}
	if !uuidV4Re.MatchString(install.ID) || len(install.ID) != 36 {
		t.Fatalf("install id is not a valid UUID v4: %q", install.ID)
	}
	if install.InstanceID != defaultID {
		t.Fatalf("InstanceID = %q, want %q", install.InstanceID, defaultID)
	}
	if install.State != AppInstallStateValidating {
		t.Fatalf("State = %q, want %q", install.State, AppInstallStateValidating)
	}
	if install.Package != "" || install.Label != "" || install.ErrorCode != "" || install.ErrorMessage != "" {
		t.Fatalf("initial fields not empty: %+v", install)
	}
	if install.CreatedAt.IsZero() || install.UpdatedAt.IsZero() {
		t.Fatalf("zero timestamps: %+v", install)
	}
	if install.CreatedAt.Location() != time.UTC || install.UpdatedAt.Location() != time.UTC {
		t.Fatalf("non-UTC timestamps: created=%v updated=%v", install.CreatedAt.Location(), install.UpdatedAt.Location())
	}

	got, err := s.GetAppInstall(ctx, install.ID)
	if err != nil {
		t.Fatalf("GetAppInstall: %v", err)
	}
	if got.ID != install.ID || got.InstanceID != install.InstanceID || got.State != install.State {
		t.Fatalf("GetAppInstall divergent: got=%+v want=%+v", got, install)
	}
	if !got.CreatedAt.Equal(install.CreatedAt) || !got.UpdatedAt.Equal(install.UpdatedAt) {
		t.Fatalf("divergent timestamps: got=(%v,%v) want=(%v,%v)", got.CreatedAt, got.UpdatedAt, install.CreatedAt, install.UpdatedAt)
	}

	time.Sleep(2 * time.Millisecond)
	if err := s.UpdateAppInstall(ctx, install.ID, AppInstallStateInstalling, "com.example", "Example", "", ""); err != nil {
		t.Fatalf("UpdateAppInstall installing: %v", err)
	}
	got, err = s.GetAppInstall(ctx, install.ID)
	if err != nil {
		t.Fatalf("GetAppInstall installing: %v", err)
	}
	if got.State != AppInstallStateInstalling || got.Package != "com.example" || got.Label != "Example" || got.ErrorCode != "" || got.ErrorMessage != "" {
		t.Fatalf("install installing divergent: %+v", got)
	}
	if !got.UpdatedAt.After(got.CreatedAt) {
		t.Fatalf("UpdatedAt %v did not advance over CreatedAt %v", got.UpdatedAt, got.CreatedAt)
	}
	if got.UpdatedAt.Location() != time.UTC || got.CreatedAt.Location() != time.UTC {
		t.Fatalf("read timestamps not UTC: %v %v", got.CreatedAt.Location(), got.UpdatedAt.Location())
	}

	if err := s.UpdateAppInstall(ctx, install.ID, "unknown", "com.example", "Example", "", ""); err == nil {
		t.Fatal("UpdateAppInstall with invalid state should fail")
	}
	got, err = s.GetAppInstall(ctx, install.ID)
	if err != nil {
		t.Fatalf("GetAppInstall after invalid state: %v", err)
	}
	if got.State != AppInstallStateInstalling {
		t.Fatalf("state changed after rejection: %q", got.State)
	}

	if err := s.UpdateAppInstall(ctx, install.ID, AppInstallStateFailed, "", "", "install_failed", "boom"); err != nil {
		t.Fatalf("UpdateAppInstall failed: %v", err)
	}
	got, err = s.GetAppInstall(ctx, install.ID)
	if err != nil {
		t.Fatalf("GetAppInstall failed: %v", err)
	}
	if got.State != AppInstallStateFailed || got.Package != "" || got.Label != "" || got.ErrorCode != "install_failed" || got.ErrorMessage != "boom" {
		t.Fatalf("install failed divergent: %+v", got)
	}
	var pkg, label, errorCode, errorMessage sql.NullString
	if err := s.db.QueryRow(`SELECT package, label, error_code, error_message FROM app_installs WHERE id = ?`, install.ID).Scan(&pkg, &label, &errorCode, &errorMessage); err != nil {
		t.Fatalf("query nullable columns: %v", err)
	}
	if pkg.Valid || label.Valid {
		t.Fatalf("package/label should be NULL: package=%+v label=%+v", pkg, label)
	}
	if !errorCode.Valid || errorCode.String != "install_failed" || !errorMessage.Valid || errorMessage.String != "boom" {
		t.Fatalf("error_code/error_message divergent: code=%+v message=%+v", errorCode, errorMessage)
	}

	if err := s.UpdateAppInstall(ctx, install.ID, AppInstallStateInstalled, "", "", "", ""); err != nil {
		t.Fatalf("UpdateAppInstall installed: %v", err)
	}
	got, err = s.GetAppInstall(ctx, install.ID)
	if err != nil {
		t.Fatalf("GetAppInstall installed: %v", err)
	}
	if got.State != AppInstallStateInstalled || got.ErrorCode != "" || got.ErrorMessage != "" {
		t.Fatalf("install installed divergent: %+v", got)
	}
	if err := s.db.QueryRow(`SELECT package, label, error_code, error_message FROM app_installs WHERE id = ?`, install.ID).Scan(&pkg, &label, &errorCode, &errorMessage); err != nil {
		t.Fatalf("query nullable columns after clearing: %v", err)
	}
	if pkg.Valid || label.Valid || errorCode.Valid || errorMessage.Valid {
		t.Fatalf("fields should be NULL after clearing: pkg=%+v label=%+v code=%+v msg=%+v", pkg, label, errorCode, errorMessage)
	}

	if err := s.UpdateAppInstall(ctx, "does-not-exist", AppInstallStateInstalled, "", "", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateAppInstall missing error = %v, want ErrNotFound", err)
	}
	if _, err := s.GetAppInstall(ctx, "does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAppInstall missing error = %v, want ErrNotFound", err)
	}
}

func TestFailIncompleteAppInstalls(t *testing.T) {
	ctx := context.Background()
	s := openAppsTestStore(t)

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}

	validating, err := s.CreateAppInstall(ctx, defaultID)
	if err != nil {
		t.Fatalf("CreateAppInstall validating: %v", err)
	}
	installing, err := s.CreateAppInstall(ctx, defaultID)
	if err != nil {
		t.Fatalf("CreateAppInstall installing: %v", err)
	}
	if err := s.UpdateAppInstall(ctx, installing.ID, AppInstallStateInstalling, "com.installing", "Installing", "", ""); err != nil {
		t.Fatalf("UpdateAppInstall installing: %v", err)
	}
	installed, err := s.CreateAppInstall(ctx, defaultID)
	if err != nil {
		t.Fatalf("CreateAppInstall installed: %v", err)
	}
	if err := s.UpdateAppInstall(ctx, installed.ID, AppInstallStateInstalled, "com.installed", "Installed", "", ""); err != nil {
		t.Fatalf("UpdateAppInstall installed: %v", err)
	}
	failed, err := s.CreateAppInstall(ctx, defaultID)
	if err != nil {
		t.Fatalf("CreateAppInstall failed: %v", err)
	}
	if err := s.UpdateAppInstall(ctx, failed.ID, AppInstallStateFailed, "com.failed", "Failed", "custom", "custom error"); err != nil {
		t.Fatalf("UpdateAppInstall failed: %v", err)
	}

	if err := s.FailIncompleteAppInstalls(ctx); err != nil {
		t.Fatalf("FailIncompleteAppInstalls: %v", err)
	}

	for _, id := range []string{validating.ID, installing.ID} {
		got, err := s.GetAppInstall(ctx, id)
		if err != nil {
			t.Fatalf("GetAppInstall %s: %v", id, err)
		}
		if got.State != AppInstallStateFailed {
			t.Fatalf("install %s State = %q, want %q", id, got.State, AppInstallStateFailed)
		}
		if got.ErrorCode != "interrupted" {
			t.Fatalf("install %s ErrorCode = %q, want %q", id, got.ErrorCode, "interrupted")
		}
		if got.ErrorMessage != "server restarted before install finished" {
			t.Fatalf("install %s ErrorMessage = %q", id, got.ErrorMessage)
		}
		if got.UpdatedAt.Location() != time.UTC {
			t.Fatalf("install %s UpdatedAt not UTC: %v", id, got.UpdatedAt.Location())
		}
	}

	gotInstalled, err := s.GetAppInstall(ctx, installed.ID)
	if err != nil {
		t.Fatalf("GetAppInstall installed: %v", err)
	}
	if gotInstalled.State != AppInstallStateInstalled || gotInstalled.ErrorCode != "" || gotInstalled.ErrorMessage != "" {
		t.Fatalf("install installed altered: %+v", gotInstalled)
	}

	gotFailed, err := s.GetAppInstall(ctx, failed.ID)
	if err != nil {
		t.Fatalf("GetAppInstall failed: %v", err)
	}
	if gotFailed.State != AppInstallStateFailed || gotFailed.ErrorCode != "custom" || gotFailed.ErrorMessage != "custom error" {
		t.Fatalf("install failed altered: %+v", gotFailed)
	}

	if err := s.FailIncompleteAppInstalls(ctx); err != nil {
		t.Fatalf("second FailIncompleteAppInstalls call: %v", err)
	}
}

func TestDeleteInstanceCascadesAppsAndInstalls(t *testing.T) {
	ctx := context.Background()
	s := openAppsTestStore(t)

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	other, err := s.CreateInstance(ctx, "Other")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	if _, err := s.UpsertApp(ctx, App{InstanceID: defaultID, Package: "com.default", VersionCode: 1, VersionName: "1.0"}); err != nil {
		t.Fatalf("UpsertApp default: %v", err)
	}
	defaultInstall, err := s.CreateAppInstall(ctx, defaultID)
	if err != nil {
		t.Fatalf("CreateAppInstall default: %v", err)
	}
	if _, err := s.UpsertApp(ctx, App{InstanceID: other.ID, Package: "com.other", VersionCode: 2, VersionName: "2.0"}); err != nil {
		t.Fatalf("UpsertApp other: %v", err)
	}
	otherInstall, err := s.CreateAppInstall(ctx, other.ID)
	if err != nil {
		t.Fatalf("CreateAppInstall other: %v", err)
	}

	count := func(table, instanceID string) int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE instance_id = ?`, instanceID).Scan(&n); err != nil {
			t.Fatalf("contar %s: %v", table, err)
		}
		return n
	}
	if got := count("apps", other.ID); got != 1 {
		t.Fatalf("apps other before delete = %d, want 1", got)
	}
	if got := count("app_installs", other.ID); got != 1 {
		t.Fatalf("app_installs other before delete = %d, want 1", got)
	}

	if err := s.DeleteInstance(ctx, other.ID); err != nil {
		t.Fatalf("DeleteInstance other: %v", err)
	}

	if got := count("apps", other.ID); got != 0 {
		t.Fatalf("apps other after delete = %d, want 0", got)
	}
	if got := count("app_installs", other.ID); got != 0 {
		t.Fatalf("app_installs other after delete = %d, want 0", got)
	}
	if _, err := s.GetApp(ctx, other.ID, "com.other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetApp other after delete error = %v, want ErrNotFound", err)
	}
	if _, err := s.GetAppInstall(ctx, otherInstall.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAppInstall other after delete error = %v, want ErrNotFound", err)
	}

	if got := count("apps", defaultID); got != 1 {
		t.Fatalf("apps default after deleting other = %d, want 1", got)
	}
	if got := count("app_installs", defaultID); got != 1 {
		t.Fatalf("app_installs default after deleting other = %d, want 1", got)
	}
	if _, err := s.GetAppInstall(ctx, defaultInstall.ID); err != nil {
		t.Fatalf("GetAppInstall default after deleting other: %v", err)
	}
}

func TestAppScansWrapInvalidTimestamps(t *testing.T) {
	ctx := context.Background()
	s := openAppsTestStore(t)

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO apps (instance_id, package, label, version_code, version_name, icon_path, size_bytes, installed_at) VALUES (?, ?, ?, 1, '1.0', NULL, 0, ?)`, defaultID, "com.bad", "Bad", "not-a-time"); err != nil {
		t.Fatalf("insert app with invalid timestamp: %v", err)
	}
	if _, err := s.GetApp(ctx, defaultID, "com.bad"); err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "installed_at") {
		t.Fatalf("GetApp invalid timestamp error = %v, want wrapped parse error", err)
	}

	install, err := s.CreateAppInstall(ctx, defaultID)
	if err != nil {
		t.Fatalf("CreateAppInstall: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE app_installs SET updated_at = ? WHERE id = ?`, "not-a-time", install.ID); err != nil {
		t.Fatalf("update invalid timestamp: %v", err)
	}
	if _, err := s.GetAppInstall(ctx, install.ID); err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "updated_at") {
		t.Fatalf("GetAppInstall invalid timestamp error = %v, want wrapped parse error", err)
	}
}
