package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSubmitInstallArchivePrepAndRun(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.KeepBlobs = false
	})
	icon := []byte{0x89, 'P', 'N', 'G', 1, 2, 3}
	env.extractor.meta = Metadata{
		Package:     "com.example.game",
		Label:       "Game Bundle",
		VersionName: "3.1.4",
		VersionCode: 314,
		IconPNG:     icon,
	}

	_, waitRun := startRun(t, env)
	_ = waitRun

	uploadDir, err := env.svc.NewUploadDir()
	if err != nil {
		t.Fatalf("NewUploadDir: %v", err)
	}
	baseData := []byte("base-apk-contents")
	splitData := []byte("split-config-contents")
	obbData := []byte("obb-contents-123")
	archivePath := filepath.Join(uploadDir, "game.xapk")
	writeZipFile(t, archivePath, []zipSpec{
		{name: "base.apk", data: baseData},
		{name: "split_config.arm64_v8a.apk", data: splitData},
		{name: "Android/obb/com.example.game/main.1.pkg.obb", data: obbData},
		{name: "readme.txt", data: []byte("ignored")},
	})

	install, err := env.svc.SubmitInstall(context.Background(), env.inst.ID, uploadDir, []UploadFile{{Name: "game.xapk", Path: archivePath}}, nil)
	if err != nil {
		t.Fatalf("SubmitInstall: %v", err)
	}
	if install.InstanceID != env.inst.ID || install.State != "installing" || install.Package != "com.example.game" || install.Label != "Game Bundle" {
		t.Fatalf("initial install = %+v", install)
	}

	done := waitInstall(t, env, install.ID, "installed", "")
	if done.Package != "com.example.game" || done.Label != "Game Bundle" {
		t.Fatalf("final install = %+v", done)
	}

	extractedDir := filepath.Join(uploadDir, "extracted")
	calls := env.extractor.callPaths()
	if len(calls) != 1 {
		t.Fatalf("Extract calls = %v", calls)
	}
	if filepath.Base(calls[0]) != "base.apk" || filepath.Dir(calls[0]) != extractedDir {
		t.Fatalf("Extract base path = %q", calls[0])
	}

	installs, _, pushes, shells := env.adb.snapshot()
	if len(installs) != 1 {
		t.Fatalf("Install calls = %+v", installs)
	}
	if installs[0].host != env.instances.host {
		t.Fatalf("Install host = %q", installs[0].host)
	}
	if len(installs[0].apks) != 2 {
		t.Fatalf("Install apks = %v", installs[0].apks)
	}
	if filepath.Base(installs[0].apks[0]) != "base.apk" {
		t.Fatalf("first apk = %q, want base.apk", installs[0].apks[0])
	}
	if filepath.Base(installs[0].apks[1]) != "split_config.arm64_v8a.apk" {
		t.Fatalf("second apk = %q", installs[0].apks[1])
	}

	if len(shells) != 2 ||
		strings.Join(shells[0].args, " ") != "appops set com.example.game REQUEST_INSTALL_PACKAGES allow" ||
		strings.Join(shells[1].args, " ") != "mkdir -p /sdcard/Android/obb/com.example.game" {
		t.Fatalf("Shell calls = %+v", shells)
	}
	if len(pushes) != 1 {
		t.Fatalf("Push calls = %+v", pushes)
	}
	if pushes[0].remote != "/sdcard/Android/obb/com.example.game/main.1.pkg.obb" {
		t.Fatalf("remote push = %q", pushes[0].remote)
	}
	if filepath.Base(pushes[0].local) != "main.1.pkg.obb" || !strings.HasPrefix(pushes[0].local, extractedDir) {
		t.Fatalf("local push = %q", pushes[0].local)
	}

	app, err := env.store.GetApp(context.Background(), env.inst.ID, "com.example.game")
	if err != nil {
		t.Fatalf("GetApp: %v", err)
	}
	wantSize := int64(len(baseData) + len(splitData) + len(obbData))
	if app.Label != "Game Bundle" || app.VersionCode != 314 || app.VersionName != "3.1.4" || app.SizeBytes != wantSize {
		t.Fatalf("saved app = %+v, want size %d", app, wantSize)
	}
	if !strings.HasPrefix(app.IconPath, "blobs/icons/") || !strings.HasSuffix(app.IconPath, ".png") {
		t.Fatalf("IconPath = %q", app.IconPath)
	}
	mustExist(t, filepath.Join(env.dataDir, filepath.FromSlash(app.IconPath)))
	gotIcon, err := env.svc.Icon(context.Background(), env.inst.ID, "com.example.game")
	if err != nil {
		t.Fatalf("Icon: %v", err)
	}
	if !bytes.Equal(gotIcon, icon) {
		t.Fatalf("Icon = %v, want %v", gotIcon, icon)
	}
	if app.InstalledAt.IsZero() {
		t.Fatal("InstalledAt empty")
	}

	mustNotExist(t, uploadDir)
}

func TestSubmitInstallRejectsInvalidUploads(t *testing.T) {
	makeFiles := func(t *testing.T, uploadDir string, names ...string) []UploadFile {
		t.Helper()
		out := make([]UploadFile, 0, len(names))
		for _, name := range names {
			out = append(out, writeUploadFile(t, uploadDir, filepath.Base(name), []byte("data")))
		}
		return out
	}

	cases := []struct {
		name        string
		configure   func(cfg *Config)
		setup       func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile)
		skipDirGone bool
	}{
		{
			name: "no files",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				return uploadDir, nil, nil
			},
		},
		{
			name: "name with traversal",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				f := writeUploadFile(t, uploadDir, "evil.apk", []byte("x"))
				f.Name = "../evil.apk"
				return uploadDir, []UploadFile{f}, nil
			},
		},
		{
			name: "name with backslash",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				f := writeUploadFile(t, uploadDir, "evil.apk", []byte("x"))
				f.Name = `sub\evil.apk`
				return uploadDir, []UploadFile{f}, nil
			},
		},
		{
			name: "unsupported extension",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				return uploadDir, makeFiles(t, uploadDir, "app.txt"), nil
			},
		},
		{
			name: "container mixed with apk",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				files := makeFiles(t, uploadDir, "base.apk", "extra.apk")
				files[1].Name = "extra.apks"
				return uploadDir, files, nil
			},
		},
		{
			name: "invalid obb extension",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				files := makeFiles(t, uploadDir, "base.apk")
				bad := writeUploadFile(t, uploadDir, "data.txt", []byte("obb"))
				return uploadDir, files, []UploadFile{bad}
			},
		},
		{
			name: "file does not exist",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				return uploadDir, []UploadFile{{Name: "base.apk", Path: filepath.Join(uploadDir, "does-not-exist.apk")}}, nil
			},
		},
		{
			name:      "upload directory does not exist",
			configure: nil,
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				other := t.TempDir()
				f := writeNamedFile(t, filepath.Join(other, "base.apk"), []byte("apk"))
				return filepath.Join(t.TempDir(), "missing-upload-dir"), []UploadFile{f}, nil
			},
			skipDirGone: true,
		},
		{
			name: "invalid package",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				env.extractor.meta = Metadata{Package: "bad", VersionCode: 1}
				return uploadDir, makeFiles(t, uploadDir, "base.apk"), nil
			},
		},
		{
			name: "icon too large",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				env.extractor.meta = Metadata{
					Package:     "com.example.app",
					VersionCode: 1,
					IconPNG:     bytes.Repeat([]byte{'x'}, maxIconBytes+1),
				}
				return uploadDir, makeFiles(t, uploadDir, "base.apk"), nil
			},
		},
		{
			name: "zip traversal",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				archive := filepath.Join(uploadDir, "bundle.apks")
				writeZipFile(t, archive, []zipSpec{
					{name: "base.apk", data: []byte("apk")},
					{name: "../evil.apk", data: []byte("evil")},
				})
				return uploadDir, []UploadFile{{Name: "bundle.apks", Path: archive}}, nil
			},
		},
		{
			name: "zip absolute path",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				archive := filepath.Join(uploadDir, "bundle.apks")
				writeZipFile(t, archive, []zipSpec{
					{name: "base.apk", data: []byte("apk")},
					{name: "/abs.apk", data: []byte("abs")},
				})
				return uploadDir, []UploadFile{{Name: "bundle.apks", Path: archive}}, nil
			},
		},
		{
			name: "zip symlink",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				archive := filepath.Join(uploadDir, "bundle.apks")
				writeZipFile(t, archive, []zipSpec{
					{name: "base.apk", data: []byte("apk")},
					{name: "link.apk", data: []byte("../escape"), mode: os.ModeSymlink | 0o777},
				})
				return uploadDir, []UploadFile{{Name: "bundle.apks", Path: archive}}, nil
			},
		},
		{
			name: "zip directory entry",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				archive := filepath.Join(uploadDir, "bundle.apks")
				writeZipFile(t, archive, []zipSpec{
					{name: "base.apk", data: []byte("apk")},
					{name: "dir/", mode: os.ModeDir | 0o755},
				})
				return uploadDir, []UploadFile{{Name: "bundle.apks", Path: archive}}, nil
			},
		},
		{
			name: "zip too many entries",
			configure: func(cfg *Config) {
				cfg.MaxZipEntries = 2
			},
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				archive := filepath.Join(uploadDir, "bundle.apks")
				writeZipFile(t, archive, []zipSpec{
					{name: "base.apk", data: []byte("apk")},
					{name: "a.txt", data: []byte("a")},
					{name: "b.txt", data: []byte("b")},
				})
				return uploadDir, []UploadFile{{Name: "bundle.apks", Path: archive}}, nil
			},
		},
		{
			name: "zip uncompressed size exceeded",
			configure: func(cfg *Config) {
				cfg.MaxZipUncompressedBytes = 1000
			},
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				archive := filepath.Join(uploadDir, "bundle.apks")
				writeZipFile(t, archive, []zipSpec{
					{name: "base.apk", data: bytes.Repeat([]byte{'a'}, 800)},
					{name: "ignore.bin", data: bytes.Repeat([]byte{'b'}, 300)},
				})
				return uploadDir, []UploadFile{{Name: "bundle.apks", Path: archive}}, nil
			},
		},
		{
			name: "zip without apk",
			setup: func(t *testing.T, env *testEnv, uploadDir string) (string, []UploadFile, []UploadFile) {
				archive := filepath.Join(uploadDir, "bundle.apks")
				writeZipFile(t, archive, []zipSpec{
					{name: "Android/obb/com.example/main.obb", data: []byte("obb")},
					{name: "readme.txt", data: []byte("readme")},
				})
				return uploadDir, []UploadFile{{Name: "bundle.apks", Path: archive}}, nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, tc.configure)
			uploadDir, err := env.svc.NewUploadDir()
			if err != nil {
				t.Fatalf("NewUploadDir: %v", err)
			}
			checkDir, files, obbs := tc.setup(t, env, uploadDir)
			_, err = env.svc.SubmitInstall(context.Background(), env.inst.ID, checkDir, files, obbs)
			if !errors.Is(err, ErrInvalidUpload) {
				t.Fatalf("err = %v, want ErrInvalidUpload", err)
			}
			if !tc.skipDirGone {
				mustNotExist(t, uploadDir)
			}
		})
	}
}

func TestExtractArchiveFlattensBasenameCollisions(t *testing.T) {
	env := newTestEnv(t, nil)
	uploadDir, err := env.svc.NewUploadDir()
	if err != nil {
		t.Fatalf("NewUploadDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(uploadDir) })

	archivePath := filepath.Join(uploadDir, "bundle.apks")
	writeZipFile(t, archivePath, []zipSpec{
		{name: "a/config.apk", data: []byte("apk-a")},
		{name: "b/config.apk", data: []byte("apk-b")},
		{name: "deep/nested/main.1.pkg.obb", data: []byte("obb-data")},
		{name: "readme.txt", data: []byte("ignore")},
	})

	apks, obbs, err := env.svc.extractArchive(context.Background(), archivePath, uploadDir)
	if err != nil {
		t.Fatalf("extractArchive: %v", err)
	}
	if len(apks) != 2 {
		t.Fatalf("apks = %+v", apks)
	}
	if len(obbs) != 1 || obbs[0].name != "main.1.pkg.obb" {
		t.Fatalf("obbs = %+v", obbs)
	}
	names := map[string]bool{}
	for _, a := range apks {
		if names[a.name] || filepath.Base(a.path) != a.name {
			t.Fatalf("duplicate/invalid name: %+v", a)
		}
		names[a.name] = true
		data, rerr := os.ReadFile(a.path)
		if rerr != nil {
			t.Fatalf("read %s: %v", a.path, rerr)
		}
		if a.name == "config.apk" && string(data) != "apk-a" {
			t.Fatalf("config.apk data = %q", data)
		}
		if a.name != "config.apk" && !strings.HasPrefix(a.name, "1_") {
			t.Fatalf("collision name without index prefix: %q", a.name)
		}
	}
	if !names["config.apk"] || !names["1_config.apk"] {
		t.Fatalf("extracted names = %v", names)
	}
	entries, err := os.ReadDir(filepath.Join(uploadDir, "extracted"))
	if err != nil {
		t.Fatalf("ReadDir extracted: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("extracted files = %d, want 3", len(entries))
	}
}
