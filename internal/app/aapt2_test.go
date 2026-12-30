package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func makeFakeAAPT2(t *testing.T, output string, exitCode int) (binary, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "aapt2.args")
	script := fmt.Sprintf(`#!/bin/sh
{
  for arg in "$@"; do
    printf '%%s\n' "$arg"
  done
  printf '\n'
} >> %s
printf '%%s' %s
exit %d
`, shellQuote(logPath), shellQuote(output), exitCode)
	binary = filepath.Join(dir, "fake-aapt2")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake aapt2: %v", err)
	}
	return binary, logPath
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return path
}

func TestAAPT2ExtractorParsesMetadataAndIcon(t *testing.T) {
	apkPath := filepath.Join(t.TempDir(), "base.apk")
	iconHigh := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 'h', 'i', 'g', 'h'}
	writeZipFile(t, apkPath, []zipSpec{
		{name: "res/mipmap-mdpi/ic_launcher.png", data: []byte("low")},
		{name: "res/mipmap-xxxhdpi/ic_launcher.png", data: iconHigh},
		{name: "res/mipmap-anydpi/ic_launcher.png", data: []byte("any")},
	})

	output := "package: name='com.example.game' versionCode='42' versionName='1.2.3' compileSdkVersion='34'\r\n" +
		"application-label:'My Game'\r\n" +
		"application-label-af:'Speletjie'\r\n" +
		"application-icon-160:'res/mipmap-mdpi/ic_launcher.png'\r\n" +
		"application-icon-480:'res/mipmap-xxxhdpi/ic_launcher.png'\r\n" +
		"application-icon:'res/mipmap-anydpi/ic_launcher.png'\r\n"
	binary, logPath := makeFakeAAPT2(t, output, 0)

	ext := NewAAPT2Extractor(binary)
	md, err := ext.Extract(context.Background(), apkPath)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if md.Package != "com.example.game" {
		t.Fatalf("Package = %q", md.Package)
	}
	if md.Label != "My Game" {
		t.Fatalf("Label = %q, want My Game", md.Label)
	}
	if md.VersionCode != 42 || md.VersionName != "1.2.3" {
		t.Fatalf("version = %d/%q", md.VersionCode, md.VersionName)
	}
	if !bytes.Equal(md.IconPNG, iconHigh) {
		t.Fatalf("IconPNG = %v, want %v", md.IconPNG, iconHigh)
	}

	argsData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(argsData)), "\n")
	want := []string{"dump", "badging", apkPath}
	if len(lines) != len(want) {
		t.Fatalf("args = %v, want %v", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("arg[%d] = %q, want %q", i, lines[i], want[i])
		}
	}
}

func TestAAPT2ExtractorMissingIconReturnsNilAndLabelFallback(t *testing.T) {
	apkPath := filepath.Join(t.TempDir(), "base.apk")
	writeZipFile(t, apkPath, []zipSpec{{name: "classes.dex", data: []byte("dex")}})
	output := "package: name='com.example.noicon' versionCode='1' versionName=''\r\n"
	binary, _ := makeFakeAAPT2(t, output, 0)

	md, err := NewAAPT2Extractor(binary).Extract(context.Background(), apkPath)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if md.IconPNG != nil {
		t.Fatalf("IconPNG = %v, want nil", md.IconPNG)
	}
	if md.Label != "com.example.noicon" {
		t.Fatalf("Label = %q, want package fallback", md.Label)
	}
	if md.VersionCode != 1 || md.VersionName != "" {
		t.Fatalf("version = %d/%q", md.VersionCode, md.VersionName)
	}
}

func TestAAPT2ExtractorIconPathNotInAPKReturnsNil(t *testing.T) {
	apkPath := filepath.Join(t.TempDir(), "base.apk")
	writeZipFile(t, apkPath, []zipSpec{{name: "classes.dex", data: []byte("dex")}})
	output := "package: name='com.example.app' versionCode='2' versionName='2.0'\n" +
		"application-icon-320:'res/mipmap/ic_missing.png'\n"
	binary, _ := makeFakeAAPT2(t, output, 0)

	md, err := NewAAPT2Extractor(binary).Extract(context.Background(), apkPath)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if md.IconPNG != nil {
		t.Fatalf("IconPNG = %v, want nil", md.IconPNG)
	}
}

func TestAAPT2ExtractorMalformedOutput(t *testing.T) {
	apkPath := filepath.Join(t.TempDir(), "base.apk")
	writeZipFile(t, apkPath, nil)

	cases := []struct {
		name   string
		output string
		exit   int
	}{
		{name: "missing package", output: "application-label:'X'\n", exit: 0},
		{name: "missing versionCode", output: "package: name='com.example.app' versionName='1.0'\n", exit: 0},
		{name: "invalid versionCode", output: "package: name='com.example.app' versionCode='abc' versionName='1.0'\n", exit: 0},
		{name: "invalid package", output: "package: name='bad-package' versionCode='1' versionName='1.0'\n", exit: 0},
		{name: "command fails", output: "error: failed to open apk\n", exit: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			binary, _ := makeFakeAAPT2(t, tc.output, tc.exit)
			if _, err := NewAAPT2Extractor(binary).Extract(context.Background(), apkPath); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestAAPT2ExtractorCanceledContext(t *testing.T) {
	apkPath := filepath.Join(t.TempDir(), "base.apk")
	writeZipFile(t, apkPath, nil)

	t.Run("pre-canceled", func(t *testing.T) {
		binary, _ := makeFakeAAPT2(t, "package: name='com.example.app' versionCode='1'\n", 0)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := NewAAPT2Extractor(binary).Extract(ctx, apkPath)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("canceled during execution", func(t *testing.T) {
		binary := writeScript(t, "sleep 5")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		_, err := NewAAPT2Extractor(binary).Extract(ctx, apkPath)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestAAPT2ExtractorOversizedIcon(t *testing.T) {
	apkPath := filepath.Join(t.TempDir(), "base.apk")
	big := bytes.Repeat([]byte{'A'}, maxIconBytes+1)
	writeZipFile(t, apkPath, []zipSpec{{name: "res/icon.png", data: big}})
	output := "package: name='com.example.app' versionCode='1' versionName='1.0'\n" +
		"application-icon-320:'res/icon.png'\n"
	binary, _ := makeFakeAAPT2(t, output, 0)

	_, err := NewAAPT2Extractor(binary).Extract(context.Background(), apkPath)
	if !errors.Is(err, ErrInvalidUpload) {
		t.Fatalf("err = %v, want ErrInvalidUpload", err)
	}
}
