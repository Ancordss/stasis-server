// Package config defines the stasisd configuration: defaults, YAML loading and validation.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration wraps time.Duration to be decoded from YAML as a string (e.g. "60s").
type Duration struct{ time.Duration }

// UnmarshalYAML accepts only scalars and parses them with time.ParseDuration.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value == nil || value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar string")
	}
	parsed, err := time.ParseDuration(value.Value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value.Value, err)
	}
	d.Duration = parsed
	return nil
}

// Std returns the underlying duration.
func (d Duration) Std() time.Duration { return d.Duration }

// Config is the full stasisd configuration.
type Config struct {
	DataDir  string         `yaml:"data_dir"`
	HTTP     HTTPConfig     `yaml:"http"`
	UDP      UDPConfig      `yaml:"udp"`
	Instance InstanceConfig `yaml:"instance"`
	Session  SessionConfig  `yaml:"session"`
	Uploads  UploadsConfig  `yaml:"uploads"`
	Capture  CaptureConfig  `yaml:"capture"`
	Logging  LoggingConfig  `yaml:"logging"`
}

type HTTPConfig struct {
	Bind string `yaml:"bind"`
}

type UDPConfig struct {
	Bind             string `yaml:"bind"`
	MaxDatagramBytes int    `yaml:"max_datagram_bytes"`
	// AdvertisedHost is returned as session `udp_host` when the HTTPS/WSS
	// endpoint is behind a proxy (for example Cloudflare) that does not relay
	// UDP. Empty keeps the client default of using the HTTPS profile host.
	AdvertisedHost string `yaml:"advertised_host"`
}

type InstanceConfig struct {
	Image                string `yaml:"image"`
	Memory               string `yaml:"memory"`
	CPUs                 int    `yaml:"cpus"`
	GPUMode              string `yaml:"gpu_mode"`
	Network              string `yaml:"network"`
	DisplayFPS           int    `yaml:"display_fps"`
	AutoProvisionDefault bool   `yaml:"auto_provision_default"`
}

type SessionConfig struct {
	Grace             Duration `yaml:"grace"`
	InactivityTimeout Duration `yaml:"inactivity_timeout"`
	MaxConcurrent     int      `yaml:"max_concurrent"`
	IdlePauseAfter    Duration `yaml:"idle_pause_after"`
	IdleStopAfter     Duration `yaml:"idle_stop_after"`
}

type UploadsConfig struct {
	MaxBytes                int64 `yaml:"max_bytes"`
	KeepBlobs               bool  `yaml:"keep_blobs"`
	MaxZipEntries           int   `yaml:"max_zip_entries"`
	MaxZipUncompressedBytes int64 `yaml:"max_zip_uncompressed_bytes"`
}

type CaptureConfig struct {
	ScrcpyServerVersion string             `yaml:"scrcpy_server_version"`
	Profiles            map[string]Profile `yaml:"profiles"`
}

type Profile struct {
	Width            int    `yaml:"width"`
	Height           int    `yaml:"height"`
	DPI              int    `yaml:"dpi"`
	FPS              int    `yaml:"fps"`
	VideoCodec       string `yaml:"video_codec"`
	VideoBitrateKbps int    `yaml:"video_bitrate_kbps"`
	AudioCodec       string `yaml:"audio_codec"`
}

type LoggingConfig struct {
	Level string `yaml:"level"`
}

// Default returns the default values that reflect deploy/config.example.yaml.
func Default() Config {
	return Config{
		DataDir: "/var/lib/stasis",
		HTTP:    HTTPConfig{Bind: "0.0.0.0:8443"},
		UDP:     UDPConfig{Bind: "0.0.0.0:40000", MaxDatagramBytes: 1200},
		Instance: InstanceConfig{
			Image:                "redroid/redroid:14.0.0-latest",
			Memory:               "2g",
			CPUs:                 2,
			GPUMode:              "guest",
			Network:              "stasis-internal",
			DisplayFPS:           60,
			AutoProvisionDefault: true,
		},
		Session: SessionConfig{
			Grace:             Duration{Duration: 60 * time.Second},
			InactivityTimeout: Duration{Duration: 5 * time.Second},
			MaxConcurrent:     1,
			IdlePauseAfter:    Duration{Duration: 5 * time.Minute},
			IdleStopAfter:     Duration{Duration: 60 * time.Minute},
		},
		Uploads: UploadsConfig{
			MaxBytes:                4294967296,
			KeepBlobs:               true,
			MaxZipEntries:           20000,
			MaxZipUncompressedBytes: 8589934592,
		},
		Capture: CaptureConfig{
			ScrcpyServerVersion: "5.2",
			Profiles: map[string]Profile{
				"phone_free": {
					Width:            720,
					Height:           1600,
					DPI:              320,
					FPS:              30,
					VideoCodec:       "h264",
					VideoBitrateKbps: 6000,
					AudioCodec:       "aac",
				},
				"phone_pro": {
					Width:            1080,
					Height:           2400,
					DPI:              420,
					FPS:              60,
					VideoCodec:       "hevc",
					VideoBitrateKbps: 15000,
					AudioCodec:       "aac",
				},
			},
		},
		Logging: LoggingConfig{Level: "info"},
	}
}

// Load reads path as YAML over the default values, rejects unknown fields and validates the result.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %q: %w", path, err)
	}

	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("decode config %q: %w", path, err)
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("validate config %q: %w", path, err)
	}
	return cfg, nil
}

// Validate checks the configuration and returns the first error found.
func (c Config) Validate() error {
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("data_dir must not be empty")
	}
	if err := validateBind("http.bind", c.HTTP.Bind); err != nil {
		return err
	}
	if err := validateBind("udp.bind", c.UDP.Bind); err != nil {
		return err
	}
	if c.UDP.MaxDatagramBytes < 576 || c.UDP.MaxDatagramBytes > 65507 {
		return fmt.Errorf("udp.max_datagram_bytes must be between 576 and 65507, got %d", c.UDP.MaxDatagramBytes)
	}

	if strings.TrimSpace(c.Instance.Image) == "" {
		return fmt.Errorf("instance.image must not be empty")
	}
	if strings.TrimSpace(c.Instance.Memory) == "" {
		return fmt.Errorf("instance.memory must not be empty")
	}
	if c.Instance.CPUs < 1 {
		return fmt.Errorf("instance.cpus must be >= 1, got %d", c.Instance.CPUs)
	}
	switch c.Instance.GPUMode {
	case "guest", "host":
	default:
		return fmt.Errorf("instance.gpu_mode must be \"guest\" or \"host\", got %q", c.Instance.GPUMode)
	}
	if strings.TrimSpace(c.Instance.Network) == "" {
		return fmt.Errorf("instance.network must not be empty")
	}
	if c.Instance.DisplayFPS != 0 && (c.Instance.DisplayFPS < 15 || c.Instance.DisplayFPS > 120) {
		return fmt.Errorf("instance.display_fps must be between 15 and 120, got %d", c.Instance.DisplayFPS)
	}

	if c.Session.Grace.Std() <= 0 {
		return fmt.Errorf("session.grace must be positive, got %s", c.Session.Grace.Std())
	}
	if c.Session.InactivityTimeout.Std() <= 0 {
		return fmt.Errorf("session.inactivity_timeout must be positive, got %s", c.Session.InactivityTimeout.Std())
	}
	if c.Session.MaxConcurrent < 1 {
		return fmt.Errorf("session.max_concurrent must be >= 1, got %d", c.Session.MaxConcurrent)
	}
	pauseAfter := c.Session.IdlePauseAfter.Std()
	stopAfter := c.Session.IdleStopAfter.Std()
	if pauseAfter < 0 {
		return fmt.Errorf("session.idle_pause_after must be >= 0, got %s", pauseAfter)
	}
	if stopAfter < 0 {
		return fmt.Errorf("session.idle_stop_after must be >= 0, got %s", stopAfter)
	}
	if pauseAfter > 0 && stopAfter > 0 && stopAfter < pauseAfter {
		return fmt.Errorf("session.idle_stop_after (%s) must be >= session.idle_pause_after (%s)", stopAfter, pauseAfter)
	}

	if c.Uploads.MaxBytes <= 0 {
		return fmt.Errorf("uploads.max_bytes must be positive, got %d", c.Uploads.MaxBytes)
	}
	if c.Uploads.MaxZipEntries <= 0 {
		return fmt.Errorf("uploads.max_zip_entries must be positive, got %d", c.Uploads.MaxZipEntries)
	}
	if c.Uploads.MaxZipUncompressedBytes <= 0 {
		return fmt.Errorf("uploads.max_zip_uncompressed_bytes must be positive, got %d", c.Uploads.MaxZipUncompressedBytes)
	}

	if strings.TrimSpace(c.Capture.ScrcpyServerVersion) == "" {
		return fmt.Errorf("capture.scrcpy_server_version must not be empty")
	}
	if len(c.Capture.Profiles) == 0 {
		return fmt.Errorf("capture.profiles must not be empty")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Capture.Profiles)) {
		if err := validateProfile("capture.profiles."+name, c.Capture.Profiles[name]); err != nil {
			return err
		}
	}

	switch c.Logging.Level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("logging.level must be one of debug, info, warn, error (lower-case), got %q", c.Logging.Level)
	}

	return nil
}

func validateBind(field, addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s must be a valid host:port: %w", field, err)
	}
	n, err := strconv.ParseUint(port, 10, 32)
	if err != nil || n == 0 || n > 65535 {
		return fmt.Errorf("%s port must be numeric in 1..65535, got %q", field, port)
	}
	return nil
}

func validateProfile(field string, p Profile) error {
	if p.Width <= 0 {
		return fmt.Errorf("%s.width must be positive, got %d", field, p.Width)
	}
	if p.Height <= 0 {
		return fmt.Errorf("%s.height must be positive, got %d", field, p.Height)
	}
	if p.DPI <= 0 {
		return fmt.Errorf("%s.dpi must be positive, got %d", field, p.DPI)
	}
	if p.FPS <= 0 {
		return fmt.Errorf("%s.fps must be positive, got %d", field, p.FPS)
	}
	switch p.VideoCodec {
	case "h264", "hevc":
	default:
		return fmt.Errorf("%s.video_codec must be \"h264\" or \"hevc\", got %q", field, p.VideoCodec)
	}
	if p.VideoBitrateKbps <= 0 {
		return fmt.Errorf("%s.video_bitrate_kbps must be positive, got %d", field, p.VideoBitrateKbps)
	}
	if p.AudioCodec != "aac" {
		return fmt.Errorf("%s.audio_codec must be \"aac\", got %q", field, p.AudioCodec)
	}
	return nil
}
