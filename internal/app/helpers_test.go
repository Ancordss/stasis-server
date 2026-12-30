package app

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"stasis.local/server/internal/store"
)

type fakeInstances struct {
	mu             sync.Mutex
	instances      map[string]store.Instance
	host           string
	getErr         error
	resumeErr      error
	stopErr        error
	containerErr   error
	getCalls       int
	resumeCalls    int
	stopCalls      int
	containerCalls int
	resumeHook     func(ctx context.Context, id string) error
}

func newFakeInstances(inst store.Instance) *fakeInstances {
	return &fakeInstances{
		instances: map[string]store.Instance{inst.ID: inst},
		host:      "10.0.0.10",
	}
}

func (f *fakeInstances) GetInstance(ctx context.Context, id string) (store.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if f.getErr != nil {
		return store.Instance{}, f.getErr
	}
	inst, ok := f.instances[id]
	if !ok {
		return store.Instance{}, fmt.Errorf("%w: instance %s", store.ErrNotFound, id)
	}
	return inst, nil
}

func (f *fakeInstances) ResumeInstance(ctx context.Context, id string) (store.Instance, error) {
	f.mu.Lock()
	f.resumeCalls++
	hook := f.resumeHook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, id); err != nil {
			return store.Instance{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resumeErr != nil {
		return store.Instance{}, f.resumeErr
	}
	inst, ok := f.instances[id]
	if !ok {
		return store.Instance{}, fmt.Errorf("%w: instance %s", store.ErrNotFound, id)
	}
	return inst, nil
}

func (f *fakeInstances) StopInstance(ctx context.Context, id string) (store.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	if f.stopErr != nil {
		return store.Instance{}, f.stopErr
	}
	inst, ok := f.instances[id]
	if !ok {
		return store.Instance{}, fmt.Errorf("%w: instance %s", store.ErrNotFound, id)
	}
	inst.State = store.InstanceStateStopped
	f.instances[id] = inst
	return inst, nil
}

func (f *fakeInstances) ContainerIP(ctx context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containerCalls++
	if f.containerErr != nil {
		return "", f.containerErr
	}
	if _, ok := f.instances[id]; !ok {
		return "", fmt.Errorf("%w: instance %s", store.ErrNotFound, id)
	}
	return f.host, nil
}

type adbInstallCall struct {
	host string
	apks []string
}

type adbUninstallCall struct {
	host string
	pkg  string
}

type adbPushCall struct {
	host   string
	local  string
	remote string
}

type adbPullCall struct {
	host   string
	remote string
	local  string
}

type adbShellCall struct {
	host string
	args []string
}

type fakeADB struct {
	mu             sync.Mutex
	installCalls   []adbInstallCall
	uninstallCalls []adbUninstallCall
	pushCalls      []adbPushCall
	pullCalls      []adbPullCall
	shellCalls     []adbShellCall
	installErr     error
	uninstallErr   error
	pushErr        error
	pullErr        error
	shellErr       error
	installHook    func(ctx context.Context, host string, apkPaths []string) error
	pullHook       func(ctx context.Context, host, remotePath, localPath string) error
	shellHook      func(ctx context.Context, host string, args []string) (string, error)
}

func (f *fakeADB) Install(ctx context.Context, host string, apkPaths []string) error {
	f.mu.Lock()
	f.installCalls = append(f.installCalls, adbInstallCall{host: host, apks: append([]string(nil), apkPaths...)})
	err := f.installErr
	hook := f.installHook
	f.mu.Unlock()
	if hook != nil {
		if herr := hook(ctx, host, apkPaths); herr != nil {
			return herr
		}
	}
	return err
}

func (f *fakeADB) Uninstall(ctx context.Context, host, packageName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uninstallCalls = append(f.uninstallCalls, adbUninstallCall{host: host, pkg: packageName})
	return f.uninstallErr
}

func (f *fakeADB) Pull(ctx context.Context, host, remotePath, localPath string) error {
	f.mu.Lock()
	f.pullCalls = append(f.pullCalls, adbPullCall{host: host, remote: remotePath, local: localPath})
	err := f.pullErr
	hook := f.pullHook
	f.mu.Unlock()
	if hook != nil {
		if herr := hook(ctx, host, remotePath, localPath); herr != nil {
			return herr
		}
	}
	return err
}

func (f *fakeADB) Push(ctx context.Context, host, localPath, remotePath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushCalls = append(f.pushCalls, adbPushCall{host: host, local: localPath, remote: remotePath})
	return f.pushErr
}

func (f *fakeADB) Shell(ctx context.Context, host string, args ...string) (string, error) {
	f.mu.Lock()
	f.shellCalls = append(f.shellCalls, adbShellCall{host: host, args: append([]string(nil), args...)})
	err := f.shellErr
	hook := f.shellHook
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, host, args)
	}
	return "", err
}

func (f *fakeADB) snapshot() ([]adbInstallCall, []adbUninstallCall, []adbPushCall, []adbShellCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]adbInstallCall(nil), f.installCalls...),
		append([]adbUninstallCall(nil), f.uninstallCalls...),
		append([]adbPushCall(nil), f.pushCalls...),
		append([]adbShellCall(nil), f.shellCalls...)
}

func (f *fakeADB) setPushErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushErr = err
}

// withoutInstallPermissionGrant separates the best-effort appops from the
// shell calls under test in each install flow.
func withoutInstallPermissionGrant(shells []adbShellCall) []adbShellCall {
	var filtered []adbShellCall
	for _, call := range shells {
		if len(call.args) == 5 &&
			call.args[0] == "appops" &&
			call.args[1] == "set" &&
			call.args[3] == "REQUEST_INSTALL_PACKAGES" &&
			call.args[4] == "allow" {
			continue
		}
		filtered = append(filtered, call)
	}
	return filtered
}

type fakeExtractor struct {
	mu    sync.Mutex
	meta  Metadata
	err   error
	calls []string
	hook  func(ctx context.Context, apkPath string) (Metadata, error)
}

func (f *fakeExtractor) Extract(ctx context.Context, apkPath string) (Metadata, error) {
	f.mu.Lock()
	f.calls = append(f.calls, apkPath)
	meta := f.meta
	err := f.err
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, apkPath)
	}
	return meta, err
}

func (f *fakeExtractor) callPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// spyStore delegates to the real store and reports when Run called
// FailIncompleteAppInstalls, to eliminate races in the tests.
type spyStore struct {
	Store
	failOnce  sync.Once
	failDone  chan struct{}
	mu        sync.Mutex
	installID []string
}

func newSpyStore(st Store) *spyStore {
	return &spyStore{Store: st, failDone: make(chan struct{})}
}

func (s *spyStore) CreateAppInstall(ctx context.Context, instanceID string) (store.AppInstall, error) {
	inst, err := s.Store.CreateAppInstall(ctx, instanceID)
	if err == nil {
		s.mu.Lock()
		s.installID = append(s.installID, inst.ID)
		s.mu.Unlock()
	}
	return inst, err
}

func (s *spyStore) lastInstallID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.installID) == 0 {
		return ""
	}
	return s.installID[len(s.installID)-1]
}

func (s *spyStore) FailIncompleteAppInstalls(ctx context.Context) error {
	err := s.Store.FailIncompleteAppInstalls(ctx)
	s.failOnce.Do(func() { close(s.failDone) })
	return err
}

type testEnv struct {
	t         *testing.T
	svc       *Service
	store     *store.Store
	spy       *spyStore
	inst      store.Instance
	instances *fakeInstances
	adb       *fakeADB
	extractor *fakeExtractor
	dataDir   string
	cfg       Config
}

func newTestEnv(t *testing.T, configure func(cfg *Config)) *testEnv {
	t.Helper()
	ctx := context.Background()

	st, err := store.Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	inst, err := st.CreateInstance(ctx, "test-instance")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	dataDir := filepath.Join(t.TempDir(), "data")
	cfg := Config{
		DataDir:                 dataDir,
		MaxZipEntries:           100,
		MaxZipUncompressedBytes: 50 << 20,
		KeepBlobs:               true,
	}
	if configure != nil {
		configure(&cfg)
	}

	instances := newFakeInstances(inst)
	adb := &fakeADB{}
	extractor := &fakeExtractor{
		meta: Metadata{
			Package:     "com.example.game",
			Label:       "Example Game",
			VersionName: "1.0.7",
			VersionCode: 7,
		},
	}
	spy := newSpyStore(st)
	svc, err := New(cfg, spy, instances, adb, extractor)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return &testEnv{
		t:         t,
		svc:       svc,
		store:     st,
		spy:       spy,
		inst:      inst,
		instances: instances,
		adb:       adb,
		extractor: extractor,
		dataDir:   dataDir,
		cfg:       cfg,
	}
}

// startRun starts Run and waits until it has executed FailIncompleteAppInstalls.
func startRun(t *testing.T, env *testEnv) (cancel context.CancelFunc, wait func()) {
	t.Helper()
	ctx, cancelFn := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.svc.Run(ctx)
	}()
	select {
	case <-env.spy.failDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not call FailIncompleteAppInstalls in time")
	}
	var once sync.Once
	waitFn := func() {
		once.Do(func() {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("Run did not return in time")
			}
		})
	}
	t.Cleanup(func() {
		cancelFn()
		waitFn()
	})
	return cancelFn, waitFn
}

func writeUploadFile(t *testing.T, uploadDir, name string, data []byte) UploadFile {
	t.Helper()
	path := filepath.Join(uploadDir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write upload file %s: %v", name, err)
	}
	return UploadFile{Name: name, Path: path}
}

func writeNamedFile(t *testing.T, path string, data []byte) UploadFile {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return UploadFile{Name: filepath.Base(path), Path: path}
}

type zipSpec struct {
	name string
	data []byte
	mode os.FileMode // if 0, regular 0o644 is used; ModeSymlink/ModeDir are respected
}

func writeZipFile(t *testing.T, path string, entries []zipSpec) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create zip %s: %v", path, err)
	}
	zw := zip.NewWriter(f)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip create %s: %v", e.name, err)
		}
		if _, err := w.Write(e.data); err != nil {
			t.Fatalf("zip write %s: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("zip file close: %v", err)
	}
}

func waitFor(t *testing.T, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", desc)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitInstall(t *testing.T, env *testEnv, installID, state, errorCode string) store.AppInstall {
	t.Helper()
	var got store.AppInstall
	waitFor(t, fmt.Sprintf("install %s state=%s code=%s", installID, state, errorCode), func() bool {
		inst, err := env.store.GetAppInstall(context.Background(), installID)
		if err != nil {
			return false
		}
		if inst.State == state && inst.ErrorCode == errorCode {
			got = inst
			return true
		}
		return false
	})
	return got
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s not to exist, stat err=%v", path, err)
	}
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}
}
