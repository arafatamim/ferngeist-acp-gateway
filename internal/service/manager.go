package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var (
	ErrServiceUnsupportedOS     = errors.New("daemon service management is unsupported on this operating system")
	ErrServiceUnsupportedConfig = errors.New("daemon service management is unsupported in this environment")
	ErrServicePermissionDenied  = errors.New("insufficient permissions to manage daemon service")
	ErrInvalidInstallOptions    = errors.New("invalid daemon install options")
	ErrServiceNotInstalled      = errors.New("daemon service is not installed")
)

const (
	defaultInstallHost = "127.0.0.1"
	defaultInstallPort = 5788
)

const linuxUnitName = "ferngeist-gateway.service"

// openrcServiceName is the OpenRC runscript name; untagged like
// linuxUnitName so the platform-neutral error tests can reference it.
const openrcServiceName = "ferngeist-gateway"

// remoteModeRequested reports whether the operator asked for remote access
// (any valid Tailscale mode). An empty string is NOT remote — it is the
// LAN/localhost default.
func remoteModeRequested(mode string) bool {
	return mode != "" && mode != "off"
}

// includePublicURL decides whether an explicit PublicURL is written into the
// service environment. It is dropped only for a LAN-only install (non-loopback
// host, no remote requested): a URL persisted by a previous --remote run would
// otherwise keep advertising the old tailnet URL. It is kept for loopback
// installs (reverse-proxy setups) and whenever remote access is requested.
func includePublicURL(options InstallOptions) bool {
	if options.PublicURL == "" {
		return false
	}
	return remoteModeRequested(options.TailscaleMode) || isLoopbackHost(options.Host)
}

type Status struct {
	Installed     bool
	LoadState     string
	ActiveState   string
	SubState      string
	UnitFileState string
	UnitPath      string
}

type InstallOptions struct {
	Host      string
	Port      int
	PublicURL string
	// Path is the executable search path captured at installation.
	Path string
	// XDG holds the XDG base directories captured at installation.
	XDG XDGDirs `json:",omitzero"`
	// TailscaleMode is written into the service environment; "off" writes
	// nothing. Valid: "off", "auto", "cli", "tsnet".
	TailscaleMode string
}

type Manager interface {
	Install(options InstallOptions) error
	// SavedInstallOptions returns the options the current install was made
	// with, if any were recorded.
	SavedInstallOptions() (InstallOptions, bool)
	Uninstall(purge bool) error
	Start() error
	Stop() error
	Restart() error
	Status() (Status, error)
	// LogDir is where the installed daemon writes gateway.log.
	LogDir() (string, error)
}

func NewManager() Manager {
	return newOSManager()
}

type unsupportedManager struct {
	err error
}

func (m unsupportedManager) Install(_ InstallOptions) error {
	return m.err
}

func (m unsupportedManager) SavedInstallOptions() (InstallOptions, bool) {
	return InstallOptions{}, false
}

func (m unsupportedManager) Uninstall(_ bool) error {
	return m.err
}

func (m unsupportedManager) Start() error {
	return m.err
}

func (m unsupportedManager) Stop() error {
	return m.err
}

func (m unsupportedManager) Restart() error {
	return m.err
}

func (m unsupportedManager) Status() (Status, error) {
	return Status{}, m.err
}

func (m unsupportedManager) LogDir() (string, error) {
	return "", m.err
}

func ValidateInstallOptions(options InstallOptions) error {
	normalized := NormalizeInstallOptions(options)
	host := strings.TrimSpace(normalized.Host)
	if host == "" {
		return fmt.Errorf("%w: host is required", ErrInvalidInstallOptions)
	}
	if normalized.Port < 1 || normalized.Port > 65535 {
		return fmt.Errorf("%w: port must be between 1 and 65535", ErrInvalidInstallOptions)
	}
	switch normalized.TailscaleMode {
	case "", "off", "auto", "cli", "tsnet":
	default:
		return fmt.Errorf("%w: invalid tailscale mode %q", ErrInvalidInstallOptions, normalized.TailscaleMode)
	}
	return nil
}

func ListenAddr(options InstallOptions) string {
	normalized := NormalizeInstallOptions(options)
	return net.JoinHostPort(strings.TrimSpace(normalized.Host), strconv.Itoa(normalized.Port))
}

func NormalizeInstallOptions(options InstallOptions) InstallOptions {
	host := strings.TrimSpace(options.Host)
	if host == "" {
		host = defaultInstallHost
	}
	port := options.Port
	if port == 0 {
		port = defaultInstallPort
	}

	return InstallOptions{
		Host:          host,
		Port:          port,
		PublicURL:     strings.TrimSpace(options.PublicURL),
		Path:          options.Path,
		XDG:           options.XDG,
		TailscaleMode: strings.TrimSpace(options.TailscaleMode),
	}
}

func isLoopbackHost(host string) bool {
	trimmed := strings.TrimSpace(strings.Trim(host, "[]"))
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}

// installCopySource is the binary copied into the service bin dir on Install.
// Defaults to the running executable with symlinks resolved (darwin's
// os.Executable reports the symlink a process was started through, which
// would defeat the self-copy check). Tests override it.
var installCopySource = func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return exe, nil
}

// sameFile reports whether a and b name the same file on disk.
func sameFile(a, b string) bool {
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// replaceFileAtomically copies src to dst through a temp file in dst's
// directory and renames it into place, so dst gets a fresh inode. Never
// truncate a binary in place: Linux refuses (ETXTBSY) while it executes,
// and macOS kills processes whose signed image changes under them.
// On Windows a running dst cannot be replaced; callers stop it first.
func replaceFileAtomically(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeFileAtomically(in, dst, perm)
}

func writeFileAtomically(in io.Reader, dst string, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".install-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// installCurrentBinary copies the install source into targetPath unless it
// already is targetPath (installing from the service bin dir).
func installCurrentBinary(targetPath string) error {
	src, err := installCopySource()
	if err != nil {
		return fmt.Errorf("resolve current binary: %w", err)
	}
	if sameFile(src, targetPath) {
		return nil
	}
	if err := replaceFileAtomically(src, targetPath, 0o755); err != nil {
		return fmt.Errorf("write service binary: %w", err)
	}
	return nil
}

// serviceExecutable returns the binary the service should run. A binary a
// package manager owns (stableExecutable) runs in place, so upgrades replace
// it and the daemon's binary watch restarts onto it; anything else is copied
// to copyTarget as before, and a copy left by an older install is removed.
func serviceExecutable(copyTarget string) (string, error) {
	src, err := installCopySource()
	if err != nil {
		return "", fmt.Errorf("resolve current binary: %w", err)
	}
	if stable, ok := stableExecutable(src); ok {
		if err := os.Remove(copyTarget); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("remove old service binary: %w", err)
		}
		return stable, nil
	}
	if err := installCurrentBinary(copyTarget); err != nil {
		return "", err
	}
	return copyTarget, nil
}

// stableExecutable maps resolved, the symlink-free path of the running
// binary, to a path its package manager keeps pointing at the current
// version: /usr/bin for the deb/rpm/pacman packages, and Homebrew's
// <prefix>/opt/<name> link for a <prefix>/Cellar/<name>/<version> keg (keg
// paths change every version and are cleaned up).
func stableExecutable(resolved string) (string, bool) {
	if resolved == "/usr/bin/ferngeist-gateway" {
		return resolved, true
	}
	binDir := filepath.Dir(resolved)
	formulaDir := filepath.Dir(filepath.Dir(binDir))
	cellar := filepath.Dir(formulaDir)
	if filepath.Base(resolved) != "ferngeist-gateway" || filepath.Base(binDir) != "bin" ||
		filepath.Base(formulaDir) != "ferngeist-gateway" || filepath.Base(cellar) != "Cellar" {
		return "", false
	}
	opt := filepath.Join(filepath.Dir(cellar), "opt", "ferngeist-gateway", "bin", "ferngeist-gateway")
	if !sameFile(opt, resolved) {
		return "", false
	}
	return opt, true
}

// installOptionsFile records install options and the captured PATH. Reinstalls
// refresh PATH; `daemon install --keep-settings` also reapplies the other options
// instead of resetting them to package defaults.
const installOptionsFile = "install-options.json"

func saveInstallOptions(configDir string, options InstallOptions) error {
	path, err := servicePath(configDir)
	if err != nil {
		return err
	}
	options.Path = path
	if options.XDG, err = serviceXDG(configDir); err != nil {
		return err
	}
	data, err := json.MarshalIndent(NormalizeInstallOptions(options), "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(configDir, installOptionsFile), data, 0o600); err != nil {
		return fmt.Errorf("record install options: %w", err)
	}
	return nil
}

func loadInstallOptions(configDir string) (InstallOptions, bool) {
	options, err := readInstallOptions(configDir)
	return options, err == nil
}

func readInstallOptions(configDir string) (InstallOptions, error) {
	data, err := os.ReadFile(filepath.Join(configDir, installOptionsFile))
	if err != nil {
		return InstallOptions{}, fmt.Errorf("read install options: %w", err)
	}
	var options InstallOptions
	if err := json.Unmarshal(data, &options); err != nil {
		return InstallOptions{}, fmt.Errorf("decode install options: %w", err)
	}
	return options, nil
}

func servicePath(configDir string) (string, error) {
	saved, err := readInstallOptions(configDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if os.Getenv("FERNGEIST_GATEWAY_PRESERVE_INSTALL_PATH") == "1" && saved.Path != "" {
		return saved.Path, nil
	}
	return os.Getenv("PATH"), nil
}

// XDGDirs are the XDG base directories the service exports to agents. systemd
// and launchd leave them unset, and some agents (omp) then read a different
// config and credential store than they do from the user's shell.
type XDGDirs struct {
	ConfigHome string `json:",omitempty"`
	DataHome   string `json:",omitempty"`
	StateHome  string `json:",omitempty"`
	CacheHome  string `json:",omitempty"`
}

type xdgVar struct {
	key   string
	value *string
}

func (x *XDGDirs) vars() []xdgVar {
	return []xdgVar{
		{"XDG_CONFIG_HOME", &x.ConfigHome},
		{"XDG_DATA_HOME", &x.DataHome},
		{"XDG_STATE_HOME", &x.StateHome},
		{"XDG_CACHE_HOME", &x.CacheHome},
	}
}

// serviceXDG captures the installing shell's XDG directories. A variable the
// installer lacks keeps its saved value: package hooks reinstall from a
// minimal environment that would otherwise drop them.
func serviceXDG(configDir string) (XDGDirs, error) {
	saved, err := readInstallOptions(configDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return XDGDirs{}, err
	}
	dirs := saved.XDG
	for _, v := range dirs.vars() {
		if current := os.Getenv(v.key); current != "" {
			*v.value = current
		}
	}
	return dirs, nil
}
