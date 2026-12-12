package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	ErrADBNotFound = errors.New("transport: adb executable not found")
	ErrNoADBDevice = errors.New("transport: no online Android device detected via adb")
)

// ADBDevice describes a device reported by `adb devices -l`.
type ADBDevice struct {
	Serial  string
	State   string
	Product string
	Model   string
	Device  string
}

type adbExecFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// ADBHelper manages cross-platform `adb reverse` tunnels for USB TCP-only audio mode.
type ADBHelper struct {
	adbPath string
	execFn  adbExecFunc
}

// NewADBHelper creates an ADB helper. If adbPath is empty, it locates `adb` in PATH
// or common Android SDK platform-tools directories across Windows, macOS, and Linux.
func NewADBHelper(adbPath string) *ADBHelper {
	if adbPath == "" {
		adbPath = findADBExecutable()
	}
	return &ADBHelper{
		adbPath: adbPath,
		execFn:  defaultADBExec,
	}
}

func defaultADBExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.Bytes(), err
}

// Path returns the resolved path to the adb binary, or empty string if unavailable.
func (h *ADBHelper) Path() string {
	return h.adbPath
}

// Available reports whether an adb executable was found.
func (h *ADBHelper) Available() bool {
	return h.adbPath != ""
}

// ListDevices returns all devices listed by `adb devices -l`.
func (h *ADBHelper) ListDevices(ctx context.Context) ([]ADBDevice, error) {
	if h.adbPath == "" {
		return nil, ErrADBNotFound
	}
	out, err := h.execFn(ctx, h.adbPath, "devices", "-l")
	if err != nil {
		return nil, fmt.Errorf("transport: adb devices failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return parseADBDevices(string(out)), nil
}

// ListOnlineDevices returns only authorized, online devices (state == "device").
func (h *ADBHelper) ListOnlineDevices(ctx context.Context) ([]ADBDevice, error) {
	all, err := h.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	online := make([]ADBDevice, 0, len(all))
	for _, d := range all {
		if d.State == "device" {
			online = append(online, d)
		}
	}
	return online, nil
}

// SetupReverse configures `adb [-s serial] reverse tcp:<remotePort> tcp:<localPort>`.
func (h *ADBHelper) SetupReverse(ctx context.Context, serial string, remotePort, localPort int) error {
	if h.adbPath == "" {
		return ErrADBNotFound
	}
	if remotePort <= 0 || localPort <= 0 {
		return fmt.Errorf("transport: invalid reverse ports remote=%d local=%d", remotePort, localPort)
	}
	args := make([]string, 0, 5)
	if serial != "" {
		args = append(args, "-s", serial)
	}
	args = append(args, "reverse", fmt.Sprintf("tcp:%d", remotePort), fmt.Sprintf("tcp:%d", localPort))
	out, err := h.execFn(ctx, h.adbPath, args...)
	if err != nil {
		return fmt.Errorf("transport: adb reverse failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// RemoveReverse removes a previously created reverse tunnel for remotePort.
func (h *ADBHelper) RemoveReverse(ctx context.Context, serial string, remotePort int) error {
	if h.adbPath == "" {
		return ErrADBNotFound
	}
	args := make([]string, 0, 5)
	if serial != "" {
		args = append(args, "-s", serial)
	}
	args = append(args, "reverse", "--remove", fmt.Sprintf("tcp:%d", remotePort))
	out, err := h.execFn(ctx, h.adbPath, args...)
	if err != nil {
		return fmt.Errorf("transport: adb reverse --remove failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// RemoveAllReverses clears all reverse tunnels on the target device.
func (h *ADBHelper) RemoveAllReverses(ctx context.Context, serial string) error {
	if h.adbPath == "" {
		return ErrADBNotFound
	}
	args := make([]string, 0, 4)
	if serial != "" {
		args = append(args, "-s", serial)
	}
	args = append(args, "reverse", "--remove-all")
	out, err := h.execFn(ctx, h.adbPath, args...)
	if err != nil {
		return fmt.Errorf("transport: adb reverse --remove-all failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// SetupTunnel detects an online device (if serial is empty), establishes
// `adb reverse tcp:<port> tcp:<port>`, and returns the selected device serial
// along with a cleanup function that tears down the reverse tunnel.
func (h *ADBHelper) SetupTunnel(ctx context.Context, serial string, port int) (string, func() error, error) {
	if serial == "" {
		online, err := h.ListOnlineDevices(ctx)
		if err != nil {
			return "", nil, err
		}
		if len(online) == 0 {
			return "", nil, ErrNoADBDevice
		}
		serial = online[0].Serial
	}
	if err := h.SetupReverse(ctx, serial, port, port); err != nil {
		return "", nil, err
	}
	cleanup := func() error {
		return h.RemoveReverse(context.Background(), serial, port)
	}
	return serial, cleanup, nil
}

func parseADBDevices(output string) []ADBDevice {
	lines := strings.Split(output, "\n")
	devices := make([]ADBDevice, 0)
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "List of devices") || strings.HasPrefix(line, "*") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		dev := ADBDevice{
			Serial: fields[0],
			State:  fields[1],
		}
		for _, tok := range fields[2:] {
			if k, v, ok := strings.Cut(tok, ":"); ok {
				switch k {
				case "product":
					dev.Product = v
				case "model":
					dev.Model = v
				case "device":
					dev.Device = v
				}
			}
		}
		devices = append(devices, dev)
	}
	return devices
}

func findADBExecutable() string {
	binName := "adb"
	if runtime.GOOS == "windows" {
		binName = "adb.exe"
	}
	if p, err := exec.LookPath(binName); err == nil {
		return p
	}

	var candidates []string
	for _, envVar := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if root := os.Getenv(envVar); root != "" {
			candidates = append(candidates, filepath.Join(root, "platform-tools", binName))
		}
	}

	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			candidates = append(candidates, filepath.Join(localAppData, "Android", "Sdk", "platform-tools", binName))
		}
	case "darwin":
		if home != "" {
			candidates = append(candidates, filepath.Join(home, "Library", "Android", "sdk", "platform-tools", binName))
		}
	default:
		if home != "" {
			candidates = append(candidates, filepath.Join(home, "Android", "Sdk", "platform-tools", binName))
		}
	}

	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}
