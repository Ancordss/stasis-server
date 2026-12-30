package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"stasis.local/server/internal/store"
)

const (
	jobsBufferSize        = 64
	maxIconBytes          = 2 * 1024 * 1024
	maxErrorMessageBytes  = 512
	terminalUpdateTimeout = 5 * time.Second
)

// ErrInvalidUpload indicates an invalid upload or invalid container file.
var ErrInvalidUpload = errors.New("app: invalid upload")

// ErrNoIcon indicates that an app has no icon available.
var ErrNoIcon = errors.New("app: no icon")

// Config configures the apps service.
type Config struct {
	DataDir                 string
	MaxZipEntries           int
	MaxZipUncompressedBytes int64
	KeepBlobs               bool
}

// UploadFile represents an uploaded file to be processed.
type UploadFile struct {
	Name string
	Path string
}

// Instances exposes the instance operations needed to install and delete apps.
type Instances interface {
	GetInstance(ctx context.Context, id string) (store.Instance, error)
	ResumeInstance(ctx context.Context, id string) (store.Instance, error)
	StopInstance(ctx context.Context, id string) (store.Instance, error)
	ContainerIP(ctx context.Context, id string) (string, error)
}

// Store exposes persistence operations for apps and installations.
type Store interface {
	ListApps(ctx context.Context, instanceID string) ([]store.App, error)
	GetApp(ctx context.Context, instanceID, packageName string) (store.App, error)
	UpsertApp(ctx context.Context, app store.App) (store.App, error)
	DeleteApp(ctx context.Context, instanceID, packageName string) error
	CreateAppInstall(ctx context.Context, instanceID string) (store.AppInstall, error)
	GetAppInstall(ctx context.Context, id string) (store.AppInstall, error)
	UpdateAppInstall(ctx context.Context, id, state, packageName, label, errorCode, errorMessage string) error
	FailIncompleteAppInstalls(ctx context.Context) error
}

// ADB exposes the ADB operations needed to install and delete apps.
type ADB interface {
	Install(ctx context.Context, host string, apkPaths []string) error
	Uninstall(ctx context.Context, host, packageName string) error
	Push(ctx context.Context, host, localPath, remotePath string) error
	Pull(ctx context.Context, host, remotePath, localPath string) error
	Shell(ctx context.Context, host string, args ...string) (string, error)
}

// Metadata represents the metadata extracted from an APK.
type Metadata struct {
	Package     string
	Label       string
	VersionName string
	VersionCode int64
	IconPNG     []byte
}

// Extractor extracts metadata from an APK.
type Extractor interface {
	Extract(ctx context.Context, apkPath string) (Metadata, error)
}

type job struct {
	installID   string
	instanceID  string
	packageName string
	label       string
	versionCode int64
	versionName string
	apkPaths    []string
	obbPaths    []string
	obbNames    []string
	iconPath    string
	sizeBytes   int64
	cleanupDir  string
}

// Service coordinates app preparation, installation and management.
type Service struct {
	cfg       Config
	dataDir   string
	store     Store
	instances Instances
	adb       ADB
	extractor Extractor
	jobs      chan job
	syncMu    sync.Mutex
}

// New validates the configuration and creates the service dependencies.
func New(cfg Config, st Store, instances Instances, adb ADB, extractor Extractor) (*Service, error) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, errors.New("app: data_dir must not be empty")
	}
	if cfg.MaxZipEntries <= 0 {
		return nil, fmt.Errorf("app: max_zip_entries must be positive, got %d", cfg.MaxZipEntries)
	}
	if cfg.MaxZipUncompressedBytes <= 0 {
		return nil, fmt.Errorf("app: max_zip_uncompressed_bytes must be positive, got %d", cfg.MaxZipUncompressedBytes)
	}
	if st == nil {
		return nil, errors.New("app: store must not be nil")
	}
	if instances == nil {
		return nil, errors.New("app: instances must not be nil")
	}
	if adb == nil {
		return nil, errors.New("app: adb must not be nil")
	}
	if extractor == nil {
		return nil, errors.New("app: extractor must not be nil")
	}

	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("app: resolve data_dir: %w", err)
	}
	dataDir = filepath.Clean(dataDir)

	if err := os.MkdirAll(filepath.Join(dataDir, "tmp"), 0o700); err != nil {
		return nil, fmt.Errorf("app: create tmp directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "blobs"), 0o750); err != nil {
		return nil, fmt.Errorf("app: create blobs directory: %w", err)
	}

	cfg.DataDir = dataDir
	return &Service{
		cfg:       cfg,
		dataDir:   dataDir,
		store:     st,
		instances: instances,
		adb:       adb,
		extractor: extractor,
		jobs:      make(chan job, jobsBufferSize),
	}, nil
}

func invalidUpload(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidUpload, fmt.Sprintf(format, args...))
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("app: generar uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// NewUploadDir creates a unique upload directory under <DataDir>/tmp.
func (s *Service) NewUploadDir() (string, error) {
	tmpDir := filepath.Join(s.dataDir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return "", fmt.Errorf("app: create tmp directory: %w", err)
	}
	for range 10 {
		id, err := newUUIDv4()
		if err != nil {
			return "", err
		}
		dir := filepath.Join(tmpDir, "upload-"+id)
		err = os.Mkdir(dir, 0o700)
		if err == nil {
			abs, aerr := filepath.Abs(dir)
			if aerr != nil {
				return "", fmt.Errorf("app: resolve upload directory: %w", aerr)
			}
			return abs, nil
		}
		if os.IsExist(err) {
			continue
		}
		return "", fmt.Errorf("app: create upload directory: %w", err)
	}
	return "", errors.New("app: could not create a unique upload directory")
}

func safeRemovePath(dir string) bool {
	if dir == "" {
		return false
	}
	cleaned := filepath.Clean(dir)
	if cleaned == "." || cleaned == string(filepath.Separator) {
		return false
	}
	return true
}

func validateUploadDir(dir string) error {
	if dir == "" {
		return errors.New("empty upload directory")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("invalid upload directory: %w", err)
	}
	if !info.IsDir() {
		return errors.New("upload directory is not a directory")
	}
	return nil
}

// SubmitInstall validates and prepares an APK(s) and OBB(s) upload, creates the
// install record and enqueues the asynchronous installation job.
func (s *Service) SubmitInstall(ctx context.Context, instanceID, uploadDir string, files []UploadFile, obbs []UploadFile) (store.AppInstall, error) {
	removable := safeRemovePath(uploadDir)
	cleanupUpload := func() {
		if removable {
			_ = os.RemoveAll(uploadDir)
		}
	}

	if err := ctx.Err(); err != nil {
		cleanupUpload()
		return store.AppInstall{}, fmt.Errorf("app: submit install: %w", err)
	}

	if _, err := s.instances.GetInstance(ctx, instanceID); err != nil {
		cleanupUpload()
		return store.AppInstall{}, fmt.Errorf("app: get instance %s: %w", instanceID, err)
	}

	if err := validateUploadDir(uploadDir); err != nil {
		cleanupUpload()
		return store.AppInstall{}, invalidUpload("%v", err)
	}

	apks, obbFiles, err := s.resolveUploads(ctx, uploadDir, files, obbs)
	if err != nil {
		cleanupUpload()
		return store.AppInstall{}, err
	}

	apks = orderAPKs(apks)
	basePath := apks[0].path

	md, err := s.extractor.Extract(ctx, basePath)
	if err != nil {
		cleanupUpload()
		return store.AppInstall{}, fmt.Errorf("%w: extract metadata: %w", ErrInvalidUpload, err)
	}
	if !validPackageName(md.Package) {
		cleanupUpload()
		return store.AppInstall{}, invalidUpload("invalid package %q", md.Package)
	}
	label := md.Label
	if label == "" {
		label = md.Package
	}

	iconPath, err := s.writeIcon(ctx, md.IconPNG)
	if err != nil {
		cleanupUpload()
		return store.AppInstall{}, err
	}

	allPrepared := make([]preparedFile, 0, len(apks)+len(obbFiles))
	allPrepared = append(allPrepared, apks...)
	allPrepared = append(allPrepared, obbFiles...)
	allFinal, err := s.prepareBlobs(ctx, allPrepared)
	if err != nil {
		cleanupUpload()
		return store.AppInstall{}, err
	}
	apkPaths := append([]string(nil), allFinal[:len(apks)]...)
	obbPaths := append([]string(nil), allFinal[len(apks):]...)

	obbNames := make([]string, len(obbFiles))
	for i, f := range obbFiles {
		obbNames[i] = f.name
	}

	var sizeBytes int64
	for _, p := range allFinal {
		info, serr := statRegular(p)
		if serr != nil {
			cleanupUpload()
			return store.AppInstall{}, invalidUpload("stat prepared file %q: %v", filepath.Base(p), serr)
		}
		sizeBytes += info.Size()
	}

	cleanupDir := uploadDir
	if s.cfg.KeepBlobs {
		if rerr := os.RemoveAll(uploadDir); rerr != nil {
			slog.Warn("app: could not delete upload directory", "dir", uploadDir, "error", rerr)
		}
		cleanupDir = ""
	}

	install, err := s.store.CreateAppInstall(ctx, instanceID)
	if err != nil {
		cleanupUpload()
		return store.AppInstall{}, fmt.Errorf("app: create app install: %w", err)
	}
	if err := s.store.UpdateAppInstall(ctx, install.ID, store.AppInstallStateInstalling, md.Package, label, "", ""); err != nil {
		cleanupUpload()
		return store.AppInstall{}, fmt.Errorf("app: update app install: %w", err)
	}
	updated, err := s.store.GetAppInstall(ctx, install.ID)
	if err != nil {
		cleanupUpload()
		return store.AppInstall{}, fmt.Errorf("app: get app install: %w", err)
	}

	j := job{
		installID:   updated.ID,
		instanceID:  instanceID,
		packageName: md.Package,
		label:       label,
		versionCode: md.VersionCode,
		versionName: md.VersionName,
		apkPaths:    apkPaths,
		obbPaths:    obbPaths,
		obbNames:    obbNames,
		iconPath:    iconPath,
		sizeBytes:   sizeBytes,
		cleanupDir:  cleanupDir,
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		s.markQueueFailure(updated.ID, md.Package, label, "canceled", ctxErr.Error())
		cleanupUpload()
		return store.AppInstall{}, fmt.Errorf("app: enqueue install: %w", ctxErr)
	}

	select {
	case s.jobs <- j:
		return updated, nil
	default:
		if ctxErr := ctx.Err(); ctxErr != nil {
			s.markQueueFailure(updated.ID, md.Package, label, "canceled", ctxErr.Error())
			cleanupUpload()
			return store.AppInstall{}, fmt.Errorf("app: enqueue install: %w", ctxErr)
		}
		s.markQueueFailure(updated.ID, md.Package, label, "queue_full", "install queue is full")
		cleanupUpload()
		return store.AppInstall{}, errors.New("app: install queue is full")
	}
}

func (s *Service) markQueueFailure(installID, packageName, label, code, message string) {
	if err := s.updateTerminalDetached(installID, store.AppInstallStateFailed, packageName, label, code, message); err != nil {
		slog.Error("app: mark install failed", "install_id", installID, "error", err)
	}
}

// orderAPKs sorts APKs by path and places base.apk first if present.
func orderAPKs(apks []preparedFile) []preparedFile {
	sort.SliceStable(apks, func(i, j int) bool {
		return apks[i].path < apks[j].path
	})
	for i, p := range apks {
		if strings.EqualFold(p.name, "base.apk") || strings.EqualFold(filepath.Base(p.path), "base.apk") {
			if i > 0 {
				base := apks[i]
				copy(apks[1:i+1], apks[0:i])
				apks[0] = base
			}
			break
		}
	}
	return apks
}

func (s *Service) prepareBlobs(ctx context.Context, files []preparedFile) ([]string, error) {
	out := make([]string, len(files))
	if !s.cfg.KeepBlobs {
		for i, f := range files {
			out[i] = f.path
		}
		return out, nil
	}
	for i, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("app: save blob: %w", err)
		}
		hash, err := hashFile(ctx, f.path)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("app: save blob: %w", ctxErr)
			}
			return nil, invalidUpload("compute hash of %q: %v", f.name, err)
		}
		dst := filepath.Join(s.dataDir, "blobs", hash, f.name)
		if err := copyFileAtomic(ctx, dst, f.path, 0o644); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("app: save blob: %w", ctxErr)
			}
			return nil, invalidUpload("copy blob %q: %v", f.name, err)
		}
		out[i] = dst
	}
	return out, nil
}

func (s *Service) writeIcon(ctx context.Context, data []byte) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	if len(data) > maxIconBytes {
		return "", invalidUpload("icon exceeds %d bytes", maxIconBytes)
	}
	sum := sha256.Sum256(data)
	name := hex.EncodeToString(sum[:]) + ".png"
	dst := filepath.Join(s.dataDir, "blobs", "icons", name)
	if err := writeBytesAtomic(ctx, dst, data, 0o644); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("app: save icon: %w", ctxErr)
		}
		return "", invalidUpload("save icon: %v", err)
	}
	return "blobs/icons/" + name, nil
}

func truncateErrorMessage(msg string) string {
	if len(msg) <= maxErrorMessageBytes {
		return msg
	}
	return msg[:maxErrorMessageBytes]
}

func (s *Service) storeUpdateInstall(ctx context.Context, id, state, packageName, label, errorCode, errorMessage string) error {
	return s.store.UpdateAppInstall(ctx, id, state, packageName, label, errorCode, truncateErrorMessage(errorMessage))
}

func (s *Service) updateTerminal(ctx context.Context, id, state, packageName, label, errorCode, errorMessage string) error {
	if ctx == nil || ctx.Err() != nil {
		return s.updateTerminalDetached(id, state, packageName, label, errorCode, errorMessage)
	}
	return s.storeUpdateInstall(ctx, id, state, packageName, label, errorCode, errorMessage)
}

func (s *Service) updateTerminalDetached(id, state, packageName, label, errorCode, errorMessage string) error {
	ctx, cancel := context.WithTimeout(context.Background(), terminalUpdateTimeout)
	defer cancel()
	return s.storeUpdateInstall(ctx, id, state, packageName, label, errorCode, errorMessage)
}

// Run processes the install queue until ctx is canceled.
func (s *Service) Run(ctx context.Context) {
	if err := s.store.FailIncompleteAppInstalls(ctx); err != nil {
		slog.Error("app: mark incomplete installations", "error", err)
	}

	for {
		select {
		case <-ctx.Done():
			s.drainQueued()
			return
		case j := <-s.jobs:
			if ctx.Err() != nil {
				s.failJobDetached(j, "interrupted", "install interrupted on shutdown")
				s.drainQueued()
				return
			}
			s.processJob(ctx, j)
		}
	}
}

func (s *Service) drainQueued() {
	for {
		select {
		case j := <-s.jobs:
			s.failJobDetached(j, "interrupted", "install interrupted on shutdown")
		default:
			return
		}
	}
}

func (s *Service) cleanupJob(j job) {
	if j.cleanupDir != "" {
		if err := os.RemoveAll(j.cleanupDir); err != nil {
			slog.Warn("app: could not clean working directory", "dir", j.cleanupDir, "error", err)
		}
	}
}

func (s *Service) failJob(ctx context.Context, j job, code string, cause error) {
	s.cleanupJob(j)
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	if err := s.updateTerminal(ctx, j.installID, store.AppInstallStateFailed, j.packageName, j.label, code, msg); err != nil {
		slog.Error("app: mark install failed", "install_id", j.installID, "error", err)
	}
}

func (s *Service) failJobDetached(j job, code, message string) {
	s.cleanupJob(j)
	if err := s.updateTerminalDetached(j.installID, store.AppInstallStateFailed, j.packageName, j.label, code, message); err != nil {
		slog.Error("app: mark install failed", "install_id", j.installID, "error", err)
	}
}

func (s *Service) rollbackInstalled(host, packageName string) {
	ctx, cancel := context.WithTimeout(context.Background(), terminalUpdateTimeout)
	defer cancel()
	_ = s.adb.Uninstall(ctx, host, packageName)
}

func (s *Service) processJob(ctx context.Context, j job) {
	if _, err := s.instances.ResumeInstance(ctx, j.instanceID); err != nil {
		s.failJob(ctx, j, "instance_error", err)
		return
	}
	host, err := s.instances.ContainerIP(ctx, j.instanceID)
	if err != nil {
		s.failJob(ctx, j, "instance_error", err)
		return
	}

	if err := s.adb.Install(ctx, host, j.apkPaths); err != nil {
		s.failJob(ctx, j, "install_failed", err)
		return
	}
	// Allow store-like apps (for example F-Droid) to install other APKs from
	// inside the virtual device without an extra Android settings detour.
	if _, err := s.adb.Shell(ctx, host, "appops", "set", j.packageName, "REQUEST_INSTALL_PACKAGES", "allow"); err != nil {
		slog.Warn("app: could not enable REQUEST_INSTALL_PACKAGES", "package", j.packageName, "error", err)
	}

	if len(j.obbPaths) > 0 {
		remoteDir := "/sdcard/Android/obb/" + j.packageName
		if _, err := s.adb.Shell(ctx, host, "mkdir", "-p", remoteDir); err != nil {
			s.rollbackInstalled(host, j.packageName)
			s.failJob(ctx, j, "obb_failed", err)
			return
		}
		for i, p := range j.obbPaths {
			name := filepath.Base(p)
			if i < len(j.obbNames) && j.obbNames[i] != "" {
				name = j.obbNames[i]
			}
			remotePath := remoteDir + "/" + name
			if err := s.adb.Push(ctx, host, p, remotePath); err != nil {
				s.rollbackInstalled(host, j.packageName)
				s.failJob(ctx, j, "obb_failed", err)
				return
			}
		}
	}

	_, err = s.store.UpsertApp(ctx, store.App{
		InstanceID:  j.instanceID,
		Package:     j.packageName,
		Label:       j.label,
		VersionCode: j.versionCode,
		VersionName: j.versionName,
		IconPath:    j.iconPath,
		SizeBytes:   j.sizeBytes,
		InstalledAt: time.Now().UTC(),
	})
	if err != nil {
		s.failJob(ctx, j, "store_error", err)
		return
	}

	s.cleanupJob(j)
	if err := s.updateTerminal(ctx, j.installID, store.AppInstallStateInstalled, j.packageName, j.label, "", ""); err != nil {
		slog.Error("app: mark install installed", "install_id", j.installID, "error", err)
	}
}

// ListApps lists the apps installed in an instance, first synchronizing those
// installed from stores inside Android (F-Droid/Aurora/…).
func (s *Service) ListApps(ctx context.Context, instanceID string) ([]store.App, error) {
	s.syncInstalled(ctx, instanceID)
	return s.store.ListApps(ctx, instanceID)
}

// GetApp returns an app of an instance by package.
func (s *Service) GetApp(ctx context.Context, instanceID, packageName string) (store.App, error) {
	return s.store.GetApp(ctx, instanceID, packageName)
}

// DeleteApp uninstalls an app and removes its OBBs and its record.
func (s *Service) DeleteApp(ctx context.Context, instanceID, packageName string) error {
	if _, err := s.store.GetApp(ctx, instanceID, packageName); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return err
		}
		return fmt.Errorf("app: get app %s/%s: %w", instanceID, packageName, err)
	}
	if _, err := s.instances.ResumeInstance(ctx, instanceID); err != nil {
		return fmt.Errorf("app: resume instance %s: %w", instanceID, err)
	}
	host, err := s.instances.ContainerIP(ctx, instanceID)
	if err != nil {
		return fmt.Errorf("app: container ip %s: %w", instanceID, err)
	}
	if err := s.adb.Uninstall(ctx, host, packageName); err != nil {
		return fmt.Errorf("app: uninstall %s: %w", packageName, err)
	}
	_, _ = s.adb.Shell(ctx, host, "rm", "-rf", "/sdcard/Android/obb/"+packageName)
	if err := s.store.DeleteApp(ctx, instanceID, packageName); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return err
		}
		return fmt.Errorf("app: delete app %s/%s: %w", instanceID, packageName, err)
	}
	return nil
}

// GetAppInstall returns an installation ensuring it belongs to the instance.
func (s *Service) GetAppInstall(ctx context.Context, instanceID, installID string) (store.AppInstall, error) {
	install, err := s.store.GetAppInstall(ctx, installID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.AppInstall{}, err
		}
		return store.AppInstall{}, fmt.Errorf("app: get app install %s: %w", installID, err)
	}
	if install.InstanceID != instanceID {
		return store.AppInstall{}, fmt.Errorf("%w: app install %s", store.ErrNotFound, installID)
	}
	return install, nil
}

// Icon returns the PNG icon of an app.
func (s *Service) Icon(ctx context.Context, instanceID, packageName string) ([]byte, error) {
	app, err := s.store.GetApp(ctx, instanceID, packageName)
	if err != nil {
		return nil, err
	}
	if app.IconPath == "" {
		return nil, ErrNoIcon
	}
	full, ok := s.resolveIconPath(app.IconPath)
	if !ok {
		return nil, fmt.Errorf("%w: invalid icon path", ErrNoIcon)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoIcon
		}
		return nil, fmt.Errorf("app: read icon: %w", err)
	}
	return data, nil
}

func (s *Service) resolveIconPath(rel string) (string, bool) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", false
	}
	norm := strings.ReplaceAll(rel, "\\", "/")
	for _, part := range strings.Split(norm, "/") {
		if part == ".." {
			return "", false
		}
	}
	clean := filepath.Clean(filepath.FromSlash(norm))
	if clean == "." || clean == ".." || filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", false
	}
	full := filepath.Join(s.dataDir, clean)
	relCheck, err := filepath.Rel(s.dataDir, full)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
		return "", false
	}
	return full, true
}
