// Package instance manages the lifecycle of Android instances.
package instance

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"stasis.local/server/internal/docker"
	"stasis.local/server/internal/store"
)

// ErrInvalidState indicates that the operation is not valid for the current
// instance state.
var ErrInvalidState = errors.New("instance: invalid state")

const (
	labelManaged  = "stasis.managed"
	labelInstance = "stasis.instance"
	labelName     = "stasis.name"
)

// Config describes the instance manager configuration.
type Config struct {
	Image       string
	Memory      string // Docker-style size, e.g. "2g", "512m"
	CPUs        int
	GPUMode     string
	Network     string
	DisplayFPS  int
	DataDir     string
	BootTimeout time.Duration
}

// BootProbe waits for an instance to finish booting on the given host.
type BootProbe interface {
	WaitBoot(ctx context.Context, host string) error
}

// Store is the persistence used by the instance manager.
type Store interface {
	EnsureDefaultInstance(ctx context.Context) (string, error)
	ListInstances(ctx context.Context) ([]store.Instance, error)
	GetInstance(ctx context.Context, id string) (store.Instance, error)
	CreateInstance(ctx context.Context, name string) (store.Instance, error)
	DeleteInstance(ctx context.Context, id string) error
	UpdateInstanceState(ctx context.Context, id, state string) error
	UpdateInstanceContainer(ctx context.Context, id, containerID string) error
}

// Docker is the Docker client used by the instance manager.
type Docker interface {
	EnsureNetwork(ctx context.Context, name string) error
	EnsureImage(ctx context.Context, image string) error
	CreateContainer(ctx context.Context, spec docker.ContainerSpec) (string, error)
	StartContainer(ctx context.Context, id string) error
	StopContainer(ctx context.Context, id string, timeoutSeconds int) error
	PauseContainer(ctx context.Context, id string) error
	UnpauseContainer(ctx context.Context, id string) error
	RemoveContainer(ctx context.Context, id string, force bool) error
	InspectContainer(ctx context.Context, id string) (docker.Container, error)
	ListContainers(ctx context.Context, labels map[string]string) ([]docker.Container, error)
}

// Manager coordinates persisted state and Docker containers.
type Manager struct {
	mu sync.Mutex

	st    Store
	dk    Docker
	probe BootProbe

	image       string
	network     string
	gpuMode     string
	displayFPS  int
	dataDir     string
	memoryBytes int64
	nanoCPUs    int64
	bootTimeout time.Duration
}

// New validates the configuration and builds a Manager. It does not call the
// Docker daemon.
func New(cfg Config, st Store, dk Docker, probe BootProbe) (*Manager, error) {
	image := strings.TrimSpace(cfg.Image)
	if image == "" {
		return nil, errors.New("instance: image is required")
	}
	network := strings.TrimSpace(cfg.Network)
	if network == "" {
		return nil, errors.New("instance: network is required")
	}
	if cfg.CPUs < 1 {
		return nil, fmt.Errorf("instance: cpus must be >= 1, got %d", cfg.CPUs)
	}
	gpuMode := strings.TrimSpace(cfg.GPUMode)
	switch gpuMode {
	case "guest", "host":
	default:
		return nil, fmt.Errorf("instance: gpu mode must be \"guest\" or \"host\", got %q", cfg.GPUMode)
	}
	displayFPS := cfg.DisplayFPS
	if displayFPS == 0 {
		displayFPS = 60
	}
	if displayFPS < 15 || displayFPS > 120 {
		return nil, fmt.Errorf("instance: display fps must be between 15 and 120, got %d", cfg.DisplayFPS)
	}
	dataDir := strings.TrimSpace(cfg.DataDir)
	if dataDir == "" {
		return nil, errors.New("instance: data dir is required")
	}
	if cfg.BootTimeout <= 0 {
		return nil, fmt.Errorf("instance: boot timeout must be positive, got %s", cfg.BootTimeout)
	}
	memoryBytes, err := parseMemory(cfg.Memory)
	if err != nil {
		return nil, err
	}

	return &Manager{
		st:          st,
		dk:          dk,
		probe:       probe,
		image:       image,
		network:     network,
		gpuMode:     gpuMode,
		displayFPS:  displayFPS,
		dataDir:     dataDir,
		memoryBytes: memoryBytes,
		nanoCPUs:    int64(cfg.CPUs) * 1_000_000_000,
		bootTimeout: cfg.BootTimeout,
	}, nil
}

// parseMemory parses sizes like "2g", "512m", "1024k" with base 1024,
// k/m/g suffixes case-insensitively and an optional trailing "b".
func parseMemory(raw string) (int64, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, fmt.Errorf("instance: invalid memory size %q", raw)
	}
	multiplier := int64(1)
	if strings.HasSuffix(s, "b") {
		s = strings.TrimSuffix(s, "b")
	}
	switch {
	case strings.HasSuffix(s, "k"):
		multiplier = 1 << 10
		s = strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		multiplier = 1 << 20
		s = strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "g"):
		multiplier = 1 << 30
		s = strings.TrimSuffix(s, "g")
	}
	if s == "" {
		return 0, fmt.Errorf("instance: invalid memory size %q", raw)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("instance: invalid memory size %q", raw)
	}
	if n > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("instance: memory size %q is too large", raw)
	}
	return n * multiplier, nil
}

func (m *Manager) instanceDir(id string) string {
	return filepath.Join(m.dataDir, "instances", id)
}

func (m *Manager) instanceDataDir(id string) string {
	return filepath.Join(m.instanceDir(id), "data")
}

func (m *Manager) containerSpec(inst store.Instance, dataDir string) docker.ContainerSpec {
	return docker.ContainerSpec{
		Name:  "stasis-instance-" + inst.ID,
		Image: m.image,
		Cmd: []string{
			"androidboot.redroid_gpu_mode=" + m.gpuMode,
			fmt.Sprintf("androidboot.redroid_fps=%d", m.displayFPS),
		},
		Labels: map[string]string{
			labelManaged:  "true",
			labelInstance: inst.ID,
			labelName:     inst.Name,
		},
		Binds:       []string{dataDir + ":/data"},
		Privileged:  true,
		MemoryBytes: m.memoryBytes,
		NanoCPUs:    m.nanoCPUs,
		NetworkName: m.network,
	}
}

// ensureContainer returns the instance container ID, creating it if it does
// not exist or if the recorded container is no longer present.
func (m *Manager) ensureContainer(ctx context.Context, inst store.Instance) (string, error) {
	if inst.ContainerID != "" {
		if _, err := m.dk.InspectContainer(ctx, inst.ContainerID); err == nil {
			return inst.ContainerID, nil
		} else if !errors.Is(err, docker.ErrNotFound) {
			return "", fmt.Errorf("instance: inspect container %s: %w", inst.ContainerID, err)
		}
	}

	if err := m.dk.EnsureNetwork(ctx, m.network); err != nil {
		return "", fmt.Errorf("instance: ensure network %s: %w", m.network, err)
	}
	if err := m.dk.EnsureImage(ctx, m.image); err != nil {
		return "", fmt.Errorf("instance: ensure image %s: %w", m.image, err)
	}

	dataDir := m.instanceDataDir(inst.ID)
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return "", fmt.Errorf("instance: create data dir %s: %w", dataDir, err)
	}

	containerID, err := m.dk.CreateContainer(ctx, m.containerSpec(inst, dataDir))
	if err != nil {
		return "", fmt.Errorf("instance: create container for %s: %w", inst.ID, err)
	}
	if err := m.st.UpdateInstanceContainer(ctx, inst.ID, containerID); err != nil {
		_ = m.dk.RemoveContainer(ctx, containerID, true)
		return "", fmt.Errorf("instance: record container %s for %s: %w", containerID, inst.ID, err)
	}
	return containerID, nil
}

// EnsureDefault guarantees the existence of the default instance and its
// container, without starting the latter.
func (m *Manager) EnsureDefault(ctx context.Context) (store.Instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id, err := m.st.EnsureDefaultInstance(ctx)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: ensure default: %w", err)
	}
	inst, err := m.st.GetInstance(ctx, id)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get default instance %s: %w", id, err)
	}
	if _, err := m.ensureContainer(ctx, inst); err != nil {
		return store.Instance{}, err
	}
	inst, err = m.st.GetInstance(ctx, id)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get default instance %s: %w", id, err)
	}
	return inst, nil
}

// stateFromDocker translates the Docker state to the persisted state.
func stateFromDocker(state string) (string, error) {
	switch state {
	case "running":
		return store.InstanceStateRunning, nil
	case "paused":
		return store.InstanceStatePaused, nil
	case "restarting":
		return store.InstanceStateStarting, nil
	case "created", "exited", "dead":
		return store.InstanceStateStopped, nil
	default:
		return "", fmt.Errorf("instance: unknown docker state %q", state)
	}
}

// Reconcile synchronizes persisted instances with containers managed by
// Stasis. Orphan containers are ignored.
func (m *Manager) Reconcile(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	instances, err := m.st.ListInstances(ctx)
	if err != nil {
		return fmt.Errorf("instance: list instances: %w", err)
	}
	containers, err := m.dk.ListContainers(ctx, map[string]string{labelManaged: "true"})
	if err != nil {
		return fmt.Errorf("instance: list managed containers: %w", err)
	}

	byInstance := make(map[string]docker.Container, len(containers))
	for _, ctr := range containers {
		if id := ctr.Labels[labelInstance]; id != "" {
			byInstance[id] = ctr
		}
	}

	var firstErr error
	record := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	for _, inst := range instances {
		ctr, found := byInstance[inst.ID]
		if !found {
			if _, err := m.ensureContainer(ctx, inst); err != nil {
				record(err)
				continue
			}
			if inst.State != store.InstanceStateStopped {
				if err := m.st.UpdateInstanceState(ctx, inst.ID, store.InstanceStateStopped); err != nil {
					record(fmt.Errorf("instance: set %s stopped: %w", inst.ID, err))
				}
			}
			continue
		}

		if inst.ContainerID != ctr.ID {
			if err := m.st.UpdateInstanceContainer(ctx, inst.ID, ctr.ID); err != nil {
				record(fmt.Errorf("instance: adopt container %s for %s: %w", ctr.ID, inst.ID, err))
				continue
			}
		}
		desired, err := stateFromDocker(ctr.State)
		if err != nil {
			record(err)
			continue
		}
		if inst.State != desired {
			if err := m.st.UpdateInstanceState(ctx, inst.ID, desired); err != nil {
				record(fmt.Errorf("instance: sync state for %s: %w", inst.ID, err))
			}
		}
	}
	return firstErr
}

// ListInstances returns all persisted instances.
func (m *Manager) ListInstances(ctx context.Context) ([]store.Instance, error) {
	return m.st.ListInstances(ctx)
}

// ContainerIP returns the instance container IP on the configured network.
func (m *Manager) ContainerIP(ctx context.Context, id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, err := m.st.GetInstance(ctx, id)
	if err != nil {
		return "", fmt.Errorf("instance: get %s: %w", id, err)
	}
	if inst.ContainerID == "" {
		return "", fmt.Errorf("instance: %s has no container", id)
	}
	ctr, err := m.dk.InspectContainer(ctx, inst.ContainerID)
	if err != nil {
		return "", fmt.Errorf("instance: inspect container %s: %w", inst.ContainerID, err)
	}
	host := ctr.Networks[m.network]
	if host == "" {
		return "", fmt.Errorf("instance: container %s has no IP in network %s", inst.ContainerID, m.network)
	}
	return host, nil
}

// GetInstance returns an instance by its identifier.
func (m *Manager) GetInstance(ctx context.Context, id string) (store.Instance, error) {
	return m.st.GetInstance(ctx, id)
}

// CreateInstance creates a persisted instance and its stopped container.
func (m *Manager) CreateInstance(ctx context.Context, name string) (store.Instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.dk.EnsureNetwork(ctx, m.network); err != nil {
		return store.Instance{}, fmt.Errorf("instance: ensure network %s: %w", m.network, err)
	}
	if err := m.dk.EnsureImage(ctx, m.image); err != nil {
		return store.Instance{}, fmt.Errorf("instance: ensure image %s: %w", m.image, err)
	}
	inst, err := m.st.CreateInstance(ctx, name)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: create instance %q: %w", name, err)
	}
	if _, err := m.ensureContainer(ctx, inst); err != nil {
		_ = m.st.DeleteInstance(ctx, inst.ID)
		return store.Instance{}, err
	}
	inst, err = m.st.GetInstance(ctx, inst.ID)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get created instance %s: %w", inst.ID, err)
	}
	return inst, nil
}

// DeleteInstance deletes a non-default instance, its container and its data.
func (m *Manager) DeleteInstance(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, err := m.st.GetInstance(ctx, id)
	if err != nil {
		return fmt.Errorf("instance: get %s: %w", id, err)
	}
	if inst.IsDefault {
		return store.ErrDefaultInstance
	}
	if inst.ContainerID != "" {
		if err := m.dk.RemoveContainer(ctx, inst.ContainerID, true); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return fmt.Errorf("instance: remove container %s: %w", inst.ContainerID, err)
		}
	}
	if err := os.RemoveAll(m.instanceDir(inst.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("instance: remove data dir for %s: %w", id, err)
	}
	if err := m.st.DeleteInstance(ctx, id); err != nil {
		return fmt.Errorf("instance: delete %s: %w", id, err)
	}
	return nil
}

// ResumeInstance starts or resumes an instance and waits for it to boot.
func (m *Manager) ResumeInstance(ctx context.Context, id string) (store.Instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, err := m.st.GetInstance(ctx, id)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get %s: %w", id, err)
	}
	if inst.State == store.InstanceStateRunning {
		return inst, nil
	}

	containerID := inst.ContainerID
	if containerID == "" {
		containerID, err = m.ensureContainer(ctx, inst)
		if err != nil {
			return store.Instance{}, err
		}
		inst.ContainerID = containerID
	}

	ctr, err := m.dk.InspectContainer(ctx, containerID)
	if errors.Is(err, docker.ErrNotFound) {
		containerID, err = m.ensureContainer(ctx, inst)
		if err != nil {
			return store.Instance{}, err
		}
		inst.ContainerID = containerID
		ctr, err = m.dk.InspectContainer(ctx, containerID)
	}
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: inspect container %s: %w", containerID, err)
	}

	started := false
	switch ctr.State {
	case "paused":
		if err := m.st.UpdateInstanceState(ctx, id, store.InstanceStateStarting); err != nil {
			return store.Instance{}, fmt.Errorf("instance: set %s starting: %w", id, err)
		}
		if err := m.dk.UnpauseContainer(ctx, containerID); err != nil {
			return store.Instance{}, fmt.Errorf("instance: unpause container %s: %w", containerID, err)
		}
		started = true
	case "running":
		// The container is already running; only the boot needs to be verified.
	default:
		if err := m.st.UpdateInstanceState(ctx, id, store.InstanceStateStarting); err != nil {
			return store.Instance{}, fmt.Errorf("instance: set %s starting: %w", id, err)
		}
		if err := m.dk.StartContainer(ctx, containerID); err != nil {
			return store.Instance{}, fmt.Errorf("instance: start container %s: %w", containerID, err)
		}
		started = true
	}

	if started {
		ctr, err = m.dk.InspectContainer(ctx, containerID)
		if err != nil {
			return store.Instance{}, fmt.Errorf("instance: inspect started container %s: %w", containerID, err)
		}
	}
	host := ctr.Networks[m.network]
	if host == "" {
		ctr, err = m.dk.InspectContainer(ctx, containerID)
		if err != nil {
			return store.Instance{}, fmt.Errorf("instance: inspect container %s for IP: %w", containerID, err)
		}
		host = ctr.Networks[m.network]
	}
	if host == "" {
		return store.Instance{}, fmt.Errorf("instance: container has no IP in network %s", m.network)
	}

	probeCtx, cancel := context.WithTimeout(ctx, m.bootTimeout)
	defer cancel()
	if err := m.probe.WaitBoot(probeCtx, host); err != nil {
		_ = m.dk.StopContainer(ctx, containerID, 10)
		if uerr := m.st.UpdateInstanceState(ctx, id, store.InstanceStateStopped); uerr != nil {
			return store.Instance{}, fmt.Errorf("instance: set %s stopped after boot failure: %w", id, uerr)
		}
		return store.Instance{}, fmt.Errorf("instance: wait boot for %s: %w", id, err)
	}

	if err := m.st.UpdateInstanceState(ctx, id, store.InstanceStateRunning); err != nil {
		return store.Instance{}, fmt.Errorf("instance: set %s running: %w", id, err)
	}
	inst, err = m.st.GetInstance(ctx, id)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get resumed instance %s: %w", id, err)
	}
	return inst, nil
}

// PauseInstance pauses a running instance.
func (m *Manager) PauseInstance(ctx context.Context, id string) (store.Instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, err := m.st.GetInstance(ctx, id)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get %s: %w", id, err)
	}
	if inst.State == store.InstanceStatePaused {
		return inst, nil
	}
	if inst.State != store.InstanceStateRunning {
		return store.Instance{}, ErrInvalidState
	}
	if err := m.dk.PauseContainer(ctx, inst.ContainerID); err != nil {
		return store.Instance{}, fmt.Errorf("instance: pause container %s: %w", inst.ContainerID, err)
	}
	if err := m.st.UpdateInstanceState(ctx, id, store.InstanceStatePaused); err != nil {
		return store.Instance{}, fmt.Errorf("instance: set %s paused: %w", id, err)
	}
	inst, err = m.st.GetInstance(ctx, id)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get paused instance %s: %w", id, err)
	}
	return inst, nil
}

// StopInstance stops an instance retaining its container and data.
func (m *Manager) StopInstance(ctx context.Context, id string) (store.Instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, err := m.st.GetInstance(ctx, id)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get %s: %w", id, err)
	}
	if inst.State == store.InstanceStateStopped {
		return inst, nil
	}

	if inst.ContainerID == "" {
		return m.markStopped(ctx, id)
	}
	ctr, err := m.dk.InspectContainer(ctx, inst.ContainerID)
	if errors.Is(err, docker.ErrNotFound) {
		return m.markStopped(ctx, id)
	}
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: inspect container %s: %w", inst.ContainerID, err)
	}

	if err := m.st.UpdateInstanceState(ctx, id, store.InstanceStateStopping); err != nil {
		return store.Instance{}, fmt.Errorf("instance: set %s stopping: %w", id, err)
	}
	if ctr.State == "paused" {
		_ = m.dk.UnpauseContainer(ctx, inst.ContainerID)
	}
	if err := m.dk.StopContainer(ctx, inst.ContainerID, 10); err != nil && !errors.Is(err, docker.ErrNotFound) {
		return store.Instance{}, fmt.Errorf("instance: stop container %s: %w", inst.ContainerID, err)
	}
	if err := m.st.UpdateInstanceState(ctx, id, store.InstanceStateStopped); err != nil {
		return store.Instance{}, fmt.Errorf("instance: set %s stopped: %w", id, err)
	}
	inst, err = m.st.GetInstance(ctx, id)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get stopped instance %s: %w", id, err)
	}
	return inst, nil
}

func (m *Manager) markStopped(ctx context.Context, id string) (store.Instance, error) {
	if err := m.st.UpdateInstanceState(ctx, id, store.InstanceStateStopped); err != nil {
		return store.Instance{}, fmt.Errorf("instance: set %s stopped: %w", id, err)
	}
	inst, err := m.st.GetInstance(ctx, id)
	if err != nil {
		return store.Instance{}, fmt.Errorf("instance: get stopped instance %s: %w", id, err)
	}
	return inst, nil
}
