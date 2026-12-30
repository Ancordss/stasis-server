package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestDefaultValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatalf("Default().Validate() = %v, want nil", err)
	}
}

func TestLoadExampleConfig(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "deploy", "config.example.yaml"))
	if err != nil {
		t.Fatalf("Load(config.example.yaml) error = %v", err)
	}

	if cfg.DataDir != "/var/lib/stasis" {
		t.Errorf("DataDir = %q, want /var/lib/stasis", cfg.DataDir)
	}
	if cfg.HTTP.Bind != "0.0.0.0:8443" {
		t.Errorf("HTTP.Bind = %q, want 0.0.0.0:8443", cfg.HTTP.Bind)
	}
	if cfg.UDP.Bind != "0.0.0.0:40000" || cfg.UDP.MaxDatagramBytes != 1200 {
		t.Errorf("UDP = %+v, want bind 0.0.0.0:40000 and max_datagram_bytes 1200", cfg.UDP)
	}
	wantInstance := InstanceConfig{
		Image:                "redroid/redroid:14.0.0-latest",
		Memory:               "2g",
		CPUs:                 2,
		GPUMode:              "guest",
		Network:              "stasis-internal",
		DisplayFPS:           60,
		AutoProvisionDefault: true,
	}
	if cfg.Instance != wantInstance {
		t.Errorf("Instance = %+v, want %+v", cfg.Instance, wantInstance)
	}
	wantSession := SessionConfig{
		Grace:             Duration{Duration: 60 * time.Second},
		InactivityTimeout: Duration{Duration: 5 * time.Second},
		MaxConcurrent:     1,
		IdlePauseAfter:    Duration{Duration: 5 * time.Minute},
		IdleStopAfter:     Duration{Duration: 60 * time.Minute},
	}
	if cfg.Session != wantSession {
		t.Errorf("Session = %+v, want %+v", cfg.Session, wantSession)
	}
	if cfg.Session.Grace.Std() != 60*time.Second ||
		cfg.Session.InactivityTimeout.Std() != 5*time.Second ||
		cfg.Session.IdlePauseAfter.Std() != 5*time.Minute ||
		cfg.Session.IdleStopAfter.Std() != 60*time.Minute {
		t.Errorf("Session durations in Std() mismatch: %+v", cfg.Session)
	}
	wantUploads := UploadsConfig{
		MaxBytes:                4294967296,
		KeepBlobs:               true,
		MaxZipEntries:           20000,
		MaxZipUncompressedBytes: 8589934592,
	}
	if cfg.Uploads != wantUploads {
		t.Errorf("Uploads = %+v, want %+v", cfg.Uploads, wantUploads)
	}
	if cfg.Capture.ScrcpyServerVersion != "5.2" {
		t.Errorf("Capture.ScrcpyServerVersion = %q, want 5.2", cfg.Capture.ScrcpyServerVersion)
	}
	wantProfiles := map[string]Profile{
		"phone_free": {
			Width: 720, Height: 1600, DPI: 320, FPS: 30,
			VideoCodec: "h264", VideoBitrateKbps: 6000, AudioCodec: "aac",
		},
		"phone_pro": {
			Width: 1080, Height: 2400, DPI: 420, FPS: 60,
			VideoCodec: "hevc", VideoBitrateKbps: 15000, AudioCodec: "aac",
		},
	}
	if !reflect.DeepEqual(cfg.Capture.Profiles, wantProfiles) {
		t.Errorf("Capture.Profiles = %+v, want %+v", cfg.Capture.Profiles, wantProfiles)
	}
	if cfg.Logging.Level != "info" {
		t.Errorf("Logging.Level = %q, want info", cfg.Logging.Level)
	}
	if want := Default(); !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load(config.example.yaml) = %+v, want Default() = %+v", cfg, want)
	}
}

func TestLoadOmittedFieldsUseDefaults(t *testing.T) {
	t.Run("empty yaml", func(t *testing.T) {
		cfg, err := Load(writeConfig(t, ""))
		if err != nil {
			t.Fatalf("Load(empty) error = %v", err)
		}
		if want := Default(); !reflect.DeepEqual(cfg, want) {
			t.Errorf("Load(empty) = %+v, want Default() = %+v", cfg, want)
		}
	})

	t.Run("minimal yaml keeps unspecified defaults", func(t *testing.T) {
		const yaml = "logging:\n  level: debug\nsession:\n  grace: 90s\n"
		cfg, err := Load(writeConfig(t, yaml))
		if err != nil {
			t.Fatalf("Load(minimal) error = %v", err)
		}
		if cfg.Logging.Level != "debug" {
			t.Errorf("Logging.Level = %q, want debug", cfg.Logging.Level)
		}
		if cfg.Session.Grace.Std() != 90*time.Second {
			t.Errorf("Session.Grace = %s, want 90s", cfg.Session.Grace.Std())
		}
		if cfg.DataDir != "/var/lib/stasis" {
			t.Errorf("DataDir = %q, want default /var/lib/stasis", cfg.DataDir)
		}
		if cfg.HTTP.Bind != "0.0.0.0:8443" {
			t.Errorf("HTTP.Bind = %q, want default 0.0.0.0:8443", cfg.HTTP.Bind)
		}
		if cfg.Session.InactivityTimeout.Std() != 5*time.Second || cfg.Session.MaxConcurrent != 1 {
			t.Errorf("Session omitted fields lost defaults: %+v", cfg.Session)
		}
		if len(cfg.Capture.Profiles) != 2 {
			t.Errorf("len(Capture.Profiles) = %d, want 2 default profiles", len(cfg.Capture.Profiles))
		}
	})
}

func TestLoadRejectsUnknownField(t *testing.T) {
	path := writeConfig(t, "data_dir: /tmp/stasis\nunknown_field: true\n")
	_, err := Load(path)
	if err == nil {
		t.Fatal("Load(unknown field) error = nil, want error")
	}
	if !strings.Contains(err.Error(), "unknown_field") {
		t.Errorf("error = %q, want mention of unknown_field", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error = %q, want mention of config path %q", err, path)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	validProfilePrefix := "capture:\n  profiles:\n    phone_free:\n      width: 720\n      height: 1600\n      dpi: 320\n      fps: 30\n"
	tests := []struct {
		name    string
		yaml    string
		wantSub string
	}{
		{
			name:    "invalid duration",
			yaml:    "session:\n  grace: cinco-minutos\n",
			wantSub: "invalid duration",
		},
		{
			name:    "non scalar duration",
			yaml:    "session:\n  grace:\n    seconds: 60\n",
			wantSub: "scalar",
		},
		{
			name:    "http port out of range",
			yaml:    "http:\n  bind: 0.0.0.0:99999\n",
			wantSub: "http.bind",
		},
		{
			name:    "udp non numeric port",
			yaml:    "udp:\n  bind: 0.0.0.0:abc\n",
			wantSub: "udp.bind",
		},
		{
			name:    "bind missing port",
			yaml:    "http:\n  bind: 0.0.0.0\n",
			wantSub: "http.bind",
		},
		{
			name:    "idle stop before pause",
			yaml:    "session:\n  idle_pause_after: 10m\n  idle_stop_after: 5m\n",
			wantSub: "idle_stop_after",
		},
		{
			name:    "invalid video codec in profile",
			yaml:    validProfilePrefix + "      video_codec: vp9\n      video_bitrate_kbps: 3000\n      audio_codec: aac\n",
			wantSub: "phone_free.video_codec",
		},
		{
			name:    "invalid audio codec in profile",
			yaml:    validProfilePrefix + "      video_codec: h264\n      video_bitrate_kbps: 3000\n      audio_codec: opus\n",
			wantSub: "phone_free.audio_codec",
		},
		{
			name:    "uppercase logging level",
			yaml:    "logging:\n  level: INFO\n",
			wantSub: "logging.level",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, tt.yaml)
			_, err := Load(path)
			if err == nil {
				t.Fatalf("Load() error = nil, want error containing %q", tt.wantSub)
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error = %q, want substring %q", err, tt.wantSub)
			}
			if !strings.Contains(err.Error(), path) {
				t.Errorf("error = %q, want mention of config path %q", err, path)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.yaml")
	_, err := Load(path)
	if err == nil {
		t.Fatal("Load(missing) error = nil, want error")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error = %q, want mention of config path %q", err, path)
	}
}

func TestLoadIdleTimersDisabledOrEqual(t *testing.T) {
	t.Run("both zero disables timers", func(t *testing.T) {
		cfg, err := Load(writeConfig(t, "session:\n  idle_pause_after: 0s\n  idle_stop_after: 0s\n"))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.Session.IdlePauseAfter.Std() != 0 || cfg.Session.IdleStopAfter.Std() != 0 {
			t.Errorf("idle timers = (%s, %s), want (0, 0)",
				cfg.Session.IdlePauseAfter.Std(), cfg.Session.IdleStopAfter.Std())
		}
	})

	t.Run("stop equal to pause accepted", func(t *testing.T) {
		cfg, err := Load(writeConfig(t, "session:\n  idle_pause_after: 10m\n  idle_stop_after: 10m\n"))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.Session.IdleStopAfter.Std() != cfg.Session.IdlePauseAfter.Std() {
			t.Errorf("idle timers = (%s, %s), want equal",
				cfg.Session.IdlePauseAfter.Std(), cfg.Session.IdleStopAfter.Std())
		}
	})

	t.Run("pause disabled while stop set accepted", func(t *testing.T) {
		cfg, err := Load(writeConfig(t, "session:\n  idle_pause_after: 0s\n  idle_stop_after: 5m\n"))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.Session.IdlePauseAfter.Std() != 0 || cfg.Session.IdleStopAfter.Std() != 5*time.Minute {
			t.Errorf("idle timers = (%s, %s), want (0, 5m)",
				cfg.Session.IdlePauseAfter.Std(), cfg.Session.IdleStopAfter.Std())
		}
	})
}

func TestValidateRejectsInvalidFields(t *testing.T) {
	setProfile := func(c *Config, mutate func(*Profile)) {
		p := c.Capture.Profiles["phone_free"]
		mutate(&p)
		c.Capture.Profiles["phone_free"] = p
	}
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantSub string
	}{
		{"empty data_dir", func(c *Config) { c.DataDir = "" }, "data_dir"},
		{"udp datagram too small", func(c *Config) { c.UDP.MaxDatagramBytes = 575 }, "max_datagram_bytes"},
		{"udp datagram too large", func(c *Config) { c.UDP.MaxDatagramBytes = 65508 }, "max_datagram_bytes"},
		{"empty instance image", func(c *Config) { c.Instance.Image = "" }, "instance.image"},
		{"empty instance memory", func(c *Config) { c.Instance.Memory = "" }, "instance.memory"},
		{"zero cpus", func(c *Config) { c.Instance.CPUs = 0 }, "instance.cpus"},
		{"invalid gpu mode", func(c *Config) { c.Instance.GPUMode = "software" }, "gpu_mode"},
		{"empty instance network", func(c *Config) { c.Instance.Network = "" }, "instance.network"},
		{"zero grace", func(c *Config) { c.Session.Grace = Duration{} }, "session.grace"},
		{"zero inactivity timeout", func(c *Config) { c.Session.InactivityTimeout = Duration{} }, "inactivity_timeout"},
		{"zero max concurrent", func(c *Config) { c.Session.MaxConcurrent = 0 }, "max_concurrent"},
		{"negative idle pause", func(c *Config) { c.Session.IdlePauseAfter = Duration{Duration: -time.Second} }, "idle_pause_after"},
		{"negative idle stop", func(c *Config) { c.Session.IdleStopAfter = Duration{Duration: -time.Second} }, "idle_stop_after"},
		{"zero uploads max bytes", func(c *Config) { c.Uploads.MaxBytes = 0 }, "max_bytes"},
		{"zero max zip entries", func(c *Config) { c.Uploads.MaxZipEntries = 0 }, "max_zip_entries"},
		{"zero max zip uncompressed bytes", func(c *Config) { c.Uploads.MaxZipUncompressedBytes = 0 }, "max_zip_uncompressed_bytes"},
		{"empty scrcpy version", func(c *Config) { c.Capture.ScrcpyServerVersion = "" }, "scrcpy_server_version"},
		{"empty profiles", func(c *Config) { c.Capture.Profiles = nil }, "capture.profiles"},
		{"profile zero width", func(c *Config) { setProfile(c, func(p *Profile) { p.Width = 0 }) }, "width"},
		{"profile zero height", func(c *Config) { setProfile(c, func(p *Profile) { p.Height = 0 }) }, "height"},
		{"profile zero dpi", func(c *Config) { setProfile(c, func(p *Profile) { p.DPI = 0 }) }, "dpi"},
		{"profile zero fps", func(c *Config) { setProfile(c, func(p *Profile) { p.FPS = 0 }) }, "fps"},
		{"profile zero bitrate", func(c *Config) { setProfile(c, func(p *Profile) { p.VideoBitrateKbps = 0 }) }, "video_bitrate_kbps"},
		{"invalid logging level", func(c *Config) { c.Logging.Level = "verbose" }, "logging.level"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			tt.mutate(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate() error = nil, want error containing %q", tt.wantSub)
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("Validate() error = %q, want substring %q", err, tt.wantSub)
			}
		})
	}
}
