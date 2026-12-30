package adb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// makeFakeADB creates an executable script that records each invocation (one
// argument per line, blank line between calls) and then runs body.
func makeFakeADB(t *testing.T, body string) (binary, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "args.log")
	script := fmt.Sprintf(`#!/bin/sh
log=%s
{
  for arg in "$@"; do
    printf '%%s\n' "$arg"
  done
  printf '\n'
} >> "$log"
%s
`, shellQuote(logPath), body)
	binary = filepath.Join(dir, "fake-adb")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake adb: %v", err)
	}
	return binary, logPath
}

func readArgLog(t *testing.T, logPath string) [][]string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read arg log: %v", err)
	}
	var calls [][]string
	var current []string
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			if len(current) > 0 {
				calls = append(calls, current)
				current = nil
			}
			continue
		}
		current = append(current, line)
	}
	if len(current) > 0 {
		calls = append(calls, current)
	}
	return calls
}

func TestNewDefaults(t *testing.T) {
	client := New("")
	if client.Binary != "adb" {
		t.Fatalf("Binary = %q, want %q", client.Binary, "adb")
	}
	if client.Port != 5555 {
		t.Fatalf("Port = %d, want 5555", client.Port)
	}

	custom := New("/opt/adb")
	if custom.Binary != "/opt/adb" {
		t.Fatalf("Binary = %q, want %q", custom.Binary, "/opt/adb")
	}
	if custom.Port != 5555 {
		t.Fatalf("Port = %d, want 5555", custom.Port)
	}
}

func TestWaitBootPollsUntilBootCompleted(t *testing.T) {
	counterPath := filepath.Join(t.TempDir(), "polls")
	body := fmt.Sprintf(`case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    n=0
    if [ -f %s ]; then
      n=$(cat %s)
    fi
    n=$((n + 1))
    printf '%%s' "$n" > %s
    if [ "$n" -le 1 ]; then
      printf '0\n'
    else
      printf '1\n'
    fi
    ;;
  *)
    printf 'unexpected args\n' >&2
    exit 2
    ;;
esac`, shellQuote(counterPath), shellQuote(counterPath), shellQuote(counterPath))
	binary, logPath := makeFakeADB(t, body)

	client := &Client{Binary: binary, Port: 5555}
	if err := client.WaitBoot(context.Background(), "host"); err != nil {
		t.Fatalf("WaitBoot returned error: %v", err)
	}

	want := [][]string{
		{"connect", "host:5555"},
		{"-s", "host:5555", "shell", "getprop", "sys.boot_completed"},
		{"-s", "host:5555", "shell", "getprop", "sys.boot_completed"},
	}
	got := readArgLog(t, logPath)
	if len(got) != len(want) {
		t.Fatalf("got %d calls %v, want %d calls %v", len(got), got, len(want), want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
		}
	}

	polls, err := os.ReadFile(counterPath)
	if err != nil {
		t.Fatalf("read poll counter: %v", err)
	}
	if string(polls) != "2" {
		t.Fatalf("poll count = %q, want 2", polls)
	}
}

func TestWaitBootAcceptsAlreadyConnectedAndTrimsCRLF(t *testing.T) {
	body := `case "$1" in
  connect)
    printf 'ALREADY CONNECTED TO [::1]:5555\r\n'
    ;;
  -s)
    printf '1 \r\n'
    ;;
  *)
    printf 'unexpected args\n' >&2
    exit 2
    ;;
esac`
	binary, logPath := makeFakeADB(t, body)

	client := &Client{Binary: binary, Port: 5555}
	if err := client.WaitBoot(context.Background(), "::1"); err != nil {
		t.Fatalf("WaitBoot returned error: %v", err)
	}

	want := [][]string{
		{"connect", "[::1]:5555"},
		{"-s", "[::1]:5555", "shell", "getprop", "sys.boot_completed"},
	}
	got := readArgLog(t, logPath)
	if len(got) != len(want) {
		t.Fatalf("got calls %v, want %v", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestWaitBootTargetFormats(t *testing.T) {
	tests := []struct {
		name string
		host string
		port int
		want string
	}{
		{
			name: "custom port",
			host: "host.docker.internal",
			port: 6037,
			want: "host.docker.internal:6037",
		},
		{
			name: "zero port falls back to default",
			host: "10.0.0.7",
			port: 0,
			want: "10.0.0.7:5555",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `case "$1" in
  connect)
    printf 'connected to target\n'
    ;;
  -s)
    printf '1\n'
    ;;
  *)
    exit 2
    ;;
esac`
			binary, logPath := makeFakeADB(t, body)
			client := &Client{Binary: binary, Port: tt.port}
			if err := client.WaitBoot(context.Background(), tt.host); err != nil {
				t.Fatalf("WaitBoot returned error: %v", err)
			}
			got := readArgLog(t, logPath)
			if len(got) != 2 {
				t.Fatalf("got calls %v, want 2 calls", got)
			}
			if !slices.Equal(got[0], []string{"connect", tt.want}) {
				t.Fatalf("connect args = %v, want [connect %s]", got[0], tt.want)
			}
			wantShell := []string{"-s", tt.want, "shell", "getprop", "sys.boot_completed"}
			if !slices.Equal(got[1], wantShell) {
				t.Fatalf("getprop args = %v, want %v", got[1], wantShell)
			}
		})
	}
}

func TestWaitBootCancelledContext(t *testing.T) {
	body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf '1\n'
    ;;
  *)
    exit 2
    ;;
esac`
	binary, logPath := makeFakeADB(t, body)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err := (&Client{Binary: binary, Port: 5555}).WaitBoot(ctx, "host")
	if err == nil {
		t.Fatal("WaitBoot returned nil, want context error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if want := "adb wait boot host:5555: context canceled"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("WaitBoot took %v with cancelled context, want quick return", elapsed)
	}
	if calls := readArgLog(t, logPath); len(calls) != 0 {
		t.Fatalf("expected no adb invocations with cancelled context, got %v", calls)
	}
}

func TestWaitBootMissingBinary(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "missing-adb")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	err := (&Client{Binary: binary, Port: 5555}).WaitBoot(ctx, "host")
	if err == nil {
		t.Fatal("WaitBoot returned nil, want error")
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("missing binary error should not be a context error: %v", err)
	}
	if !strings.HasPrefix(err.Error(), "adb wait boot host:5555: ") {
		t.Fatalf("error = %q, want adb wait boot prefix", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("missing binary took %v, want immediate error", elapsed)
	}
}

func TestWaitBootConnectFailureRetriedUntilTimeout(t *testing.T) {
	body := `case "$1" in
  connect)
    printf "failed to connect to 'host:5555': Connection refused\n"
    ;;
  -s)
    printf '1\n'
    ;;
  *)
    exit 2
    ;;
esac`
	binary, logPath := makeFakeADB(t, body)

	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := (&Client{Binary: binary, Port: 5555}).WaitBoot(ctx, "host")
	if err == nil {
		t.Fatal("WaitBoot returned nil, want context deadline error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if want := "adb wait boot host:5555: context deadline exceeded"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("WaitBoot returned after %v, want wait until timeout", elapsed)
	}

	calls := readArgLog(t, logPath)
	if len(calls) < 2 {
		t.Fatalf("got %d calls %v, want at least 2 connect retries", len(calls), calls)
	}
	for i, call := range calls {
		if !slices.Equal(call, []string{"connect", "host:5555"}) {
			t.Fatalf("call %d args = %v, want [connect host:5555]", i, call)
		}
	}
}

func TestInstallSingleAPK(t *testing.T) {
	body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    if [ "$3" = "install" ]; then
      printf 'Performing Streamed Install\nSuccess\n'
    else
      printf 'unexpected command %s\n' "$3" >&2
      exit 2
    fi
    ;;
  *)
    exit 2
    ;;
esac`
	binary, logPath := makeFakeADB(t, body)
	client := &Client{Binary: binary, Port: 5555}

	if err := client.Install(context.Background(), "host", []string{"/tmp/app.apk"}); err != nil {
		t.Fatalf("Install returned error: %v", err)
	}

	want := [][]string{
		{"connect", "host:5555"},
		{"-s", "host:5555", "install", "-r", "/tmp/app.apk"},
	}
	got := readArgLog(t, logPath)
	if len(got) != len(want) {
		t.Fatalf("got calls %v, want %v", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestInstallMultipleAPKsPreservesOrder(t *testing.T) {
	body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    if [ "$3" = "install-multiple" ]; then
      printf 'Success\n'
    else
      printf 'unexpected command %s\n' "$3" >&2
      exit 2
    fi
    ;;
  *)
    exit 2
    ;;
esac`
	binary, logPath := makeFakeADB(t, body)
	client := &Client{Binary: binary, Port: 5555}

	apks := []string{"/tmp/base.apk", "/tmp/split_1.apk", "/tmp/split_2.apk"}
	if err := client.Install(context.Background(), "host", apks); err != nil {
		t.Fatalf("Install returned error: %v", err)
	}

	wantInstall := append([]string{"-s", "host:5555", "install-multiple", "-r"}, apks...)
	want := [][]string{
		{"connect", "host:5555"},
		wantInstall,
	}
	got := readArgLog(t, logPath)
	if len(got) != len(want) {
		t.Fatalf("got calls %v, want %v", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestInstallFailureOutput(t *testing.T) {
	tests := []struct {
		name   string
		output string
		exit   int
	}{
		{name: "failure marker", output: "Failure [INSTALL_FAILED_OLDER_SDK]", exit: 0},
		{name: "non-zero exit", output: "adb: failed to install app.apk", exit: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(`case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf '%%s\n' %s
    exit %d
    ;;
  *)
    exit 2
    ;;
esac`, shellQuote(tt.output), tt.exit)
			binary, _ := makeFakeADB(t, body)
			client := &Client{Binary: binary, Port: 5555}

			err := client.Install(context.Background(), "host", []string{"/tmp/app.apk"})
			if err == nil {
				t.Fatal("Install returned nil, want error")
			}
			if !strings.Contains(err.Error(), tt.output) {
				t.Fatalf("error = %q, want output %q included", err, tt.output)
			}
			if !strings.Contains(err.Error(), "adb install host:5555") {
				t.Fatalf("error = %q, want host context", err)
			}
		})
	}
}

func TestUninstall(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf 'Success\n'
    ;;
  *)
    exit 2
    ;;
esac`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		if err := client.Uninstall(context.Background(), "host", "com.example.app"); err != nil {
			t.Fatalf("Uninstall returned error: %v", err)
		}

		want := [][]string{
			{"connect", "host:5555"},
			{"-s", "host:5555", "uninstall", "com.example.app"},
		}
		got := readArgLog(t, logPath)
		if len(got) != len(want) {
			t.Fatalf("got calls %v, want %v", got, want)
		}
		for i := range want {
			if !slices.Equal(got[i], want[i]) {
				t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
			}
		}
	})

	t.Run("failure", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf 'Failure [DELETE_FAILED_INTERNAL_ERROR]\n'
    exit 1
    ;;
  *)
    exit 2
    ;;
esac`
		binary, _ := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		err := client.Uninstall(context.Background(), "host", "com.example.app")
		if err == nil {
			t.Fatal("Uninstall returned nil, want error")
		}
		if !strings.Contains(err.Error(), "Failure [DELETE_FAILED_INTERNAL_ERROR]") {
			t.Fatalf("error = %q, want output included", err)
		}
		if !strings.Contains(err.Error(), "com.example.app") {
			t.Fatalf("error = %q, want package context", err)
		}
	})
}

func TestPush(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf '1 file pushed, 0 skipped.\n'
    ;;
  *)
    exit 2
    ;;
esac`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}
		local := filepath.Join(t.TempDir(), "payload.bin")
		if err := os.WriteFile(local, []byte("data"), 0o644); err != nil {
			t.Fatalf("write local file: %v", err)
		}

		if err := client.Push(context.Background(), "host", local, "/data/local/tmp/payload.bin"); err != nil {
			t.Fatalf("Push returned error: %v", err)
		}

		want := [][]string{
			{"connect", "host:5555"},
			{"-s", "host:5555", "push", local, "/data/local/tmp/payload.bin"},
		}
		got := readArgLog(t, logPath)
		if len(got) != len(want) {
			t.Fatalf("got calls %v, want %v", got, want)
		}
		for i := range want {
			if !slices.Equal(got[i], want[i]) {
				t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
			}
		}
	})

	t.Run("missing local file", func(t *testing.T) {
		body := `printf 'unexpected adb invocation\n' >&2
exit 2`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}
		missing := filepath.Join(t.TempDir(), "does-not-exist.bin")

		err := client.Push(context.Background(), "host", missing, "/data/local/tmp/payload.bin")
		if err == nil {
			t.Fatal("Push returned nil, want error")
		}
		if !strings.Contains(err.Error(), "does-not-exist.bin") {
			t.Fatalf("error = %q, want local path included", err)
		}
		if calls := readArgLog(t, logPath); len(calls) != 0 {
			t.Fatalf("expected no adb invocations, got %v", calls)
		}
	})
}

func TestShell(t *testing.T) {
	t.Run("trimmed output", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf '  hello world \r\n'
    ;;
  *)
    exit 2
    ;;
esac`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		out, err := client.Shell(context.Background(), "host", "echo", "hello world")
		if err != nil {
			t.Fatalf("Shell returned error: %v", err)
		}
		if out != "hello world" {
			t.Fatalf("output = %q, want %q", out, "hello world")
		}

		want := [][]string{
			{"connect", "host:5555"},
			{"-s", "host:5555", "shell", "echo", "hello world"},
		}
		got := readArgLog(t, logPath)
		if len(got) != len(want) {
			t.Fatalf("got calls %v, want %v", got, want)
		}
		for i := range want {
			if !slices.Equal(got[i], want[i]) {
				t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
			}
		}
	})

	t.Run("non-zero exit", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf 'error: input/output error\n'
    exit 1
    ;;
  *)
    exit 2
    ;;
esac`
		binary, _ := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		out, err := client.Shell(context.Background(), "host", "echo", "hi")
		if err == nil {
			t.Fatal("Shell returned nil error, want error")
		}
		if out != "" {
			t.Fatalf("output = %q, want empty", out)
		}
		if !strings.Contains(err.Error(), "input/output error") {
			t.Fatalf("error = %q, want command output included", err)
		}
	})
}

func TestConnectFailureStopsOperation(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantOutput string
	}{
		{
			name: "non-connected output",
			body: `case "$1" in
  connect)
    printf "failed to connect to 'host:5555'\n"
    ;;
  *)
    exit 2
    ;;
esac`,
			wantOutput: "failed to connect",
		},
		{
			name: "connect exit error",
			body: `case "$1" in
  connect)
    printf 'error: cannot connect\n' >&2
    exit 1
    ;;
  *)
    exit 2
    ;;
esac`,
			wantOutput: "cannot connect",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binary, logPath := makeFakeADB(t, tt.body)
			client := &Client{Binary: binary, Port: 5555}

			_, err := client.Shell(context.Background(), "host", "echo", "hi")
			if err == nil {
				t.Fatal("Shell returned nil error, want connect failure")
			}
			if !strings.Contains(err.Error(), tt.wantOutput) {
				t.Fatalf("error = %q, want connect output included", err)
			}
			if !strings.Contains(err.Error(), "host:5555") {
				t.Fatalf("error = %q, want target context", err)
			}
			calls := readArgLog(t, logPath)
			if len(calls) != 1 || !slices.Equal(calls[0], []string{"connect", "host:5555"}) {
				t.Fatalf("got calls %v, want only connect", calls)
			}
		})
	}
}

func TestOperationsCancelledContext(t *testing.T) {
	body := `exit 99`
	binary, logPath := makeFakeADB(t, body)
	client := &Client{Binary: binary, Port: 5555}
	local := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(local, []byte("data"), 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	checks := []struct {
		name string
		op   func() error
	}{
		{name: "Install", op: func() error { return client.Install(ctx, "host", []string{"/tmp/app.apk"}) }},
		{name: "Uninstall", op: func() error { return client.Uninstall(ctx, "host", "com.example.app") }},
		{name: "Push", op: func() error { return client.Push(ctx, "host", local, "/data/local/tmp/payload.bin") }},
		{name: "Shell", op: func() error { _, err := client.Shell(ctx, "host", "echo", "hi"); return err }},
		{name: "Reverse", op: func() error { return client.Reverse(ctx, "host", "scrcpy_ab12", 27183) }},
		{name: "RemoveReverse", op: func() error { return client.RemoveReverse(ctx, "host", "scrcpy_ab12") }},
		{name: "StartShell", op: func() error { _, err := client.StartShell(ctx, "host", "echo", "hi"); return err }},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			err := check.op()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
		})
	}

	if calls := readArgLog(t, logPath); len(calls) != 0 {
		t.Fatalf("expected no adb invocations with cancelled context, got %v", calls)
	}
}

func TestReverse(t *testing.T) {
	body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    if [ "$3" = "reverse" ]; then
      printf '8080\n'
    else
      printf 'unexpected command %s\n' "$3" >&2
      exit 2
    fi
    ;;
  *)
    exit 2
    ;;
esac`
	binary, logPath := makeFakeADB(t, body)
	client := &Client{Binary: binary, Port: 5555}

	if err := client.Reverse(context.Background(), "host", "scrcpy_ab12", 27183); err != nil {
		t.Fatalf("Reverse returned error: %v", err)
	}

	want := [][]string{
		{"connect", "host:5555"},
		{"-s", "host:5555", "reverse", "localabstract:scrcpy_ab12", "tcp:27183"},
	}
	got := readArgLog(t, logPath)
	if len(got) != len(want) {
		t.Fatalf("got calls %v, want %v", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestReverseValidationDoesNotInvokeADB(t *testing.T) {
	body := `printf 'unexpected adb invocation\n' >&2
exit 2`
	binary, logPath := makeFakeADB(t, body)
	client := &Client{Binary: binary, Port: 5555}

	tests := []struct {
		name   string
		socket string
		port   int
	}{
		{name: "port zero", socket: "scrcpy_ab12", port: 0},
		{name: "port negative", socket: "scrcpy_ab12", port: -1},
		{name: "port too large", socket: "scrcpy_ab12", port: 65536},
		{name: "empty socket", socket: "", port: 27183},
		{name: "whitespace socket", socket: "  ", port: 27183},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := client.Reverse(context.Background(), "host", tt.socket, tt.port); err == nil {
				t.Fatal("Reverse returned nil, want validation error")
			}
		})
	}
	if calls := readArgLog(t, logPath); len(calls) != 0 {
		t.Fatalf("expected no adb invocations, got %v", calls)
	}
}

func TestReverseFailureIncludesOutput(t *testing.T) {
	body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf '  adb: error: cannot bind listener: Address already in use  \n' >&2
    exit 1
    ;;
  *)
    exit 2
    ;;
esac`
	binary, _ := makeFakeADB(t, body)
	client := &Client{Binary: binary, Port: 5555}

	err := client.Reverse(context.Background(), "host", "scrcpy_ab12", 27183)
	if err == nil {
		t.Fatal("Reverse returned nil, want error")
	}
	if !strings.Contains(err.Error(), "adb: error: cannot bind listener: Address already in use") {
		t.Fatalf("error = %q, want trimmed output included", err)
	}
	if strings.Contains(err.Error(), "  adb: error") {
		t.Fatalf("error = %q, want output trimmed", err)
	}
	if !strings.Contains(err.Error(), "host:5555") {
		t.Fatalf("error = %q, want target context", err)
	}
}

func TestRemoveReverse(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    if [ "$3" = "reverse" ] && [ "$4" = "--remove" ]; then
      printf 'removed\n'
    else
      printf 'unexpected command %s %s\n' "$3" "$4" >&2
      exit 2
    fi
    ;;
  *)
    exit 2
    ;;
esac`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		if err := client.RemoveReverse(context.Background(), "host", "scrcpy_ab12"); err != nil {
			t.Fatalf("RemoveReverse returned error: %v", err)
		}

		want := [][]string{
			{"connect", "host:5555"},
			{"-s", "host:5555", "reverse", "--remove", "localabstract:scrcpy_ab12"},
		}
		got := readArgLog(t, logPath)
		if len(got) != len(want) {
			t.Fatalf("got calls %v, want %v", got, want)
		}
		for i := range want {
			if !slices.Equal(got[i], want[i]) {
				t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
			}
		}
	})

	t.Run("empty socket does not invoke adb", func(t *testing.T) {
		body := `printf 'unexpected adb invocation\n' >&2
exit 2`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		if err := client.RemoveReverse(context.Background(), "host", ""); err == nil {
			t.Fatal("RemoveReverse returned nil, want validation error")
		}
		if calls := readArgLog(t, logPath); len(calls) != 0 {
			t.Fatalf("expected no adb invocations, got %v", calls)
		}
	})

	t.Run("failure includes output", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf 'error: listener not found\n'
    exit 1
    ;;
  *)
    exit 2
    ;;
esac`
		binary, _ := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		err := client.RemoveReverse(context.Background(), "host", "scrcpy_ab12")
		if err == nil {
			t.Fatal("RemoveReverse returned nil, want error")
		}
		if !strings.Contains(err.Error(), "error: listener not found") {
			t.Fatalf("error = %q, want output included", err)
		}
		if !strings.Contains(err.Error(), "host:5555") {
			t.Fatalf("error = %q, want target context", err)
		}
	})
}

func TestStartShell(t *testing.T) {
	t.Run("passes args and waits for success", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    if [ "$3" != "shell" ]; then
      printf 'unexpected command %s\n' "$3" >&2
      exit 2
    fi
    exit 0
    ;;
  *)
    exit 2
    ;;
esac`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}
		args := []string{"app_process", "/", "com.genymobile.scrcpy.Server", "2.4", "tunnel_forward=false", "scid=ab12"}

		proc, err := client.StartShell(context.Background(), "host", args...)
		if err != nil {
			t.Fatalf("StartShell returned error: %v", err)
		}
		if proc == nil {
			t.Fatal("StartShell returned nil Process")
		}
		if err := proc.Wait(); err != nil {
			t.Fatalf("Process.Wait returned error: %v", err)
		}

		wantShell := append([]string{"-s", "host:5555", "shell"}, args...)
		want := [][]string{
			{"connect", "host:5555"},
			wantShell,
		}
		got := readArgLog(t, logPath)
		if len(got) != len(want) {
			t.Fatalf("got calls %v, want %v", got, want)
		}
		for i := range want {
			if !slices.Equal(got[i], want[i]) {
				t.Fatalf("call %d args = %v, want %v", i, got[i], want[i])
			}
		}
	})

	t.Run("wait reports non-zero exit code", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf 'connected to host:5555\n'
    ;;
  -s)
    printf 'fatal shell error\n' >&2
    exit 7
    ;;
  *)
    exit 2
    ;;
esac`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		proc, err := client.StartShell(context.Background(), "host", "app_process", "/", "com.genymobile.scrcpy.Server")
		if err != nil {
			t.Fatalf("StartShell returned error: %v", err)
		}
		waitErr := proc.Wait()
		if waitErr == nil {
			t.Fatal("Process.Wait returned nil, want non-zero exit error")
		}
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			t.Fatalf("Wait error = %v, want *exec.ExitError", waitErr)
		}
		if exitErr.ExitCode() != 7 {
			t.Fatalf("exit code = %d, want 7", exitErr.ExitCode())
		}
		if calls := readArgLog(t, logPath); len(calls) != 2 {
			t.Fatalf("got calls %v, want 2 calls", calls)
		}
	})

	t.Run("missing binary", func(t *testing.T) {
		binary := filepath.Join(t.TempDir(), "missing-adb")
		client := &Client{Binary: binary, Port: 5555}

		proc, err := client.StartShell(context.Background(), "host", "echo", "hi")
		if err == nil {
			t.Fatal("StartShell returned nil error, want missing binary error")
		}
		if proc != nil {
			t.Fatalf("StartShell returned process %v, want nil", proc)
		}
		if !strings.Contains(err.Error(), "adb shell host:5555") {
			t.Fatalf("error = %q, want adb shell context", err)
		}
	})

	t.Run("connect required before starting shell", func(t *testing.T) {
		body := `case "$1" in
  connect)
    printf "failed to connect to 'host:5555'\n"
    ;;
  *)
    exit 2
    ;;
esac`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		proc, err := client.StartShell(context.Background(), "host", "echo", "hi")
		if err == nil {
			t.Fatal("StartShell returned nil error, want connect failure")
		}
		if proc != nil {
			t.Fatalf("StartShell returned process %v, want nil", proc)
		}
		if !strings.Contains(err.Error(), "failed to connect") {
			t.Fatalf("error = %q, want connect output included", err)
		}
		calls := readArgLog(t, logPath)
		if len(calls) != 1 || !slices.Equal(calls[0], []string{"connect", "host:5555"}) {
			t.Fatalf("got calls %v, want only connect", calls)
		}
	})

	t.Run("empty args does not invoke adb", func(t *testing.T) {
		body := `printf 'unexpected adb invocation\n' >&2
exit 2`
		binary, logPath := makeFakeADB(t, body)
		client := &Client{Binary: binary, Port: 5555}

		proc, err := client.StartShell(context.Background(), "host")
		if err == nil {
			t.Fatal("StartShell returned nil error, want validation error")
		}
		if proc != nil {
			t.Fatalf("StartShell returned process %v, want nil", proc)
		}
		if calls := readArgLog(t, logPath); len(calls) != 0 {
			t.Fatalf("expected no adb invocations, got %v", calls)
		}
	})
}
