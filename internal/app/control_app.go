package app

import (
	"context"
	"fmt"
	"strings"
)

// ClearAppData clears the data, cache and login state of an installed app
// without uninstalling it (`pm clear`). Returns an error if Android does not report Success.
func (s *Service) ClearAppData(ctx context.Context, instanceID, packageName string) error {
	packageName = strings.TrimSpace(packageName)
	if !forceStopPackagePattern.MatchString(packageName) {
		return fmt.Errorf("app: invalid package name %q", packageName)
	}
	if _, err := s.instances.GetInstance(ctx, instanceID); err != nil {
		return fmt.Errorf("app: get instance %s: %w", instanceID, err)
	}
	if _, err := s.instances.ResumeInstance(ctx, instanceID); err != nil {
		return fmt.Errorf("app: resume instance %s: %w", instanceID, err)
	}
	host, err := s.instances.ContainerIP(ctx, instanceID)
	if err != nil {
		return fmt.Errorf("app: container ip %s: %w", instanceID, err)
	}
	out, err := s.adb.Shell(ctx, host, "pm", "clear", packageName)
	if err != nil {
		return fmt.Errorf("app: clear data %s: %w", packageName, err)
	}
	if !strings.Contains(out, "Success") {
		return fmt.Errorf("app: clear data %s: unexpected output %q", packageName, out)
	}
	return nil
}

// OpenAppSettings opens the app details/settings screen in Android
// (`android.settings.APPLICATION_DETAILS_SETTINGS`).
func (s *Service) OpenAppSettings(ctx context.Context, instanceID, packageName string) error {
	packageName = strings.TrimSpace(packageName)
	if !forceStopPackagePattern.MatchString(packageName) {
		return fmt.Errorf("app: invalid package name %q", packageName)
	}
	if _, err := s.instances.GetInstance(ctx, instanceID); err != nil {
		return fmt.Errorf("app: get instance %s: %w", instanceID, err)
	}
	if _, err := s.instances.ResumeInstance(ctx, instanceID); err != nil {
		return fmt.Errorf("app: resume instance %s: %w", instanceID, err)
	}
	host, err := s.instances.ContainerIP(ctx, instanceID)
	if err != nil {
		return fmt.Errorf("app: container ip %s: %w", instanceID, err)
	}
	if _, err := s.adb.Shell(
		ctx, host,
		"am", "start",
		"-a", "android.settings.APPLICATION_DETAILS_SETTINGS",
		"-d", "package:"+packageName,
	); err != nil {
		return fmt.Errorf("app: open settings %s: %w", packageName, err)
	}
	return nil
}
