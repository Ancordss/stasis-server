package app

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"stasis.local/server/internal/store"
)

const installedSyncTimeout = 25 * time.Second

// syncInstalled reconciles the apps table with the third-party packages
// actually installed in Android, to include those installed from stores
// (F-Droid, Aurora Store, etc.). It is best-effort: if the Instance is paused or
// ADB fails, the persisted list is returned without breaking the request.
func (s *Service) syncInstalled(ctx context.Context, instanceID string) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	inst, err := s.instances.GetInstance(ctx, instanceID)
	if err != nil {
		return
	}
	if inst.State != store.InstanceStateRunning {
		return
	}
	host, err := s.instances.ContainerIP(ctx, instanceID)
	if err != nil {
		return
	}
	syncCtx, cancel := context.WithTimeout(ctx, installedSyncTimeout)
	defer cancel()

	out, err := s.adb.Shell(syncCtx, host, "pm", "list", "packages", "-3")
	if err != nil {
		slog.Debug("app: could not list installed packages", "instance_id", instanceID, "error", err)
		return
	}
	installed := parseInstalledPackages(out)
	if len(installed) == 0 {
		// An empty result can also come from an Android that is still booting;
		// we do not delete existing rows in that case.
		return
	}
	installedSet := make(map[string]struct{}, len(installed))
	for _, pkg := range installed {
		installedSet[pkg] = struct{}{}
	}

	existing, err := s.store.ListApps(ctx, instanceID)
	if err != nil {
		return
	}
	existingSet := make(map[string]store.App, len(existing))
	for _, item := range existing {
		existingSet[item.Package] = item
	}
	for _, item := range existing {
		if _, ok := installedSet[item.Package]; !ok {
			if derr := s.store.DeleteApp(ctx, instanceID, item.Package); derr != nil {
				slog.Debug("app: could not remove app that is no longer installed", "instance_id", instanceID, "package", item.Package, "error", derr)
			}
		}
	}

	tmpDir, err := os.MkdirTemp(filepath.Join(s.dataDir, "tmp"), "appsync-")
	if err != nil {
		slog.Warn("app: could not create temp dir for app sync", "error", err)
		return
	}
	defer os.RemoveAll(tmpDir)

	for _, pkg := range installed {
		if _, ok := existingSet[pkg]; ok {
			continue
		}
		md, iconPath, sizeBytes, inspectErr := s.inspectInstalledApp(syncCtx, host, pkg, tmpDir)
		if inspectErr != nil {
			slog.Debug("app: incomplete metadata for installed app", "instance_id", instanceID, "package", pkg, "error", inspectErr)
			md = Metadata{Package: pkg, Label: pkg}
			iconPath = ""
			sizeBytes = 0
		}
		label := strings.TrimSpace(md.Label)
		if label == "" {
			label = pkg
		}
		if _, err := s.store.UpsertApp(ctx, store.App{
			InstanceID:  instanceID,
			Package:     pkg,
			Label:       label,
			VersionCode: md.VersionCode,
			VersionName: md.VersionName,
			IconPath:    iconPath,
			SizeBytes:   sizeBytes,
			InstalledAt: time.Now().UTC(),
		}); err != nil {
			slog.Warn("app: could not register store-installed app", "instance_id", instanceID, "package", pkg, "error", err)
			continue
		}
		slog.Info("app: discovered app installed on device", "instance_id", instanceID, "package", pkg, "label", label)
	}
}

func parseInstalledPackages(out string) []string {
	seen := make(map[string]struct{})
	var packages []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "package:")
		if !validPackageName(line) {
			continue
		}
		if _, ok := seen[line]; ok {
			continue
		}
		seen[line] = struct{}{}
		packages = append(packages, line)
	}
	sort.Strings(packages)
	return packages
}

func (s *Service) inspectInstalledApp(
	ctx context.Context,
	host, packageName, tmpDir string,
) (Metadata, string, int64, error) {
	pathsOut, err := s.adb.Shell(ctx, host, "pm", "path", packageName)
	if err != nil {
		return Metadata{}, "", 0, err
	}
	remoteAPK := selectBaseAPKPath(pathsOut)
	if remoteAPK == "" {
		return Metadata{}, "", 0, os.ErrNotExist
	}
	localAPK := filepath.Join(tmpDir, packageName+".apk")
	if err := s.adb.Pull(ctx, host, remoteAPK, localAPK); err != nil {
		return Metadata{}, "", 0, err
	}
	defer os.Remove(localAPK)

	info, statErr := os.Stat(localAPK)
	if statErr != nil {
		return Metadata{}, "", 0, statErr
	}
	md, err := s.extractor.Extract(ctx, localAPK)
	if err != nil {
		return Metadata{}, "", info.Size(), err
	}
	iconPath, err := s.writeIcon(ctx, md.IconPNG)
	if err != nil {
		return Metadata{}, "", info.Size(), err
	}
	return md, iconPath, info.Size(), nil
}

func selectBaseAPKPath(pathsOut string) string {
	var first string
	for _, line := range strings.Split(pathsOut, "\n") {
		path := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "package:"))
		if path == "" {
			continue
		}
		if first == "" {
			first = path
		}
		if strings.HasSuffix(path, "/base.apk") {
			return path
		}
	}
	return first
}
