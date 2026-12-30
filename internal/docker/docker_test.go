package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

const testAPIVersion = "1.47"

// serveDocker starts a fake Docker HTTP server over a Unix socket.
// It automatically responds to /_ping unless apiVersion is empty (which fails).
func serveDocker(t *testing.T, apiVersion string, handler http.HandlerFunc) (socketPath string, pings *atomic.Int32) {
	t.Helper()

	// t.TempDir on macOS usually exceeds the sockaddr_un length limit.
	dir, err := os.MkdirTemp("", "docker-test-")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socketPath = filepath.Join(dir, "docker.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	var count atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			count.Add(1)
			if apiVersion == "" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"ping failed"}`))
				return
			}
			if apiVersion == "missing-header" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("API-Version", apiVersion)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
			return
		}
		handler(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return socketPath, &count
}

func newTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *atomic.Int32) {
	t.Helper()
	sock, pings := serveDocker(t, testAPIVersion, handler)
	return New(sock), pings
}

func TestNewDefaultSocketPath(t *testing.T) {
	c := New("")
	if c.socketPath != "/var/run/docker.sock" {
		t.Fatalf("socketPath = %q, want /var/run/docker.sock", c.socketPath)
	}
	custom := New("/tmp/custom.sock")
	if custom.socketPath != "/tmp/custom.sock" {
		t.Fatalf("socketPath = %q, want /tmp/custom.sock", custom.socketPath)
	}
}

func TestPingNegotiatesAndCachesVersion(t *testing.T) {
	var paths atomic.Value
	var calls atomic.Int32
	client, pings := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		paths.Store(r.URL.Path)
		if r.URL.Path != "/v1.47/containers/x/start" {
			t.Errorf("path = %q, want /v1.47/containers/x/start", r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	version, err := client.Ping(context.Background())
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if version != testAPIVersion {
		t.Fatalf("version = %q, want %q", version, testAPIVersion)
	}
	if got := pings.Load(); got != 1 {
		t.Fatalf("pings = %d, want 1", got)
	}

	if err := client.StartContainer(context.Background(), "x"); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	if got := pings.Load(); got != 1 {
		t.Fatalf("pings after StartContainer = %d, want 1 (cached version)", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}
	if got, _ := paths.Load().(string); got != "/v1.47/containers/x/start" {
		t.Fatalf("path = %q", got)
	}
}

func TestVersionNegotiatedOnFirstRequest(t *testing.T) {
	var paths []string
	client, pings := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/v1.47/networks/stasis-internal":
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	if err := client.EnsureNetwork(context.Background(), "stasis-internal"); err != nil {
		t.Fatalf("EnsureNetwork: %v", err)
	}
	if len(paths) != 1 || paths[0] != "/v1.47/networks/stasis-internal" {
		t.Fatalf("paths = %v", paths)
	}
	if got := pings.Load(); got != 1 {
		t.Fatalf("pings = %d, want 1", got)
	}
}

func TestPingErrors(t *testing.T) {
	if _, err := New(filepath.Join(t.TempDir(), "missing.sock")).Ping(context.Background()); err == nil {
		t.Fatal("Ping over missing socket: err = nil")
	}

	sock, _ := serveDocker(t, "", nil)
	if _, err := New(sock).Ping(context.Background()); err == nil {
		t.Fatal("Ping with 500: err = nil")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError {
			t.Fatalf("err = %v, want APIError 500", err)
		}
	}

	sock, _ = serveDocker(t, "missing-header", nil)
	if _, err := New(sock).Ping(context.Background()); err == nil {
		t.Fatal("Ping without API-Version: err = nil")
	}
}

func TestPingErrorPropagatesToMethods(t *testing.T) {
	sock, _ := serveDocker(t, "", nil)
	if err := New(sock).EnsureNetwork(context.Background(), "net"); err == nil {
		t.Fatal("EnsureNetwork without successful ping: err = nil")
	}
}

func TestEnsureNetworkExisting(t *testing.T) {
	var postCalled bool
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1.47/networks/stasis-internal" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Method == http.MethodPost {
			postCalled = true
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Name":"stasis-internal"}`))
	})
	if err := client.EnsureNetwork(context.Background(), "stasis-internal"); err != nil {
		t.Fatalf("EnsureNetwork: %v", err)
	}
	if postCalled {
		t.Fatal("must not call networks/create")
	}
}

func TestEnsureNetworkCreatesWhenMissing(t *testing.T) {
	var createdBody map[string]any
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.47/networks/stasis-internal":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"network stasis-internal not found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1.47/networks/create":
			if err := json.NewDecoder(r.Body).Decode(&createdBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"net-1","Warning":""}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	if err := client.EnsureNetwork(context.Background(), "stasis-internal"); err != nil {
		t.Fatalf("EnsureNetwork: %v", err)
	}
	if createdBody["Name"] != "stasis-internal" {
		t.Fatalf("Name = %v", createdBody["Name"])
	}
	if createdBody["Driver"] != "bridge" {
		t.Fatalf("Driver = %v", createdBody["Driver"])
	}
	if createdBody["CheckDuplicate"] != true {
		t.Fatalf("CheckDuplicate = %v", createdBody["CheckDuplicate"])
	}
}

func TestEnsureNetworkConflictIsSuccess(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"message":"network already exists"}`))
	})
	if err := client.EnsureNetwork(context.Background(), "stasis-internal"); err != nil {
		t.Fatalf("EnsureNetwork with 409: %v", err)
	}
}

func TestEnsureNetworkCreateError(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"bridge driver unavailable"}`))
	})
	err := client.EnsureNetwork(context.Background(), "stasis-internal")
	if err == nil {
		t.Fatal("err = nil")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusInternalServerError || apiErr.Message != "bridge driver unavailable" {
		t.Fatalf("apiErr = %+v", apiErr)
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatal("500 must not map to ErrNotFound")
	}
}

func TestEnsureImageExisting(t *testing.T) {
	var pullCalled bool
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			pullCalled = true
		}
		if r.Method != http.MethodGet || r.URL.Path != "/v1.47/images/redroid/redroid:14.0.0-latest/json" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Id":"sha256:abc"}`))
	})
	if err := client.EnsureImage(context.Background(), "redroid/redroid:14.0.0-latest"); err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}
	if pullCalled {
		t.Fatal("must not pull")
	}
}

func TestEnsureImagePullSuccess(t *testing.T) {
	var query map[string][]string
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.47/images/redroid/redroid:14.0.0-latest/json":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.47/images/create":
			query = r.URL.Query()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"status":"Pulling from redroid/redroid","id":"14.0.0-latest"}`+"\n"+
				`{"status":"Download complete","id":"abc"}`+"\n")
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	if err := client.EnsureImage(context.Background(), "redroid/redroid:14.0.0-latest"); err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}
	if got := query["fromImage"]; len(got) != 1 || got[0] != "redroid/redroid" {
		t.Fatalf("fromImage = %v", query["fromImage"])
	}
	if got := query["tag"]; len(got) != 1 || got[0] != "14.0.0-latest" {
		t.Fatalf("tag = %v", query["tag"])
	}
}

func TestEnsureImagePullErrorLine(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"status":"Pulling"}`+"\n"+
			`{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}`+"\n")
	})
	err := client.EnsureImage(context.Background(), "redroid/redroid:14.0.0-latest")
	if err == nil {
		t.Fatal("err = nil, expected pull error")
	}
	if !contains(err.Error(), "manifest unknown") {
		t.Fatalf("err = %v, want contains manifest unknown", err)
	}
}

func TestEnsureImagePullErrorDetailOnly(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"errorDetail":{"message":"unauthorized"}}`)
	})
	err := client.EnsureImage(context.Background(), "redroid/redroid")
	if err == nil || !contains(err.Error(), "unauthorized") {
		t.Fatalf("err = %v, want unauthorized", err)
	}
}

func TestEnsureImageRefForms(t *testing.T) {
	tests := []struct {
		name       string
		ref        string
		inspect    string
		fromImage  string
		tag        string
		wantTagKey bool
	}{
		{
			name:       "without tag assumes latest",
			ref:        "redroid/redroid",
			inspect:    "/v1.47/images/redroid/redroid/json",
			fromImage:  "redroid/redroid",
			tag:        "latest",
			wantTagKey: true,
		},
		{
			name:       "with digest",
			ref:        "redroid/redroid@sha256:deadbeef",
			inspect:    "/v1.47/images/redroid/redroid@sha256:deadbeef/json",
			fromImage:  "redroid/redroid@sha256:deadbeef",
			wantTagKey: false,
		},
		{
			name:       "registry with port and tag",
			ref:        "localhost:5000/redroid/redroid:14.0.0",
			inspect:    "/v1.47/images/localhost:5000/redroid/redroid:14.0.0/json",
			fromImage:  "localhost:5000/redroid/redroid",
			tag:        "14.0.0",
			wantTagKey: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var query map[string][]string
			client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == tc.inspect:
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodPost && r.URL.Path == "/v1.47/images/create":
					query = r.URL.Query()
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"status":"ok"}`+"\n")
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			if err := client.EnsureImage(context.Background(), tc.ref); err != nil {
				t.Fatalf("EnsureImage(%q): %v", tc.ref, err)
			}
			if got := query["fromImage"]; len(got) != 1 || got[0] != tc.fromImage {
				t.Fatalf("fromImage = %v, want %q", got, tc.fromImage)
			}
			if tc.wantTagKey {
				if got := query["tag"]; len(got) != 1 || got[0] != tc.tag {
					t.Fatalf("tag = %v, want %q", got, tc.tag)
				}
			} else if got, ok := query["tag"]; ok && len(got) > 0 && got[0] != "" {
				t.Fatalf("tag = %v, must not be sent with digest", got)
			}
		})
	}
}

func TestEnsureImagePullHTTPError(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"registry unreachable"}`))
	})
	err := client.EnsureImage(context.Background(), "redroid/redroid:latest")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError || apiErr.Message != "registry unreachable" {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateContainer(t *testing.T) {
	var method, path string
	var query map[string][]string
	var body map[string]any
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		path = r.URL.Path
		query = r.URL.Query()
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"cid-123","Warnings":[]}`))
	})

	id, err := client.CreateContainer(context.Background(), ContainerSpec{
		Name:        "stasis-demo",
		Image:       "redroid/redroid:14.0.0-latest",
		Cmd:         []string{"--foo", "bar"},
		Labels:      map[string]string{"stasis.instance": "demo"},
		Binds:       []string{"/data/demo:/data"},
		Privileged:  true,
		MemoryBytes: 2 * 1024 * 1024 * 1024,
		NanoCPUs:    2_000_000_000,
		NetworkName: "stasis-internal",
	})
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	if id != "cid-123" {
		t.Fatalf("id = %q", id)
	}
	if method != http.MethodPost || path != "/v1.47/containers/create" {
		t.Fatalf("request = %s %s", method, path)
	}
	if got := query["name"]; len(got) != 1 || got[0] != "stasis-demo" {
		t.Fatalf("name query = %v", got)
	}
	if body["Image"] != "redroid/redroid:14.0.0-latest" {
		t.Fatalf("Image = %v", body["Image"])
	}
	if cmd, ok := body["Cmd"].([]any); !ok || len(cmd) != 2 || cmd[0] != "--foo" {
		t.Fatalf("Cmd = %v", body["Cmd"])
	}
	labels, _ := body["Labels"].(map[string]any)
	if labels["stasis.instance"] != "demo" {
		t.Fatalf("Labels = %v", body["Labels"])
	}

	hostConfig, ok := body["HostConfig"].(map[string]any)
	if !ok {
		t.Fatalf("HostConfig = %v", body["HostConfig"])
	}
	if hostConfig["Privileged"] != true {
		t.Fatalf("Privileged = %v", hostConfig["Privileged"])
	}
	if hostConfig["Memory"] != float64(2*1024*1024*1024) {
		t.Fatalf("Memory = %v", hostConfig["Memory"])
	}
	if _, exists := hostConfig["NanoCpus"]; !exists {
		t.Fatalf("HostConfig without NanoCpus: %v", hostConfig)
	}
	if hostConfig["NanoCpus"] != float64(2_000_000_000) {
		t.Fatalf("NanoCpus = %v", hostConfig["NanoCpus"])
	}
	binds, _ := hostConfig["Binds"].([]any)
	if len(binds) != 1 || binds[0] != "/data/demo:/data" {
		t.Fatalf("Binds = %v", hostConfig["Binds"])
	}

	netConfig, ok := body["NetworkingConfig"].(map[string]any)
	if !ok {
		t.Fatalf("NetworkingConfig = %v", body["NetworkingConfig"])
	}
	endpoints, _ := netConfig["EndpointsConfig"].(map[string]any)
	if _, exists := endpoints["stasis-internal"]; !exists {
		t.Fatalf("EndpointsConfig = %v", endpoints)
	}
}

func TestCreateContainerWithoutNetworkOrOptionalFields(t *testing.T) {
	var body map[string]any
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if r.URL.RawQuery != "" {
			t.Errorf("query = %q, expected empty", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"cid-plain"}`))
	})
	id, err := client.CreateContainer(context.Background(), ContainerSpec{Image: "redroid/redroid"})
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	if id != "cid-plain" {
		t.Fatalf("id = %q", id)
	}
	if _, exists := body["NetworkingConfig"]; exists {
		t.Fatalf("NetworkingConfig must not be included: %v", body["NetworkingConfig"])
	}
	if _, exists := body["Cmd"]; exists {
		t.Fatalf("Cmd must not be included")
	}
	if _, exists := body["Labels"]; exists {
		t.Fatalf("Labels must not be included")
	}
	if _, ok := body["HostConfig"]; !ok {
		t.Fatalf("HostConfig must be present")
	}
}

func TestCreateContainerEmptyIDAndError(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") == "bad" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"name already in use"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":""}`))
	})
	if _, err := client.CreateContainer(context.Background(), ContainerSpec{Image: "x"}); err == nil {
		t.Fatal("empty Id: err = nil")
	}

	_, err := client.CreateContainer(context.Background(), ContainerSpec{Name: "bad", Image: "x"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Message != "name already in use" {
		t.Fatalf("err = %v", err)
	}
}

func TestContainerLifecycleStatusHandling(t *testing.T) {
	type observation struct {
		method string
		path   string
		query  map[string][]string
	}
	var observed []observation
	statusByPath := map[string]int{}
	msgByPath := map[string]string{}
	var mu chan struct{} = make(chan struct{}, 1)
	mu <- struct{}{}

	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		<-mu
		observed = append(observed, observation{method: r.Method, path: r.URL.EscapedPath(), query: r.URL.Query()})
		status := statusByPath[r.URL.EscapedPath()]
		msg := msgByPath[r.URL.EscapedPath()]
		mu <- struct{}{}
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		if msg != "" {
			_, _ = w.Write([]byte(`{"message":"` + msg + `"}`))
		}
	})

	ctx := context.Background()
	statusByPath["/v1.47/containers/c1/start"] = http.StatusNoContent
	if err := client.StartContainer(ctx, "c1"); err != nil {
		t.Fatalf("Start 204: %v", err)
	}
	statusByPath["/v1.47/containers/c1/start"] = http.StatusNotModified
	if err := client.StartContainer(ctx, "c1"); err != nil {
		t.Fatalf("Start 304: %v", err)
	}

	if err := client.StopContainer(ctx, "c1", 5); err != nil {
		t.Fatalf("Stop 204: %v", err)
	}
	statusByPath["/v1.47/containers/c1/stop"] = http.StatusNotModified
	if err := client.StopContainer(ctx, "c1", 0); err != nil {
		t.Fatalf("Stop 304: %v", err)
	}
	statusByPath["/v1.47/containers/c1/stop"] = http.StatusNoContent

	if err := client.PauseContainer(ctx, "c1"); err != nil {
		t.Fatalf("Pause 204: %v", err)
	}
	if err := client.UnpauseContainer(ctx, "c1"); err != nil {
		t.Fatalf("Unpause 204: %v", err)
	}
	if err := client.RemoveContainer(ctx, "c1", true); err != nil {
		t.Fatalf("Remove 204: %v", err)
	}
	statusByPath["/v1.47/containers/c1"] = http.StatusNoContent
	if err := client.RemoveContainer(ctx, "c1", false); err != nil {
		t.Fatalf("Remove 204 force=false: %v", err)
	}

	// Verify method, escaped path and query of key observations.
	<-mu
	defer func() { mu <- struct{}{} }()
	find := func(method, path string) observation {
		for _, o := range observed {
			if o.method == method && o.path == path {
				return o
			}
		}
		t.Fatalf("did not observe %s %s in %v", method, path, observed)
		return observation{}
	}
	startObs := find(http.MethodPost, "/v1.47/containers/c1/start")
	_ = startObs
	stopObs := find(http.MethodPost, "/v1.47/containers/c1/stop")
	if got := stopObs.query["t"]; len(got) != 1 || got[0] != "5" {
		t.Fatalf("t = %v, want 5", got)
	}
	removeTrue := -1
	removeFalse := -1
	for i, o := range observed {
		if o.method == http.MethodDelete && o.path == "/v1.47/containers/c1" {
			if first(o.query, "force") == "true" && removeTrue == -1 {
				removeTrue = i
			}
			if first(o.query, "force") == "false" && removeFalse == -1 {
				removeFalse = i
			}
		}
	}
	if removeTrue == -1 || removeFalse == -1 {
		t.Fatalf("missing force=true/false query in Delete: %v", observed)
	}
}

func TestContainerLifecycleNotFoundAndErrors(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.47/containers/broken/start" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`not json`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container"}`))
	})

	ctx := context.Background()
	checks := []struct {
		name string
		err  error
	}{
		{"start", client.StartContainer(ctx, "missing")},
		{"stop", client.StopContainer(ctx, "missing", 1)},
		{"pause", client.PauseContainer(ctx, "missing")},
		{"unpause", client.UnpauseContainer(ctx, "missing")},
		{"remove", client.RemoveContainer(ctx, "missing", true)},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			if check.err == nil {
				t.Fatal("err = nil")
			}
			if !errors.Is(check.err, ErrNotFound) {
				t.Fatalf("errors.Is(%v, ErrNotFound) = false", check.err)
			}
			var apiErr *APIError
			if !errors.As(check.err, &apiErr) {
				t.Fatalf("errors.As *APIError failed for %v", check.err)
			}
			if apiErr.StatusCode != http.StatusNotFound || apiErr.Message != "No such container" {
				t.Fatalf("apiErr = %+v", apiErr)
			}
		})
	}

	err := client.StartContainer(ctx, "broken")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("err = %v", err)
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatal("500 must not be ErrNotFound")
	}
	if apiErr.Message != "not json" {
		t.Fatalf("fallback message = %q, want not json", apiErr.Message)
	}
}

func TestPathEscapingIDsAndNetwork(t *testing.T) {
	var paths []string
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		switch {
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/v1.47/networks/my%20net":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	ctx := context.Background()
	if err := client.EnsureNetwork(ctx, "my net"); err != nil {
		t.Fatalf("EnsureNetwork: %v", err)
	}
	if err := client.StartContainer(ctx, "a/b"); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	if len(paths) != 2 || paths[0] != "/v1.47/networks/my%20net" || paths[1] != "/v1.47/containers/a%2Fb/start" {
		t.Fatalf("paths = %v", paths)
	}
}

func TestInspectContainer(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1.47/containers/cid1/json" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{
			"Id":"cid1",
			"Name":"/stasis-demo",
			"Config":{"Image":"redroid/redroid:14.0.0-latest","Labels":{"stasis.instance":"demo"}},
			"State":{"Status":"running"},
			"NetworkSettings":{"Networks":{"stasis-internal":{"IPAddress":"172.18.0.5"},"bridge":{"IPAddress":"172.17.0.2"}}}
		}`)
	})

	c, err := client.InspectContainer(context.Background(), "cid1")
	if err != nil {
		t.Fatalf("InspectContainer: %v", err)
	}
	if c.ID != "cid1" {
		t.Fatalf("ID = %q", c.ID)
	}
	if c.Name != "stasis-demo" {
		t.Fatalf("Name = %q, want stasis-demo", c.Name)
	}
	if c.Image != "redroid/redroid:14.0.0-latest" {
		t.Fatalf("Image = %q", c.Image)
	}
	if c.State != "running" {
		t.Fatalf("State = %q", c.State)
	}
	if c.Labels["stasis.instance"] != "demo" {
		t.Fatalf("Labels = %v", c.Labels)
	}
	if c.Networks["stasis-internal"] != "172.18.0.5" || c.Networks["bridge"] != "172.17.0.2" {
		t.Fatalf("Networks = %v", c.Networks)
	}
}

func TestInspectContainerNotFound(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container: nope"}`))
	})
	_, err := client.InspectContainer(context.Background(), "nope")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Message != "No such container: nope" {
		t.Fatalf("err = %v, want APIError with message", err)
	}
}

func TestListContainers(t *testing.T) {
	var query map[string][]string
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1.47/containers/json" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		query = r.URL.Query()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `[
			{
				"Id":"c1",
				"Names":["/stasis-demo"],
				"Image":"redroid/redroid:14.0.0-latest",
				"State":"running",
				"Status":"Up 2 hours",
				"Labels":{"stasis.instance":"demo"},
				"NetworkSettings":{"Networks":{"stasis-internal":{"IPAddress":"172.18.0.9"}}}
			},
			{
				"Id":"c2",
				"Names":["/stasis-other"],
				"Image":"redroid/redroid:14.0.0-latest",
				"State":"exited",
				"Status":"Exited (0) 1 minute ago",
				"Labels":{},
				"NetworkSettings":{"Networks":null}
			}
		]`)
	})

	list, err := client.ListContainers(context.Background(), map[string]string{
		"z-key": "z-val",
		"a-key": "a-val",
	})
	if err != nil {
		t.Fatalf("ListContainers: %v", err)
	}
	if got := query["all"]; len(got) != 1 || got[0] != "1" {
		t.Fatalf("all = %v", got)
	}
	var filters map[string][]string
	if err := json.Unmarshal([]byte(first(query, "filters")), &filters); err != nil {
		t.Fatalf("invalid filters %q: %v", first(query, "filters"), err)
	}
	wantLabels := []string{"a-key=a-val", "z-key=z-val"}
	if len(filters["label"]) != 2 || filters["label"][0] != wantLabels[0] || filters["label"][1] != wantLabels[1] {
		t.Fatalf("label filters = %v, want %v", filters["label"], wantLabels)
	}

	if len(list) != 2 {
		t.Fatalf("len(list) = %d, want 2", len(list))
	}
	if list[0].ID != "c1" || list[0].Name != "stasis-demo" || list[0].Image != "redroid/redroid:14.0.0-latest" ||
		list[0].State != "running" || list[0].Status != "Up 2 hours" || list[0].Labels["stasis.instance"] != "demo" ||
		list[0].Networks["stasis-internal"] != "172.18.0.9" {
		t.Fatalf("list[0] = %+v", list[0])
	}
	if list[1].ID != "c2" || list[1].Name != "stasis-other" || list[1].State != "exited" {
		t.Fatalf("list[1] = %+v", list[1])
	}
	if list[1].Networks == nil {
		t.Fatal("Networks of list[1] is nil, must be empty map")
	}
}

func TestListContainersEmptyReturnsNonNil(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("all") != "1" {
			t.Errorf("all = %q", r.URL.Query().Get("all"))
		}
		var filters map[string][]string
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil {
			t.Errorf("invalid filters: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	})
	list, err := client.ListContainers(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListContainers: %v", err)
	}
	if list == nil {
		t.Fatal("nil list, expected non-nil empty slice")
	}
	if len(list) != 0 {
		t.Fatalf("len = %d, want 0", len(list))
	}
}

func TestListContainersHTTPError(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"invalid filter"}`))
	})
	_, err := client.ListContainers(context.Background(), map[string]string{"k": "v"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Message != "invalid filter" {
		t.Fatalf("err = %v", err)
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatal("400 must not map to ErrNotFound")
	}
}

func TestAPIErrorFormattingAndUnwrap(t *testing.T) {
	err404 := &APIError{StatusCode: http.StatusNotFound, Message: "missing"}
	if !errors.Is(err404, ErrNotFound) {
		t.Fatal("404 must wrap ErrNotFound")
	}
	if got := err404.Error(); got == "" || !contains(got, "404") || !contains(got, "missing") {
		t.Fatalf("Error() = %q", got)
	}
	err500 := &APIError{StatusCode: http.StatusInternalServerError}
	if errors.Is(err500, ErrNotFound) {
		t.Fatal("500 must not wrap ErrNotFound")
	}
	if got := err500.Error(); got == "" || !contains(got, "500") {
		t.Fatalf("Error() = %q", got)
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (func() bool {
		for i := 0; i+len(substr) <= len(s); i++ {
			if s[i:i+len(substr)] == substr {
				return true
			}
		}
		return false
	})()
}

func first(q map[string][]string, key string) string {
	if values := q[key]; len(values) > 0 {
		return values[0]
	}
	return ""
}
