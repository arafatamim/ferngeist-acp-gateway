package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/acquire"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/agentext"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/api"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/caffeine"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/catalog"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/cleanup"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/config"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/customagents"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/discovery"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/harness"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/logging"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/pairing"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/projects"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/push"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/quota"
	acpregistry "github.com/arafatamim/ferngeist-acp-gateway/internal/registry"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/remote"
	gatewayruntime "github.com/arafatamim/ferngeist-acp-gateway/internal/runtime"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/session"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/storage"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/turns"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/update"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/workspace"
)

// tsnetLogf receives the embedded Tailscale node's internal subsystem lines.
// Run points it at the daemon's structured logger so they surface as
// "component=tsnet" Debug entries instead of raw stderr text; the default
// drops them so the package-level seam needs no logger.
var tsnetLogf = func(string, ...any) {}

// agentExtensionBudget bounds the bytes every session's extension engine may
// retain together.
const agentExtensionBudget = 16 << 20

// tsnetUserLogf receives tsnet's user-facing lines (state path, login link,
// auth loop). Run points it at the daemon's structured logger at Info level —
// these are the lines an operator needs to act on, and without this sink
// tsnet prints them through the standard library logger in a different
// format.
var tsnetUserLogf = func(string, ...any) {}

// remoteProvision is the seam tests override to avoid real Tailscale.
var remoteProvision = func(ctx context.Context, cfg config.Config, localAddr string, port int, loginHook func(string)) (*remote.Result, error) {
	p := remote.NewProvisioner(remote.NewCLI(remote.ExecRunner{}), remote.NewTSNet)
	p.SetLogf(tsnetLogf)
	p.SetUserLogf(tsnetUserLogf)
	p.SetLoginHook(loginHook)
	return p.Provision(ctx, cfg, localAddr, port)
}

// Run boots the full gateway daemon and blocks until the context is cancelled or
// one of the HTTP surfaces exits unexpectedly.
func Run(ctx context.Context, build config.BuildInfo) error {
	cfg := config.Load()
	if err := cfg.ValidateAdmin(); err != nil {
		return err
	}
	// Keep the credential out of agents and other subprocesses launched by the daemon.
	if err := os.Unsetenv(config.AdminTokenEnv); err != nil {
		return errors.New("clear admin token from subprocess environment")
	}
	logger, logSvc, err := logging.New(cfg.LogLevel, cfg.LogDir, cfg.LogMaxSize, cfg.LogMaxBackups)
	if err != nil {
		return fmt.Errorf("initialize logger: %w", err)
	}
	routeTsnetLogs(logger)
	defer logSvc.Close()

	store, err := openStateDB(logger, cfg.StateDBPath)
	if err != nil {
		return fmt.Errorf("open state database: %w", err)
	}
	defer store.Close()

	cfg, err = prepareState(ctx, store, logger, cfg)
	if err != nil {
		return err
	}

	registryClient := acpregistry.New(cfg.RegistryURL, 6*time.Hour)
	defer registryClient.Close()
	cleanups := newCleanups(store, logger)
	catalogSvc, runtimeSvc := newAgentRuntime(cfg, logger, store, registryClient, cleanups)
	// Pre-boot the next process of each agent in use, so a connect skips the
	// agent's startup (see runtime.spareIdleTTL for how long one idles).
	runtimeSvc.EnableSpares()
	defer runtimeSvc.Close() // after serve's session shutdown, before store.Close
	pairingSvc := pairing.NewServiceWithOptions(logger, store, pairing.Options{
		ArmTTL:                 cfg.PairingArmTTL,
		CredentialTTL:          cfg.CredentialTTL,
		GracePeriod:            cfg.CredentialGracePeriod,
		AllowDiagnosticsExport: cfg.AllowDiagnosticsExport,
		AllowRuntimeRestartEnv: cfg.AllowRuntimeRestartEnv,
		Cleanups:               cleanups,
	})
	pushSvc, vapidPublicKey, err := newPushService(logger, store)
	if err != nil {
		return fmt.Errorf("establish web push keys: %w", err)
	}
	cfg.VAPIDPublicKey = vapidPublicKey

	access := newRemoteAccess(ctx, &cfg, store, pushSvc, logger)
	startUpdateNotifier(ctx, cfg, build, pushSvc, store)
	return serveGateway(ctx, api.Deps{
		Config: cfg, Build: build, Logger: logger, Catalog: catalogSvc,
		Runtime: runtimeSvc, Pairing: pairingSvc, Logs: logSvc,
		Registry: registryClient, Push: pushSvc, Cleanups: cleanups,
	}, store, access)
}

// openStateDB opens the state database and logs which file it is: a daemon on
// an unexpected database looks like one that lost its pairings.
func openStateDB(logger *slog.Logger, path string) (*storage.SQLiteStore, error) {
	// A "file:" DSN is passed to SQLite as written.
	if !strings.HasPrefix(path, "file:") {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		path = abs
		// The default state directory does not exist before the first run.
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	}
	logger.Info("opening state database", slog.String("path", path))
	return storage.Open(path)
}

// serve runs the API server until ctx is cancelled or the server fails, then
// drains. A ListenAndServe failure still runs the whole shutdown sequence (HTTP
// drain, remote close, session shutdown): returning early would orphan the
// agent processes. The serve error is reported after cleanup completes.
func serve(ctx context.Context, server *api.Server, access *remote.Access, sessionSvc *session.RuntimeSession, logger *slog.Logger) error {
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()

	var serveErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown requested")
	case err := <-errCh:
		errCh = nil
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("api server failed; draining before exit", slog.String("error", err.Error()))
			serveErr = err
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var shutdownErr error
	// Drain HTTP first so no request starts an agent during teardown, then
	// stop remote access.
	if err := server.Shutdown(shutdownCtx); err != nil {
		shutdownErr = fmt.Errorf("graceful shutdown failed: %w", err)
	}
	// Shutdown can return before ListenAndServe does. Join it before dependent
	// services and Run's database and logger are closed.
	if errCh != nil {
		<-errCh
	}
	if access != nil {
		if err := access.Close(); err != nil {
			logger.Warn("remote access shutdown", slog.String("error", err.Error()))
		}
	}
	// Stop the session service (inbound diagnostic writer and all session
	// pumps), which also stops every agent process it owns.
	sessionSvc.Shutdown()

	logger.Info("gateway daemon stopped")
	return errors.Join(serveErr, shutdownErr)
}

// routeTsnetLogs sends the embedded Tailscale node's chatter into the
// structured log: subsystem lines at Debug (diagnostic; a fresh node is
// created on every retry attempt), user-facing lines at Info (state path,
// login link, auth loop — the operator needs these). Without the second sink
// tsnet prints the user-facing lines via the standard library logger in a
// different format.
func routeTsnetLogs(logger *slog.Logger) {
	tsnetLogf = func(format string, args ...any) {
		logger.Debug("tsnet", slog.String("detail", fmt.Sprintf(format, args...)))
	}
	tsnetUserLogf = func(format string, args ...any) {
		logger.Info("tsnet", slog.String("detail", fmt.Sprintf(format, args...)))
	}
}

// customAgentProvider feeds the catalog the custom agents stored in SQLite.
func customAgentProvider(store *storage.SQLiteStore, logger *slog.Logger) func() []catalog.CustomAgent {
	return func() []catalog.CustomAgent {
		records, err := store.ListCustomAgents(context.Background())
		if err != nil {
			logger.Warn("list custom agents failed", slog.String("error", err.Error()))
			return nil
		}
		out := make([]catalog.CustomAgent, 0, len(records))
		for _, record := range records {
			out = append(out, catalog.CustomAgent{
				ID:          record.ID,
				DisplayName: record.DisplayName,
				Command:     record.Command,
				Args:        record.Args,
				Hint:        record.Hint,
			})
		}
		return out
	}
}

// newRemoteAccess sets up remote access provisioning: Tailscale CLI when
// available, embedded tsnet node otherwise. Best-effort — a provisioning
// failure never prevents the daemon from booting. With an auth key login is
// non-interactive, so it provisions now and records the URL in cfg before the
// API server starts; otherwise the caller runs Start's background retry loop,
// so fixing a tailnet setting is enough — no restart. Returns nil when remote
// access is off or the listen address is unusable.
func newRemoteAccess(ctx context.Context, cfg *config.Config, store *storage.SQLiteStore, pushSvc push.PushService, logger *slog.Logger) *remote.Access {
	if cfg.TailscaleMode == "off" {
		return nil
	}
	port, err := portOf(cfg.ListenAddr)
	if err != nil {
		logger.Warn("remote access disabled: invalid listen address", slog.String("error", err.Error()))
		return nil
	}
	access := remote.New(remoteProvision, store, pushSvc, logger, *cfg, port)
	if cfg.TailscaleAuthKey != "" {
		// Failures here are configuration errors — log once, don't retry.
		if res, err := access.Provision(ctx); err != nil {
			remote.LogSetupIssue(logger, err)
		} else if res != nil {
			cfg.PublicBaseURL = res.URL
		}
	}
	return access
}

// startUpdateNotifier runs the periodic update-available check: it fetches the
// latest stable release and pushes a notification to paired devices when a
// newer version exists. It never applies the update — the user runs
// `ferngeist-gateway update`. Package-manager builds (apt, pacman, brew) are
// updated by their package manager, so they never announce it.
func startUpdateNotifier(ctx context.Context, cfg config.Config, build config.BuildInfo, pushSvc push.PushService, store *storage.SQLiteStore) {
	selfUpdating := build.UpdateChannel == "" || build.UpdateChannel == "self"
	if !cfg.UpdateCheckEnabled || !selfUpdating {
		return
	}
	checker := update.NewChecker("arafatamim/ferngeist-acp-gateway")
	notifier := update.NewNotifier(checker, pushSvc, store.GetPairedDeviceIDs)
	notifier.Interval = cfg.UpdateCheckInterval
	go notifier.Run(ctx, build.Version)
}

// startDiscovery advertises the gateway over mDNS on the LAN.
func startDiscovery(cfg config.Config, discoverySvc *discovery.Service, pairingSvc *pairing.Service, logger *slog.Logger) {
	port, err := portOf(cfg.ListenAddr)
	if err != nil {
		return
	}
	if err := discoverySvc.Start(cfg.GatewayName, port, DiscoveryTXTRecords(cfg, pairingSvc.ActiveDeviceCount())); err != nil {
		logger.Warn("mdns discovery unavailable", slog.String("error", err.Error()))
	}
}

// portOf extracts the TCP port from a listen address like "127.0.0.1:5788".
func portOf(addr string) (int, error) {
	_, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, err
	}
	return net.LookupPort("tcp", portText)
}

// newPushService builds the platform-neutral push dispatcher with the Web Push
// provider, signing with this gateway's VAPID key (generated once, persisted).
// It returns the public key clients subscribe against. Web Push needs no
// third-party credentials, so delivery is always on.
func newPushService(logger *slog.Logger, store *storage.SQLiteStore) (*push.Dispatcher, string, error) {
	pushLogger := logger.With("component", "push")
	publicKey, privateKey, err := store.EnsureVAPIDKeys(context.Background(), push.GenerateVAPIDKeys)
	if err != nil {
		return nil, "", err
	}
	return push.NewDispatcher(store, map[string]push.Provider{
		push.PlatformWebPush: push.NewWebPushProvider(publicKey, privateKey, pushLogger),
	}, pushLogger), publicKey, nil
}

// DiscoveryTXTRecords keeps the mDNS payload intentionally small and stable so
// Android can make fast pairing decisions without another round-trip.
func DiscoveryTXTRecords(cfg config.Config, pairedDeviceCount int) []string {
	return []string{
		"gateway_name=" + cfg.GatewayName,
		"gateway_version=dev",
		"protocol_version=" + api.ProtocolVersion,
		fmt.Sprintf("pairing_required=%t", pairedDeviceCount == 0),
	}
}

// ApplyPersistedSettings treats SQLite as the source of user defaults while
// still letting process-level environment variables win for local debugging and
// packaged deployments.
func ApplyPersistedSettings(logger *slog.Logger, store *storage.SQLiteStore, cfg config.Config) config.Config {
	record, err := store.GetGatewaySettings(context.Background())
	if err == nil {
		enableLAN := record.EnableLAN
		return cfg.ApplyPersistedSettings(config.PersistedSettings{
			RegistryURL:   record.RegistryURL,
			PublicBaseURL: record.PublicBaseURL,
			EnableLAN:     &enableLAN,
			GatewayName:   record.GatewayName,
		})
	}
	if !errors.Is(err, storage.ErrNotFound) {
		logger.Warn("failed to load gateway settings", slog.String("error", err.Error()))
	}

	if err := store.SaveGatewaySettings(context.Background(), storage.GatewaySettingsRecord{
		RegistryURL:   cfg.RegistryURL,
		PublicBaseURL: cfg.PublicBaseURL,
		EnableLAN:     cfg.EnableLAN,
		GatewayName:   cfg.GatewayName,
	}); err != nil {
		logger.Warn("failed to seed gateway settings", slog.String("error", err.Error()))
	}
	return cfg
}

func prepareState(ctx context.Context, store *storage.SQLiteStore, logger *slog.Logger, cfg config.Config) (config.Config, error) {
	// Establish this gateway's stable instance id (generated once, persisted).
	// Clients receive it at pairing and use it to address the gateway and resolve
	// its pushes for deep-linking.
	gatewayID, err := store.EnsureGatewayID(ctx)
	if err != nil {
		return cfg, fmt.Errorf("establish gateway id: %w", err)
	}
	cfg.GatewayID = gatewayID

	return ApplyPersistedSettings(logger, store, cfg), nil
}

// newCleanups creates the runner the daemon's services register with, holding
// the one cleanup that no service owns.
func newCleanups(store *storage.SQLiteStore, logger *slog.Logger) *cleanup.Runner {
	cleanups := new(cleanup.Runner)
	// Reconcile sessions orphaned by a previous shutdown.
	// Any session that was active or disconnected at shutdown is now stale
	// since its backing process no longer exists.
	cleanups.OnStartup(func(ctx context.Context) {
		if err := store.ReconcileSessionsOnStartup(ctx); err != nil {
			logger.Warn("failed to reconcile stale sessions on startup", slog.String("error", err.Error()))
		}
	})
	return cleanups
}

func newAgentRuntime(cfg config.Config, logger *slog.Logger, store *storage.SQLiteStore, registryClient *acpregistry.Client, cleanups *cleanup.Runner) (*catalog.Service, *gatewayruntime.Supervisor) {
	catalogSvc := catalog.New(".", registryClient)
	catalogSvc.SetNpmResolver(catalog.ResolveNpmBinaryNames)
	// Custom agents live in SQLite; the catalog pulls them on every refresh so
	// client edits show up without a daemon restart.
	catalogSvc.SetCustomProvider(customAgentProvider(store, logger))
	installer := acquire.New(logger, cfg.ManagedBinDir, store, cleanups)
	installer.SetJSRuntime(cfg.JSRuntime)
	runtimeSvc := gatewayruntime.NewSupervisor(logger, ".", store, installer, cleanups)

	return catalogSvc, runtimeSvc
}

func composeServer(deps api.Deps, store *storage.SQLiteStore) (*api.Server, *session.RuntimeSession) {
	cfg, logger := deps.Config, deps.Logger
	extensionBudget := agentext.NewBudget(agentExtensionBudget)
	// The workspace service and the session layer each need one lookup from the
	// other, so the chat lookup is bound late: sessionSvc is set below, before
	// anything can call it.
	var sessionSvc *session.RuntimeSession
	deps.Workspace = workspace.New(func() *storage.SQLiteStore { return store }, logger,
		func() time.Time { return time.Now().UTC() },
		func(match func(cwd string) bool) []string { return sessionSvc.ChatsUsing(match) },
		deps.Cleanups)
	sessionSvc = session.NewRuntimeSession(logger, store, deps.Runtime, session.NewTokenService(logger), session.Config{
		MaxDisconnected:  cfg.SessionMaxDisconnected,
		MaxPerDevice:     cfg.MaxSessionsPerDevice,
		ProgressInterval: cfg.ProgressInterval,
		TurnSummaries:    cfg.TurnSummaries,
		PushSvc:          deps.Push,
		BranchOf:         deps.Workspace.BranchOf,
		ResolveHarness: func(agentID, workingDir string, env []string) session.Harness {
			profile := harness.Resolve(agentID, workingDir, env)
			return session.Harness{Extensions: profile.Extensions, TurnFinished: profile.TurnFinished}
		},
		ExtensionBudget:    extensionBudget,
		GatewayID:          cfg.GatewayID,
		FrameLogEnabled:    cfg.FrameLogEnabled,
		FrameLogDir:        cfg.LogDir,
		FrameLogMaxSize:    cfg.LogMaxSize,
		FrameLogMaxBackups: cfg.LogMaxBackups,
		Cleanups:           deps.Cleanups,
	})

	deps.Quotas = quota.NewCache(quota.Collect, time.Minute, 5*time.Minute).Get
	deps.Session = sessionSvc
	deps.CustomAgents = customagents.New(store, deps.Catalog, deps.Runtime.List, logger)
	deps.Projects = projects.New(deps.Catalog, deps.Runtime, deps.Workspace)
	return api.NewServer(deps), sessionSvc
}

// startKeepAwake keeps the host awake while any turn runs, including one
// waiting on a human: sleeping then would cut off the client that must answer.
// The returned stop runs after serve has shut the sessions down.
func startKeepAwake(ctx context.Context, sessionSvc *session.RuntimeSession, logger *slog.Logger) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	busy := func() bool {
		return slices.ContainsFunc(sessionSvc.TurnSnapshot().Turns, func(t turns.Status) bool {
			return t.State == turns.StateRunning
		})
	}
	go func() {
		defer close(done)
		caffeine.Run(ctx, busy, logger)
	}()
	return func() {
		cancel()
		<-done
	}
}

func serveGateway(ctx context.Context, deps api.Deps, store *storage.SQLiteStore, access *remote.Access) error {
	cfg, logger := deps.Config, deps.Logger
	discoverySvc := discovery.New(logger)
	if cfg.EnableLAN {
		startDiscovery(cfg, discoverySvc, deps.Pairing, logger)
	}
	defer discoverySvc.Stop()
	deps.Discovery = discoverySvc
	server, sessionSvc := composeServer(deps, store)
	// Every owner has registered by now, and nothing has launched an agent yet.
	deps.Cleanups.RunStartup(ctx)
	defer deps.Cleanups.Start(ctx)()
	if cfg.KeepAwake {
		defer startKeepAwake(ctx, sessionSvc, logger)()
	}
	if access != nil {
		server.SetRemoteSetup(access.Snapshot)
		server.SetPublicURL(access.URL())
		if cfg.TailscaleAuthKey == "" {
			// Asynchronous: first boot with a human login, or a tailnet that
			// still needs HTTPS/Funnel enabled. Start owns the retry loop and
			// hands the live public URL to the status path on success, so
			// status reports it without a restart.
			access.Start(ctx, server.SetPublicURL)
		}
	}
	logger.Info(
		"starting gateway daemon",
		slog.String("listen_addr", cfg.ListenAddr),
		slog.String("admin_listen_addr", cfg.AdminListenAddr),
		slog.Bool("lan_enabled", cfg.EnableLAN),
	)
	return serve(ctx, server, access, sessionSvc, logger)
}
