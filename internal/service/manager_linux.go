//go:build linux && !android

package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// OOMPolicy=continue: systemd's default ends the whole unit when the kernel
// kills any process in it, so one oversized agent would take every session down.
const linuxUnitTemplate = `[Unit]
Description=Ferngeist daemon

[Service]
Type=simple
WorkingDirectory=%s
EnvironmentFile=%s
EnvironmentFile=-%s
ExecStart="%s" daemon run
Restart=on-failure
RestartSec=2
OOMPolicy=continue

[Install]
WantedBy=default.target
`

type linuxManager struct{}

// Linux picks its service manager at runtime, not by build tag: both managers
// compile into the same Linux binary, and which one is real depends on the
// booted host. systemd wins when both tools exist (a systemd host with the
// openrc package installed is still systemd). A host with neither keeps the
// systemd manager, whose ensureSystemctlAvailable error names the missing tool.
var linuxInitSystem = detectLinuxInitSystem

const (
	initSystemd = "systemd"
	initOpenRC  = "openrc"
)

// initToolDirs are where init-system tools live, in preference order. Detection
// cannot trust the invoking shell's PATH: Alpine ships rc-service, rc-update and
// supervise-daemon in /sbin, and a minimal PATH (or a sudo secure_path without
// /sbin) hides them, which made install report a missing systemctl on a host
// that has OpenRC.
var initToolDirs = []string{"/sbin", "/usr/sbin", "/usr/local/sbin", "/bin", "/usr/bin", "/usr/local/bin"}

// findInitTool resolves name from PATH and then the standard directories,
// returning an absolute path so callers exec the tool they detected.
func findInitTool(name string) (string, bool) {
	if path, err := exec.LookPath(name); err == nil {
		return path, true
	}
	for _, dir := range initToolDirs {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

func detectLinuxInitSystem() string {
	if _, ok := findInitTool("systemctl"); ok {
		return initSystemd
	}
	if _, ok := findInitTool("rc-service"); ok {
		return initOpenRC
	}
	return ""
}

func newOSManager() Manager {
	if linuxInitSystem() == initOpenRC {
		return &openrcManager{}
	}
	return &linuxManager{}
}

func (m *linuxManager) Install(options InstallOptions) error {
	options = NormalizeInstallOptions(options)
	if err := ValidateInstallOptions(options); err != nil {
		return err
	}
	if err := m.ensureSystemctlAvailable(); err != nil {
		return err
	}

	paths, err := resolveLinuxPaths()
	if err != nil {
		return err
	}

	if err := mkdirLinuxState(paths); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(paths.unitPath), 0o755); err != nil {
		return fmt.Errorf("create systemd user directory: %w", err)
	}

	// A reinstall with a different binary must stop the running daemon first:
	// the old process holds targetPath open for execution, and Linux refuses
	// to overwrite an executing file (ETXTBSY). Best-effort — a fresh install
	// or stopped service makes stop a no-op. systemd reports a unit it has
	// never loaded as "Unit ferngeist-gateway.service not loaded.", which is
	// exactly the fresh-install case and must not abort the install. The
	// daemon is brought back by the enable --now below.
	if err := m.systemctl("stop", linuxUnitName); err != nil {
		if !isSystemctlUnitMissing(err) {
			return err
		}
	}

	if err := installLinuxFiles(paths, options); err != nil {
		// The stop above left the old service down; bring it back (best-effort).
		_ = m.systemctl("start", linuxUnitName)
		return err
	}

	if err := m.systemctl("daemon-reload"); err != nil {
		return err
	}
	// The service is stopped here, so `enable --now` starts the new binary;
	// a further restart would only kill the daemon while it initializes.
	if err := m.systemctl("enable", "--now", linuxUnitName); err != nil {
		return err
	}
	ensureLinger()

	return nil
}

func installLinuxFiles(paths linuxPaths, options InstallOptions) error {
	written, err := writeLinuxServiceFiles(paths, options)
	if err != nil {
		return err
	}
	return writeLinuxUnitFile(written)
}

// writeLinuxServiceFiles installs everything but the init-system unit: the
// service binary (left in place when a package manager owns it), the env
// file both Linux managers load, and the recorded install options.
func writeLinuxServiceFiles(paths linuxPaths, options InstallOptions) (linuxPaths, error) {
	execPath, err := serviceExecutable(paths.binaryPath)
	if err != nil {
		return paths, err
	}
	paths.execPath = execPath
	return paths, writeLinuxServiceSettings(paths, options)
}

func writeLinuxServiceSettings(paths linuxPaths, options InstallOptions) error {
	if err := writeLinuxEnvFile(paths, options); err != nil {
		return err
	}
	return saveInstallOptions(paths.configDir, options)
}

// mkdirLinuxState creates the state tree both Linux managers install into.
func mkdirLinuxState(paths linuxPaths) error {
	dirs := []struct {
		path string
		what string
	}{
		{paths.rootDir, "root"},
		{paths.binDir, "bin"},
		{paths.configDir, "config"},
		{paths.logDir, "log"},
		{paths.managedBinDir, "managed bin"},
		{filepath.Dir(paths.dbPath), "state db"},
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir.path, 0o755); err != nil {
			return fmt.Errorf("create service %s directory: %w", dir.what, err)
		}
	}
	return nil
}

// ensureLinger makes the user manager outlive logins so the gateway runs at
// boot and after logout. Best-effort: enabling linger can need polkit rights,
// and the CLI prints a hint when it is still off.
func ensureLinger() {
	out, err := exec.Command("loginctl", "show-user", strconv.Itoa(os.Getuid()), "--property=Linger", "--value").Output()
	if err != nil || strings.TrimSpace(string(out)) != "no" {
		return
	}
	_ = exec.Command("loginctl", "enable-linger").Run()
}

func (m *linuxManager) LogDir() (string, error) {
	paths, err := resolveLinuxPaths()
	return paths.logDir, err
}

func (m *linuxManager) SavedInstallOptions() (InstallOptions, bool) {
	paths, err := resolveLinuxPaths()
	if err != nil {
		return InstallOptions{}, false
	}
	return loadInstallOptions(paths.configDir)
}

func (m *linuxManager) Uninstall(purge bool) error {
	if err := m.ensureSystemctlAvailable(); err != nil {
		return err
	}

	paths, err := resolveLinuxPaths()
	if err != nil {
		return err
	}

	if err := m.systemctl("disable", "--now", linuxUnitName); err != nil {
		if !isSystemctlUnitMissing(err) {
			return err
		}
	}

	if err := os.Remove(paths.unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove systemd unit: %w", err)
	}

	if err := m.systemctl("daemon-reload"); err != nil {
		return err
	}

	if purge {
		if err := os.RemoveAll(paths.rootDir); err != nil {
			return fmt.Errorf("purge service data: %w", err)
		}
	}

	return nil
}

func (m *linuxManager) Start() error {
	if err := m.ensureSystemctlAvailable(); err != nil {
		return err
	}
	if err := m.ensureInstalled(); err != nil {
		return err
	}
	return m.systemctl("start", linuxUnitName)
}

func (m *linuxManager) Stop() error {
	if err := m.ensureSystemctlAvailable(); err != nil {
		return err
	}
	if err := m.ensureInstalled(); err != nil {
		return err
	}
	return m.systemctl("stop", linuxUnitName)
}

func (m *linuxManager) Restart() error {
	if err := m.ensureSystemctlAvailable(); err != nil {
		return err
	}
	if err := m.ensureInstalled(); err != nil {
		return err
	}
	return m.systemctl("restart", linuxUnitName)
}

func (m *linuxManager) Status() (Status, error) {
	if err := m.ensureSystemctlAvailable(); err != nil {
		return Status{}, err
	}

	out, err := m.systemctlOutput("show", linuxUnitName, "--property=LoadState,ActiveState,SubState,UnitFileState", "--value")
	if err != nil {
		if isSystemctlUnitMissing(err) {
			paths, pathErr := resolveLinuxPaths()
			if pathErr != nil {
				return Status{}, pathErr
			}
			return Status{Installed: false, UnitPath: paths.unitPath}, nil
		}
		return Status{}, err
	}

	paths, pathErr := resolveLinuxPaths()
	if pathErr != nil {
		return Status{}, pathErr
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")
	status := Status{Installed: true, UnitPath: paths.unitPath}
	if len(lines) > 0 {
		status.LoadState = strings.TrimSpace(lines[0])
	}
	if len(lines) > 1 {
		status.ActiveState = strings.TrimSpace(lines[1])
	}
	if len(lines) > 2 {
		status.SubState = strings.TrimSpace(lines[2])
	}
	if len(lines) > 3 {
		status.UnitFileState = strings.TrimSpace(lines[3])
	}

	if strings.EqualFold(status.LoadState, "not-found") {
		status.Installed = false
	}

	return status, nil
}

func (m *linuxManager) ensureSystemctlAvailable() error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return fmt.Errorf("%w: systemctl is not available", ErrServiceUnsupportedConfig)
	}

	cmd := exec.Command("systemctl", "--user", "show-environment")
	if out, err := cmd.CombinedOutput(); err != nil {
		message := strings.TrimSpace(string(out))
		if message == "" {
			message = err.Error()
		}
		return fmt.Errorf("%w: %s", ErrServiceUnsupportedConfig, message)
	}

	return nil
}

func (m *linuxManager) ensureInstalled() error {
	status, err := m.Status()
	if err != nil {
		return err
	}
	if !status.Installed {
		return ErrServiceNotInstalled
	}
	return nil
}

func (m *linuxManager) systemctl(args ...string) error {
	_, err := m.systemctlOutput(args...)
	return err
}

func (m *linuxManager) systemctlOutput(args ...string) (string, error) {
	cmd := exec.Command("systemctl", append([]string{"--user"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(out))
		if message == "" {
			message = err.Error()
		}
		return "", newSystemctlError(args, linuxUnitName, message)
	}
	return string(out), nil
}

type linuxPaths struct {
	rootDir       string
	binDir        string
	configDir     string
	logDir        string
	managedBinDir string
	dbPath        string
	binaryPath    string
	execPath      string // what the unit runs: binaryPath or a stableExecutable
	envPath       string
	overridePath  string
	unitPath      string
}

func resolveLinuxPaths() (linuxPaths, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return linuxPaths{}, fmt.Errorf("resolve user home directory: %w", err)
	}
	return linuxPathsForHome(home), nil
}

// linuxPathsForHome lays out the Linux state tree under the given home. The
// systemd user unit lives under ~/.config; the OpenRC manager derives its
// script path from /etc instead, but shares everything else from here.
func linuxPathsForHome(home string) linuxPaths {
	rootDir := filepath.Join(home, ".local", "share", "ferngeist-gateway")

	return linuxPaths{
		rootDir:       rootDir,
		binDir:        filepath.Join(rootDir, "bin"),
		configDir:     filepath.Join(rootDir, "config"),
		logDir:        filepath.Join(rootDir, "logs"),
		managedBinDir: filepath.Join(rootDir, "managed-bin"),
		dbPath:        filepath.Join(rootDir, "ferngeist-gateway.db"),
		binaryPath:    filepath.Join(rootDir, "bin", "ferngeist-gateway"),
		execPath:      filepath.Join(rootDir, "bin", "ferngeist-gateway"),
		envPath:       filepath.Join(rootDir, "config", "daemon.env"),
		overridePath:  filepath.Join(rootDir, "config", "daemon.override.env"),
		unitPath:      filepath.Join(home, ".config", "systemd", "user", linuxUnitName),
	}
}

func writeLinuxEnvFile(paths linuxPaths, options InstallOptions) error {
	path, err := servicePath(paths.configDir)
	if err != nil {
		return err
	}
	options = NormalizeInstallOptions(options)
	listenAddr := ListenAddr(options)
	enableLAN := "0"
	if !isLoopbackHost(options.Host) {
		enableLAN = "1"
	}

	lines := []string{
		"FERNGEIST_GATEWAY_LISTEN_ADDR=" + listenAddr,
		"FERNGEIST_GATEWAY_ENABLE_LAN=" + enableLAN,
		`FERNGEIST_GATEWAY_STATE_DB="` + escapeShellQuoted(paths.dbPath) + `"`,
		`FERNGEIST_GATEWAY_LOG_DIR="` + escapeShellQuoted(paths.logDir) + `"`,
		`FERNGEIST_GATEWAY_MANAGED_BIN_DIR="` + escapeShellQuoted(paths.managedBinDir) + `"`,
	}
	if path != "" {
		// Double-quoted values preserve whitespace and are literal in both
		// systemd's EnvironmentFile parser and OpenRC's child shell.
		lines = append(lines, `PATH="`+escapeShellQuoted(path)+`"`)
	}
	xdg, err := serviceXDG(paths.configDir)
	if err != nil {
		return err
	}
	for _, v := range xdg.vars() {
		if *v.value != "" {
			lines = append(lines, v.key+`="`+escapeShellQuoted(*v.value)+`"`)
		}
	}
	// A persisted remote URL must not survive into a LAN-only service: it
	// would otherwise keep advertising the old tailnet URL.
	if includePublicURL(options) {
		lines = append(lines, "FERNGEIST_GATEWAY_PUBLIC_BASE_URL="+options.PublicURL)
	}
	if remoteModeRequested(options.TailscaleMode) {
		lines = append(lines, "FERNGEIST_GATEWAY_TAILSCALE_MODE="+options.TailscaleMode)
	}
	lines = append(lines, "")

	content := strings.Join(lines, "\n")

	if err := os.WriteFile(paths.envPath, []byte(content), 0o644); err != nil {
		return fmt.Errorf("write service environment file: %w", err)
	}

	return nil
}

func writeLinuxUnitFile(paths linuxPaths) error {
	unitBody := fmt.Sprintf(
		linuxUnitTemplate,
		escapeSystemdValue(paths.rootDir),
		escapeSystemdValue(paths.envPath),
		escapeSystemdValue(paths.overridePath),
		escapeSystemdExecArg(paths.execPath),
	)

	if err := os.WriteFile(paths.unitPath, []byte(unitBody), 0o644); err != nil {
		return fmt.Errorf("write systemd unit file: %w", err)
	}

	return nil
}

func escapeSystemdValue(value string) string {
	return strings.ReplaceAll(value, "%", "%%")
}

// escapeSystemdExecArg escapes a value for use inside a double-quoted
// ExecStart argument.
func escapeSystemdExecArg(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return escapeSystemdValue(value)
}
