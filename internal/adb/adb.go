// Package adb runs the ADB client to connect to a Redroid instance and wait for
// Android to finish booting.
package adb

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBinary = "adb"
	defaultPort   = 5555
	pollInterval  = 500 * time.Millisecond
)

// Client runs the ADB binary against the given host and port.
type Client struct {
	Binary string
	Port   int
}

// Process represents a started adb process; the caller decides when to wait for
// it or terminate it.
type Process interface {
	Wait() error
	Kill() error
}

// cmdProcess adapts an *exec.Cmd to Process, because the command itself does
// not expose Kill directly.
type cmdProcess struct {
	cmd *exec.Cmd
}

func (p *cmdProcess) Wait() error {
	return p.cmd.Wait()
}

func (p *cmdProcess) Kill() error {
	return p.cmd.Process.Kill()
}

// New creates a client with the given binary. If binary is empty, "adb" is
// used and the default port is 5555.
func New(binary string) *Client {
	if binary == "" {
		binary = defaultBinary
	}
	return &Client{Binary: binary, Port: defaultPort}
}

func (c *Client) binary() string {
	if c != nil && c.Binary != "" {
		return c.Binary
	}
	return defaultBinary
}

func (c *Client) port() int {
	if c != nil && c.Port > 0 {
		return c.Port
	}
	return defaultPort
}

func (c *Client) target(host string) string {
	return net.JoinHostPort(host, strconv.Itoa(c.port()))
}

// connect runs "adb connect" and returns the trimmed output.
func (c *Client) connect(ctx context.Context, target string) (string, error) {
	out, err := c.run(ctx, "connect", target)
	return strings.TrimSpace(string(out)), err
}

func (c *Client) ensureConnected(ctx context.Context, target string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("adb connect %s: %w", target, err)
	}
	out, err := c.connect(ctx, target)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("adb connect %s: %w", target, ctxErr)
	}
	if err != nil {
		return fmt.Errorf("adb connect %s: %w: %s", target, err, out)
	}
	if !strings.Contains(strings.ToLower(out), "connected to") {
		return fmt.Errorf("adb connect %s: not connected: %s", target, out)
	}
	return nil
}

// WaitBoot connects to ADB on the given host and polls the sys.boot_completed
// property until Android finishes booting or the context is canceled.
func (c *Client) WaitBoot(ctx context.Context, host string) error {
	target := c.target(host)
	wrap := func(err error) error {
		return fmt.Errorf("adb wait boot %s: %w", target, err)
	}

	if err := ctx.Err(); err != nil {
		return wrap(err)
	}

	connected := false
	for {
		if err := ctx.Err(); err != nil {
			return wrap(err)
		}

		if !connected {
			out, err := c.connect(ctx, target)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return wrap(ctxErr)
			}
			if err != nil && !isExitError(err) {
				return wrap(err)
			}
			if strings.Contains(strings.ToLower(out), "connected to") {
				connected = true
			} else {
				if err := wait(ctx, pollInterval); err != nil {
					return wrap(err)
				}
				continue
			}
		}

		out, err := c.run(ctx, "-s", target, "shell", "getprop", "sys.boot_completed")
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return wrap(ctxErr)
		}
		if err := wait(ctx, pollInterval); err != nil {
			return wrap(err)
		}
	}
}

// Install installs one or more APKs on the given device.
func (c *Client) Install(ctx context.Context, host string, apkPaths []string) error {
	target := c.target(host)
	if len(apkPaths) == 0 {
		return fmt.Errorf("adb install %s: at least one APK path is required", target)
	}
	for _, p := range apkPaths {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("adb install %s: APK path must not be empty", target)
		}
	}
	if err := c.ensureConnected(ctx, target); err != nil {
		return fmt.Errorf("adb install %s: %w", target, err)
	}

	args := []string{"-s", target}
	if len(apkPaths) == 1 {
		args = append(args, "install", "-r", apkPaths[0])
	} else {
		args = append(args, "install-multiple", "-r")
		args = append(args, apkPaths...)
	}

	out, err := c.run(ctx, args...)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("adb install %s: %w", target, ctxErr)
	}
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("adb install %s %s: %w: %s", target, strings.Join(apkPaths, " "), err, trimmed)
	}
	if containsInstallFailure(trimmed) || !strings.Contains(trimmed, "Success") {
		return fmt.Errorf("adb install %s %s: install failed: %s", target, strings.Join(apkPaths, " "), trimmed)
	}
	return nil
}

// Uninstall removes the given package from the device.
func (c *Client) Uninstall(ctx context.Context, host, packageName string) error {
	target := c.target(host)
	if strings.TrimSpace(packageName) == "" {
		return fmt.Errorf("adb uninstall %s: package name must not be empty", target)
	}
	if err := c.ensureConnected(ctx, target); err != nil {
		return fmt.Errorf("adb uninstall %s %s: %w", target, packageName, err)
	}

	out, err := c.run(ctx, "-s", target, "uninstall", packageName)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("adb uninstall %s %s: %w", target, packageName, ctxErr)
	}
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("adb uninstall %s %s: %w: %s", target, packageName, err, trimmed)
	}
	if !strings.Contains(trimmed, "Success") {
		return fmt.Errorf("adb uninstall %s %s: uninstall failed: %s", target, packageName, trimmed)
	}
	return nil
}

// Pull copies a file from the device to the local host.
func (c *Client) Pull(ctx context.Context, host, remotePath, localPath string) error {
	target := c.target(host)
	if strings.TrimSpace(remotePath) == "" || strings.TrimSpace(localPath) == "" {
		return fmt.Errorf("adb pull %s: remote and local paths are required", target)
	}
	if err := c.ensureConnected(ctx, target); err != nil {
		return fmt.Errorf("adb pull %s %s -> %s: %w", target, remotePath, localPath, err)
	}
	out, err := c.run(ctx, "-s", target, "pull", remotePath, localPath)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("adb pull %s %s -> %s: %w", target, remotePath, localPath, ctxErr)
	}
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("adb pull %s %s -> %s: %w: %s", target, remotePath, localPath, err, trimmed)
	}
	return nil
}

// Push copies a local file to the device.
func (c *Client) Push(ctx context.Context, host, localPath, remotePath string) error {
	target := c.target(host)
	if strings.TrimSpace(localPath) == "" || strings.TrimSpace(remotePath) == "" {
		return fmt.Errorf("adb push %s: local and remote paths are required", target)
	}
	if _, err := os.Stat(localPath); err != nil {
		return fmt.Errorf("adb push %s %s -> %s: %w", target, localPath, remotePath, err)
	}
	if err := c.ensureConnected(ctx, target); err != nil {
		return fmt.Errorf("adb push %s %s -> %s: %w", target, localPath, remotePath, err)
	}

	out, err := c.run(ctx, "-s", target, "push", localPath, remotePath)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("adb push %s %s -> %s: %w", target, localPath, remotePath, ctxErr)
	}
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("adb push %s %s -> %s: %w: %s", target, localPath, remotePath, err, trimmed)
	}
	return nil
}

// Reverse creates an adb reverse tunnel from the host to a device
// localabstract socket.
func (c *Client) Reverse(ctx context.Context, host, socketName string, port int) error {
	target := c.target(host)
	if strings.TrimSpace(socketName) == "" {
		return fmt.Errorf("adb reverse %s: socket name must not be empty", target)
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("adb reverse %s: port %d must be between 1 and 65535", target, port)
	}
	if err := c.ensureConnected(ctx, target); err != nil {
		return fmt.Errorf("adb reverse %s %s: %w", target, socketName, err)
	}

	out, err := c.run(ctx, "-s", target, "reverse", "localabstract:"+socketName, "tcp:"+strconv.Itoa(port))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("adb reverse %s %s: %w", target, socketName, ctxErr)
	}
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("adb reverse %s localabstract:%s tcp:%d: %w: %s", target, socketName, port, err, trimmed)
	}
	return nil
}

// RemoveReverse removes a previously created adb reverse tunnel.
func (c *Client) RemoveReverse(ctx context.Context, host, socketName string) error {
	target := c.target(host)
	if strings.TrimSpace(socketName) == "" {
		return fmt.Errorf("adb reverse --remove %s: socket name must not be empty", target)
	}
	if err := c.ensureConnected(ctx, target); err != nil {
		return fmt.Errorf("adb reverse --remove %s %s: %w", target, socketName, err)
	}

	out, err := c.run(ctx, "-s", target, "reverse", "--remove", "localabstract:"+socketName)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("adb reverse --remove %s %s: %w", target, socketName, ctxErr)
	}
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("adb reverse --remove %s localabstract:%s: %w: %s", target, socketName, err, trimmed)
	}
	return nil
}

// StartShell starts a command on the device and returns the process without
// waiting for it. The caller owns calling Wait or Kill.
func (c *Client) StartShell(ctx context.Context, host string, args ...string) (Process, error) {
	target := c.target(host)
	if len(args) == 0 {
		return nil, fmt.Errorf("adb shell %s: at least one command argument is required", target)
	}
	if err := c.ensureConnected(ctx, target); err != nil {
		return nil, fmt.Errorf("adb shell %s %s: %w", target, strings.Join(args, " "), err)
	}

	cmdArgs := append([]string{"-s", target, "shell"}, args...)
	cmd := exec.CommandContext(ctx, c.binary(), cmdArgs...)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("adb shell %s %s: %w", target, strings.Join(args, " "), err)
	}
	return &cmdProcess{cmd: cmd}, nil
}

// Shell runs a command on the device and returns the trimmed output.
func (c *Client) Shell(ctx context.Context, host string, args ...string) (string, error) {
	target := c.target(host)
	if len(args) == 0 {
		return "", fmt.Errorf("adb shell %s: at least one command argument is required", target)
	}
	if err := c.ensureConnected(ctx, target); err != nil {
		return "", fmt.Errorf("adb shell %s: %w", target, err)
	}

	cmdArgs := append([]string{"-s", target, "shell"}, args...)
	out, err := c.run(ctx, cmdArgs...)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", fmt.Errorf("adb shell %s %s: %w", target, strings.Join(args, " "), ctxErr)
	}
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("adb shell %s %s: %w: %s", target, strings.Join(args, " "), err, trimmed)
	}
	return trimmed, nil
}

func containsInstallFailure(out string) bool {
	lower := strings.ToLower(out)
	return strings.Contains(lower, "failure") ||
		strings.Contains(lower, "install_failed") ||
		strings.Contains(lower, "error")
}

func (c *Client) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.binary(), args...)
	return cmd.CombinedOutput()
}

func isExitError(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr)
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
