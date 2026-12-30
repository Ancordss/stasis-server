package instance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"stasis.local/server/internal/docker"
	"stasis.local/server/internal/store"
)

const (
	testImage       = "redroid/redroid:14.0.0-latest"
	testNetwork     = "stasis-internal"
	testBootTimeout = 5 * time.Second
)

func testConfig(dataDir string) Config {
	return Config{
		Image:       testImage,
		Memory:      "2g",
		CPUs:        2,
		GPUMode:     "guest",
		Network:     testNetwork,
		DataDir:     dataDir,
		BootTimeout: testBootTimeout,
	}
}

func openTestStore(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q): %v", path, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func newTestManager(t *testing.T, mutate func(*Config)) (*Manager, *store.Store, *fakeDocker, *fakeProbe, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := testConfig(dir)
	if mutate != nil {
		mutate(&cfg)
	}
	st := openTestStore(t, filepath.Join(dir, "stasis.db"))
	dk := newFakeDocker()
	probe := &fakeProbe{}
	m, err := New(cfg, st, dk, probe)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return m, st, dk, probe, dir
}

func managedLabels(id, name string) map[string]string {
	return map[string]string{
		labelManaged:  "true",
		labelInstance: id,
		labelName:     name,
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneContainer(c docker.Container) docker.Container {
	cp := c
	cp.Labels = cloneStringMap(c.Labels)
	cp.Networks = cloneStringMap(c.Networks)
	return cp
}

// fakeDocker is an in-memory Docker with deterministic state transitions.
type fakeDocker struct {
	ensuredNetworks []string
	ensuredImages   []string
	containers      map[string]*fakeContainer
	order           []string
	nextID          int
	defaultIP       string
	createSpecs     []docker.ContainerSpec
	events          []string

	startCalls   []string
	stopCalls    []fakeStopCall
	pauseCalls   []string
	unpauseCalls []string
	removeCalls  []fakeRemoveCall

	ensureNetworkErr error
	ensureImageErr   error
	createErr        error
	startErr         error
	stopErr          error
	pauseErr         error
	unpauseErr       error
	removeErr        error
	inspectErr       error
	listErr          error
}

type fakeContainer struct {
	ctr         docker.Container
	networkName string
	ip          string
}

type fakeStopCall struct {
	id      string
	timeout int
}

type fakeRemoveCall struct {
	id    string
	force bool
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		containers: make(map[string]*fakeContainer),
		nextID:     1,
		defaultIP:  "172.18.0.2",
	}
}

func (f *fakeDocker) EnsureNetwork(_ context.Context, name string) error {
	if f.ensureNetworkErr != nil {
		return f.ensureNetworkErr
	}
	f.ensuredNetworks = append(f.ensuredNetworks, name)
	return nil
}

func (f *fakeDocker) EnsureImage(_ context.Context, image string) error {
	if f.ensureImageErr != nil {
		return f.ensureImageErr
	}
	f.ensuredImages = append(f.ensuredImages, image)
	return nil
}

func (f *fakeDocker) CreateContainer(_ context.Context, spec docker.ContainerSpec) (string, error) {
	if f.createErr != nil {
		return "", f.createErr
	}
	id := fmt.Sprintf("ctr-%d", f.nextID)
	f.nextID++
	fc := &fakeContainer{
		ctr: docker.Container{
			ID:       id,
			Name:     spec.Name,
			Image:    spec.Image,
			State:    "created",
			Status:   "Created",
			Labels:   cloneStringMap(spec.Labels),
			Networks: map[string]string{},
		},
		networkName: spec.NetworkName,
		ip:          f.defaultIP,
	}
	f.containers[id] = fc
	f.order = append(f.order, id)
	f.createSpecs = append(f.createSpecs, docker.ContainerSpec{
		Name:        spec.Name,
		Image:       spec.Image,
		Cmd:         append([]string(nil), spec.Cmd...),
		Labels:      cloneStringMap(spec.Labels),
		Binds:       append([]string(nil), spec.Binds...),
		Privileged:  spec.Privileged,
		MemoryBytes: spec.MemoryBytes,
		NanoCPUs:    spec.NanoCPUs,
		NetworkName: spec.NetworkName,
	})
	f.events = append(f.events, "create:"+id)
	return id, nil
}

func (f *fakeDocker) StartContainer(_ context.Context, id string) error {
	if f.startErr != nil {
		return f.startErr
	}
	fc, ok := f.containers[id]
	if !ok {
		return docker.ErrNotFound
	}
	fc.ctr.State = "running"
	fc.ctr.Status = "Up"
	if fc.ip != "" && fc.networkName != "" {
		if fc.ctr.Networks == nil {
			fc.ctr.Networks = map[string]string{}
		}
		fc.ctr.Networks[fc.networkName] = fc.ip
	}
	f.startCalls = append(f.startCalls, id)
	f.events = append(f.events, "start:"+id)
	return nil
}

func (f *fakeDocker) StopContainer(_ context.Context, id string, timeoutSeconds int) error {
	f.stopCalls = append(f.stopCalls, fakeStopCall{id: id, timeout: timeoutSeconds})
	if f.stopErr != nil {
		return f.stopErr
	}
	fc, ok := f.containers[id]
	if !ok {
		return docker.ErrNotFound
	}
	fc.ctr.State = "exited"
	fc.ctr.Status = "Exited"
	f.events = append(f.events, fmt.Sprintf("stop:%s:%d", id, timeoutSeconds))
	return nil
}

func (f *fakeDocker) PauseContainer(_ context.Context, id string) error {
	if f.pauseErr != nil {
		return f.pauseErr
	}
	fc, ok := f.containers[id]
	if !ok {
		return docker.ErrNotFound
	}
	fc.ctr.State = "paused"
	fc.ctr.Status = "Paused"
	f.pauseCalls = append(f.pauseCalls, id)
	f.events = append(f.events, "pause:"+id)
	return nil
}

func (f *fakeDocker) UnpauseContainer(_ context.Context, id string) error {
	if f.unpauseErr != nil {
		return f.unpauseErr
	}
	fc, ok := f.containers[id]
	if !ok {
		return docker.ErrNotFound
	}
	fc.ctr.State = "running"
	fc.ctr.Status = "Up"
	f.unpauseCalls = append(f.unpauseCalls, id)
	f.events = append(f.events, "unpause:"+id)
	return nil
}

func (f *fakeDocker) RemoveContainer(_ context.Context, id string, force bool) error {
	f.removeCalls = append(f.removeCalls, fakeRemoveCall{id: id, force: force})
	if f.removeErr != nil {
		return f.removeErr
	}
	if _, ok := f.containers[id]; !ok {
		return docker.ErrNotFound
	}
	delete(f.containers, id)
	f.events = append(f.events, "remove:"+id)
	return nil
}

func (f *fakeDocker) InspectContainer(_ context.Context, id string) (docker.Container, error) {
	if f.inspectErr != nil {
		return docker.Container{}, f.inspectErr
	}
	fc, ok := f.containers[id]
	if !ok {
		return docker.Container{}, docker.ErrNotFound
	}
	return cloneContainer(fc.ctr), nil
}

func (f *fakeDocker) ListContainers(_ context.Context, labels map[string]string) ([]docker.Container, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]docker.Container, 0, len(f.containers))
	for _, id := range f.order {
		fc, ok := f.containers[id]
		if !ok {
			continue
		}
		matches := true
		for k, v := range labels {
			if fc.ctr.Labels[k] != v {
				matches = false
				break
			}
		}
		if matches {
			out = append(out, cloneContainer(fc.ctr))
		}
	}
	return out, nil
}

// put inserts a container directly into the fake (to simulate pre-existing
// or orphan containers).
func (f *fakeDocker) put(c docker.Container, networkName, ip string) {
	fc := &fakeContainer{ctr: cloneContainer(c), networkName: networkName, ip: ip}
	if fc.ctr.Networks == nil {
		fc.ctr.Networks = map[string]string{}
	}
	f.containers[c.ID] = fc
	f.order = append(f.order, c.ID)
}

func (f *fakeDocker) setState(id, state string) {
	fc, ok := f.containers[id]
	if !ok {
		panic("fakeDocker.setState: unknown container " + id)
	}
	fc.ctr.State = state
}

func (f *fakeDocker) setIP(id, ip string) {
	fc, ok := f.containers[id]
	if !ok {
		panic("fakeDocker.setIP: unknown container " + id)
	}
	fc.ip = ip
	if fc.networkName == "" {
		return
	}
	if ip == "" {
		delete(fc.ctr.Networks, fc.networkName)
		return
	}
	if fc.ctr.Networks == nil {
		fc.ctr.Networks = map[string]string{}
	}
	fc.ctr.Networks[fc.networkName] = ip
}

func (f *fakeDocker) container(id string) (docker.Container, bool) {
	fc, ok := f.containers[id]
	if !ok {
		return docker.Container{}, false
	}
	return cloneContainer(fc.ctr), true
}

func (f *fakeDocker) removeDirect(id string) {
	delete(f.containers, id)
}

type fakeProbeCall struct {
	host        string
	deadline    time.Time
	hasDeadline bool
}

type fakeProbe struct {
	calls []fakeProbeCall
	err   error
}

func (p *fakeProbe) WaitBoot(ctx context.Context, host string) error {
	deadline, ok := ctx.Deadline()
	p.calls = append(p.calls, fakeProbeCall{host: host, deadline: deadline, hasDeadline: ok})
	return p.err
}

type countingStore struct {
	*store.Store
	stateUpdates        int
	containerUpdates    int
	failContainerUpdate error
}

func (c *countingStore) UpdateInstanceState(ctx context.Context, id, state string) error {
	c.stateUpdates++
	return c.Store.UpdateInstanceState(ctx, id, state)
}

func (c *countingStore) UpdateInstanceContainer(ctx context.Context, id, containerID string) error {
	if c.failContainerUpdate != nil {
		return c.failContainerUpdate
	}
	c.containerUpdates++
	return c.Store.UpdateInstanceContainer(ctx, id, containerID)
}

func TestNewValidationAndMemory(t *testing.T) {
	valid := []struct {
		memory string
		want   int64
	}{
		{"2g", 2 << 30},
		{"512m", 512 << 20},
		{"1024k", 1024 << 10},
		{"2G", 2 << 30},
		{"512MB", 512 << 20},
		{"1024kb", 1024 << 10},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.memory, func(t *testing.T) {
			dir := t.TempDir()
			cfg := testConfig(dir)
			cfg.Memory = tc.memory
			dk := newFakeDocker()
			probe := &fakeProbe{}
			m, err := New(cfg, nil, dk, probe)
			if err != nil {
				t.Fatalf("New(%q): %v", tc.memory, err)
			}
			if m.memoryBytes != tc.want {
				t.Fatalf("memoryBytes = %d, want %d", m.memoryBytes, tc.want)
			}
			if m.nanoCPUs != int64(cfg.CPUs)*1_000_000_000 {
				t.Fatalf("nanoCPUs = %d, want %d", m.nanoCPUs, int64(cfg.CPUs)*1_000_000_000)
			}
			if len(dk.ensuredNetworks) != 0 || len(dk.ensuredImages) != 0 || len(dk.createSpecs) != 0 || len(probe.calls) != 0 {
				t.Fatalf("New made calls to the daemon or probe")
			}
		})
	}

	invalidMemory := []string{
		"", "   ", "abc", "2x", "0", "0g", "-512m", "1.5g", "g", "gb", "2 g", "99999999999999999999g",
	}
	for _, mem := range invalidMemory {
		t.Run("invalid memory/"+mem, func(t *testing.T) {
			cfg := testConfig(t.TempDir())
			cfg.Memory = mem
			if _, err := New(cfg, nil, newFakeDocker(), &fakeProbe{}); err == nil {
				t.Fatalf("New with memory %q should fail", mem)
			}
		})
	}

	invalidConfigs := []struct {
		name   string
		mutate func(*Config)
	}{
		{"empty image", func(c *Config) { c.Image = "  " }},
		{"empty network", func(c *Config) { c.Network = " " }},
		{"zero cpus", func(c *Config) { c.CPUs = 0 }},
		{"negative cpus", func(c *Config) { c.CPUs = -1 }},
		{"invalid gpu mode", func(c *Config) { c.GPUMode = "software" }},
		{"empty gpu mode", func(c *Config) { c.GPUMode = "" }},
		{"empty data dir", func(c *Config) { c.DataDir = " " }},
		{"zero boot timeout", func(c *Config) { c.BootTimeout = 0 }},
		{"negative boot timeout", func(c *Config) { c.BootTimeout = -time.Second }},
	}
	for _, tc := range invalidConfigs {
		t.Run("invalid config/"+tc.name, func(t *testing.T) {
			cfg := testConfig(t.TempDir())
			tc.mutate(&cfg)
			if _, err := New(cfg, nil, newFakeDocker(), &fakeProbe{}); err == nil {
				t.Fatalf("New with %s should fail", tc.name)
			}
		})
	}
}

func TestEnsureDefault(t *testing.T) {
	dir := t.TempDir()
	st := openTestStore(t, filepath.Join(dir, "stasis.db"))
	dk := newFakeDocker()
	probe := &fakeProbe{}
	cfg := testConfig(dir)
	m, err := New(cfg, st, dk, probe)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	inst, err := m.EnsureDefault(ctx)
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	if !inst.IsDefault {
		t.Fatalf("default instance not marked as default")
	}
	if inst.State != store.InstanceStateStopped {
		t.Fatalf("state = %q, want %q", inst.State, store.InstanceStateStopped)
	}
	if inst.ContainerID == "" {
		t.Fatalf("ContainerID empty after EnsureDefault")
	}

	persisted, err := st.GetInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if persisted.ContainerID != inst.ContainerID || persisted.State != inst.State {
		t.Fatalf("persisted instance = %+v, want %+v", persisted, inst)
	}

	if len(dk.createSpecs) != 1 {
		t.Fatalf("CreateContainer called %d times, want 1", len(dk.createSpecs))
	}
	spec := dk.createSpecs[0]
	dataDir := filepath.Join(dir, "instances", inst.ID, "data")
	wantLabels := managedLabels(inst.ID, inst.Name)
	if spec.Name != "stasis-instance-"+inst.ID {
		t.Errorf("Name = %q", spec.Name)
	}
	if spec.Image != cfg.Image {
		t.Errorf("Image = %q, want %q", spec.Image, cfg.Image)
	}
	wantCmd := []string{"androidboot.redroid_gpu_mode=guest", "androidboot.redroid_fps=60"}
	if !reflect.DeepEqual(spec.Cmd, wantCmd) {
		t.Errorf("Cmd = %v, want %v", spec.Cmd, wantCmd)
	}
	if !spec.Privileged {
		t.Errorf("Privileged = false, want true")
	}
	if spec.MemoryBytes != 2<<30 {
		t.Errorf("MemoryBytes = %d, want %d", spec.MemoryBytes, int64(2<<30))
	}
	if spec.NanoCPUs != 2_000_000_000 {
		t.Errorf("NanoCPUs = %d, want 2000000000", spec.NanoCPUs)
	}
	if !reflect.DeepEqual(spec.Binds, []string{dataDir + ":/data"}) {
		t.Errorf("Binds = %v, want [%s:/data]", spec.Binds, dataDir)
	}
	if spec.NetworkName != cfg.Network {
		t.Errorf("NetworkName = %q, want %q", spec.NetworkName, cfg.Network)
	}
	if !reflect.DeepEqual(spec.Labels, wantLabels) {
		t.Errorf("Labels = %v, want %v", spec.Labels, wantLabels)
	}

	fi, err := os.Stat(dataDir)
	if err != nil {
		t.Fatalf("data dir was not created: %v", err)
	}
	if !fi.IsDir() {
		t.Fatalf("data dir is not a directory")
	}
	perm := fi.Mode().Perm()
	if perm&0o700 != 0o700 || perm&0o007 != 0 {
		t.Fatalf("data dir permissions = %o, want 0750", perm)
	}

	if len(dk.startCalls) != 0 {
		t.Fatalf("EnsureDefault must not start the container: startCalls=%v", dk.startCalls)
	}
	ctr, ok := dk.container(inst.ContainerID)
	if !ok {
		t.Fatalf("container %s does not exist in Docker", inst.ContainerID)
	}
	if ctr.State != "created" {
		t.Fatalf("Docker state = %q, want created", ctr.State)
	}

	inst2, err := m.EnsureDefault(ctx)
	if err != nil {
		t.Fatalf("second EnsureDefault: %v", err)
	}
	if inst2.ID != inst.ID || inst2.ContainerID != inst.ContainerID {
		t.Fatalf("EnsureDefault was not idempotent: %+v vs %+v", inst2, inst)
	}
	if len(dk.createSpecs) != 1 || len(dk.containers) != 1 {
		t.Fatalf("EnsureDefault duplicated containers: specs=%d containers=%d", len(dk.createSpecs), len(dk.containers))
	}
}

func TestEnsureContainerRollbackOnStoreUpdateFailure(t *testing.T) {
	dir := t.TempDir()
	st := openTestStore(t, filepath.Join(dir, "stasis.db"))
	dk := newFakeDocker()
	probe := &fakeProbe{}
	cs := &countingStore{Store: st, failContainerUpdate: errors.New("store update failed")}
	m, err := New(testConfig(dir), cs, dk, probe)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	if _, err := m.EnsureDefault(ctx); !errors.Is(err, cs.failContainerUpdate) {
		t.Fatalf("EnsureDefault err = %v, want %v", err, cs.failContainerUpdate)
	}
	if len(dk.containers) != 0 {
		t.Fatalf("container was not removed after UpdateInstanceContainer failure")
	}
	if len(dk.removeCalls) != 1 || !dk.removeCalls[0].force {
		t.Fatalf("removeCalls = %+v, want a forced removal", dk.removeCalls)
	}
	id, err := st.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	inst, err := st.GetInstance(ctx, id)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if inst.ContainerID != "" {
		t.Fatalf("ContainerID = %q, want empty", inst.ContainerID)
	}
}

func TestReconcile(t *testing.T) {
	dir := t.TempDir()
	st := openTestStore(t, filepath.Join(dir, "stasis.db"))
	dk := newFakeDocker()
	probe := &fakeProbe{}
	cfg := testConfig(dir)
	cs := &countingStore{Store: st}
	m, err := New(cfg, cs, dk, probe)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	defaultID, err := st.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	other, err := st.CreateInstance(ctx, "Second")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if err := st.UpdateInstanceContainer(ctx, other.ID, "ctr-missing"); err != nil {
		t.Fatalf("UpdateInstanceContainer: %v", err)
	}
	if err := st.UpdateInstanceState(ctx, other.ID, store.InstanceStateRunning); err != nil {
		t.Fatalf("UpdateInstanceState: %v", err)
	}

	const adoptedID = "ctr-adopt"
	dk.put(docker.Container{
		ID:       adoptedID,
		Name:     "stasis-instance-" + defaultID,
		Image:    cfg.Image,
		State:    "paused",
		Labels:   managedLabels(defaultID, "Default"),
		Networks: map[string]string{cfg.Network: "10.0.0.7"},
	}, cfg.Network, "10.0.0.7")
	const orphanID = "ctr-orphan"
	dk.put(docker.Container{
		ID:     orphanID,
		Name:   "stasis-instance-ghost",
		Image:  cfg.Image,
		State:  "running",
		Labels: managedLabels("ghost", "Ghost"),
	}, cfg.Network, "10.0.0.8")

	if err := m.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	gotDefault, err := st.GetInstance(ctx, defaultID)
	if err != nil {
		t.Fatalf("GetInstance default: %v", err)
	}
	if gotDefault.ContainerID != adoptedID {
		t.Fatalf("ContainerID default = %q, want %q", gotDefault.ContainerID, adoptedID)
	}
	if gotDefault.State != store.InstanceStatePaused {
		t.Fatalf("default state = %q, want paused", gotDefault.State)
	}

	gotOther, err := st.GetInstance(ctx, other.ID)
	if err != nil {
		t.Fatalf("GetInstance other: %v", err)
	}
	if gotOther.ContainerID == "" || gotOther.ContainerID == "ctr-missing" {
		t.Fatalf("ContainerID other = %q, want recreated container", gotOther.ContainerID)
	}
	if gotOther.State != store.InstanceStateStopped {
		t.Fatalf("other state = %q, want stopped", gotOther.State)
	}
	otherCtr, ok := dk.container(gotOther.ContainerID)
	if !ok {
		t.Fatalf("recreated container %s does not exist", gotOther.ContainerID)
	}
	if !reflect.DeepEqual(otherCtr.Labels, managedLabels(other.ID, "Second")) {
		t.Fatalf("labels of recreated container = %v", otherCtr.Labels)
	}
	if otherCtr.Name != "stasis-instance-"+other.ID {
		t.Fatalf("name of recreated container = %q", otherCtr.Name)
	}

	orphan, ok := dk.container(orphanID)
	if !ok {
		t.Fatalf("orphan container was deleted")
	}
	if orphan.State != "running" {
		t.Fatalf("orphan state changed to %q", orphan.State)
	}

	if cs.stateUpdates != 2 {
		t.Fatalf("stateUpdates = %d, want 2", cs.stateUpdates)
	}
	if cs.containerUpdates != 2 {
		t.Fatalf("containerUpdates = %d, want 2", cs.containerUpdates)
	}

	statesBefore := cs.stateUpdates
	containersBefore := cs.containerUpdates
	if err := m.Reconcile(ctx); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if cs.stateUpdates != statesBefore {
		t.Fatalf("Reconcile updated state unnecessarily: %d -> %d", statesBefore, cs.stateUpdates)
	}
	if cs.containerUpdates != containersBefore {
		t.Fatalf("Reconcile updated container unnecessarily: %d -> %d", containersBefore, cs.containerUpdates)
	}

	stateCases := []struct {
		dockerState string
		want        string
	}{
		{"running", store.InstanceStateRunning},
		{"paused", store.InstanceStatePaused},
		{"restarting", store.InstanceStateStarting},
		{"created", store.InstanceStateStopped},
		{"exited", store.InstanceStateStopped},
		{"dead", store.InstanceStateStopped},
	}
	for _, tc := range stateCases {
		dk.setState(adoptedID, tc.dockerState)
		if err := m.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile with Docker state %q: %v", tc.dockerState, err)
		}
		got, err := st.GetInstance(ctx, defaultID)
		if err != nil {
			t.Fatalf("GetInstance: %v", err)
		}
		if got.State != tc.want {
			t.Fatalf("Docker %q synced state %q, want %q", tc.dockerState, got.State, tc.want)
		}
	}

	if orphan, ok = dk.container(orphanID); !ok || orphan.State != "running" {
		t.Fatalf("orphan altered after reconciliations: ok=%v state=%q", ok, orphan.State)
	}
}

func TestCreateInstance(t *testing.T) {
	m, st, dk, _, dir := newTestManager(t, nil)
	ctx := context.Background()

	inst, err := m.CreateInstance(ctx, "Work Phone")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if inst.IsDefault {
		t.Fatalf("new instance marked as default")
	}
	if inst.Name != "Work Phone" {
		t.Fatalf("Name = %q", inst.Name)
	}
	if inst.State != store.InstanceStateStopped {
		t.Fatalf("State = %q, want stopped", inst.State)
	}
	if inst.ContainerID == "" {
		t.Fatalf("ContainerID empty")
	}
	persisted, err := st.GetInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if persisted.ContainerID != inst.ContainerID || persisted.State != inst.State {
		t.Fatalf("persisted = %+v, want %+v", persisted, inst)
	}
	ctr, ok := dk.container(inst.ContainerID)
	if !ok {
		t.Fatalf("container %s does not exist", inst.ContainerID)
	}
	if ctr.Name != "stasis-instance-"+inst.ID {
		t.Fatalf("container name = %q", ctr.Name)
	}
	if !reflect.DeepEqual(ctr.Labels, managedLabels(inst.ID, "Work Phone")) {
		t.Fatalf("labels = %v", ctr.Labels)
	}
	if len(dk.ensuredNetworks) == 0 || len(dk.ensuredImages) == 0 {
		t.Fatalf("CreateInstance did not ensure network/image: networks=%v images=%v", dk.ensuredNetworks, dk.ensuredImages)
	}
	dataDir := filepath.Join(dir, "instances", inst.ID, "data")
	if fi, err := os.Stat(dataDir); err != nil || !fi.IsDir() {
		t.Fatalf("data dir %s does not exist: %v", dataDir, err)
	}

	errDocker := errors.New("docker create failed")
	dk.createErr = errDocker
	if _, err := m.CreateInstance(ctx, "Broken"); !errors.Is(err, errDocker) {
		t.Fatalf("CreateInstance err = %v, want %v", err, errDocker)
	}
	list, err := m.ListInstances(ctx)
	if err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	if len(list) != 1 || list[0].ID != inst.ID {
		t.Fatalf("rollback left instances: %+v", list)
	}
	if len(dk.containers) != 1 {
		t.Fatalf("containers after rollback = %d, want 1", len(dk.containers))
	}
}

func TestResumeFromStopped(t *testing.T) {
	m, st, dk, probe, _ := newTestManager(t, nil)
	ctx := context.Background()

	inst, err := m.EnsureDefault(ctx)
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	dk.setIP(inst.ContainerID, "10.20.30.40")

	before := time.Now()
	resumed, err := m.ResumeInstance(ctx, inst.ID)
	after := time.Now()
	if err != nil {
		t.Fatalf("ResumeInstance: %v", err)
	}
	if resumed.State != store.InstanceStateRunning {
		t.Fatalf("state = %q, want running", resumed.State)
	}
	if resumed.ContainerID != inst.ContainerID {
		t.Fatalf("ContainerID = %q, want %q", resumed.ContainerID, inst.ContainerID)
	}
	persisted, err := st.GetInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if persisted.State != store.InstanceStateRunning {
		t.Fatalf("persisted state = %q, want running", persisted.State)
	}
	ctr, ok := dk.container(inst.ContainerID)
	if !ok || ctr.State != "running" {
		t.Fatalf("container = %+v (ok=%v), want running", ctr, ok)
	}
	if len(dk.startCalls) != 1 || dk.startCalls[0] != inst.ContainerID {
		t.Fatalf("startCalls = %v", dk.startCalls)
	}
	if len(probe.calls) != 1 {
		t.Fatalf("probe.calls = %d, want 1", len(probe.calls))
	}
	call := probe.calls[0]
	if call.host != "10.20.30.40" {
		t.Fatalf("probe host = %q, want 10.20.30.40", call.host)
	}
	if !call.hasDeadline || call.deadline.Before(before) || call.deadline.After(after.Add(testBootTimeout)) {
		t.Fatalf("probe deadline = %v (ok=%v), want bounded by BootTimeout", call.deadline, call.hasDeadline)
	}

	again, err := m.ResumeInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("idempotent ResumeInstance: %v", err)
	}
	if again.State != store.InstanceStateRunning {
		t.Fatalf("idempotent state = %q", again.State)
	}
	if len(dk.startCalls) != 1 || len(probe.calls) != 1 {
		t.Fatalf("ResumeInstance running repeated operations: starts=%d probes=%d", len(dk.startCalls), len(probe.calls))
	}

	stopped, err := m.StopInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("StopInstance: %v", err)
	}
	if stopped.State != store.InstanceStateStopped {
		t.Fatalf("state after stop = %q, want stopped", stopped.State)
	}
	resumedAgain, err := m.ResumeInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("ResumeInstance from stopped: %v", err)
	}
	if resumedAgain.State != store.InstanceStateRunning {
		t.Fatalf("state after resuming = %q", resumedAgain.State)
	}
	if len(dk.startCalls) != 2 {
		t.Fatalf("startCalls = %v, want 2", dk.startCalls)
	}
	if len(probe.calls) != 2 || probe.calls[1].host != "10.20.30.40" {
		t.Fatalf("probe.calls = %+v", probe.calls)
	}
}

func TestResumeContextDeadlineIsMinOfCallerAndBootTimeout(t *testing.T) {
	m, _, dk, probe, _ := newTestManager(t, nil)
	ctx := context.Background()
	inst, err := m.EnsureDefault(ctx)
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	dk.setIP(inst.ContainerID, "10.0.0.11")

	callerCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	callerDeadline, ok := callerCtx.Deadline()
	if !ok {
		t.Fatalf("callerCtx without deadline")
	}
	if _, err := m.ResumeInstance(callerCtx, inst.ID); err != nil {
		t.Fatalf("ResumeInstance: %v", err)
	}
	if len(probe.calls) != 1 {
		t.Fatalf("probe.calls = %d, want 1", len(probe.calls))
	}
	if !probe.calls[0].hasDeadline || !probe.calls[0].deadline.Equal(callerDeadline) {
		t.Fatalf("probe deadline = %v, want caller deadline %v", probe.calls[0].deadline, callerDeadline)
	}
}

func TestResumeProbeFailure(t *testing.T) {
	m, st, dk, probe, _ := newTestManager(t, nil)
	ctx := context.Background()
	inst, err := m.EnsureDefault(ctx)
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	dk.setIP(inst.ContainerID, "10.0.0.12")

	errProbe := errors.New("boot timed out")
	probe.err = errProbe
	if _, err := m.ResumeInstance(ctx, inst.ID); !errors.Is(err, errProbe) {
		t.Fatalf("ResumeInstance err = %v, want %v", err, errProbe)
	}
	persisted, err := st.GetInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if persisted.State != store.InstanceStateStopped {
		t.Fatalf("state = %q, want stopped", persisted.State)
	}
	ctr, ok := dk.container(inst.ContainerID)
	if !ok || ctr.State != "exited" {
		t.Fatalf("container = %+v (ok=%v), want exited", ctr, ok)
	}
	if len(dk.stopCalls) != 1 || dk.stopCalls[0].timeout != 10 || dk.stopCalls[0].id != inst.ContainerID {
		t.Fatalf("stopCalls = %+v, want stop with timeout 10", dk.stopCalls)
	}
}

func TestResumePausedUnpauses(t *testing.T) {
	m, st, dk, probe, _ := newTestManager(t, nil)
	ctx := context.Background()
	inst, err := m.EnsureDefault(ctx)
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	dk.setState(inst.ContainerID, "paused")
	dk.setIP(inst.ContainerID, "10.1.1.1")
	if err := st.UpdateInstanceState(ctx, inst.ID, store.InstanceStatePaused); err != nil {
		t.Fatalf("UpdateInstanceState: %v", err)
	}

	resumed, err := m.ResumeInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("ResumeInstance: %v", err)
	}
	if resumed.State != store.InstanceStateRunning {
		t.Fatalf("state = %q, want running", resumed.State)
	}
	if len(dk.unpauseCalls) != 1 || dk.unpauseCalls[0] != inst.ContainerID {
		t.Fatalf("unpauseCalls = %v", dk.unpauseCalls)
	}
	if len(dk.startCalls) != 0 {
		t.Fatalf("StartContainer must not be called: %v", dk.startCalls)
	}
	if len(probe.calls) != 1 || probe.calls[0].host != "10.1.1.1" {
		t.Fatalf("probe.calls = %+v", probe.calls)
	}
	ctr, ok := dk.container(inst.ContainerID)
	if !ok || ctr.State != "running" {
		t.Fatalf("container = %+v (ok=%v), want running", ctr, ok)
	}
}

func TestResumeMissingContainerRecreates(t *testing.T) {
	m, st, dk, probe, _ := newTestManager(t, nil)
	ctx := context.Background()
	inst, err := m.EnsureDefault(ctx)
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	oldID := inst.ContainerID
	dk.removeDirect(oldID)

	resumed, err := m.ResumeInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("ResumeInstance: %v", err)
	}
	if resumed.State != store.InstanceStateRunning {
		t.Fatalf("state = %q, want running", resumed.State)
	}
	if resumed.ContainerID == "" || resumed.ContainerID == oldID {
		t.Fatalf("ContainerID = %q, want recreated container (old %q)", resumed.ContainerID, oldID)
	}
	persisted, err := st.GetInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if persisted.ContainerID != resumed.ContainerID {
		t.Fatalf("persisted ContainerID = %q, want %q", persisted.ContainerID, resumed.ContainerID)
	}
	if _, ok := dk.container(oldID); ok {
		t.Fatalf("old container %s still exists", oldID)
	}
	ctr, ok := dk.container(resumed.ContainerID)
	if !ok || ctr.State != "running" {
		t.Fatalf("container = %+v (ok=%v), want running", ctr, ok)
	}
	if len(probe.calls) != 1 || probe.calls[0].host != dk.defaultIP {
		t.Fatalf("probe.calls = %+v, want host %q", probe.calls, dk.defaultIP)
	}
}

func TestResumeNoIPError(t *testing.T) {
	m, _, dk, probe, _ := newTestManager(t, nil)
	ctx := context.Background()
	inst, err := m.EnsureDefault(ctx)
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	dk.setIP(inst.ContainerID, "")

	_, err = m.ResumeInstance(ctx, inst.ID)
	if err == nil {
		t.Fatalf("ResumeInstance should fail without IP")
	}
	want := "instance: container has no IP in network " + testNetwork
	if err.Error() != want {
		t.Fatalf("err = %q, want %q", err.Error(), want)
	}
	if len(probe.calls) != 0 {
		t.Fatalf("probe must not run without IP")
	}
}

func TestPauseInstance(t *testing.T) {
	t.Run("invalid from stopped", func(t *testing.T) {
		m, st, dk, _, _ := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.EnsureDefault(ctx)
		if err != nil {
			t.Fatalf("EnsureDefault: %v", err)
		}
		if _, err := m.PauseInstance(ctx, inst.ID); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("PauseInstance err = %v, want ErrInvalidState", err)
		}
		if len(dk.pauseCalls) != 0 {
			t.Fatalf("PauseContainer must not be called")
		}
		persisted, _ := st.GetInstance(ctx, inst.ID)
		if persisted.State != store.InstanceStateStopped {
			t.Fatalf("state = %q, want stopped", persisted.State)
		}
	})

	t.Run("invalid from starting", func(t *testing.T) {
		m, st, _, _, _ := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.EnsureDefault(ctx)
		if err != nil {
			t.Fatalf("EnsureDefault: %v", err)
		}
		if err := st.UpdateInstanceState(ctx, inst.ID, store.InstanceStateStarting); err != nil {
			t.Fatalf("UpdateInstanceState: %v", err)
		}
		if _, err := m.PauseInstance(ctx, inst.ID); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("PauseInstance err = %v, want ErrInvalidState", err)
		}
	})

	t.Run("running to paused idempotent", func(t *testing.T) {
		m, st, dk, _, _ := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.EnsureDefault(ctx)
		if err != nil {
			t.Fatalf("EnsureDefault: %v", err)
		}
		if err := st.UpdateInstanceState(ctx, inst.ID, store.InstanceStateRunning); err != nil {
			t.Fatalf("UpdateInstanceState: %v", err)
		}
		dk.setState(inst.ContainerID, "running")

		paused, err := m.PauseInstance(ctx, inst.ID)
		if err != nil {
			t.Fatalf("PauseInstance: %v", err)
		}
		if paused.State != store.InstanceStatePaused {
			t.Fatalf("state = %q, want paused", paused.State)
		}
		ctr, ok := dk.container(inst.ContainerID)
		if !ok || ctr.State != "paused" {
			t.Fatalf("container = %+v (ok=%v), want paused", ctr, ok)
		}
		if len(dk.pauseCalls) != 1 || dk.pauseCalls[0] != inst.ContainerID {
			t.Fatalf("pauseCalls = %v", dk.pauseCalls)
		}

		again, err := m.PauseInstance(ctx, inst.ID)
		if err != nil {
			t.Fatalf("idempotent PauseInstance: %v", err)
		}
		if again.State != store.InstanceStatePaused {
			t.Fatalf("idempotent state = %q", again.State)
		}
		if len(dk.pauseCalls) != 1 {
			t.Fatalf("pauseCalls = %v, want 1", dk.pauseCalls)
		}
	})
}

func TestStopInstance(t *testing.T) {
	t.Run("running to stopped keeps container", func(t *testing.T) {
		m, st, dk, _, _ := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.EnsureDefault(ctx)
		if err != nil {
			t.Fatalf("EnsureDefault: %v", err)
		}
		if err := st.UpdateInstanceState(ctx, inst.ID, store.InstanceStateRunning); err != nil {
			t.Fatalf("UpdateInstanceState: %v", err)
		}
		dk.setState(inst.ContainerID, "running")

		stopped, err := m.StopInstance(ctx, inst.ID)
		if err != nil {
			t.Fatalf("StopInstance: %v", err)
		}
		if stopped.State != store.InstanceStateStopped {
			t.Fatalf("state = %q, want stopped", stopped.State)
		}
		ctr, ok := dk.container(inst.ContainerID)
		if !ok {
			t.Fatalf("StopInstance must not delete the container")
		}
		if ctr.State != "exited" {
			t.Fatalf("Docker state = %q, want exited", ctr.State)
		}
		if len(dk.stopCalls) != 1 || dk.stopCalls[0].id != inst.ContainerID || dk.stopCalls[0].timeout != 10 {
			t.Fatalf("stopCalls = %+v", dk.stopCalls)
		}
		if len(dk.removeCalls) != 0 {
			t.Fatalf("removeCalls = %+v, want empty", dk.removeCalls)
		}

		again, err := m.StopInstance(ctx, inst.ID)
		if err != nil {
			t.Fatalf("idempotent StopInstance: %v", err)
		}
		if again.State != store.InstanceStateStopped {
			t.Fatalf("state = %q", again.State)
		}
		if len(dk.stopCalls) != 1 {
			t.Fatalf("StopInstance stopped repeated stop: %+v", dk.stopCalls)
		}
	})

	t.Run("paused unpauses before stop", func(t *testing.T) {
		m, st, dk, _, _ := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.EnsureDefault(ctx)
		if err != nil {
			t.Fatalf("EnsureDefault: %v", err)
		}
		if err := st.UpdateInstanceState(ctx, inst.ID, store.InstanceStatePaused); err != nil {
			t.Fatalf("UpdateInstanceState: %v", err)
		}
		dk.setState(inst.ContainerID, "paused")

		stopped, err := m.StopInstance(ctx, inst.ID)
		if err != nil {
			t.Fatalf("StopInstance: %v", err)
		}
		if stopped.State != store.InstanceStateStopped {
			t.Fatalf("state = %q, want stopped", stopped.State)
		}
		if len(dk.unpauseCalls) != 1 || dk.unpauseCalls[0] != inst.ContainerID {
			t.Fatalf("unpauseCalls = %v", dk.unpauseCalls)
		}
		if len(dk.stopCalls) != 1 || dk.stopCalls[0].timeout != 10 {
			t.Fatalf("stopCalls = %+v", dk.stopCalls)
		}
		unpauseIdx, stopIdx := -1, -1
		for i, ev := range dk.events {
			if ev == "unpause:"+inst.ContainerID {
				unpauseIdx = i
			}
			if ev == fmt.Sprintf("stop:%s:10", inst.ContainerID) {
				stopIdx = i
			}
		}
		if unpauseIdx < 0 || stopIdx < 0 || unpauseIdx > stopIdx {
			t.Fatalf("events = %v, want unpause before stop", dk.events)
		}
	})

	t.Run("missing container marks stopped", func(t *testing.T) {
		m, st, dk, _, _ := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.EnsureDefault(ctx)
		if err != nil {
			t.Fatalf("EnsureDefault: %v", err)
		}
		if err := st.UpdateInstanceState(ctx, inst.ID, store.InstanceStateRunning); err != nil {
			t.Fatalf("UpdateInstanceState: %v", err)
		}
		dk.removeDirect(inst.ContainerID)

		stopped, err := m.StopInstance(ctx, inst.ID)
		if err != nil {
			t.Fatalf("StopInstance: %v", err)
		}
		if stopped.State != store.InstanceStateStopped {
			t.Fatalf("state = %q, want stopped", stopped.State)
		}
		if len(dk.stopCalls) != 0 || len(dk.unpauseCalls) != 0 {
			t.Fatalf("must not call stop/unpause: stops=%v unpauses=%v", dk.stopCalls, dk.unpauseCalls)
		}
	})

	t.Run("stop error leaves stopping", func(t *testing.T) {
		m, st, dk, _, _ := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.EnsureDefault(ctx)
		if err != nil {
			t.Fatalf("EnsureDefault: %v", err)
		}
		if err := st.UpdateInstanceState(ctx, inst.ID, store.InstanceStateRunning); err != nil {
			t.Fatalf("UpdateInstanceState: %v", err)
		}
		dk.setState(inst.ContainerID, "running")
		errStop := errors.New("stop failed")
		dk.stopErr = errStop

		if _, err := m.StopInstance(ctx, inst.ID); !errors.Is(err, errStop) {
			t.Fatalf("StopInstance err = %v, want %v", err, errStop)
		}
		persisted, err := st.GetInstance(ctx, inst.ID)
		if err != nil {
			t.Fatalf("GetInstance: %v", err)
		}
		if persisted.State != store.InstanceStateStopping {
			t.Fatalf("state = %q, want stopping", persisted.State)
		}

		dk.stopErr = nil
		stopped, err := m.StopInstance(ctx, inst.ID)
		if err != nil {
			t.Fatalf("StopInstance retry: %v", err)
		}
		if stopped.State != store.InstanceStateStopped {
			t.Fatalf("state after retry = %q, want stopped", stopped.State)
		}
	})
}

func TestDeleteInstance(t *testing.T) {
	t.Run("default is protected", func(t *testing.T) {
		m, st, dk, _, dir := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.EnsureDefault(ctx)
		if err != nil {
			t.Fatalf("EnsureDefault: %v", err)
		}
		instanceDir := filepath.Join(dir, "instances", inst.ID)
		if _, err := os.Stat(instanceDir); err != nil {
			t.Fatalf("default data dir does not exist: %v", err)
		}
		if err := m.DeleteInstance(ctx, inst.ID); !errors.Is(err, store.ErrDefaultInstance) {
			t.Fatalf("DeleteInstance default err = %v, want ErrDefaultInstance", err)
		}
		if _, ok := dk.container(inst.ContainerID); !ok {
			t.Fatalf("default container was removed")
		}
		if _, err := os.Stat(instanceDir); err != nil {
			t.Fatalf("default data dir was removed: %v", err)
		}
		if _, err := st.GetInstance(ctx, inst.ID); err != nil {
			t.Fatalf("default row was deleted: %v", err)
		}
		if len(dk.removeCalls) != 0 {
			t.Fatalf("removeCalls = %+v, want empty", dk.removeCalls)
		}
	})

	t.Run("non-default removes container data and row", func(t *testing.T) {
		m, st, dk, _, dir := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.CreateInstance(ctx, "Temp")
		if err != nil {
			t.Fatalf("CreateInstance: %v", err)
		}
		instanceDir := filepath.Join(dir, "instances", inst.ID)
		fixture := filepath.Join(instanceDir, "data", "fixture.txt")
		if err := os.WriteFile(fixture, []byte("hola"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		if err := m.DeleteInstance(ctx, inst.ID); err != nil {
			t.Fatalf("DeleteInstance: %v", err)
		}
		if _, ok := dk.container(inst.ContainerID); ok {
			t.Fatalf("container was deleted")
		}
		if len(dk.removeCalls) != 1 || dk.removeCalls[0].id != inst.ContainerID || !dk.removeCalls[0].force {
			t.Fatalf("removeCalls = %+v, want forced removal of %s", dk.removeCalls, inst.ContainerID)
		}
		if _, err := os.Stat(instanceDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("data dir still exists: err=%v", err)
		}
		if _, err := st.GetInstance(ctx, inst.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("persisted row still exists: err=%v", err)
		}
	})

	t.Run("missing docker container is ignored", func(t *testing.T) {
		m, st, dk, _, dir := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.CreateInstance(ctx, "Gone")
		if err != nil {
			t.Fatalf("CreateInstance: %v", err)
		}
		instanceDir := filepath.Join(dir, "instances", inst.ID)
		dk.removeDirect(inst.ContainerID)

		if err := m.DeleteInstance(ctx, inst.ID); err != nil {
			t.Fatalf("DeleteInstance: %v", err)
		}
		if _, err := os.Stat(instanceDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("data dir still exists: err=%v", err)
		}
		if _, err := st.GetInstance(ctx, inst.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("persisted row still exists: err=%v", err)
		}
	})

	t.Run("missing id yields store not found", func(t *testing.T) {
		m, _, dk, _, _ := newTestManager(t, nil)
		ctx := context.Background()
		if err := m.DeleteInstance(ctx, "does-not-exist"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("DeleteInstance missing err = %v, want store.ErrNotFound", err)
		}
		if len(dk.removeCalls) != 0 {
			t.Fatalf("removeCalls = %+v, want empty", dk.removeCalls)
		}
	})

	t.Run("docker remove error preserves row and data", func(t *testing.T) {
		m, st, dk, _, dir := newTestManager(t, nil)
		ctx := context.Background()
		inst, err := m.CreateInstance(ctx, "Keep")
		if err != nil {
			t.Fatalf("CreateInstance: %v", err)
		}
		instanceDir := filepath.Join(dir, "instances", inst.ID)
		errRemove := errors.New("remove failed")
		dk.removeErr = errRemove

		if err := m.DeleteInstance(ctx, inst.ID); !errors.Is(err, errRemove) {
			t.Fatalf("DeleteInstance err = %v, want %v", err, errRemove)
		}
		if _, err := st.GetInstance(ctx, inst.ID); err != nil {
			t.Fatalf("row was deleted despite the error: %v", err)
		}
		if _, err := os.Stat(instanceDir); err != nil {
			t.Fatalf("data dir was deleted despite the error: %v", err)
		}
	})
}

func TestListAndGetPassthroughAndMissingErrors(t *testing.T) {
	m, st, _, _, _ := newTestManager(t, nil)
	ctx := context.Background()

	def, err := m.EnsureDefault(ctx)
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	other, err := m.CreateInstance(ctx, "Second")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	list, err := m.ListInstances(ctx)
	if err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	storeList, err := st.ListInstances(ctx)
	if err != nil {
		t.Fatalf("store.ListInstances: %v", err)
	}
	if !reflect.DeepEqual(list, storeList) {
		t.Fatalf("ListInstances = %+v, want %+v", list, storeList)
	}
	if len(list) != 2 || list[0].ID != def.ID || list[1].ID != other.ID {
		t.Fatalf("unexpected ListInstances: %+v", list)
	}
	got, err := m.GetInstance(ctx, other.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if got.ID != other.ID {
		t.Fatalf("GetInstance = %+v", got)
	}
	if _, err := m.GetInstance(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetInstance missing err = %v", err)
	}
	if _, err := m.ResumeInstance(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ResumeInstance missing err = %v", err)
	}
	if _, err := m.PauseInstance(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("PauseInstance missing err = %v", err)
	}
	if _, err := m.StopInstance(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("StopInstance missing err = %v", err)
	}
}

func TestResumeMissingContainerIDStartsCreatedContainer(t *testing.T) {
	dir := t.TempDir()
	st := openTestStore(t, filepath.Join(dir, "stasis.db"))
	dk := newFakeDocker()
	probe := &fakeProbe{}
	m, err := New(testConfig(dir), st, dk, probe)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	id, err := st.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}

	resumed, err := m.ResumeInstance(ctx, id)
	if err != nil {
		t.Fatalf("ResumeInstance: %v", err)
	}
	if resumed.State != store.InstanceStateRunning {
		t.Fatalf("state = %q, want running", resumed.State)
	}
	if resumed.ContainerID == "" || len(dk.createSpecs) != 1 {
		t.Fatalf("did not create container: %+v specs=%d", resumed, len(dk.createSpecs))
	}
	if len(dk.startCalls) != 1 || len(probe.calls) != 1 || probe.calls[0].host != dk.defaultIP {
		t.Fatalf("starts=%v probe=%+v", dk.startCalls, probe.calls)
	}
	if !strings.HasPrefix(resumed.ContainerID, "ctr-") {
		t.Fatalf("ContainerID = %q", resumed.ContainerID)
	}
}
