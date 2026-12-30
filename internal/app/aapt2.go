package app

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// AAPT2Extractor extracts metadata and icon from an APK using the aapt2 binary.
type AAPT2Extractor struct {
	Binary string
}

// NewAAPT2Extractor creates an extractor with the given binary (default "aapt2").
func NewAAPT2Extractor(binary string) *AAPT2Extractor {
	if binary == "" {
		binary = "aapt2"
	}
	return &AAPT2Extractor{Binary: binary}
}

var packageAttrRe = regexp.MustCompile(`([A-Za-z][A-Za-z0-9_]*)='([^']*)'`)

// Extract runs `aapt2 dump badging` on apkPath and extracts package, version,
// label and PNG icon from the APK.
func (e *AAPT2Extractor) Extract(ctx context.Context, apkPath string) (Metadata, error) {
	if err := ctx.Err(); err != nil {
		return Metadata{}, fmt.Errorf("aapt2 dump badging: %w", err)
	}
	binary := "aapt2"
	if e != nil && e.Binary != "" {
		binary = e.Binary
	}

	cmd := exec.CommandContext(ctx, binary, "dump", "badging", apkPath)
	out, err := cmd.CombinedOutput()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Metadata{}, fmt.Errorf("aapt2 dump badging: %w", ctxErr)
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return Metadata{}, fmt.Errorf("aapt2 dump badging: %w: %s", err, msg)
		}
		return Metadata{}, fmt.Errorf("aapt2 dump badging: %w", err)
	}

	text := strings.ReplaceAll(string(out), "\r\n", "\n")
	lines := strings.Split(text, "\n")

	var (
		md                  Metadata
		packageFound        bool
		versionCodeFound    bool
		labelDefault        string
		labelLocalized      string
		labelLocalizedFound bool
		bestIconDensity     = -1
		bestIconPath        string
	)

	for _, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimSpace(line)

		switch {
		case strings.HasPrefix(trimmed, "package:"):
			if packageFound {
				continue
			}
			rest := strings.TrimPrefix(trimmed, "package:")
			attrs := parsePackageAttrs(rest)
			md.Package = attrs["name"]
			if v, ok := attrs["versionName"]; ok {
				md.VersionName = v
			}
			rawCode, ok := attrs["versionCode"]
			if ok {
				code, perr := strconv.ParseInt(rawCode, 10, 64)
				if perr != nil {
					return Metadata{}, fmt.Errorf("aapt2 dump badging: invalid versionCode %q: %w", rawCode, perr)
				}
				md.VersionCode = code
				versionCodeFound = true
			}
			packageFound = true

		case strings.HasPrefix(trimmed, "application-label:"):
			if labelDefault == "" {
				labelDefault = quoteContent(strings.TrimPrefix(trimmed, "application-label:"))
			}

		case strings.HasPrefix(trimmed, "application-icon:"):
			iconPath := quoteContent(strings.TrimPrefix(trimmed, "application-icon:"))
			if iconPath != "" && strings.HasSuffix(strings.ToLower(iconPath), ".png") && bestIconDensity < 0 {
				bestIconDensity = 0
				bestIconPath = iconPath
			}

		case strings.HasPrefix(trimmed, "application-icon-"):
			rest := strings.TrimPrefix(trimmed, "application-icon-")
			idx := strings.IndexByte(rest, ':')
			if idx < 0 {
				continue
			}
			densityStr := rest[:idx]
			density, derr := strconv.Atoi(densityStr)
			if derr != nil || density < 0 {
				continue
			}
			iconPath := quoteContent(rest[idx+1:])
			if iconPath == "" || !strings.HasSuffix(strings.ToLower(iconPath), ".png") {
				continue
			}
			if density > bestIconDensity {
				bestIconDensity = density
				bestIconPath = iconPath
			}

		case strings.HasPrefix(trimmed, "application-label-"):
			if !labelLocalizedFound {
				label := quoteContent(strings.TrimPrefix(trimmed, "application-label-"))
				if label != "" {
					// The prefix may include the locale; the content follows the ':'.
					if colon := strings.IndexByte(trimmed, ':'); colon >= 0 {
						label = quoteContent(trimmed[colon+1:])
					}
					labelLocalized = label
					labelLocalizedFound = true
				}
			}
		}
	}

	if !packageFound || md.Package == "" {
		return Metadata{}, errors.New("aapt2 dump badging: output without package name")
	}
	if !validPackageName(md.Package) {
		return Metadata{}, fmt.Errorf("aapt2 dump badging: invalid package %q", md.Package)
	}
	if !versionCodeFound {
		return Metadata{}, errors.New("aapt2 dump badging: output without versionCode")
	}

	label := labelDefault
	if label == "" {
		label = labelLocalized
	}
	if label == "" {
		label = md.Package
	}
	md.Label = label

	if bestIconPath != "" {
		zr, err := zip.OpenReader(apkPath)
		if err != nil {
			return Metadata{}, fmt.Errorf("open apk %s: %w", apkPath, err)
		}
		defer zr.Close()

		var iconFile *zip.File
		for _, zf := range zr.File {
			if zf.Name == bestIconPath {
				iconFile = zf
				break
			}
		}
		if iconFile != nil {
			if iconFile.UncompressedSize64 > uint64(maxIconBytes) {
				return Metadata{}, fmt.Errorf("%w: icon %s exceeds %d bytes", ErrInvalidUpload, bestIconPath, maxIconBytes)
			}
			rc, err := iconFile.Open()
			if err != nil {
				return Metadata{}, fmt.Errorf("open icon %s: %w", bestIconPath, err)
			}
			data, rerr := io.ReadAll(io.LimitReader(rc, int64(maxIconBytes)+1))
			cerr := rc.Close()
			if rerr != nil {
				return Metadata{}, fmt.Errorf("read icon %s: %w", bestIconPath, rerr)
			}
			if cerr != nil {
				return Metadata{}, fmt.Errorf("close icon %s: %w", bestIconPath, cerr)
			}
			if len(data) > maxIconBytes {
				return Metadata{}, fmt.Errorf("%w: icon %s exceeds %d bytes", ErrInvalidUpload, bestIconPath, maxIconBytes)
			}
			md.IconPNG = data
		}
	}

	return md, nil
}

// parsePackageAttrs extracts key='value' pairs from the package: line.
func parsePackageAttrs(s string) map[string]string {
	attrs := make(map[string]string)
	for _, m := range packageAttrRe.FindAllStringSubmatch(s, -1) {
		attrs[m[1]] = m[2]
	}
	return attrs
}

// quoteContent returns the content between the first and last single quote.
func quoteContent(s string) string {
	first := strings.IndexByte(s, '\'')
	last := strings.LastIndexByte(s, '\'')
	if first < 0 || last <= first {
		return ""
	}
	return s[first+1 : last]
}
