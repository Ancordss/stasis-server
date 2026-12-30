// Command stasisd is the Stasis Server: single service per Host that manages
// Redroid Instances and streams Android Apps over HTTPS/WSS + custom UDP.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"stasis.local/server/internal/adb"
	"stasis.local/server/internal/app"
	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/config"
	"stasis.local/server/internal/docker"
	"stasis.local/server/internal/httpapi"
	"stasis.local/server/internal/identity"
	"stasis.local/server/internal/instance"
	"stasis.local/server/internal/logring"
	"stasis.local/server/internal/session"
	"stasis.local/server/internal/store"
	"stasis.local/server/internal/udpserver"
	"stasis.local/server/internal/version"
)

const defaultConfigPath = "/etc/stasis/config.yaml"

func main() {
	if err := run(); err != nil {
		slog.Error("stasisd failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	fs := flag.NewFlagSet("stasisd", flag.ContinueOnError)
	configPath := fs.String("config", envOr("STASIS_CONFIG", defaultConfigPath), "path to config.yaml")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return err
	}
	if *showVersion {
		fmt.Println(version.Version)
		return nil
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	logBuffer := logring.New(4096)
	logger := newLogger(cfg.Logging.Level, logBuffer)
	slog.SetDefault(logger)

	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}

	token, created, err := identity.LoadOrCreateToken(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("server token: %w", err)
	}
	if created {
		// Shown once: the user copies it into the iOS client pairing flow.
		logger.Info("generated server token", "token", token, "path", filepath.Join(cfg.DataDir, identity.TokenFileName))
	}

	tlsMaterial, err := identity.LoadOrCreateTLS(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("TLS material: %w", err)
	}
	cert, err := tls.X509KeyPair(tlsMaterial.CertPEM, tlsMaterial.KeyPEM)
	if err != nil {
		return fmt.Errorf("load TLS keypair: %w", err)
	}

	st, err := store.Open(filepath.Join(cfg.DataDir, "stasis.db"))
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Error("close store", "error", err)
		}
	}()

	ctx := context.Background()
	dockerClient := docker.New(envOr("STASIS_DOCKER_SOCKET", "/var/run/docker.sock"))
	adbClient := adb.New("adb")
	manager, err := instance.New(instance.Config{
		Image:       cfg.Instance.Image,
		Memory:      cfg.Instance.Memory,
		CPUs:        cfg.Instance.CPUs,
		GPUMode:     cfg.Instance.GPUMode,
		Network:     cfg.Instance.Network,
		DisplayFPS:  cfg.Instance.DisplayFPS,
		DataDir:     cfg.DataDir,
		BootTimeout: 2 * time.Minute,
	}, st, dockerClient, adbClient)
	if err != nil {
		return fmt.Errorf("instance manager: %w", err)
	}

	var defaultInstanceID string
	if cfg.Instance.AutoProvisionDefault {
		inst, err := manager.EnsureDefault(ctx)
		if err != nil {
			return fmt.Errorf("default instance: %w", err)
		}
		defaultInstanceID = inst.ID
	} else {
		defaultInstanceID, err = st.DefaultInstanceID(ctx)
		if err != nil {
			return fmt.Errorf("default instance: %w", err)
		}
	}
	if err := manager.Reconcile(ctx); err != nil {
		return fmt.Errorf("reconcile instances: %w", err)
	}

	// In-progress uploads from a previous run are not resumed; we clean tmp.
	if err := os.RemoveAll(filepath.Join(cfg.DataDir, "tmp")); err != nil {
		return fmt.Errorf("clean temp dir: %w", err)
	}
	appSvc, err := app.New(app.Config{
		DataDir:                 cfg.DataDir,
		MaxZipEntries:           cfg.Uploads.MaxZipEntries,
		MaxZipUncompressedBytes: cfg.Uploads.MaxZipUncompressedBytes,
		KeepBlobs:               cfg.Uploads.KeepBlobs,
	}, st, manager, adbClient, app.NewAAPT2Extractor(envOr("STASIS_AAPT2", "aapt2")))
	if err != nil {
		return fmt.Errorf("app service: %w", err)
	}
	appCtx, cancelApp := context.WithCancel(context.Background())
	appDone := make(chan struct{})
	go func() {
		defer close(appDone)
		appSvc.Run(appCtx)
	}()
	defer func() {
		cancelApp()
		<-appDone
	}()

	var sessionMgr *session.Manager
	udpSrv, err := udpserver.New(udpserver.Config{
		Bind:             cfg.UDP.Bind,
		MaxDatagramBytes: cfg.UDP.MaxDatagramBytes,
	}, sessionOps{get: func() *session.Manager { return sessionMgr }})
	if err != nil {
		return fmt.Errorf("udp server: %w", err)
	}
	sessionMgr, err = session.New(session.Config{
		MaxConcurrent:     cfg.Session.MaxConcurrent,
		Grace:             cfg.Session.Grace.Std(),
		InactivityTimeout: cfg.Session.InactivityTimeout.Std(),
		IdlePauseAfter:    cfg.Session.IdlePauseAfter.Std(),
		IdleStopAfter:     cfg.Session.IdleStopAfter.Std(),
		Profiles:          cfg.Capture.Profiles,
	}, st, manager, captureFactory{
		adb:     adbClient,
		jarPath: envOr("STASIS_SCRCPY_SERVER", "/usr/local/share/stasis/scrcpy-server"),
	}, udpSrv)
	if err != nil {
		return fmt.Errorf("session manager: %w", err)
	}
	if err := sessionMgr.Start(ctx); err != nil {
		return fmt.Errorf("start session manager: %w", err)
	}
	defer sessionMgr.Close()
	if err := udpSrv.Start(ctx); err != nil {
		return fmt.Errorf("start udp server: %w", err)
	}
	defer func() {
		if err := udpSrv.Close(); err != nil {
			slog.Error("close udp server", "error", err)
		}
	}()

	udpPort, err := portFromBind(cfg.UDP.Bind)
	if err != nil {
		return fmt.Errorf("udp bind: %w", err)
	}

	handler := httpapi.New(httpapi.Deps{
		Version:           version.Version,
		TLSFingerprint:    tlsMaterial.Fingerprint,
		UDPPort:           udpPort,
		UDPHost:           cfg.UDP.AdvertisedHost,
		DefaultInstanceID: defaultInstanceID,
		Limits: httpapi.Limits{
			MaxConcurrentSessions:    cfg.Session.MaxConcurrent,
			SessionGraceSeconds:      seconds(cfg.Session.Grace),
			InactivityTimeoutSeconds: seconds(cfg.Session.InactivityTimeout),
			IdlePauseAfterSeconds:    seconds(cfg.Session.IdlePauseAfter),
			IdleStopAfterSeconds:     seconds(cfg.Session.IdleStopAfter),
			MaxUploadBytes:           cfg.Uploads.MaxBytes,
		},
		Token:     token,
		Instances: manager,
		Apps:      appSvc,
		Sessions:  sessionMgr,
		Logs:      logBuffer,
	})

	ln, err := net.Listen("tcp", cfg.HTTP.Bind)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.HTTP.Bind, err)
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		},
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("stasisd listening",
			"version", version.Version,
			"http", ln.Addr().String(),
			"udp_port", udpPort,
			"tls_fingerprint", tlsMaterial.Fingerprint,
			"default_instance_id", defaultInstanceID,
		)
		if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	case sig := <-sigCh:
		logger.Info("shutting down", "signal", sig.String())
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
			return fmt.Errorf("shutdown: %w", err)
		}
		return <-errCh
	}
}

// sessionOps adapts the session manager to udpserver.Sessions. It resolves the
// manager lazily because the manager and the UDP media sink reference each other.
type sessionOps struct {
	get func() *session.Manager
}

func (o sessionOps) GetSession(ctx context.Context, id string) (store.Session, error) {
	return o.get().GetSession(ctx, id)
}

func (o sessionOps) NoteActivity(ctx context.Context, id string) error {
	return o.get().NoteActivity(ctx, id)
}

func (o sessionOps) SendTouch(ctx context.Context, sessionID string, action capture.TouchAction, pointerID uint64, xNorm, yNorm, pressure float64) error {
	return o.get().SendTouch(ctx, sessionID, action, pointerID, xNorm, yNorm, pressure)
}

func (o sessionOps) SendKey(ctx context.Context, sessionID string, keycode int32, down bool, repeat uint16) error {
	return o.get().SendKey(ctx, sessionID, keycode, down, repeat)
}

func (o sessionOps) SendText(ctx context.Context, sessionID, text string) error {
	return o.get().SendText(ctx, sessionID, text)
}

func (o sessionOps) SendScroll(ctx context.Context, sessionID string, xNorm, yNorm, dxNorm, dyNorm float64) error {
	return o.get().SendScroll(ctx, sessionID, xNorm, yNorm, dxNorm, dyNorm)
}

func (o sessionOps) Subscribe(sessionID string) (<-chan session.Event, func()) {
	return o.get().Subscribe(sessionID)
}

// captureFactory adapts internal/capture.Start to session.CaptureFactory.
type captureFactory struct {
	adb     *adb.Client
	jarPath string
}

func (f captureFactory) Start(ctx context.Context, spec capture.Spec, host string) (session.CaptureSession, error) {
	// Existing installs and reinstalls launched from a session also need the
	// "install unknown apps" AppOp. Idempotent and best-effort.
	if _, err := f.adb.Shell(ctx, host, "appops", "set", spec.Package, "REQUEST_INSTALL_PACKAGES", "allow"); err != nil {
		slog.Warn("grant REQUEST_INSTALL_PACKAGES failed", "package", spec.Package, "error", err)
	}
	inner, err := capture.Start(ctx, spec, host, captureADB{client: f.adb}, f.jarPath)
	if err != nil {
		slog.Warn("capture start failed", "package", spec.Package, "error", err)
		return nil, err
	}
	slog.Info("capture started",
		"package", spec.Package,
		"width", spec.Width,
		"height", spec.Height,
		"fps", spec.FPS,
		"bitrate_kbps", spec.VideoBitrateKbps,
		"codec", spec.VideoCodec,
	)
	return &stoppingCaptureSession{
		CaptureSession: inner,
		adb:            f.adb,
		host:           host,
		packageName:    spec.Package,
	}, nil
}

// stoppingCaptureSession guarantees the launched app is force-stopped when
// the session closes. Without this, apps like Metronome keep playing in the
// background in the shared Android user and leak audio into the next session.
type stoppingCaptureSession struct {
	session.CaptureSession
	adb         *adb.Client
	host        string
	packageName string
}

func (s *stoppingCaptureSession) Close() error {
	err := s.CaptureSession.Close()
	if s.packageName != "" && s.adb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if _, shellErr := s.adb.Shell(ctx, s.host, "am", "force-stop", s.packageName); shellErr != nil {
			slog.Warn("force-stop app on capture close failed", "package", s.packageName, "error", shellErr)
		} else {
			slog.Info("force-stopped app on capture close", "package", s.packageName)
		}
		cancel()
	}
	return err
}

// captureADB adapts *adb.Client to capture.ADB (Process interface types differ
// between the adb and capture packages).
type captureADB struct {
	client *adb.Client
}

func (a captureADB) Push(ctx context.Context, host, localPath, remotePath string) error {
	return a.client.Push(ctx, host, localPath, remotePath)
}

func (a captureADB) Reverse(ctx context.Context, host, socketName string, port int) error {
	return a.client.Reverse(ctx, host, socketName, port)
}

func (a captureADB) RemoveReverse(ctx context.Context, host, socketName string) error {
	return a.client.RemoveReverse(ctx, host, socketName)
}

func (a captureADB) StartShell(ctx context.Context, host string, args ...string) (capture.Process, error) {
	p, err := a.client.StartShell(ctx, host, args...)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func newLogger(level string, buf *logring.Buffer) *slog.Logger {
	var l slog.Level
	switch strings.ToLower(level) {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	base := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: l})
	if buf != nil {
		return slog.New(logring.NewHandler(base, buf))
	}
	return slog.New(base)
}

func portFromBind(bind string) (int, error) {
	_, portStr, err := net.SplitHostPort(bind)
	if err != nil {
		return 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid port %q", portStr)
	}
	return port, nil
}

func seconds(d config.Duration) int64 {
	return int64(d.Std() / time.Second)
}
