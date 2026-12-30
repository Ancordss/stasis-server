package app

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"stasis.local/server/internal/store"
)

// MemoryTrimResult summarizes how much available memory Android reported before
// and after killing background processes and trimming caches.
type MemoryTrimResult struct {
	MemAvailableBeforeKB int64
	MemAvailableAfterKB  int64
	FreedKB              int64
}

// ForceStopResult lists the packages that were force-stopped.
type ForceStopResult struct {
	Packages []string
}

var forceStopPackagePattern = regexp.MustCompile(`^[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)*$`)

// RestartInstance stops and starts the Redroid container again preserving
// /data and waits for Android to finish booting.
func (s *Service) RestartInstance(ctx context.Context, instanceID string) (store.Instance, error) {
	if _, err := s.instances.GetInstance(ctx, instanceID); err != nil {
		return store.Instance{}, fmt.Errorf("app: get instance %s: %w", instanceID, err)
	}
	if _, err := s.instances.StopInstance(ctx, instanceID); err != nil {
		return store.Instance{}, fmt.Errorf("app: stop instance %s: %w", instanceID, err)
	}
	inst, err := s.instances.ResumeInstance(ctx, instanceID)
	if err != nil {
		return store.Instance{}, fmt.Errorf("app: resume instance %s: %w", instanceID, err)
	}
	return inst, nil
}

// TrimInstanceMemory kills background processes, empties app caches and
// reports available memory before/after from /proc/meminfo.
func (s *Service) TrimInstanceMemory(ctx context.Context, instanceID string) (MemoryTrimResult, error) {
	if _, err := s.instances.ResumeInstance(ctx, instanceID); err != nil {
		return MemoryTrimResult{}, fmt.Errorf("app: resume instance %s: %w", instanceID, err)
	}
	host, err := s.instances.ContainerIP(ctx, instanceID)
	if err != nil {
		return MemoryTrimResult{}, fmt.Errorf("app: container ip %s: %w", instanceID, err)
	}
	beforeOut, err := s.adb.Shell(ctx, host, "cat", "/proc/meminfo")
	if err != nil {
		return MemoryTrimResult{}, fmt.Errorf("app: read meminfo: %w", err)
	}
	before, err := parseMemAvailableKB(beforeOut)
	if err != nil {
		return MemoryTrimResult{}, fmt.Errorf("app: parse meminfo before: %w", err)
	}
	if _, err := s.adb.Shell(ctx, host, "am", "kill-all"); err != nil {
		return MemoryTrimResult{}, fmt.Errorf("app: kill background apps: %w", err)
	}
	if _, err := s.adb.Shell(ctx, host, "pm", "trim-caches", "1099511627776"); err != nil {
		return MemoryTrimResult{}, fmt.Errorf("app: trim caches: %w", err)
	}
	_, _ = s.adb.Shell(ctx, host, "sync")
	afterOut, err := s.adb.Shell(ctx, host, "cat", "/proc/meminfo")
	if err != nil {
		return MemoryTrimResult{}, fmt.Errorf("app: read meminfo after: %w", err)
	}
	after, err := parseMemAvailableKB(afterOut)
	if err != nil {
		return MemoryTrimResult{}, fmt.Errorf("app: parse meminfo after: %w", err)
	}
	freed := after - before
	if freed < 0 {
		freed = 0
	}
	return MemoryTrimResult{
		MemAvailableBeforeKB: before,
		MemAvailableAfterKB:  after,
		FreedKB:              freed,
	}, nil
}

// ForceStopApps force-stops a specific app or all user apps (third-party
// packages) when packageName is empty.
func (s *Service) ForceStopApps(ctx context.Context, instanceID, packageName string) (ForceStopResult, error) {
	packageName = strings.TrimSpace(packageName)
	if packageName != "" && !forceStopPackagePattern.MatchString(packageName) {
		return ForceStopResult{}, fmt.Errorf("app: invalid package name %q", packageName)
	}
	if _, err := s.instances.ResumeInstance(ctx, instanceID); err != nil {
		return ForceStopResult{}, fmt.Errorf("app: resume instance %s: %w", instanceID, err)
	}
	host, err := s.instances.ContainerIP(ctx, instanceID)
	if err != nil {
		return ForceStopResult{}, fmt.Errorf("app: container ip %s: %w", instanceID, err)
	}
	packages := []string{}
	if packageName != "" {
		packages = []string{packageName}
	} else {
		out, err := s.adb.Shell(ctx, host, "pm", "list", "packages", "-3")
		if err != nil {
			return ForceStopResult{}, fmt.Errorf("app: list user packages: %w", err)
		}
		seen := make(map[string]struct{})
		for _, line := range strings.Split(out, "\n") {
			pkg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "package:"))
			if pkg == "" || !forceStopPackagePattern.MatchString(pkg) {
				continue
			}
			seen[pkg] = struct{}{}
		}
		for pkg := range seen {
			packages = append(packages, pkg)
		}
		sort.Strings(packages)
	}
	killed := make([]string, 0, len(packages))
	for _, pkg := range packages {
		if _, err := s.adb.Shell(ctx, host, "am", "force-stop", pkg); err != nil {
			return ForceStopResult{Packages: killed}, fmt.Errorf("app: force-stop %s: %w", pkg, err)
		}
		killed = append(killed, pkg)
	}
	return ForceStopResult{Packages: killed}, nil
}

func parseMemAvailableKB(out string) (int64, error) {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "MemAvailable:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return kb, nil
		}
	}
	return 0, fmt.Errorf("MemAvailable not found")
}
