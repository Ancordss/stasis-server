// Package docker implements a minimal HTTP client for the Docker Engine
// accessible over a Unix socket.
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const defaultSocketPath = "/var/run/docker.sock"

// ErrNotFound indicates that Docker responded 404 for a requested resource.
var ErrNotFound = errors.New("docker: not found")

// APIError represents a non-successful HTTP response from the Docker daemon.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("docker: API error %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("docker: API error %d", e.StatusCode)
}

// Unwrap makes errors.Is(err, ErrNotFound) work for 404 responses.
func (e *APIError) Unwrap() error {
	if e.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	return nil
}

// Client is a Docker Engine client over a Unix socket.
type Client struct {
	socketPath string
	httpClient *http.Client

	mu      sync.Mutex
	version string
}

// New creates a client connected to the given Unix socket. If socketPath is
// empty, /var/run/docker.sock is used.
func New(socketPath string) *Client {
	if socketPath == "" {
		socketPath = defaultSocketPath
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		socketPath: socketPath,
		httpClient: &http.Client{Transport: transport},
	}
}

// ContainerSpec describes the container to create.
type ContainerSpec struct {
	Name        string
	Image       string
	Cmd         []string
	Labels      map[string]string
	Binds       []string
	Privileged  bool
	MemoryBytes int64
	NanoCPUs    int64
	NetworkName string
}

// Container is the reduced container representation returned by Docker.
type Container struct {
	ID       string
	Name     string
	Image    string
	State    string // Docker State.Status: running, paused, exited, created, restarting, dead
	Status   string
	Labels   map[string]string
	Networks map[string]string // network name -> IPAddress
}

// do sends an HTTP request to the Unix socket without prepending an API version.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, payload any) (*http.Response, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("docker: encode request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}

	target := "http://docker" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("docker: build request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker: %s %s: %w", method, path, err)
	}
	return resp, nil
}

// request sends a request with the negotiated /v<version> prefix.
func (c *Client) request(ctx context.Context, method, path string, query url.Values, payload any) (*http.Response, error) {
	version, err := c.apiVersion(ctx)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, method, "/v"+version+path, query, payload)
}

// ping runs GET /_ping without version and returns API-Version.
func (c *Client) ping(ctx context.Context) (string, error) {
	resp, err := c.do(ctx, http.MethodGet, "/_ping", nil, nil)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", apiErrorFromResponse(resp)
	}
	resp.Body.Close()

	version := resp.Header.Get("API-Version")
	if version == "" {
		return "", errors.New("docker: ping without API-Version header")
	}
	return version, nil
}

// Ping queries the daemon and returns the negotiated API version.
func (c *Client) Ping(ctx context.Context) (apiVersion string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	version, err := c.ping(ctx)
	if err != nil {
		return "", err
	}
	c.version = version
	return version, nil
}

func (c *Client) apiVersion(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.version != "" {
		return c.version, nil
	}
	version, err := c.ping(ctx)
	if err != nil {
		return "", err
	}
	c.version = version
	return version, nil
}

func apiErrorFromResponse(resp *http.Response) *APIError {
	defer resp.Body.Close()

	apiErr := &APIError{StatusCode: resp.StatusCode}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed struct {
		Message string `json:"message"`
	}
	if len(body) > 0 && json.Unmarshal(body, &parsed) == nil && parsed.Message != "" {
		apiErr.Message = parsed.Message
	} else {
		apiErr.Message = strings.TrimSpace(string(body))
	}
	return apiErr
}

func is2xx(status int) bool {
	return status >= 200 && status < 300
}

// EnsureNetwork guarantees that the given bridge network exists.
func (c *Client) EnsureNetwork(ctx context.Context, name string) error {
	resp, err := c.request(ctx, http.MethodGet, "/networks/"+url.PathEscape(name), nil, nil)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		resp.Body.Close()
		return nil
	case http.StatusNotFound:
		resp.Body.Close()
	default:
		return apiErrorFromResponse(resp)
	}

	payload := struct {
		Name           string `json:"Name"`
		Driver         string `json:"Driver"`
		CheckDuplicate bool   `json:"CheckDuplicate"`
	}{
		Name:           name,
		Driver:         "bridge",
		CheckDuplicate: true,
	}
	resp, err = c.request(ctx, http.MethodPost, "/networks/create", nil, payload)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK, http.StatusConflict:
		resp.Body.Close()
		return nil
	default:
		return apiErrorFromResponse(resp)
	}
}

type imageRef struct {
	full      string
	repo      string
	tag       string
	hasDigest bool
}

func parseImageRef(ref string) imageRef {
	parsed := imageRef{full: ref}
	if i := strings.Index(ref, "@"); i >= 0 {
		parsed.repo = ref[:i]
		parsed.hasDigest = true
		return parsed
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash {
		parsed.repo = ref[:lastColon]
		parsed.tag = ref[lastColon+1:]
		if parsed.tag == "" {
			parsed.tag = "latest"
		}
	} else {
		parsed.repo = ref
		parsed.tag = "latest"
	}
	return parsed
}

func imageInspectPath(ref string) string {
	u := url.URL{Path: "/images/" + ref + "/json"}
	return u.EscapedPath()
}

// EnsureImage guarantees that the image is present locally, pulling it if
// necessary. It accepts references with a tag, without a tag (latest) or with a digest.
func (c *Client) EnsureImage(ctx context.Context, image string) error {
	resp, err := c.request(ctx, http.MethodGet, imageInspectPath(image), nil, nil)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		resp.Body.Close()
		return nil
	case http.StatusNotFound:
		resp.Body.Close()
	default:
		return apiErrorFromResponse(resp)
	}

	ref := parseImageRef(image)
	query := url.Values{}
	if ref.hasDigest {
		query.Set("fromImage", ref.full)
	} else {
		query.Set("fromImage", ref.repo)
		query.Set("tag", ref.tag)
	}

	resp, err = c.request(ctx, http.MethodPost, "/images/create", query, nil)
	if err != nil {
		return err
	}
	if !is2xx(resp.StatusCode) {
		return apiErrorFromResponse(resp)
	}
	defer resp.Body.Close()

	decoder := json.NewDecoder(resp.Body)
	for {
		var event struct {
			Error       string `json:"error"`
			ErrorDetail *struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		err := decoder.Decode(&event)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("docker: decode pull progress for %s: %w", image, err)
		}
		if event.Error != "" {
			return fmt.Errorf("docker: pull %s: %s", image, event.Error)
		}
		if event.ErrorDetail != nil && event.ErrorDetail.Message != "" {
			return fmt.Errorf("docker: pull %s: %s", image, event.ErrorDetail.Message)
		}
	}
}

// CreateContainer creates a stopped container and returns its ID.
func (c *Client) CreateContainer(ctx context.Context, spec ContainerSpec) (id string, err error) {
	hostConfig := struct {
		Privileged bool     `json:"Privileged,omitempty"`
		Memory     int64    `json:"Memory,omitempty"`
		NanoCPUs   int64    `json:"NanoCpus,omitempty"`
		Binds      []string `json:"Binds,omitempty"`
	}{
		Privileged: spec.Privileged,
		Memory:     spec.MemoryBytes,
		NanoCPUs:   spec.NanoCPUs,
		Binds:      spec.Binds,
	}
	payload := struct {
		Image            string            `json:"Image"`
		Cmd              []string          `json:"Cmd,omitempty"`
		Labels           map[string]string `json:"Labels,omitempty"`
		HostConfig       any               `json:"HostConfig"`
		NetworkingConfig *networkingConfig `json:"NetworkingConfig,omitempty"`
	}{
		Image:      spec.Image,
		Cmd:        spec.Cmd,
		Labels:     spec.Labels,
		HostConfig: hostConfig,
	}
	if spec.NetworkName != "" {
		payload.NetworkingConfig = &networkingConfig{
			EndpointsConfig: map[string]struct{}{
				spec.NetworkName: {},
			},
		}
	}

	query := url.Values{}
	if spec.Name != "" {
		query.Set("name", spec.Name)
	}
	resp, err := c.request(ctx, http.MethodPost, "/containers/create", query, payload)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusCreated {
		return "", apiErrorFromResponse(resp)
	}
	defer resp.Body.Close()

	var created struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		return "", fmt.Errorf("docker: decode created container: %w", err)
	}
	if created.ID == "" {
		return "", errors.New("docker: created container without Id")
	}
	return created.ID, nil
}

type networkingConfig struct {
	EndpointsConfig map[string]struct{} `json:"EndpointsConfig"`
}

// StartContainer starts the given container.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	resp, err := c.request(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		resp.Body.Close()
		return nil
	}
	return apiErrorFromResponse(resp)
}

// StopContainer stops the given container waiting timeoutSeconds.
func (c *Client) StopContainer(ctx context.Context, id string, timeoutSeconds int) error {
	query := url.Values{"t": []string{strconv.Itoa(timeoutSeconds)}}
	resp, err := c.request(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/stop", query, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		resp.Body.Close()
		return nil
	}
	return apiErrorFromResponse(resp)
}

// PauseContainer pauses the given container.
func (c *Client) PauseContainer(ctx context.Context, id string) error {
	resp, err := c.request(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/pause", nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNoContent {
		resp.Body.Close()
		return nil
	}
	return apiErrorFromResponse(resp)
}

// UnpauseContainer resumes the given container.
func (c *Client) UnpauseContainer(ctx context.Context, id string) error {
	resp, err := c.request(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/unpause", nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNoContent {
		resp.Body.Close()
		return nil
	}
	return apiErrorFromResponse(resp)
}

// RemoveContainer removes the given container.
func (c *Client) RemoveContainer(ctx context.Context, id string, force bool) error {
	query := url.Values{"force": []string{strconv.FormatBool(force)}}
	resp, err := c.request(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), query, nil)
	if err != nil {
		return err
	}
	if is2xx(resp.StatusCode) || resp.StatusCode == http.StatusNotModified {
		resp.Body.Close()
		return nil
	}
	return apiErrorFromResponse(resp)
}

// InspectContainer returns the summarized state of the given container.
func (c *Client) InspectContainer(ctx context.Context, id string) (Container, error) {
	resp, err := c.request(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil)
	if err != nil {
		return Container{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Container{}, apiErrorFromResponse(resp)
	}
	defer resp.Body.Close()

	var raw struct {
		ID     string `json:"Id"`
		Name   string `json:"Name"`
		Config struct {
			Image  string            `json:"Image"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		State struct {
			Status string `json:"Status"`
		} `json:"State"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return Container{}, fmt.Errorf("docker: decode inspect: %w", err)
	}

	networks := make(map[string]string, len(raw.NetworkSettings.Networks))
	for name, network := range raw.NetworkSettings.Networks {
		networks[name] = network.IPAddress
	}
	return Container{
		ID:       raw.ID,
		Name:     strings.TrimPrefix(raw.Name, "/"),
		Image:    raw.Config.Image,
		State:    raw.State.Status,
		Labels:   raw.Config.Labels,
		Networks: networks,
	}, nil
}

// ListContainers lists all containers (including stopped ones)
// filtering by k=v labels.
func (c *Client) ListContainers(ctx context.Context, labelFilters map[string]string) ([]Container, error) {
	keys := make([]string, 0, len(labelFilters))
	for key := range labelFilters {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	labels := make([]string, 0, len(keys))
	for _, key := range keys {
		labels = append(labels, key+"="+labelFilters[key])
	}
	filterBytes, err := json.Marshal(map[string][]string{"label": labels})
	if err != nil {
		return nil, fmt.Errorf("docker: encode filters: %w", err)
	}
	query := url.Values{
		"all":     []string{"1"},
		"filters": []string{string(filterBytes)},
	}

	resp, err := c.request(ctx, http.MethodGet, "/containers/json", query, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiErrorFromResponse(resp)
	}
	defer resp.Body.Close()

	var raw []struct {
		ID              string            `json:"Id"`
		Names           []string          `json:"Names"`
		Image           string            `json:"Image"`
		State           string            `json:"State"`
		Status          string            `json:"Status"`
		Labels          map[string]string `json:"Labels"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("docker: decode container list: %w", err)
	}

	containers := make([]Container, 0, len(raw))
	for _, item := range raw {
		name := ""
		if len(item.Names) > 0 {
			name = strings.TrimPrefix(item.Names[0], "/")
		}
		networks := make(map[string]string, len(item.NetworkSettings.Networks))
		for networkName, network := range item.NetworkSettings.Networks {
			networks[networkName] = network.IPAddress
		}
		containers = append(containers, Container{
			ID:       item.ID,
			Name:     name,
			Image:    item.Image,
			State:    item.State,
			Status:   item.Status,
			Labels:   item.Labels,
			Networks: networks,
		})
	}
	return containers, nil
}
