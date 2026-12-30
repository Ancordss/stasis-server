package app

import (
	"context"
	"os"
	"strings"
	"testing"

	"stasis.local/server/internal/store"
)

func TestListAppsDiscoversStoreInstalledPackages(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	env.inst.State = store.InstanceStateRunning
	env.instances.instances[env.inst.ID] = env.inst

	env.adb.shellHook = func(_ context.Context, _ string, args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch joined {
		case "pm list packages -3":
			return "package:com.aurora.store\npackage:jp.nonbili.noutube\n", nil
		case "pm path com.aurora.store":
			return "package:/data/app/com.aurora.store/base.apk\n", nil
		case "pm path jp.nonbili.noutube":
			return "package:/data/app/jp.nonbili.noutube/base.apk\n", nil
		}
		return "", nil
	}
	env.adb.pullHook = func(_ context.Context, _ string, _, localPath string) error {
		return os.WriteFile(localPath, []byte("fake apk"), 0o600)
	}
	env.extractor.hook = func(_ context.Context, apkPath string) (Metadata, error) {
		if strings.Contains(apkPath, "com.aurora.store") {
			return Metadata{
				Package:     "com.aurora.store",
				Label:       "Aurora Store",
				VersionName: "4.8.6",
				VersionCode: 40806,
				IconPNG:     []byte("aurora-icon"),
			}, nil
		}
		return Metadata{
			Package:     "jp.nonbili.noutube",
			Label:       "NewPipe",
			VersionName: "0.27",
			VersionCode: 27,
		}, nil
	}

	apps, err := env.svc.ListApps(ctx, env.inst.ID)
	if err != nil {
		t.Fatalf("ListApps: %v", err)
	}
	if len(apps) != 2 {
		t.Fatalf("apps = %+v, want 2 discovered apps", apps)
	}
	byPkg := map[string]store.App{}
	for _, app := range apps {
		byPkg[app.Package] = app
	}
	aurora := byPkg["com.aurora.store"]
	if aurora.Label != "Aurora Store" || aurora.VersionName != "4.8.6" || aurora.IconPath == "" {
		t.Fatalf("aurora app = %+v", aurora)
	}
	icon, err := env.svc.Icon(ctx, env.inst.ID, "com.aurora.store")
	if err != nil {
		t.Fatalf("Icon: %v", err)
	}
	if string(icon) != "aurora-icon" {
		t.Fatalf("icon = %q", string(icon))
	}

	// Uninstalling from Android and listing again must remove it from the catalog.
	env.adb.shellHook = func(_ context.Context, _ string, args []string) (string, error) {
		if strings.Join(args, " ") == "pm list packages -3" {
			return "package:jp.nonbili.noutube\n", nil
		}
		return "package:/data/app/jp.nonbili.noutube/base.apk\n", nil
	}
	apps, err = env.svc.ListApps(ctx, env.inst.ID)
	if err != nil {
		t.Fatalf("ListApps after uninstall: %v", err)
	}
	if len(apps) != 1 || apps[0].Package != "jp.nonbili.noutube" {
		t.Fatalf("apps after uninstall = %+v", apps)
	}
}

func TestListAppsSkipsDeviceSyncWhenPaused(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	if _, err := env.store.UpsertApp(ctx, store.App{
		InstanceID: env.inst.ID,
		Package:    "com.example.saved",
		Label:      "Saved",
	}); err != nil {
		t.Fatalf("UpsertApp: %v", err)
	}
	apps, err := env.svc.ListApps(ctx, env.inst.ID)
	if err != nil {
		t.Fatalf("ListApps: %v", err)
	}
	if len(apps) != 1 || apps[0].Package != "com.example.saved" {
		t.Fatalf("apps = %+v", apps)
	}
	_, _, _, _ = env.adb.snapshot()
	if len(env.adb.shellCalls) != 0 {
		t.Fatalf("ADB shell called while paused: %+v", env.adb.shellCalls)
	}
}
