package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"stasis.local/server/internal/store"
)

func TestNewValidationAndDirectories(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	inst, err := st.CreateInstance(ctx, "inst")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	instances := newFakeInstances(inst)
	adb := &fakeADB{}
	ext := &fakeExtractor{}

	validCfg := func(dir string) Config {
		return Config{
			DataDir:                 dir,
			MaxZipEntries:           10,
			MaxZipUncompressedBytes: 1000,
		}
	}

	cases := []struct {
		name string
		cfg  Config
		st   Store
		i    Instances
		a    ADB
		e    Extractor
	}{
		{name: "empty data_dir", cfg: validCfg(""), st: st, i: instances, a: adb, e: ext},
		{name: "max zip entries zero", cfg: func() Config { c := validCfg(t.TempDir()); c.MaxZipEntries = 0; return c }(), st: st, i: instances, a: adb, e: ext},
		{name: "max zip bytes zero", cfg: func() Config { c := validCfg(t.TempDir()); c.MaxZipUncompressedBytes = 0; return c }(), st: st, i: instances, a: adb, e: ext},
		{name: "store nil", cfg: validCfg(t.TempDir()), st: nil, i: instances, a: adb, e: ext},
		{name: "instances nil", cfg: validCfg(t.TempDir()), st: st, i: nil, a: adb, e: ext},
		{name: "adb nil", cfg: validCfg(t.TempDir()), st: st, i: instances, a: nil, e: ext},
		{name: "extractor nil", cfg: validCfg(t.TempDir()), st: st, i: instances, a: adb, e: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.cfg, tc.st, tc.i, tc.a, tc.e); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}

	dataDir := filepath.Join(t.TempDir(), "data")
	svc, err := New(validCfg(dataDir), st, instances, adb, ext)
	if err != nil {
		t.Fatalf("valid New: %v", err)
	}
	tmpInfo, err := os.Stat(filepath.Join(dataDir, "tmp"))
	if err != nil {
		t.Fatalf("stat tmp: %v", err)
	}
	if !tmpInfo.IsDir() || tmpInfo.Mode().Perm() != 0o700 {
		t.Fatalf("tmp dir mode = %v", tmpInfo.Mode())
	}
	blobsInfo, err := os.Stat(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("stat blobs: %v", err)
	}
	if !blobsInfo.IsDir() || blobsInfo.Mode().Perm() != 0o750 {
		t.Fatalf("blobs dir mode = %v", blobsInfo.Mode())
	}

	dir1, err := svc.NewUploadDir()
	if err != nil {
		t.Fatalf("NewUploadDir 1: %v", err)
	}
	dir2, err := svc.NewUploadDir()
	if err != nil {
		t.Fatalf("NewUploadDir 2: %v", err)
	}
	if dir1 == dir2 {
		t.Fatalf("duplicate upload directories: %q", dir1)
	}
	for _, dir := range []string{dir1, dir2} {
		if !filepath.IsAbs(dir) || !strings.HasPrefix(dir, filepath.Join(dataDir, "tmp")+string(filepath.Separator)) {
			t.Fatalf("upload dir not absolute/under tmp: %q", dir)
		}
		if !strings.HasPrefix(filepath.Base(dir), "upload-") {
			t.Fatalf("upload dir without upload- prefix: %q", dir)
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("invalid upload dir %q: %v", dir, err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("upload dir mode = %v", info.Mode())
		}
	}
}

func TestSubmitInstallAndRunSuccess(t *testing.T) {
	env := newTestEnv(t, nil)
	icon := []byte{0x89, 'P', 'N', 'G', 9, 8, 7}
	env.extractor.meta = Metadata{
		Package:     "com.example.app",
		Label:       "Example App",
		VersionName: "2.5.0",
		VersionCode: 250,
		IconPNG:     icon,
	}
	startRun(t, env)

	uploadDir, err := env.svc.NewUploadDir()
	if err != nil {
		t.Fatalf("NewUploadDir: %v", err)
	}
	baseData := []byte("base-apk-bytes-123")
	splitData := []byte("split-bytes")
	obbData := []byte("obb-bytes-456")
	base := writeUploadFile(t, uploadDir, "base.apk", baseData)
	split := writeUploadFile(t, uploadDir, "a_split.apk", splitData)
	obb := writeUploadFile(t, uploadDir, "main.1.obb", obbData)

	install, err := env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir, []UploadFile{split, base}, []UploadFile{obb})
	if err != nil {
		t.Fatalf("SubmitInstall: %v", err)
	}
	if install.State != "installing" || install.Package != "com.example.app" || install.Label != "Example App" {
		t.Fatalf("install = %+v", install)
	}
	mustNotExist(t, uploadDir)

	got := waitInstall(t, env, install.ID, "installed", "")
	if got.Package != "com.example.app" || got.Label != "Example App" {
		t.Fatalf("final install = %+v", got)
	}

	calls := env.extractor.callPaths()
	if len(calls) != 1 || filepath.Base(calls[0]) != "base.apk" {
		t.Fatalf("Extract calls = %v", calls)
	}

	installs, _, pushes, shells := env.adb.snapshot()
	if len(installs) != 1 || installs[0].host != env.instances.host {
		t.Fatalf("Install calls = %+v", installs)
	}
	if len(installs[0].apks) != 2 {
		t.Fatalf("Install apks = %v", installs[0].apks)
	}
	if filepath.Base(installs[0].apks[0]) != "base.apk" {
		t.Fatalf("base must come first, apks = %v", installs[0].apks)
	}
	if filepath.Base(installs[0].apks[1]) != "a_split.apk" {
		t.Fatalf("second apk = %q", installs[0].apks[1])
	}
	for _, p := range installs[0].apks {
		if !strings.HasPrefix(p, filepath.Join(env.dataDir, "blobs")) {
			t.Fatalf("unexpected apk blob path: %q", p)
		}
		mustExist(t, p)
	}
	if len(shells) != 2 ||
		strings.Join(shells[0].args, " ") != "appops set com.example.app REQUEST_INSTALL_PACKAGES allow" ||
		strings.Join(shells[1].args, " ") != "mkdir -p /sdcard/Android/obb/com.example.app" {
		t.Fatalf("Shell calls = %+v", shells)
	}
	if len(pushes) != 1 {
		t.Fatalf("Push calls = %+v", pushes)
	}
	if pushes[0].remote != "/sdcard/Android/obb/com.example.app/main.1.obb" {
		t.Fatalf("remote = %q", pushes[0].remote)
	}
	if filepath.Base(pushes[0].local) != "main.1.obb" || !strings.HasPrefix(pushes[0].local, filepath.Join(env.dataDir, "blobs")) {
		t.Fatalf("local push = %q", pushes[0].local)
	}

	app, err := env.store.GetApp(context.Background(), env.inst.ID, "com.example.app")
	if err != nil {
		t.Fatalf("GetApp: %v", err)
	}
	wantSize := int64(len(baseData) + len(splitData) + len(obbData))
	if app.Label != "Example App" || app.VersionCode != 250 || app.VersionName != "2.5.0" || app.SizeBytes != wantSize {
		t.Fatalf("app = %+v, want size %d", app, wantSize)
	}
	if !strings.HasPrefix(app.IconPath, "blobs/icons/") || !strings.HasSuffix(app.IconPath, ".png") {
		t.Fatalf("IconPath = %q", app.IconPath)
	}
	iconData, err := env.svc.Icon(context.Background(), env.inst.ID, "com.example.app")
	if err != nil {
		t.Fatalf("Icon: %v", err)
	}
	if !bytes.Equal(iconData, icon) {
		t.Fatalf("icon = %v, want %v", iconData, icon)
	}
	apps, err := env.svc.ListApps(context.Background(), env.inst.ID)
	if err != nil || len(apps) != 1 || apps[0].Package != "com.example.app" {
		t.Fatalf("ListApps = %+v, err=%v", apps, err)
	}
	gotApp, err := env.svc.GetApp(context.Background(), env.inst.ID, "com.example.app")
	if err != nil || gotApp.Package != "com.example.app" {
		t.Fatalf("GetApp service = %+v, err=%v", gotApp, err)
	}
	fetchedInstall, err := env.svc.GetAppInstall(context.Background(), env.inst.ID, install.ID)
	if err != nil || fetchedInstall.State != "installed" {
		t.Fatalf("GetAppInstall = %+v, err=%v", fetchedInstall, err)
	}
}

func TestKeepBlobsFalseKeepsFilesUntilDoneAndCleansUploadDir(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.KeepBlobs = false
	})
	env.extractor.meta.IconPNG = nil
	startRun(t, env)

	resumeStarted := make(chan struct{})
	release := make(chan struct{})
	env.instances.resumeHook = func(ctx context.Context, id string) error {
		close(resumeStarted)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	uploadDir, err := env.svc.NewUploadDir()
	if err != nil {
		t.Fatalf("NewUploadDir: %v", err)
	}
	apk := writeUploadFile(t, uploadDir, "base.apk", []byte("apk-keep"))
	obb := writeUploadFile(t, uploadDir, "data.obb", []byte("obb-keep"))
	install, err := env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir, []UploadFile{apk}, []UploadFile{obb})
	if err != nil {
		t.Fatalf("SubmitInstall: %v", err)
	}
	<-resumeStarted
	// While the job is in progress, the files remain in uploadDir.
	mustExist(t, apk.Path)
	mustExist(t, obb.Path)
	close(release)

	waitInstall(t, env, install.ID, "installed", "")
	mustNotExist(t, uploadDir)
	mustNotExist(t, apk.Path)
	mustNotExist(t, obb.Path)

	installs, _, pushes, _ := env.adb.snapshot()
	if len(installs) != 1 || len(installs[0].apks) != 1 {
		t.Fatalf("Install calls = %+v", installs)
	}
	if !strings.HasPrefix(installs[0].apks[0], uploadDir) {
		t.Fatalf("KeepBlobs=false should install from uploadDir, got %q", installs[0].apks[0])
	}
	if len(pushes) != 1 || filepath.Base(pushes[0].local) != "data.obb" || !strings.HasPrefix(pushes[0].local, uploadDir) {
		t.Fatalf("Push calls = %+v", pushes)
	}

	entries, err := os.ReadDir(filepath.Join(env.dataDir, "blobs"))
	if err != nil {
		t.Fatalf("ReadDir blobs: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("blobs should be empty with KeepBlobs=false and nil icon, entries=%v", entries)
	}
}

func TestBlobDeduplication(t *testing.T) {
	env := newTestEnv(t, nil)
	env.extractor.meta.IconPNG = nil
	startRun(t, env)

	data := []byte("same-apk-content")
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	blobPath := filepath.Join(env.dataDir, "blobs", hash, "base.apk")

	submit := func() store.AppInstall {
		t.Helper()
		uploadDir, err := env.svc.NewUploadDir()
		if err != nil {
			t.Fatalf("NewUploadDir: %v", err)
		}
		file := writeUploadFile(t, uploadDir, "base.apk", data)
		install, err := env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir, []UploadFile{file}, nil)
		if err != nil {
			t.Fatalf("SubmitInstall: %v", err)
		}
		mustNotExist(t, uploadDir)
		return install
	}

	inst1 := submit()
	waitInstall(t, env, inst1.ID, "installed", "")
	info1, err := os.Stat(blobPath)
	if err != nil {
		t.Fatalf("stat blob: %v", err)
	}

	inst2 := submit()
	waitInstall(t, env, inst2.ID, "installed", "")
	info2, err := os.Stat(blobPath)
	if err != nil {
		t.Fatalf("stat blob 2: %v", err)
	}
	if !os.SameFile(info1, info2) {
		t.Fatal("the blob was rewritten instead of deduplicated")
	}
	entries, err := os.ReadDir(filepath.Dir(blobPath))
	if err != nil {
		t.Fatalf("ReadDir blob dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "base.apk" {
		t.Fatalf("blob dir contents = %v", entries)
	}
}

func TestSubmitInstallInstanceNotFound(t *testing.T) {
	env := newTestEnv(t, nil)
	env.instances.getErr = fmt.Errorf("%w: instance missing", store.ErrNotFound)
	uploadDir, err := env.svc.NewUploadDir()
	if err != nil {
		t.Fatalf("NewUploadDir: %v", err)
	}
	file := writeUploadFile(t, uploadDir, "base.apk", []byte("apk"))
	_, err = env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir, []UploadFile{file}, nil)
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err = %v, want store.ErrNotFound", err)
	}
	if errors.Is(err, ErrInvalidUpload) {
		t.Fatalf("ErrNotFound must not be wrapped as ErrInvalidUpload: %v", err)
	}
	mustNotExist(t, uploadDir)
	if len(env.extractor.callPaths()) != 0 {
		t.Fatal("metadata must not have been extracted with a missing instance")
	}
}

func TestSubmitInstallCanceledQueueAndQueueFull(t *testing.T) {
	t.Run("queue full", func(t *testing.T) {
		env := newTestEnv(t, func(cfg *Config) { cfg.KeepBlobs = false })
		env.svc.jobs = make(chan job, 1)

		uploadDir1, _ := env.svc.NewUploadDir()
		file1 := writeUploadFile(t, uploadDir1, "base.apk", []byte("apk-1"))
		inst1, err := env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir1, []UploadFile{file1}, nil)
		if err != nil {
			t.Fatalf("SubmitInstall 1: %v", err)
		}
		if inst1.State != "installing" {
			t.Fatalf("inst1 = %+v", inst1)
		}
		t.Cleanup(func() { _ = os.RemoveAll(uploadDir1) })

		uploadDir2, _ := env.svc.NewUploadDir()
		file2 := writeUploadFile(t, uploadDir2, "base.apk", []byte("apk-2"))
		_, err = env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir2, []UploadFile{file2}, nil)
		if err == nil {
			t.Fatal("expected queue full error")
		}
		if errors.Is(err, ErrInvalidUpload) {
			t.Fatalf("queue full is not ErrInvalidUpload: %v", err)
		}
		// The first install remains in installing because there is no Run.
		got1, gerr := env.store.GetAppInstall(context.Background(), inst1.ID)
		if gerr != nil || got1.State != "installing" {
			t.Fatalf("inst1 state = %+v, err=%v", got1, gerr)
		}
		failedID := env.spy.lastInstallID()
		if failedID == "" || failedID == inst1.ID {
			t.Fatalf("failed install not recorded: %q", failedID)
		}
		got2, gerr := env.store.GetAppInstall(context.Background(), failedID)
		if gerr != nil || got2.State != "failed" || got2.ErrorCode != "queue_full" {
			t.Fatalf("inst2 state = %+v, err=%v", got2, gerr)
		}
		mustNotExist(t, uploadDir2)
	})

	t.Run("canceled while enqueuing", func(t *testing.T) {
		env := newTestEnv(t, func(cfg *Config) { cfg.KeepBlobs = false })
		env.svc.jobs = make(chan job, 1)
		ctx, cancel := context.WithCancel(context.Background())
		env.svc.store = &cancelOnGetInstallStore{Store: env.svc.store, cancel: cancel}

		uploadDir, _ := env.svc.NewUploadDir()
		file := writeUploadFile(t, uploadDir, "base.apk", []byte("apk-cancel"))
		_, err := env.svc.SubmitInstall(ctx, env.inst.ID, uploadDir, []UploadFile{file}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrInvalidUpload) {
			t.Fatalf("canceled must not be ErrInvalidUpload: %v", err)
		}
		mustNotExist(t, uploadDir)
		failedID := env.spy.lastInstallID()
		if failedID == "" {
			t.Fatal("install was not recorded")
		}
		got, gerr := env.store.GetAppInstall(context.Background(), failedID)
		if gerr != nil || got.State != "failed" || got.ErrorCode != "canceled" {
			t.Fatalf("inst state = %+v, err=%v", got, gerr)
		}
	})
}

type cancelOnGetInstallStore struct {
	Store
	cancel context.CancelFunc
	once   sync.Once
}

func (s *cancelOnGetInstallStore) GetAppInstall(ctx context.Context, id string) (store.AppInstall, error) {
	inst, err := s.Store.GetAppInstall(ctx, id)
	s.once.Do(s.cancel)
	return inst, err
}

type failUpsertStore struct {
	Store
}

func (s *failUpsertStore) UpsertApp(ctx context.Context, app store.App) (store.App, error) {
	return store.App{}, errors.New("upsert boom")
}

func TestRunFailurePaths(t *testing.T) {
	longMsg := strings.Repeat("x", 1000)

	cases := []struct {
		name           string
		setup          func(env *testEnv)
		withOBB        bool
		wantCode       string
		wantUninstall  bool
		wantInstall    bool
		wantShell      bool
		wantPush       bool
		wantMessageLen int
	}{
		{
			name: "resume fails",
			setup: func(env *testEnv) {
				env.instances.resumeErr = errors.New("resume boom")
			},
			wantCode: "instance_error",
		},
		{
			name: "container ip fails",
			setup: func(env *testEnv) {
				env.instances.containerErr = errors.New("no ip")
			},
			wantCode: "instance_error",
		},
		{
			name: "install fails",
			setup: func(env *testEnv) {
				env.adb.installErr = errors.New(longMsg)
			},
			wantCode:       "install_failed",
			wantInstall:    true,
			wantMessageLen: maxErrorMessageBytes,
		},
		{
			name:    "obb push fails",
			withOBB: true,
			setup: func(env *testEnv) {
				env.adb.pushErr = errors.New("push denied")
			},
			wantCode:      "obb_failed",
			wantUninstall: true,
			wantInstall:   true,
			wantShell:     true,
			wantPush:      true,
		},
		{
			name:    "obb mkdir fails",
			withOBB: true,
			setup: func(env *testEnv) {
				env.adb.shellErr = errors.New("mkdir denied")
			},
			wantCode:      "obb_failed",
			wantUninstall: true,
			wantInstall:   true,
			wantShell:     true,
		},
		{
			name: "store upsert fails",
			setup: func(env *testEnv) {
				env.svc.store = &failUpsertStore{Store: env.svc.store}
			},
			wantCode:    "store_error",
			wantInstall: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, func(cfg *Config) { cfg.KeepBlobs = false })
			tc.setup(env)
			startRun(t, env)

			uploadDir, err := env.svc.NewUploadDir()
			if err != nil {
				t.Fatalf("NewUploadDir: %v", err)
			}
			file := writeUploadFile(t, uploadDir, "base.apk", []byte("apk-failure"))
			var obbs []UploadFile
			if tc.withOBB {
				obbs = append(obbs, writeUploadFile(t, uploadDir, "main.obb", []byte("obb-failure")))
			}
			install, err := env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir, []UploadFile{file}, obbs)
			if err != nil {
				t.Fatalf("SubmitInstall: %v", err)
			}
			got := waitInstall(t, env, install.ID, "failed", tc.wantCode)
			mustNotExist(t, uploadDir)

			installs, uninstalls, pushes, shells := env.adb.snapshot()
			if tc.wantInstall && len(installs) != 1 {
				t.Fatalf("Install calls = %+v", installs)
			}
			if !tc.wantInstall && len(installs) != 0 {
				t.Fatalf("Install must not be called: %+v", installs)
			}
			if tc.wantUninstall {
				if len(uninstalls) != 1 || uninstalls[0].host != env.instances.host || uninstalls[0].pkg != "com.example.game" {
					t.Fatalf("Uninstall rollback calls = %+v", uninstalls)
				}
			} else if len(uninstalls) != 0 {
				t.Fatalf("Uninstall must not be called: %+v", uninstalls)
			}
			filteredShells := withoutInstallPermissionGrant(shells)
			if tc.wantShell != (len(filteredShells) == 1) {
				t.Fatalf("Shell calls = %+v", shells)
			}
			if tc.wantPush != (len(pushes) == 1) {
				t.Fatalf("Push calls = %+v", pushes)
			}
			if tc.wantMessageLen > 0 && len(got.ErrorMessage) != tc.wantMessageLen {
				t.Fatalf("ErrorMessage len = %d, want %d", len(got.ErrorMessage), tc.wantMessageLen)
			}
			if _, err := env.store.GetApp(context.Background(), env.inst.ID, "com.example.game"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("app must not be saved, err=%v", err)
			}
		})
	}
}

func TestRunStartMarksIncompleteInstallsFailed(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()

	validating, err := env.store.CreateAppInstall(ctx, env.inst.ID)
	if err != nil {
		t.Fatalf("CreateAppInstall validating: %v", err)
	}
	installing, err := env.store.CreateAppInstall(ctx, env.inst.ID)
	if err != nil {
		t.Fatalf("CreateAppInstall installing: %v", err)
	}
	if err := env.store.UpdateAppInstall(ctx, installing.ID, store.AppInstallStateInstalling, "com.example.old", "Old", "", ""); err != nil {
		t.Fatalf("UpdateAppInstall installing: %v", err)
	}

	startRun(t, env)
	gotV := waitInstall(t, env, validating.ID, "failed", "interrupted")
	gotI := waitInstall(t, env, installing.ID, "failed", "interrupted")
	if gotV.ErrorMessage == "" || gotI.ErrorMessage == "" {
		t.Fatalf("empty messages: %+v %+v", gotV, gotI)
	}
	installs, _, _, _ := env.adb.snapshot()
	if len(installs) != 0 {
		t.Fatalf("there must be no ADB calls: %+v", installs)
	}
}

func TestRunQueuedJobInterruptedOnContextCancel(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) { cfg.KeepBlobs = false })
	started := make(chan struct{})
	var once sync.Once
	env.instances.resumeHook = func(ctx context.Context, id string) error {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return ctx.Err()
	}
	cancel, wait := startRun(t, env)

	uploadDir1, err := env.svc.NewUploadDir()
	if err != nil {
		t.Fatalf("NewUploadDir 1: %v", err)
	}
	file1 := writeUploadFile(t, uploadDir1, "base.apk", []byte("apk-1"))
	inst1, err := env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir1, []UploadFile{file1}, nil)
	if err != nil {
		t.Fatalf("SubmitInstall 1: %v", err)
	}
	<-started

	uploadDir2, err := env.svc.NewUploadDir()
	if err != nil {
		t.Fatalf("NewUploadDir 2: %v", err)
	}
	file2 := writeUploadFile(t, uploadDir2, "base.apk", []byte("apk-2"))
	inst2, err := env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir2, []UploadFile{file2}, nil)
	if err != nil {
		t.Fatalf("SubmitInstall 2: %v", err)
	}

	cancel()
	wait()

	waitInstall(t, env, inst2.ID, "failed", "interrupted")
	mustNotExist(t, uploadDir2)
	waitInstall(t, env, inst1.ID, "failed", "instance_error")
	mustNotExist(t, uploadDir1)
}

func TestGetAppInstallMismatch(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	install, err := env.store.CreateAppInstall(ctx, env.inst.ID)
	if err != nil {
		t.Fatalf("CreateAppInstall: %v", err)
	}

	got, err := env.svc.GetAppInstall(ctx, env.inst.ID, install.ID)
	if err != nil || got.ID != install.ID {
		t.Fatalf("own GetAppInstall = %+v, err=%v", got, err)
	}
	if _, err := env.svc.GetAppInstall(ctx, "other-instance", install.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("mismatch err = %v, want store.ErrNotFound", err)
	}
	if _, err := env.svc.GetAppInstall(ctx, env.inst.ID, "does-not-exist"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing err = %v, want store.ErrNotFound", err)
	}
}

func TestDeleteApp(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	pkg := "com.example.delete"
	if _, err := env.store.UpsertApp(ctx, store.App{
		InstanceID:  env.inst.ID,
		Package:     pkg,
		Label:       "Delete Me",
		VersionCode: 1,
		VersionName: "1.0",
	}); err != nil {
		t.Fatalf("UpsertApp: %v", err)
	}
	// The rm -rf of OBB is best-effort: a Shell error must not prevent deletion.
	env.adb.shellErr = errors.New("rm failed")

	if err := env.svc.DeleteApp(ctx, env.inst.ID, pkg); err != nil {
		t.Fatalf("DeleteApp: %v", err)
	}
	if env.instances.resumeCalls != 1 || env.instances.containerCalls != 1 {
		t.Fatalf("resume=%d container=%d", env.instances.resumeCalls, env.instances.containerCalls)
	}
	_, uninstalls, _, shells := env.adb.snapshot()
	if len(uninstalls) != 1 || uninstalls[0].host != env.instances.host || uninstalls[0].pkg != pkg {
		t.Fatalf("Uninstall calls = %+v", uninstalls)
	}
	if len(shells) != 1 || strings.Join(shells[0].args, " ") != "rm -rf /sdcard/Android/obb/"+pkg {
		t.Fatalf("Shell calls = %+v", shells)
	}
	if _, err := env.store.GetApp(ctx, env.inst.ID, pkg); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("app should have been deleted, err=%v", err)
	}

	// Missing package: ErrNotFound without touching the instance or ADB.
	resumeBefore := env.instances.resumeCalls
	if err := env.svc.DeleteApp(ctx, env.inst.ID, "com.example.missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err = %v, want store.ErrNotFound", err)
	}
	if env.instances.resumeCalls != resumeBefore {
		t.Fatal("must not have resumed the instance for a missing package")
	}
}

func TestDeleteAppUninstallFailureKeepsRow(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	pkg := "com.example.faildel"
	if _, err := env.store.UpsertApp(ctx, store.App{InstanceID: env.inst.ID, Package: pkg}); err != nil {
		t.Fatalf("UpsertApp: %v", err)
	}
	env.adb.uninstallErr = errors.New("uninstall denied")
	if err := env.svc.DeleteApp(ctx, env.inst.ID, pkg); err == nil {
		t.Fatal("expected uninstall error")
	}
	if _, err := env.store.GetApp(ctx, env.inst.ID, pkg); err != nil {
		t.Fatalf("app must remain if Uninstall fails: %v", err)
	}
}

func TestIcon(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()

	iconData := []byte("png-icon-bytes")
	iconRel := "blobs/icons/abc123.png"
	iconFull := filepath.Join(env.dataDir, "blobs", "icons", "abc123.png")
	if err := os.MkdirAll(filepath.Dir(iconFull), 0o750); err != nil {
		t.Fatalf("mkdir icons: %v", err)
	}
	if err := os.WriteFile(iconFull, iconData, 0o644); err != nil {
		t.Fatalf("write icon: %v", err)
	}

	secret := filepath.Join(env.dataDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}

	seed := func(pkg, iconPath string) {
		t.Helper()
		if _, err := env.store.UpsertApp(ctx, store.App{
			InstanceID: env.inst.ID,
			Package:    pkg,
			Label:      pkg,
			IconPath:   iconPath,
		}); err != nil {
			t.Fatalf("UpsertApp %s: %v", pkg, err)
		}
	}

	seed("com.example.withicon", iconRel)
	got, err := env.svc.Icon(ctx, env.inst.ID, "com.example.withicon")
	if err != nil || !bytes.Equal(got, iconData) {
		t.Fatalf("Icon = %q, err=%v", got, err)
	}

	seed("com.example.noicon", "")
	if _, err := env.svc.Icon(ctx, env.inst.ID, "com.example.noicon"); !errors.Is(err, ErrNoIcon) {
		t.Fatalf("no icon err = %v, want ErrNoIcon", err)
	}

	seed("com.example.missingfile", "blobs/icons/missing.png")
	if _, err := env.svc.Icon(ctx, env.inst.ID, "com.example.missingfile"); !errors.Is(err, ErrNoIcon) {
		t.Fatalf("missing file err = %v, want ErrNoIcon", err)
	}

	for i, bad := range []string{"../secret.txt", "blobs/../../secret.txt", "blobs/icons/../../secret.txt", "/etc/passwd"} {
		pkg := fmt.Sprintf("com.example.badpath%d", i)
		seed(pkg, bad)
		if _, err := env.svc.Icon(ctx, env.inst.ID, pkg); !errors.Is(err, ErrNoIcon) {
			t.Fatalf("path traversal %q err = %v, want ErrNoIcon", bad, err)
		}
	}
}

func TestRunStopsOnCancelWithNoJobs(t *testing.T) {
	env := newTestEnv(t, nil)
	cancel, wait := startRun(t, env)
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		wait()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
