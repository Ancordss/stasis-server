package app

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var packageNameRe = regexp.MustCompile(`^[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)+$`)

func validPackageName(pkg string) bool {
	return packageNameRe.MatchString(pkg)
}

type preparedFile struct {
	path string
	name string
}

// validateUploadName validates that name is a safe basename without separators
// or traversal components.
func validateUploadName(name string) error {
	if name == "" {
		return errors.New("empty name")
	}
	if name == "." || name == ".." {
		return fmt.Errorf("unsafe name %q", name)
	}
	if strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("name with separator %q", name)
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("name with traversal %q", name)
	}
	if strings.ContainsRune(name, 0) {
		return fmt.Errorf("name with null byte %q", name)
	}
	if filepath.Base(name) != name {
		return fmt.Errorf("name is not a basename %q", name)
	}
	return nil
}

// validateZipEntryPath normalizes and validates a ZIP entry path.
func validateZipEntryPath(name string) (cleaned, base string, err error) {
	if name == "" || strings.ContainsRune(name, 0) {
		return "", "", errors.New("empty path or path with null byte")
	}
	norm := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(norm, "/") || path.IsAbs(norm) || (len(norm) >= 2 && norm[1] == ':') {
		return "", "", fmt.Errorf("absolute path %q", name)
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", "", fmt.Errorf("path with traversal %q", name)
		}
	}
	cleaned = path.Clean(norm)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", "", fmt.Errorf("unsafe path %q", name)
	}
	base = path.Base(cleaned)
	if err := validateUploadName(base); err != nil {
		return "", "", fmt.Errorf("invalid basename in %q: %w", name, err)
	}
	return cleaned, base, nil
}

func hasExt(name, ext string) bool {
	return strings.EqualFold(filepath.Ext(name), ext)
}

func isArchiveName(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".apks", ".xapk", ".apkm":
		return true
	default:
		return false
	}
}

func statRegular(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return info, nil
}

// resolveUploads validates the received files, extracts container files
// (.apks/.xapk/.apkm) if applicable and returns the APKs and OBBs to process.
func (s *Service) resolveUploads(ctx context.Context, uploadDir string, files []UploadFile, obbs []UploadFile) ([]preparedFile, []preparedFile, error) {
	if len(files) == 0 {
		return nil, nil, invalidUpload("no files received")
	}

	for _, f := range files {
		if err := validateUploadName(f.Name); err != nil {
			return nil, nil, invalidUpload("invalid file name %q: %v", f.Name, err)
		}
		if f.Path == "" {
			return nil, nil, invalidUpload("file %q has no path", f.Name)
		}
		if _, err := statRegular(f.Path); err != nil {
			return nil, nil, invalidUpload("file %q is invalid: %v", f.Name, err)
		}
	}
	for _, o := range obbs {
		if err := validateUploadName(o.Name); err != nil {
			return nil, nil, invalidUpload("invalid OBB name %q: %v", o.Name, err)
		}
		if !hasExt(o.Name, ".obb") {
			return nil, nil, invalidUpload("invalid OBB extension %q", o.Name)
		}
		if o.Path == "" {
			return nil, nil, invalidUpload("OBB %q has no path", o.Name)
		}
		if _, err := statRegular(o.Path); err != nil {
			return nil, nil, invalidUpload("OBB %q is invalid: %v", o.Name, err)
		}
	}

	var apks, obbFiles []preparedFile

	if len(files) == 1 && isArchiveName(files[0].Name) {
		extractedAPKs, extractedOBBs, err := s.extractArchive(ctx, files[0].Path, uploadDir)
		if err != nil {
			return nil, nil, err
		}
		apks = append(apks, extractedAPKs...)
		obbFiles = append(obbFiles, extractedOBBs...)
	} else {
		for _, f := range files {
			if isArchiveName(f.Name) {
				return nil, nil, invalidUpload("cannot mix container file %q with other files", f.Name)
			}
			if !hasExt(f.Name, ".apk") {
				return nil, nil, invalidUpload("unsupported file extension %q", f.Name)
			}
			apks = append(apks, preparedFile{path: f.Path, name: f.Name})
		}
	}

	for _, o := range obbs {
		obbFiles = append(obbFiles, preparedFile{path: o.Path, name: o.Name})
	}

	if len(apks) == 0 {
		return nil, nil, invalidUpload("no APK found")
	}
	return apks, obbFiles, nil
}

// extractArchive safely extracts .apk and .obb entries from a ZIP.
func (s *Service) extractArchive(ctx context.Context, archivePath, uploadDir string) ([]preparedFile, []preparedFile, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, nil, invalidUpload("open container file: %v", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, invalidUpload("stat container file: %v", err)
	}
	zr, err := zip.NewReader(f, info.Size())
	if err != nil {
		return nil, nil, invalidUpload("invalid container file: %v", err)
	}
	if len(zr.File) > s.cfg.MaxZipEntries {
		return nil, nil, invalidUpload("too many entries in container: %d > %d", len(zr.File), s.cfg.MaxZipEntries)
	}

	type candidate struct {
		file *zip.File
		flat string
		ext  string
	}
	var candidates []candidate
	used := make(map[string]bool)
	var totalUncompressed uint64

	for i, zf := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("app: extract container: %w", err)
		}
		_, base, err := validateZipEntryPath(zf.Name)
		if err != nil {
			return nil, nil, invalidUpload("unsafe container entry %q: %v", zf.Name, err)
		}
		norm := strings.ReplaceAll(zf.Name, "\\", "/")
		if strings.HasSuffix(norm, "/") {
			return nil, nil, invalidUpload("container entry %q is not a regular file", zf.Name)
		}
		mode := zf.Mode()
		if mode&os.ModeSymlink != 0 || !mode.IsRegular() {
			return nil, nil, invalidUpload("container entry %q is not a regular file", zf.Name)
		}
		if zf.UncompressedSize64 > math.MaxInt64 {
			return nil, nil, invalidUpload("invalid entry size %q", zf.Name)
		}
		if totalUncompressed > math.MaxUint64-zf.UncompressedSize64 {
			return nil, nil, invalidUpload("container uncompressed size overflows")
		}
		totalUncompressed += zf.UncompressedSize64
		if totalUncompressed > uint64(s.cfg.MaxZipUncompressedBytes) {
			return nil, nil, invalidUpload("container uncompressed size %d exceeds limit %d", totalUncompressed, s.cfg.MaxZipUncompressedBytes)
		}

		ext := strings.ToLower(path.Ext(base))
		if ext != ".apk" && ext != ".obb" {
			continue
		}
		flat := base
		if used[flat] {
			flat = fmt.Sprintf("%d_%s", i, base)
			for n := 1; used[flat]; n++ {
				flat = fmt.Sprintf("%d_%d_%s", i, n, base)
			}
		}
		used[flat] = true
		candidates = append(candidates, candidate{file: zf, flat: flat, ext: ext})
	}

	extractedDir := filepath.Join(uploadDir, "extracted")
	if err := os.MkdirAll(extractedDir, 0o700); err != nil {
		return nil, nil, invalidUpload("create extraction directory: %v", err)
	}

	var apks, obbs []preparedFile
	var writtenTotal uint64
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("app: extract container: %w", err)
		}
		rc, err := c.file.Open()
		if err != nil {
			return nil, nil, invalidUpload("open entry %q: %v", c.file.Name, err)
		}
		dst := filepath.Join(extractedDir, c.flat)
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			_ = rc.Close()
			return nil, nil, invalidUpload("create extracted file %q: %v", c.flat, err)
		}
		remaining := s.cfg.MaxZipUncompressedBytes - int64(writtenTotal)
		if remaining < 0 {
			remaining = 0
		}
		n, copyErr := copyZipEntry(ctx, out, rc, remaining, c.file.UncompressedSize64)
		closeOutErr := out.Close()
		closeInErr := rc.Close()
		if copyErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, nil, fmt.Errorf("app: extract container: %w", ctxErr)
			}
			return nil, nil, invalidUpload("extract entry %q: %v", c.file.Name, copyErr)
		}
		if closeInErr != nil {
			return nil, nil, invalidUpload("close entry %q: %v", c.file.Name, closeInErr)
		}
		if closeOutErr != nil {
			return nil, nil, invalidUpload("close extracted file %q: %v", c.flat, closeOutErr)
		}
		if uint64(n) != c.file.UncompressedSize64 {
			return nil, nil, invalidUpload("inconsistent extracted size in %q", c.file.Name)
		}
		writtenTotal += uint64(n)
		pf := preparedFile{path: dst, name: c.flat}
		if c.ext == ".apk" {
			apks = append(apks, pf)
		} else {
			obbs = append(obbs, pf)
		}
	}

	return apks, obbs, nil
}

// copyZipEntry copies a ZIP entry respecting size limits and context.
func copyZipEntry(ctx context.Context, dst io.Writer, src io.Reader, limit int64, expected uint64) (int64, error) {
	buf := make([]byte, copyBufferSize)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > limit {
				return written, errors.New("uncompressed bytes limit exceeded")
			}
			if uint64(written) > expected {
				return written, errors.New("entry larger than declared")
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return written, werr
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return written, rerr
		}
	}
	return written, nil
}
