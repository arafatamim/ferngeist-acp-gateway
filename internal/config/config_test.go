package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestApplyPersistedSettingsUsesStoredValuesWhenEnvMissing(t *testing.T) {
	cfg := Config{
		RegistryURL: "https://default.example/registry.json",
		GatewayName: "default-gateway",
	}
	enableLAN := true

	updated := cfg.ApplyPersistedSettings(PersistedSettings{
		RegistryURL:   "https://stored.example/registry.json",
		PublicBaseURL: "https://helper.example.com",
		EnableLAN:     &enableLAN,
		GatewayName:   "stored-gateway",
	})

	if updated.RegistryURL != "https://stored.example/registry.json" {
		t.Fatalf("RegistryURL = %q", updated.RegistryURL)
	}
	if updated.PublicBaseURL != "https://helper.example.com" {
		t.Fatalf("PublicBaseURL = %q", updated.PublicBaseURL)
	}
	if !updated.EnableLAN {
		t.Fatal("EnableLAN should be true from persisted settings")
	}
	if updated.GatewayName != "stored-gateway" {
		t.Fatalf("GatewayName = %q", updated.GatewayName)
	}
}

func TestApplyPersistedSettingsKeepsExplicitEnvOverrides(t *testing.T) {
	t.Setenv("FERNGEIST_GATEWAY_REGISTRY_URL", "https://env.example/registry.json")
	t.Setenv("FERNGEIST_GATEWAY_PUBLIC_BASE_URL", "https://env.example.com")
	t.Setenv("FERNGEIST_GATEWAY_ENABLE_LAN", "1")
	t.Setenv("FERNGEIST_GATEWAY_NAME", "env-gateway")

	// Simulate a LAN run (no --remote) with an explicit env URL: the env
	// value already loaded into cfg must win over the persisted URL.
	enableLAN := true
	cfg := Config{
		RegistryURL:   "https://env.example/registry.json",
		PublicBaseURL: "https://env.example.com",
		EnableLAN:     true,
		TailscaleMode: "off",
		GatewayName:   "env-gateway",
	}

	updated := cfg.ApplyPersistedSettings(PersistedSettings{
		RegistryURL:   "https://stored.example/registry.json",
		PublicBaseURL: "https://stored.example.com",
		EnableLAN:     &enableLAN,
		GatewayName:   "stored-gateway",
	})

	if updated.RegistryURL != cfg.RegistryURL {
		t.Fatalf("RegistryURL = %q, want env value %q", updated.RegistryURL, cfg.RegistryURL)
	}
	if updated.PublicBaseURL != cfg.PublicBaseURL {
		t.Fatalf("PublicBaseURL = %q, want env value %q", updated.PublicBaseURL, cfg.PublicBaseURL)
	}
	if updated.EnableLAN != cfg.EnableLAN {
		t.Fatalf("EnableLAN = %t, want env value %t", updated.EnableLAN, cfg.EnableLAN)
	}
	if updated.GatewayName != cfg.GatewayName {
		t.Fatalf("GatewayName = %q, want env value %q", updated.GatewayName, cfg.GatewayName)
	}
}

func TestDefaultStatePathsDoNotDependOnTheWorkingDirectory(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "LocalAppData"} {
		t.Setenv(key, home)
	}
	t.Setenv("FERNGEIST_GATEWAY_STATE_DB", "")
	t.Setenv("FERNGEIST_GATEWAY_LOG_DIR", "")
	t.Chdir(t.TempDir())
	installed := filepath.Join(defaultStateDir(), "ferngeist-gateway.db")

	cfg := Load()
	if !strings.HasPrefix(installed, home) || cfg.StateDBPath != installed || cfg.LogDir != filepath.Join(defaultStateDir(), "logs") {
		t.Fatalf("fresh run: StateDBPath = %q, LogDir = %q, want both under %q", cfg.StateDBPath, cfg.LogDir, home)
	}

	if err := os.WriteFile("ferngeist-gateway.db", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Load().StateDBPath; got != "ferngeist-gateway.db" {
		t.Fatalf("StateDBPath = %q, want the working directory database an earlier run made", got)
	}

	if err := os.MkdirAll(filepath.Dir(installed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Load().StateDBPath; got != installed {
		t.Fatalf("StateDBPath = %q, want %q over the working directory", got, installed)
	}
}

func TestLoadDefaultsDeviceSessionCapToSeven(t *testing.T) {
	t.Setenv("FERNGEIST_GATEWAY_MAX_SESSIONS_PER_DEVICE", "")
	if got := Load().MaxSessionsPerDevice; got != 7 {
		t.Fatalf("MaxSessionsPerDevice = %d, want 7", got)
	}
}

func TestLoadUpdateCheckDefaults(t *testing.T) {
	cfg := Load()
	if !cfg.UpdateCheckEnabled {
		t.Fatal("UpdateCheckEnabled should default to true")
	}
	if cfg.UpdateCheckInterval != 24*time.Hour {
		t.Fatalf("UpdateCheckInterval = %v, want 24h", cfg.UpdateCheckInterval)
	}
}

func TestLoadUpdateCheckEnvOverrides(t *testing.T) {
	t.Setenv("FERNGEIST_GATEWAY_UPDATE_CHECK_ENABLED", "0")
	t.Setenv("FERNGEIST_GATEWAY_UPDATE_CHECK_INTERVAL_SECONDS", "3600")
	cfg := Load()
	if cfg.UpdateCheckEnabled {
		t.Fatal("UpdateCheckEnabled should be false when env is 0")
	}
	if cfg.UpdateCheckInterval != time.Hour {
		t.Fatalf("UpdateCheckInterval = %v, want 1h", cfg.UpdateCheckInterval)
	}
}

func TestLoadUpdateCheckDisabledFalseString(t *testing.T) {
	t.Setenv("FERNGEIST_GATEWAY_UPDATE_CHECK_ENABLED", "false")
	cfg := Load()
	if cfg.UpdateCheckEnabled {
		t.Fatal("UpdateCheckEnabled should be false for 'false'")
	}
}

func TestLoadTurnSummariesAreOnUnlessDisabled(t *testing.T) {
	if !Load().TurnSummaries {
		t.Fatal("TurnSummaries should default to true")
	}
	for value, want := range map[string]bool{"1": true, "0": false, "false": false} {
		t.Setenv("FERNGEIST_GATEWAY_TURN_SUMMARIES", value)
		if got := Load().TurnSummaries; got != want {
			t.Fatalf("TurnSummaries with %q = %v, want %v", value, got, want)
		}
	}
}

func TestLoadIncludesPairingSecurityDefaults(t *testing.T) {
	cfg := Load()

	if cfg.PairingArmTTL <= 0 {
		t.Fatal("PairingArmTTL should be positive")
	}
	if cfg.PairingMaxAttempts <= 0 {
		t.Fatal("PairingMaxAttempts should be positive")
	}
	if cfg.PairingLockoutWindow <= 0 {
		t.Fatal("PairingLockoutWindow should be positive")
	}
	if cfg.PairingStartRefill <= 0 {
		t.Fatal("PairingStartRefill should be positive")
	}
	if cfg.PairingCompleteRefill <= 0 {
		t.Fatal("PairingCompleteRefill should be positive")
	}
	if cfg.PairingBurstPerIP <= 0 {
		t.Fatal("PairingBurstPerIP should be positive")
	}
	if cfg.PairingBurstGlobal <= 0 {
		t.Fatal("PairingBurstGlobal should be positive")
	}
	if cfg.CredentialTTL <= 0 {
		t.Fatal("CredentialTTL should be positive")
	}
	if cfg.RequireProofOfPossession {
		t.Fatal("RequireProofOfPossession should default to false without public mode")
	}
	if !cfg.AllowLegacyBearerCredentials {
		t.Fatal("AllowLegacyBearerCredentials should default to true without public mode")
	}
}

func TestLoadAppliesPairingSecurityEnvOverrides(t *testing.T) {
	t.Setenv("FERNGEIST_GATEWAY_PAIRING_ARM_TTL_SECONDS", "45")
	t.Setenv("FERNGEIST_GATEWAY_PAIRING_MAX_ATTEMPTS", "9")
	t.Setenv("FERNGEIST_GATEWAY_PAIRING_LOCKOUT_SECONDS", "75")
	t.Setenv("FERNGEIST_GATEWAY_PAIRING_START_REFILL_SECONDS", "7")
	t.Setenv("FERNGEIST_GATEWAY_PAIRING_COMPLETE_REFILL_SECONDS", "3")
	t.Setenv("FERNGEIST_GATEWAY_PAIRING_BURST_PER_IP", "11")
	t.Setenv("FERNGEIST_GATEWAY_PAIRING_BURST_GLOBAL", "42")
	t.Setenv("FERNGEIST_GATEWAY_CREDENTIAL_TTL_SECONDS", "86400")
	t.Setenv("FERNGEIST_GATEWAY_ALLOW_REMOTE_DIAGNOSTICS_EXPORT", "1")
	t.Setenv("FERNGEIST_GATEWAY_ALLOW_REMOTE_RUNTIME_RESTART_ENV", "true")
	t.Setenv("FERNGEIST_GATEWAY_REQUIRE_PROOF_OF_POSSESSION", "true")
	t.Setenv("FERNGEIST_GATEWAY_ALLOW_LEGACY_BEARER_CREDENTIALS", "false")

	cfg := Load()

	if cfg.PairingArmTTL != 45*time.Second {
		t.Fatalf("PairingArmTTL = %s", cfg.PairingArmTTL)
	}
	if cfg.PairingMaxAttempts != 9 {
		t.Fatalf("PairingMaxAttempts = %d", cfg.PairingMaxAttempts)
	}
	if cfg.PairingLockoutWindow != 75*time.Second {
		t.Fatalf("PairingLockoutWindow = %s", cfg.PairingLockoutWindow)
	}
	if cfg.PairingStartRefill != 7*time.Second {
		t.Fatalf("PairingStartRefill = %s", cfg.PairingStartRefill)
	}
	if cfg.PairingCompleteRefill != 3*time.Second {
		t.Fatalf("PairingCompleteRefill = %s", cfg.PairingCompleteRefill)
	}
	if cfg.PairingBurstPerIP != 11 {
		t.Fatalf("PairingBurstPerIP = %d", cfg.PairingBurstPerIP)
	}
	if cfg.PairingBurstGlobal != 42 {
		t.Fatalf("PairingBurstGlobal = %d", cfg.PairingBurstGlobal)
	}
	if cfg.CredentialTTL != 24*time.Hour {
		t.Fatalf("CredentialTTL = %s", cfg.CredentialTTL)
	}
	if !cfg.AllowDiagnosticsExport {
		t.Fatal("AllowDiagnosticsExport should be true")
	}
	if !cfg.AllowRuntimeRestartEnv {
		t.Fatal("AllowRuntimeRestartEnv should be true")
	}
	if !cfg.RequireProofOfPossession {
		t.Fatal("RequireProofOfPossession should be true")
	}
	if cfg.AllowLegacyBearerCredentials {
		t.Fatal("AllowLegacyBearerCredentials should be false")
	}
}

func TestApplyPersistedSettingsSkipsStaleURLWhenRemoteOff(t *testing.T) {
	// A URL persisted by a previous --remote run must not survive into a
	// boot without remote access: plain localhost or LAN mode would
	// otherwise keep advertising the old tailnet URL.
	enableLAN := true
	cfg := Config{EnableLAN: true, TailscaleMode: "off"}
	updated := cfg.ApplyPersistedSettings(PersistedSettings{
		PublicBaseURL: "https://stale.tail1234.ts.net",
		EnableLAN:     &enableLAN,
	})
	if updated.PublicBaseURL != "" {
		t.Fatalf("PublicBaseURL = %q, want empty (stale URL must not survive non-remote boot)", updated.PublicBaseURL)
	}

	enableLAN = false
	updated = cfg.ApplyPersistedSettings(PersistedSettings{
		PublicBaseURL: "https://stale.tail1234.ts.net",
		EnableLAN:     &enableLAN,
	})
	if updated.PublicBaseURL != "" {
		t.Fatalf("PublicBaseURL = %q, want empty (stale URL must not survive plain localhost boot)", updated.PublicBaseURL)
	}
}

func TestApplyPersistedSettingsKeepsURLWhenRemoteRequested(t *testing.T) {
	// Any explicit remote mode (auto/cli/tsnet) still gets its persisted URL.
	for _, mode := range []string{"auto", "cli", "tsnet"} {
		enableLAN := false
		cfg := Config{TailscaleMode: mode}
		updated := cfg.ApplyPersistedSettings(PersistedSettings{
			PublicBaseURL: "https://gw.tail1234.ts.net",
			EnableLAN:     &enableLAN,
		})
		if updated.PublicBaseURL != "https://gw.tail1234.ts.net" {
			t.Fatalf("mode %q: PublicBaseURL = %q, want persisted URL", mode, updated.PublicBaseURL)
		}
	}
}

func TestApplyPersistedSettingsDefaultsPublicModeToProofAndNoLegacy(t *testing.T) {
	cfg := Config{}
	updated := cfg.ApplyPersistedSettings(PersistedSettings{PublicBaseURL: "https://helper.example.com"})
	if !updated.RequireProofOfPossession {
		t.Fatal("RequireProofOfPossession should default to true in public mode")
	}
	if updated.AllowLegacyBearerCredentials {
		t.Fatal("AllowLegacyBearerCredentials should default to false in public mode")
	}
}

func TestLoadDefaultsCredentialGracePeriod(t *testing.T) {
	cfg := Load()
	if cfg.CredentialGracePeriod != 90*24*time.Hour {
		t.Fatalf("CredentialGracePeriod = %v, want %v", cfg.CredentialGracePeriod, 90*24*time.Hour)
	}
}

func TestLoadReadsCredentialGracePeriodEnv(t *testing.T) {
	t.Setenv("FERNGEIST_GATEWAY_CREDENTIAL_GRACE_SECONDS", "3600")
	cfg := Load()
	if cfg.CredentialGracePeriod != time.Hour {
		t.Fatalf("CredentialGracePeriod = %v, want %v", cfg.CredentialGracePeriod, time.Hour)
	}
}

func TestLoadAllowsDisablingGrace(t *testing.T) {
	t.Setenv("FERNGEIST_GATEWAY_CREDENTIAL_GRACE_SECONDS", "0")
	cfg := Load()
	if cfg.CredentialGracePeriod != 0 {
		t.Fatalf("CredentialGracePeriod = %v, want 0", cfg.CredentialGracePeriod)
	}
}

func TestLoadTailscaleModeDefaultOff(t *testing.T) {
	cfg := Load()
	if cfg.TailscaleMode != "off" {
		t.Fatalf("TailscaleMode = %q, want %q", cfg.TailscaleMode, "off")
	}
}

func TestLoadTailscaleEnv(t *testing.T) {
	t.Setenv("FERNGEIST_GATEWAY_TAILSCALE_MODE", "auto")
	t.Setenv("FERNGEIST_GATEWAY_TAILSCALE_AUTH_KEY", "tskey-test")
	t.Setenv("FERNGEIST_GATEWAY_TAILSCALE_HOSTNAME", "my-gw")
	t.Setenv("FERNGEIST_GATEWAY_TAILSCALE_PRIVATE", "1")
	cfg := Load()
	if cfg.TailscaleMode != "auto" || cfg.TailscaleAuthKey != "tskey-test" ||
		cfg.TailscaleHostname != "my-gw" || !cfg.TailscalePrivate {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestLoadTailscaleModeInvalid(t *testing.T) {
	t.Setenv("FERNGEIST_GATEWAY_TAILSCALE_MODE", "bogus")
	if cfg := Load(); cfg.TailscaleMode != "off" {
		t.Fatalf("TailscaleMode = %q, want %q", cfg.TailscaleMode, "off")
	}
}

func TestLoadTailscaleModeForcesPublicSecurityDefaults(t *testing.T) {
	// Even before the public URL is known (async provisioning), an enabled
	// Tailscale mode must engage the same strict defaults as a public URL.
	t.Setenv("FERNGEIST_GATEWAY_TAILSCALE_MODE", "auto")
	cfg := Load()
	if !cfg.RequireProofOfPossession {
		t.Fatal("RequireProofOfPossession should default true when Tailscale mode is enabled")
	}
	if cfg.AllowLegacyBearerCredentials {
		t.Fatal("AllowLegacyBearerCredentials should default false when Tailscale mode is enabled")
	}
}
