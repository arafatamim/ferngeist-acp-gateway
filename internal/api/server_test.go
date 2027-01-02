package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/acquire"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/catalog"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/config"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/customagents"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/discovery"
	gatewaylogging "github.com/arafatamim/ferngeist-acp-gateway/internal/logging"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/pairing"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/push"
	acpregistry "github.com/arafatamim/ferngeist-acp-gateway/internal/registry"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/remote"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/runtime"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/session"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/storage"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/workspace"
	"github.com/coder/websocket"
)

func TestStatusIncludesProtocolVersion(t *testing.T) {
	server := newTestServer()
	server.startedAt = time.Date(2026, 3, 25, 9, 59, 30, 0, time.UTC)
	server.now = func() time.Time { return time.Date(2026, 3, 25, 10, 0, 0, 0, time.UTC) }

	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}

	if response.ProtocolVersion != ProtocolVersion {
		t.Fatalf("ProtocolVersion = %q, want %q", response.ProtocolVersion, ProtocolVersion)
	}
	if response.Version != "dev" {
		t.Fatalf("Version = %q, want %q", response.Version, "dev")
	}
	if response.UptimeSeconds != 30 {
		t.Fatalf("UptimeSeconds = %d, want 30", response.UptimeSeconds)
	}
	if response.Build.Version != "dev" {
		t.Fatalf("Build.Version = %q, want %q", response.Build.Version, "dev")
	}
	if response.Discovery.ServiceType != "_ferngeist-gateway._tcp" {
		t.Fatalf("Discovery.ServiceType = %q, want %q", response.Discovery.ServiceType, "_ferngeist-gateway._tcp")
	}
	if response.RuntimeCounts.Total != 0 {
		t.Fatalf("RuntimeCounts.Total = %d, want 0", response.RuntimeCounts.Total)
	}
	if response.Registry.State != "disabled" {
		t.Fatalf("Registry.State = %q, want %q", response.Registry.State, "disabled")
	}
	if response.Remote.Configured {
		t.Fatal("Remote.Configured should be false by default")
	}
	if response.Remote.Mode != "local_only" {
		t.Fatalf("Remote.Mode = %q, want %q", response.Remote.Mode, "local_only")
	}
	if response.Remote.Scope != "local" {
		t.Fatalf("Remote.Scope = %q, want %q", response.Remote.Scope, "local")
	}
	if !response.Remote.Healthy {
		t.Fatal("Remote.Healthy should be true by default")
	}
}

func TestStatusRejectsNonGetMethods(t *testing.T) {
	server := newTestServer()

	request := httptest.NewRequest(http.MethodPost, "/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusMethodNotAllowed)
	}

	var response errorResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Error != "method not allowed" {
		t.Fatalf("error = %q, want %q", response.Error, "method not allowed")
	}
}

func TestStatusUsesConfiguredGatewayName(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "127.0.0.1:0", GatewayName: "desk-alpha"},
		Logger:    logger,
		Catalog:   catalog.New(".", nil),
		Runtime:   runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})

	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Name != "desk-alpha" {
		t.Fatalf("Name = %q, want %q", response.Name, "desk-alpha")
	}
}

func TestRemoteStatusKeepsProvisioningDetailsOnAdmin(t *testing.T) {
	const publicURL = "https://gateway.example.invalid"
	const authURL = "https://login.example.invalid/synthetic-link"
	const hint = "synthetic provisioning hint"
	const lastErr = "synthetic provisioning error"

	server := newConfiguredTestServer(config.Config{TailscaleMode: "tsnet", AllowDiagnosticsExport: true})
	server.SetPublicURL(publicURL)
	token := pairDevice(t, server)
	server.SetRemoteSetup(func() *remote.RemoteSetupSnapshot {
		return &remote.RemoteSetupSnapshot{
			State:        "pending",
			AuthRequired: true,
			AuthURL:      authURL,
			Hint:         hint,
			LastErr:      lastErr,
		}
	})

	for _, tc := range []struct {
		path          string
		handler       http.Handler
		wantDetails   bool
		wantPublicURL string
	}{
		{"/v1/status", server.Handler(), false, ""},
		{"/admin/v1/status", server.AdminHandler(), true, publicURL},
		{"/v1/diagnostics/export", server.Handler(), false, publicURL},
	} {
		t.Run(tc.path, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.path == "/v1/diagnostics/export" {
				request.Header.Set("Authorization", "Bearer "+token)
			}
			recorder := httptest.NewRecorder()
			tc.handler.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
			}
			var response struct {
				Remote  remoteStatus               `json:"remote"`
				Gateway diagnosticsGatewaySnapshot `json:"gateway"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			got := response.Remote
			if tc.path == "/v1/diagnostics/export" {
				got = response.Gateway.Remote
			}
			if !got.AuthRequired || got.Healthy || got.Mode != "tsnet" || got.ProvisioningState != "pending" {
				t.Errorf("remote status = %+v, want pending tsnet login", got)
			}
			if got.PublicURL != tc.wantPublicURL {
				t.Errorf("remote public URL = %q, want %q", got.PublicURL, tc.wantPublicURL)
			}
			for _, detail := range []string{`"authUrl"`, authURL, hint, lastErr} {
				if strings.Contains(recorder.Body.String(), detail) != tc.wantDetails {
					t.Errorf("presence of %q in response differs from expected %t", detail, tc.wantDetails)
				}
			}
		})
	}
}

func TestStatusOmitsAuthFieldsWithoutRemoteSetup(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "127.0.0.1:0"},
		Logger:    logger,
		Catalog:   catalog.New(".", nil),
		Runtime:   runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})

	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Remote.AuthRequired {
		t.Fatal("Remote.AuthRequired = true, want false without a pending setup")
	}
	if response.Remote.AuthURL != "" {
		t.Fatalf("Remote.AuthURL = %q, want empty without a pending setup", response.Remote.AuthURL)
	}
}

func TestStatusIncludesRegistryHealth(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "127.0.0.1:0"},
		Logger:    logger,
		Catalog:   catalog.New(".", nil),
		Runtime:   runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
		Registry: fakeRegistryStatusProvider{
			status: acpregistry.Status{
				URL:           "https://cdn.agentclientprotocol.com/registry/v1/latest/registry.json",
				State:         "ready",
				Version:       "1.0.0",
				AgentCount:    25,
				LastFetchedAt: time.Date(2026, 3, 25, 10, 0, 0, 0, time.UTC),
			},
		},
	})

	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Registry.State != "ready" {
		t.Fatalf("Registry.State = %q, want %q", response.Registry.State, "ready")
	}
	if response.Registry.AgentCount != 25 {
		t.Fatalf("Registry.AgentCount = %d, want %d", response.Registry.AgentCount, 25)
	}
}

func TestStatusIncludesRemoteConfigurationState(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "127.0.0.1:0", PublicBaseURL: "https://helper.example.com"},
		Logger:    logger,
		Catalog:   catalog.New(".", nil),
		Runtime:   runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})

	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if !response.Remote.Configured {
		t.Fatal("Remote.Configured should be true when PublicBaseURL is set")
	}
	if response.Remote.Mode != "manual_reverse_proxy" {
		t.Fatalf("Remote.Mode = %q, want %q", response.Remote.Mode, "manual_reverse_proxy")
	}
	if response.Remote.Scope != "unknown" {
		t.Fatalf("Remote.Scope = %q, want %q", response.Remote.Scope, "unknown")
	}
	if response.Remote.Healthy {
		t.Fatal("Remote.Healthy should be false for an unverified URL")
	}
	if response.Remote.PublicURL != "" {
		t.Fatalf("Remote.PublicURL should not be exposed on public status, got %q", response.Remote.PublicURL)
	}
}

func TestStatusIncludesLANRemoteVisibility(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "127.0.0.1:0", EnableLAN: true},
		Logger:    logger,
		Catalog:   catalog.New(".", nil),
		Runtime:   runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})

	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Remote.Configured {
		t.Fatal("Remote.Configured should be false for LAN-only visibility")
	}
	if response.Remote.Mode != "lan_direct" {
		t.Fatalf("Remote.Mode = %q, want %q", response.Remote.Mode, "lan_direct")
	}
	if response.Remote.Scope != "lan" {
		t.Fatalf("Remote.Scope = %q, want %q", response.Remote.Scope, "lan")
	}
	if !response.Remote.Healthy {
		t.Fatal("Remote.Healthy should be true for LAN mode")
	}
}

func TestStatusClassifiesTailscaleRemoteVisibility(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "127.0.0.1:0", PublicBaseURL: "https://helper.tail123.ts.net"},
		Logger:    logger,
		Catalog:   catalog.New(".", nil),
		Runtime:   runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})

	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Remote.Mode != "tailscale" {
		t.Fatalf("Remote.Mode = %q, want %q", response.Remote.Mode, "tailscale")
	}
	if response.Remote.Scope != "unknown" {
		t.Fatalf("Remote.Scope = %q, want %q", response.Remote.Scope, "unknown")
	}
}

func TestManagedRemoteStatusUsesProvisioningState(t *testing.T) {
	for _, tc := range []struct {
		name        string
		private     bool
		snapshot    *remote.RemoteSetupSnapshot
		wantScope   string
		wantState   string
		wantHealthy bool
	}{
		{"public failure", false, &remote.RemoteSetupSnapshot{State: "failed", LastErr: "setup failed"}, "public", "failed", false},
		{"private pending", true, nil, "private", "pending", false},
		{"public ready", false, &remote.RemoteSetupSnapshot{State: "ready"}, "public", "ready", true},
		{"private ready", true, &remote.RemoteSetupSnapshot{State: "ready"}, "private", "ready", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			server := newTestServerFromDeps(Deps{Config: config.Config{ListenAddr: "127.0.0.1:0", PublicBaseURL: "https://gw.tail.ts.net", TailscaleMode: "tsnet", TailscalePrivate: tc.private}, Logger: logger, Catalog: catalog.New(".", nil), Runtime: runtime.NewSupervisor(logger, ".", nil, nil, nil), Pairing: pairing.NewService(logger, nil), Discovery: discovery.New(logger)})
			server.SetRemoteSetup(func() *remote.RemoteSetupSnapshot { return tc.snapshot })
			server.cfg.RequireProofOfPossession = false
			recorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
			var response statusResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			got := response.Remote
			if got.Scope != tc.wantScope || got.ProvisioningState != tc.wantState || got.Healthy != tc.wantHealthy {
				t.Fatalf("remote status = %+v, want scope %q state %q healthy %t", got, tc.wantScope, tc.wantState, tc.wantHealthy)
			}
			if !tc.private && !strings.Contains(got.Warning, "proof-of-possession") {
				t.Fatalf("public security warning missing: %+v", got)
			}
		})
	}
}

func TestAdminPairingStartIncludesPayload(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "127.0.0.1:0", PublicBaseURL: "https://helper.example.com"},
		Logger:    logger,
		Catalog:   catalog.New(".", nil),
		Runtime:   runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})

	request := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	recorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var response adminPairingResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.State != string(pairing.ChallengeStateActive) {
		t.Fatalf("State = %q, want %q", response.State, pairing.ChallengeStateActive)
	}
	if response.Host != "helper.example.com" {
		t.Fatalf("Host = %q, want %q", response.Host, "helper.example.com")
	}
	if response.Scheme != "https" {
		t.Fatalf("Scheme = %q, want %q", response.Scheme, "https")
	}
	if !strings.Contains(response.Payload, "ferngeist-gateway://pair?") {
		t.Fatalf("Payload = %q, want ferngeist-gateway URI", response.Payload)
	}
}

func TestAdminStatusIncludesPairingReachability(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newTestServerFromDeps(Deps{
		Config: config.Config{
			ListenAddr:      "127.0.0.1:0",
			AdminListenAddr: "127.0.0.1:5789",
			PublicBaseURL:   "https://helper.example.com",
		},
		Logger:    logger,
		Catalog:   catalog.New(".", nil),
		Runtime:   runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})

	request := httptest.NewRequest(http.MethodGet, "/admin/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var response adminStatusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.AdminListenAddr != "127.0.0.1:5789" {
		t.Fatalf("AdminListenAddr = %q", response.AdminListenAddr)
	}
	if !response.PairingTarget.Reachable {
		t.Fatal("PairingTarget.Reachable should be true")
	}
	if response.PairingTarget.Scheme != "https" {
		t.Fatalf("PairingTarget.Scheme = %q", response.PairingTarget.Scheme)
	}
	if response.PairingTarget.Host != "helper.example.com" {
		t.Fatalf("PairingTarget.Host = %q", response.PairingTarget.Host)
	}
}

func TestAdminDevicesListAndRevoke(t *testing.T) {
	server := newTestServer()
	token := pairDevice(t, server)

	listRequest := httptest.NewRequest(http.MethodGet, "/admin/v1/devices", nil)
	listRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(listRecorder, listRequest)

	if listRecorder.Code != http.StatusOK {
		t.Fatalf("list status code = %d, want %d", listRecorder.Code, http.StatusOK)
	}

	var listResponse adminDevicesResponse
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &listResponse); err != nil {
		t.Fatalf("Unmarshal(list) error = %v", err)
	}
	if len(listResponse.Devices) != 1 {
		t.Fatalf("len(devices) = %d, want 1", len(listResponse.Devices))
	}

	revokeRequest := httptest.NewRequest(http.MethodDelete, "/admin/v1/devices/"+listResponse.Devices[0].DeviceID, nil)
	revokeRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(revokeRecorder, revokeRequest)

	if revokeRecorder.Code != http.StatusOK {
		t.Fatalf("revoke status code = %d, want %d", revokeRecorder.Code, http.StatusOK)
	}

	agentsRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	agentsRequest.Header.Set("Authorization", "Bearer "+token)
	agentsRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(agentsRecorder, agentsRequest)

	if agentsRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("agents status code after revoke = %d, want %d", agentsRecorder.Code, http.StatusUnauthorized)
	}
}

func TestStatusFlagsInvalidRemoteConfiguration(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "127.0.0.1:0", PublicBaseURL: "://bad-url"},
		Logger:    logger,
		Catalog:   catalog.New(".", nil),
		Runtime:   runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})

	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Remote.Healthy {
		t.Fatal("Remote.Healthy should be false for invalid PublicBaseURL")
	}
	if response.Remote.Warning == "" {
		t.Fatal("Remote.Warning should describe invalid remote configuration")
	}
}

// TestStatusReportsLiveSetPublicURL covers asynchronous remote provisioning:
// the URL is provisioned after NewServer snapshots the config, so
// SetPublicURL must make remoteStatus report it live, without a restart.
func TestStatusReportsLiveSetPublicURL(t *testing.T) {
	server := newTestServer()

	// Before provisioning: local only.
	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Remote.Configured {
		t.Fatal("Remote.Configured should be false before SetPublicURL")
	}
	if response.Remote.Mode != "local_only" {
		t.Fatalf("Remote.Mode = %q, want %q before SetPublicURL", response.Remote.Mode, "local_only")
	}

	// Provisioning completes asynchronously: the live URL appears in status.
	server.SetPublicURL("https://gw.tail123.ts.net")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	response = statusResponse{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if !response.Remote.Configured {
		t.Fatal("Remote.Configured should be true after SetPublicURL")
	}
	if response.Remote.Mode != "tailscale" {
		t.Fatalf("Remote.Mode = %q, want %q after SetPublicURL", response.Remote.Mode, "tailscale")
	}
	if response.Remote.Healthy {
		t.Fatal("Remote.Healthy should be false for an unverified URL")
	}

	// Clearing the live URL falls back to the boot config (empty here).
	server.SetPublicURL("")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	response = statusResponse{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Remote.Configured {
		t.Fatal("Remote.Configured should be false after clearing live URL")
	}
}

func TestPairingRoundTrip(t *testing.T) {
	server := newTestServer()

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)

	if startRecorder.Code != http.StatusOK {
		t.Fatalf("start status code = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	var startResponse pairStartResponse
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &startResponse); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}
	if startResponse.ChallengeID == "" {
		t.Fatal("ChallengeID should not be empty")
	}

	challengeStatusRequest := httptest.NewRequest(http.MethodGet, "/admin/v1/pairings/"+startResponse.ChallengeID, nil)
	challengeStatusRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(challengeStatusRecorder, challengeStatusRequest)
	if challengeStatusRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing status code = %d, want %d", challengeStatusRecorder.Code, http.StatusOK)
	}

	var challengeStatus adminPairingResponse
	if err := json.Unmarshal(challengeStatusRecorder.Body.Bytes(), &challengeStatus); err != nil {
		t.Fatalf("Unmarshal(admin pairing status) error = %v", err)
	}
	if challengeStatus.Code == "" {
		t.Fatal("Admin pairing status should include code")
	}

	body, err := json.Marshal(pairCompleteRequest{
		ChallengeID: startResponse.ChallengeID,
		Code:        challengeStatus.Code,
		DeviceName:  "Pixel 9",
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	completeRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
	completeRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(completeRecorder, completeRequest)

	if completeRecorder.Code != http.StatusOK {
		t.Fatalf("complete status code = %d, want %d", completeRecorder.Code, http.StatusOK)
	}

	var completeResponse pairCompleteResponse
	if err := json.Unmarshal(completeRecorder.Body.Bytes(), &completeResponse); err != nil {
		t.Fatalf("Unmarshal(complete) error = %v", err)
	}

	if completeResponse.DeviceName != "Pixel 9" {
		t.Fatalf("DeviceName = %q, want %q", completeResponse.DeviceName, "Pixel 9")
	}
	if completeResponse.Token == "" {
		t.Fatal("Token should not be empty")
	}
}

func TestPairingRoundTripWithCodeOnlyComplete(t *testing.T) {
	server := newTestServer()

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)

	if startRecorder.Code != http.StatusOK {
		t.Fatalf("start status code = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	var startResponse pairStartResponse
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &startResponse); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}

	challengeStatusRequest := httptest.NewRequest(http.MethodGet, "/admin/v1/pairings/"+startResponse.ChallengeID, nil)
	challengeStatusRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(challengeStatusRecorder, challengeStatusRequest)
	if challengeStatusRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing status code = %d, want %d", challengeStatusRecorder.Code, http.StatusOK)
	}

	var challengeStatus adminPairingResponse
	if err := json.Unmarshal(challengeStatusRecorder.Body.Bytes(), &challengeStatus); err != nil {
		t.Fatalf("Unmarshal(admin pairing status) error = %v", err)
	}

	body, err := json.Marshal(pairCompleteRequest{
		Code:       challengeStatus.Code,
		DeviceName: "Pixel 9",
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	completeRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
	completeRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(completeRecorder, completeRequest)

	if completeRecorder.Code != http.StatusOK {
		t.Fatalf("complete status code = %d, want %d", completeRecorder.Code, http.StatusOK)
	}
}

func TestAuthRefreshRotatesCredentialToken(t *testing.T) {
	server := newConfiguredTestServer(config.Config{ListenAddr: "192.0.2.1:5788", CredentialTTL: 24 * time.Hour, GatewayID: "gw-test-id"})
	oldToken := pairDevice(t, server)

	refreshRequest := httptest.NewRequest(http.MethodPost, "/v1/auth/refresh", nil)
	refreshRequest.Header.Set("Authorization", "Bearer "+oldToken)
	refreshRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(refreshRecorder, refreshRequest)

	if refreshRecorder.Code != http.StatusOK {
		t.Fatalf("refresh status code = %d, want %d", refreshRecorder.Code, http.StatusOK)
	}

	var refreshed pairCompleteResponse
	if err := json.Unmarshal(refreshRecorder.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("Unmarshal(refresh) error = %v", err)
	}
	if refreshed.Token == "" {
		t.Fatal("refreshed token should not be empty")
	}
	if refreshed.Token == oldToken {
		t.Fatal("refresh should rotate the token")
	}
	if refreshed.GatewayID != "gw-test-id" {
		t.Fatalf("refresh gatewayId = %q, want %q", refreshed.GatewayID, "gw-test-id")
	}

	oldRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	oldRequest.Header.Set("Authorization", "Bearer "+oldToken)
	oldRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(oldRecorder, oldRequest)
	if oldRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("old token status code = %d, want %d", oldRecorder.Code, http.StatusUnauthorized)
	}

	newRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	newRequest.Header.Set("Authorization", "Bearer "+refreshed.Token)
	newRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(newRecorder, newRequest)
	if newRecorder.Code != http.StatusOK {
		t.Fatalf("new token status code = %d, want %d", newRecorder.Code, http.StatusOK)
	}
}

func TestAuthRefreshRequiresValidCredential(t *testing.T) {
	server := newTestServer()

	request := httptest.NewRequest(http.MethodPost, "/v1/auth/refresh", nil)
	request.Header.Set("Authorization", "Bearer invalid-token")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}

func TestPublicModeRequiresProofKeyForPairing(t *testing.T) {
	server := newConfiguredTestServer(config.Config{ListenAddr: "192.0.2.1:5788", RequireProofOfPossession: true})

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)
	if startRecorder.Code != http.StatusOK {
		t.Fatalf("start status code = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	var startResponse pairStartResponse
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &startResponse); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}

	challengeStatusRequest := httptest.NewRequest(http.MethodGet, "/admin/v1/pairings/"+startResponse.ChallengeID, nil)
	challengeStatusRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(challengeStatusRecorder, challengeStatusRequest)
	var challengeStatus adminPairingResponse
	if err := json.Unmarshal(challengeStatusRecorder.Body.Bytes(), &challengeStatus); err != nil {
		t.Fatalf("Unmarshal(admin pairing status) error = %v", err)
	}

	body, err := json.Marshal(pairCompleteRequest{ChallengeID: startResponse.ChallengeID, Code: challengeStatus.Code, DeviceName: "Pixel 9"})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	completeRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
	completeRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(completeRecorder, completeRequest)
	if completeRecorder.Code != http.StatusBadRequest {
		t.Fatalf("complete status code = %d, want %d", completeRecorder.Code, http.StatusBadRequest)
	}
}

func TestLegacyBearerCredentialCanBeDisabled(t *testing.T) {
	server := newTestServer()
	server.cfg.AllowLegacyBearerCredentials = false
	token := pairDevice(t, server)

	request := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}

func TestProofBoundCredentialRequiresSignedRequests(t *testing.T) {
	server := newTestServer()
	credential := pairDeviceWithProof(t, server)

	unsignedRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	unsignedRequest.Header.Set("Authorization", "Bearer "+credential.token)
	unsignedRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(unsignedRecorder, unsignedRequest)
	if unsignedRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned status code = %d, want %d", unsignedRecorder.Code, http.StatusUnauthorized)
	}

	signedRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, signedRequest, credential, nil, time.Now().UTC(), "nonce-1")
	signedRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(signedRecorder, signedRequest)
	if signedRecorder.Code != http.StatusOK {
		t.Fatalf("signed status code = %d, want %d", signedRecorder.Code, http.StatusOK)
	}
}

func TestProofBoundCredentialRejectsReplay(t *testing.T) {
	server := newTestServer()
	credential := pairDeviceWithProof(t, server)
	proofTime := time.Now().UTC()

	firstRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, firstRequest, credential, nil, proofTime, "nonce-replay")
	firstRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(firstRecorder, firstRequest)
	if firstRecorder.Code != http.StatusOK {
		t.Fatalf("first status code = %d, want %d", firstRecorder.Code, http.StatusOK)
	}

	secondRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, secondRequest, credential, nil, proofTime, "nonce-replay")
	secondRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(secondRecorder, secondRequest)
	if secondRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("second status code = %d, want %d", secondRecorder.Code, http.StatusUnauthorized)
	}
}

func TestProofClockSkewRejectionCarriesCodeAndServerTime(t *testing.T) {
	server := newTestServer()
	credential := pairDeviceWithProof(t, server)

	skewedRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, skewedRequest, credential, nil, time.Now().UTC().Add(-37*time.Minute), "nonce-skewed")
	skewedRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(skewedRecorder, skewedRequest)
	if skewedRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("skewed status code = %d, want %d", skewedRecorder.Code, http.StatusUnauthorized)
	}
	var rejection errorResponse
	if err := json.Unmarshal(skewedRecorder.Body.Bytes(), &rejection); err != nil {
		t.Fatalf("Unmarshal(rejection) error = %v", err)
	}
	if rejection.Code != proofExpired {
		t.Fatalf("code = %q, want %q", rejection.Code, proofExpired)
	}
	// Clients predating code classify skew by this substring; it must not unpair them.
	if !strings.Contains(rejection.Error, "proof expired") {
		t.Fatalf("error = %q, want it to contain %q", rejection.Error, "proof expired")
	}
	if rejection.ServerTime == nil {
		t.Fatal("serverTime missing from proof_expired rejection")
	}

	// A client correcting by the gateway's clock gets through on the same credential.
	retryRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, retryRequest, credential, nil, *rejection.ServerTime, "nonce-retry")
	retryRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(retryRecorder, retryRequest)
	if retryRecorder.Code != http.StatusOK {
		t.Fatalf("retry status code = %d, want %d", retryRecorder.Code, http.StatusOK)
	}

	statusRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(statusRecorder, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	var status statusResponse
	if err := json.Unmarshal(statusRecorder.Body.Bytes(), &status); err != nil {
		t.Fatalf("Unmarshal(status) error = %v", err)
	}
	if status.ServerTime.IsZero() {
		t.Fatal("serverTime missing from /v1/status")
	}
}

func TestPairingLockoutTracksChallengeAcrossIPs(t *testing.T) {
	server := newTestServer()

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)
	if startRecorder.Code != http.StatusOK {
		t.Fatalf("start status code = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	var startResponse pairStartResponse
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &startResponse); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}

	for i := 0; i < pairingMaxAttempts; i++ {
		body, err := json.Marshal(pairCompleteRequest{ChallengeID: startResponse.ChallengeID, Code: "000000", DeviceName: "Pixel 9"})
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		completeRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
		completeRequest.RemoteAddr = fmt.Sprintf("203.0.113.%d:1234", i+1)
		completeRecorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(completeRecorder, completeRequest)
		if completeRecorder.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want %d", i+1, completeRecorder.Code, http.StatusUnauthorized)
		}
	}

	body, err := json.Marshal(pairCompleteRequest{ChallengeID: startResponse.ChallengeID, Code: "000000", DeviceName: "Pixel 9"})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	lockedRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
	lockedRequest.RemoteAddr = "203.0.113.250:9999"
	lockedRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(lockedRecorder, lockedRequest)
	if lockedRecorder.Code != http.StatusTooManyRequests {
		t.Fatalf("locked status code = %d, want %d", lockedRecorder.Code, http.StatusTooManyRequests)
	}
}

func TestProofBoundCredentialRefreshRequiresProofAndRotatesToken(t *testing.T) {
	server := newTestServer()
	credential := pairDeviceWithProof(t, server)

	refreshRequest := httptest.NewRequest(http.MethodPost, "/v1/auth/refresh", nil)
	signProofRequest(t, refreshRequest, credential, nil, time.Now().UTC(), "nonce-refresh")
	refreshRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(refreshRecorder, refreshRequest)
	if refreshRecorder.Code != http.StatusOK {
		t.Fatalf("refresh status code = %d, want %d", refreshRecorder.Code, http.StatusOK)
	}

	var refreshed pairCompleteResponse
	if err := json.Unmarshal(refreshRecorder.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("Unmarshal(refresh) error = %v", err)
	}
	if refreshed.Token == credential.token {
		t.Fatal("refresh should rotate the token")
	}

	oldRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, oldRequest, credential, nil, time.Now().UTC(), "nonce-old")
	oldRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(oldRecorder, oldRequest)
	if oldRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("old token status code = %d, want %d", oldRecorder.Code, http.StatusUnauthorized)
	}

	credential.token = refreshed.Token
	newRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, newRequest, credential, nil, time.Now().UTC(), "nonce-new")
	newRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(newRecorder, newRequest)
	if newRecorder.Code != http.StatusOK {
		t.Fatalf("new token status code = %d, want %d", newRecorder.Code, http.StatusOK)
	}
}

func TestProtectedEndpointRequiresCredential(t *testing.T) {
	server := newTestServer()

	request := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}

func TestAgentsEndpointIncludesRuntimeState(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)

	server := newTestServerWithBaseDir(baseDir)
	attachTestSessionService(t, server)
	token := pairDevice(t, server)

	request := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("initial agents status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var initial agentsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &initial); err != nil {
		t.Fatalf("Unmarshal(initial agents) error = %v", err)
	}

	mockAgent := findAgentState(t, initial.Agents, "mock-acp")
	if mockAgent.Running {
		t.Fatal("mock-acp should not be running before connect")
	}
	if mockAgent.RuntimeID != "" {
		t.Fatalf("RuntimeID = %q, want empty before connect", mockAgent.RuntimeID)
	}

	connectAgent(t, server, token, "mock-acp")

	request = httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("running agents status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var running agentsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &running); err != nil {
		t.Fatalf("Unmarshal(running agents) error = %v", err)
	}

	mockAgent = findAgentState(t, running.Agents, "mock-acp")
	if !mockAgent.Running {
		t.Fatal("mock-acp should be marked running after connect")
	}
	if mockAgent.RuntimeID == "" {
		t.Fatal("RuntimeID should not be empty after connect")
	}
	if mockAgent.RuntimeStatus != "running" {
		t.Fatalf("RuntimeStatus = %q, want %q", mockAgent.RuntimeStatus, "running")
	}
}

func TestAgentsRejectsNonGetMethods(t *testing.T) {
	server := newTestServer()
	token := pairDevice(t, server)

	request := httptest.NewRequest(http.MethodPost, "/v1/agents", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusMethodNotAllowed)
	}
}

func TestAgentsListsMultipleRuntimesAndConnectNew(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)
	server := newTestServerWithBaseDir(baseDir)
	attachTestSessionService(t, server)
	token := pairDevice(t, server)

	start := func() runtimeConnectResponse {
		t.Helper()
		return connectAgent(t, server, token, "mock-acp")
	}

	first := start()
	second := start()
	if first.RuntimeID == second.RuntimeID {
		t.Fatalf("connecting twice must launch distinct runtimes, both = %q", first.RuntimeID)
	}

	t.Cleanup(func() {
		stopReq := httptest.NewRequest(http.MethodPost, "/v1/agents/mock-acp/stop", nil)
		stopReq.Header.Set("Authorization", "Bearer "+token)
		stopRec := httptest.NewRecorder()
		server.Handler().ServeHTTP(stopRec, stopReq)
	})

	// GET /v1/agents lists both runtimes; newest is reflected in the legacy fields.
	agentsReq := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	agentsReq.Header.Set("Authorization", "Bearer "+token)
	agentsRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(agentsRec, agentsReq)
	if agentsRec.Code != http.StatusOK {
		t.Fatalf("agents status = %d", agentsRec.Code)
	}
	var agentsResp agentsResponse
	if err := json.Unmarshal(agentsRec.Body.Bytes(), &agentsResp); err != nil {
		t.Fatalf("Unmarshal(agents) error = %v", err)
	}
	state := findAgentState(t, agentsResp.Agents, "mock-acp")
	if len(state.Runtimes) != 2 {
		t.Fatalf("len(runtimes) = %d, want 2", len(state.Runtimes))
	}
	if !state.Running {
		t.Fatal("expected running=true")
	}

	// Stop all runtimes, then agents shows none running.
	stopReq := httptest.NewRequest(http.MethodPost, "/v1/agents/mock-acp/stop", nil)
	stopReq.Header.Set("Authorization", "Bearer "+token)
	stopRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(stopRec, stopReq)
	if stopRec.Code != http.StatusOK {
		t.Fatalf("stop status = %d, body=%s", stopRec.Code, stopRec.Body.String())
	}

	agentsReq2 := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	agentsReq2.Header.Set("Authorization", "Bearer "+token)
	agentsRec2 := httptest.NewRecorder()
	server.Handler().ServeHTTP(agentsRec2, agentsReq2)
	var agentsResp2 agentsResponse
	if err := json.Unmarshal(agentsRec2.Body.Bytes(), &agentsResp2); err != nil {
		t.Fatalf("Unmarshal(agents2) error = %v", err)
	}
	state2 := findAgentState(t, agentsResp2.Agents, "mock-acp")
	if state2.Running {
		t.Fatal("expected running=false after agent stop")
	}
	if len(state2.Runtimes) != 2 {
		t.Fatalf("len(runtimes after stop) = %d, want 2 (stopped runtimes still tracked)", len(state2.Runtimes))
	}
}

func TestPairingRejectsWrongCode(t *testing.T) {
	server := newTestServer()

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)

	var startResponse pairStartResponse
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &startResponse); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}

	body, err := json.Marshal(pairCompleteRequest{
		ChallengeID: startResponse.ChallengeID,
		Code:        "000000",
		DeviceName:  "Pixel 9",
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	completeRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
	completeRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(completeRecorder, completeRequest)

	if completeRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("complete status code = %d, want %d", completeRecorder.Code, http.StatusUnauthorized)
	}
}

func TestPairStartRequiresLocalApproval(t *testing.T) {
	server := newTestServer()

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)

	if startRecorder.Code != http.StatusForbidden {
		t.Fatalf("status code = %d, want %d", startRecorder.Code, http.StatusForbidden)
	}
}

func TestPairStartResponseDoesNotExposeCode(t *testing.T) {
	server := newTestServer()

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)
	if startRecorder.Code != http.StatusOK {
		t.Fatalf("start status code = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	var raw map[string]any
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &raw); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}
	if _, ok := raw["code"]; ok {
		t.Fatalf("public start response should not expose code: %v", raw)
	}
}

func TestPublicPairStatusReturnsStateWithoutCode(t *testing.T) {
	server := newTestServer()

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)
	if startRecorder.Code != http.StatusOK {
		t.Fatalf("start status code = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	var startResponse pairStartResponse
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &startResponse); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}

	statusRequest := httptest.NewRequest(http.MethodGet, "/v1/pair/status/"+startResponse.ChallengeID, nil)
	statusRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(statusRecorder, statusRequest)
	if statusRecorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", statusRecorder.Code, http.StatusOK)
	}

	var raw map[string]any
	if err := json.Unmarshal(statusRecorder.Body.Bytes(), &raw); err != nil {
		t.Fatalf("Unmarshal(status) error = %v", err)
	}
	if raw["challengeId"] != startResponse.ChallengeID {
		t.Fatalf("challengeId = %v, want %q", raw["challengeId"], startResponse.ChallengeID)
	}
	if raw["state"] != string(pairing.ChallengeStateActive) {
		t.Fatalf("state = %v, want %q", raw["state"], pairing.ChallengeStateActive)
	}
	if _, ok := raw["code"]; ok {
		t.Fatalf("public pair status should not expose code: %v", raw)
	}
}

func TestPairCompleteLocksOutAfterRepeatedMismatches(t *testing.T) {
	server := newTestServer()

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)
	if startRecorder.Code != http.StatusOK {
		t.Fatalf("start status code = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	var startResponse pairStartResponse
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &startResponse); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}

	for i := 0; i < pairingMaxAttempts; i++ {
		body, err := json.Marshal(pairCompleteRequest{
			ChallengeID: startResponse.ChallengeID,
			Code:        "000000",
			DeviceName:  "Pixel 9",
		})
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		completeRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
		completeRecorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(completeRecorder, completeRequest)
		if completeRecorder.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want %d", i+1, completeRecorder.Code, http.StatusUnauthorized)
		}
	}

	body, err := json.Marshal(pairCompleteRequest{
		ChallengeID: startResponse.ChallengeID,
		Code:        "000000",
		DeviceName:  "Pixel 9",
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	lockedRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
	lockedRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(lockedRecorder, lockedRequest)
	if lockedRecorder.Code != http.StatusTooManyRequests {
		t.Fatalf("locked status code = %d, want %d", lockedRecorder.Code, http.StatusTooManyRequests)
	}
}

func TestPairStartRateLimitedPerIP(t *testing.T) {
	server := newTestServer()

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	for i := 0; i < pairingBurstPerIP; i++ {
		startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
		startRecorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(startRecorder, startRequest)
		if startRecorder.Code != http.StatusOK {
			t.Fatalf("attempt %d status code = %d, want %d", i+1, startRecorder.Code, http.StatusOK)
		}
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)
	if startRecorder.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited status code = %d, want %d", startRecorder.Code, http.StatusTooManyRequests)
	}
}

func TestPairCompleteRejectsOversizedBody(t *testing.T) {
	server := newTestServer()

	oversized := bytes.Repeat([]byte("a"), int(jsonBodyLimit)+1)
	request := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(oversized))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
}

func TestPairStartUsesConfiguredBurstLimit(t *testing.T) {
	server := newConfiguredTestServer(config.Config{ListenAddr: "192.0.2.1:5788", PairingBurstPerIP: 1, PairingBurstGlobal: 1})

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status code = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)
	if startRecorder.Code != http.StatusOK {
		t.Fatalf("first status code = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	secondRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	secondRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(secondRecorder, secondRequest)
	if secondRecorder.Code != http.StatusTooManyRequests {
		t.Fatalf("second status code = %d, want %d", secondRecorder.Code, http.StatusTooManyRequests)
	}
}

func TestDiagnosticsSummaryIncludesPersistedFailures(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()

	if err := store.SaveRuntimeFailure(context.Background(), storage.RuntimeFailureRecord{
		RuntimeID:  "run-failed",
		AgentID:    "mock-acp",
		AgentName:  "Mock ACP",
		LastError:  "process exited with status 1",
		CreatedAt:  time.Date(2026, 3, 25, 10, 0, 0, 0, time.UTC),
		FailedAt:   time.Date(2026, 3, 25, 10, 5, 0, 0, time.UTC),
		LogPreview: `[{"timestamp":"2026-03-25T10:04:59Z","stream":"stderr","message":"boom"}]`,
	}); err != nil {
		t.Fatalf("SaveRuntimeFailure() error = %v", err)
	}

	server := newTestServerWithStore(t.TempDir(), store)
	token := pairDevice(t, server)

	request := httptest.NewRequest(http.MethodGet, "/v1/diagnostics/summary", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var response diagnosticsSummaryResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if len(response.Runtime.RecentFailures) != 1 {
		t.Fatalf("len(RecentFailures) = %d, want 1", len(response.Runtime.RecentFailures))
	}
	if response.Runtime.RecentFailures[0].LastError != "process exited with status 1" {
		t.Fatalf("LastError = %q", response.Runtime.RecentFailures[0].LastError)
	}
}

func TestDiagnosticsExportIncludesGatewayLogsAndRuntimeLogs(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)

	logSvc, err := gatewaylogging.NewService(filepath.Join(baseDir, "logs"), "gateway.log", 1024*1024, 2)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	t.Cleanup(func() {
		_ = logSvc.Close()
	})

	logger := slog.New(slog.NewJSONHandler(io.MultiWriter(io.Discard, logSvc), nil))
	logger.Info("diagnostic export ready", slog.String("component", "test"))

	cfg := config.Config{ListenAddr: "192.0.2.1:5788", LogDir: filepath.Join(baseDir, "logs"), StateDBPath: filepath.Join(baseDir, "state.db"), GatewayName: "test-gateway", AllowDiagnosticsExport: true}
	server := newTestServerFromDeps(Deps{
		Config:    cfg,
		Build:     config.BuildInfo{Version: "1.2.3", Commit: "abc123", BuiltAt: "2026-03-25T10:00:00Z", GoVersion: "go1.test"},
		Logger:    logger,
		Catalog:   catalog.New(baseDir, nil),
		Runtime:   runtime.NewSupervisor(logger, baseDir, nil, nil, nil),
		Pairing:   pairing.NewServiceWithOptions(logger, nil, pairing.Options{AllowDiagnosticsExport: cfg.AllowDiagnosticsExport}),
		Discovery: discovery.New(logger),
		Logs:      logSvc,
	})
	attachTestSessionService(t, server)
	token := pairDevice(t, server)

	connectAgent(t, server, token, "mock-acp")

	request := httptest.NewRequest(http.MethodGet, "/v1/diagnostics/export", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var response diagnosticsExportResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if len(response.GatewayLogs) == 0 {
		t.Fatal("GatewayLogs should not be empty")
	}
	if !strings.Contains(strings.Join(response.GatewayLogs, "\n"), "diagnostic export ready") {
		t.Fatalf("GatewayLogs do not contain diagnostic line: %v", response.GatewayLogs)
	}
	if len(response.Runtimes) != 1 {
		t.Fatalf("len(Runtimes) = %d, want 1", len(response.Runtimes))
	}
	if response.Gateway.Build.Version != "1.2.3" {
		t.Fatalf("Gateway.Build.Version = %q, want %q", response.Gateway.Build.Version, "1.2.3")
	}
	if response.Gateway.Remote.PublicURL != "" {
		t.Fatalf("Gateway.Remote.PublicURL = %q, want empty by default", response.Gateway.Remote.PublicURL)
	}
	if response.Gateway.Remote.Mode != "local_only" {
		t.Fatalf("Gateway.Remote.Mode = %q, want %q", response.Gateway.Remote.Mode, "local_only")
	}
	if response.Gateway.Remote.Scope != "local" {
		t.Fatalf("Gateway.Remote.Scope = %q, want %q", response.Gateway.Remote.Scope, "local")
	}
	foundRuntimeLogs := false
	for range 30 {
		request = httptest.NewRequest(http.MethodGet, "/v1/diagnostics/export", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder = httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("Unmarshal() error = %v", err)
		}
		if len(response.RuntimeLogs[response.Runtimes[0].ID]) > 0 {
			foundRuntimeLogs = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !foundRuntimeLogs {
		t.Fatal("runtime logs should not be empty")
	}
}

func TestDiagnosticsExportRequiresElevatedScopeByDefault(t *testing.T) {
	server := newTestServer()
	token := pairDevice(t, server)

	request := httptest.NewRequest(http.MethodGet, "/v1/diagnostics/export", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusForbidden)
	}
}

func TestRuntimeLifecycleEndpoints(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)

	server := newTestServerWithBaseDir(baseDir)
	attachTestSessionService(t, server)
	token := pairDevice(t, server)

	// Connecting starts the agent and creates the resilient session in one step,
	// returning the WebSocket descriptor plus the session credentials.
	connectResponse := connectAgent(t, server, token, "mock-acp")
	if connectResponse.RuntimeID == "" {
		t.Fatal("Runtime ID should not be empty")
	}
	if connectResponse.SessionID == "" {
		t.Fatal("Session ID should not be empty")
	}
	if connectResponse.AttachToken == "" {
		t.Fatal("AttachToken should not be empty")
	}
	if connectResponse.WebSocketPath == "" {
		t.Fatal("WebSocketPath should not be empty")
	}
	if connectResponse.Scheme != "ws" {
		t.Fatalf("Scheme = %q, want %q", connectResponse.Scheme, "ws")
	}
	if !strings.Contains(connectResponse.WebSocketURL, connectResponse.WebSocketPath) {
		t.Fatalf("WebSocketURL = %q does not contain path %q", connectResponse.WebSocketURL, connectResponse.WebSocketPath)
	}
	runtimeID := connectResponse.RuntimeID

	listRequest := httptest.NewRequest(http.MethodGet, "/v1/runtimes", nil)
	listRequest.Header.Set("Authorization", "Bearer "+token)
	listRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(listRecorder, listRequest)

	if listRecorder.Code != http.StatusOK {
		t.Fatalf("list status code = %d, want %d", listRecorder.Code, http.StatusOK)
	}

	var listResponse runtimesResponse
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &listResponse); err != nil {
		t.Fatalf("Unmarshal(list) error = %v", err)
	}
	if len(listResponse.Runtimes) != 1 {
		t.Fatalf("len(runtimes) = %d, want 1", len(listResponse.Runtimes))
	}

	diagnosticsRequest := httptest.NewRequest(http.MethodGet, "/v1/diagnostics/summary", nil)
	diagnosticsRequest.Header.Set("Authorization", "Bearer "+token)
	diagnosticsRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(diagnosticsRecorder, diagnosticsRequest)
	if diagnosticsRecorder.Code != http.StatusOK {
		t.Fatalf("diagnostics status code = %d, want %d", diagnosticsRecorder.Code, http.StatusOK)
	}
	var diagnostics diagnosticsSummaryResponse
	if err := json.Unmarshal(diagnosticsRecorder.Body.Bytes(), &diagnostics); err != nil {
		t.Fatalf("Unmarshal(diagnostics) error = %v", err)
	}
	if diagnostics.Runtime.Running != 1 {
		t.Fatalf("Runtime.Running = %d, want 1", diagnostics.Runtime.Running)
	}

	var logsResponse runtimeLogsResponse
	foundStartupLog := false
	for range 30 {
		logsRequest := httptest.NewRequest(http.MethodGet, "/v1/runtimes/"+runtimeID+"/logs", nil)
		logsRequest.Header.Set("Authorization", "Bearer "+token)
		logsRecorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(logsRecorder, logsRequest)
		if logsRecorder.Code != http.StatusOK {
			t.Fatalf("logs status code = %d, want %d", logsRecorder.Code, http.StatusOK)
		}
		if err := json.Unmarshal(logsRecorder.Body.Bytes(), &logsResponse); err != nil {
			t.Fatalf("Unmarshal(logs) error = %v", err)
		}
		for _, entry := range logsResponse.Logs {
			if strings.Contains(entry.Message, "mock-stdio-agent started") {
				foundStartupLog = true
				break
			}
		}
		if foundStartupLog {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !foundStartupLog {
		t.Fatal("expected startup log entry to be captured")
	}

	stopRequest := httptest.NewRequest(http.MethodPost, "/v1/agents/mock-acp/stop", nil)
	stopRequest.Header.Set("Authorization", "Bearer "+token)
	stopRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(stopRecorder, stopRequest)

	if stopRecorder.Code != http.StatusOK {
		t.Fatalf("stop status code = %d, want %d", stopRecorder.Code, http.StatusOK)
	}

	listRequest = httptest.NewRequest(http.MethodGet, "/v1/runtimes", nil)
	listRequest.Header.Set("Authorization", "Bearer "+token)
	listRecorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(listRecorder, listRequest)
	if listRecorder.Code != http.StatusOK {
		t.Fatalf("post-stop list status code = %d, want %d", listRecorder.Code, http.StatusOK)
	}
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &listResponse); err != nil {
		t.Fatalf("Unmarshal(post-stop list) error = %v", err)
	}
	if len(listResponse.Runtimes) != 1 {
		t.Fatalf("len(post-stop runtimes) = %d, want 1", len(listResponse.Runtimes))
	}
	if listResponse.Runtimes[0].Status != runtime.StatusStopped {
		t.Fatalf("post-stop runtime status = %q, want %q", listResponse.Runtimes[0].Status, runtime.StatusStopped)
	}

	diagnosticsRequest = httptest.NewRequest(http.MethodGet, "/v1/diagnostics/summary", nil)
	diagnosticsRequest.Header.Set("Authorization", "Bearer "+token)
	diagnosticsRecorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(diagnosticsRecorder, diagnosticsRequest)
	if diagnosticsRecorder.Code != http.StatusOK {
		t.Fatalf("post-stop diagnostics status code = %d, want %d", diagnosticsRecorder.Code, http.StatusOK)
	}
	if err := json.Unmarshal(diagnosticsRecorder.Body.Bytes(), &diagnostics); err != nil {
		t.Fatalf("Unmarshal(post-stop diagnostics) error = %v", err)
	}
	if diagnostics.Runtime.Stopped != 1 {
		t.Fatalf("Runtime.Stopped = %d, want 1", diagnostics.Runtime.Stopped)
	}
}

func TestRuntimeRestartEndpointReturnsFreshConnectDescriptor(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)

	server := newConfiguredTestServerWithBaseDir(baseDir, config.Config{ListenAddr: "192.0.2.1:5788", AllowRuntimeRestartEnv: true})
	attachTestSessionService(t, server)
	token := pairDevice(t, server)

	startResponse := connectAgent(t, server, token, "mock-acp")

	restartBody, err := json.Marshal(runtimeRestartRequest{
		Env: map[string]string{"FERNGEIST_TEST_ENV": "restart-token"},
	})
	if err != nil {
		t.Fatalf("Marshal(restart) error = %v", err)
	}
	restartRequest := httptest.NewRequest(http.MethodPost, "/v1/runtimes/"+startResponse.RuntimeID+"/restart", bytes.NewReader(restartBody))
	restartRequest.Header.Set("Authorization", "Bearer "+token)
	restartRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(restartRecorder, restartRequest)
	if restartRecorder.Code != http.StatusOK {
		t.Fatalf("restart status code = %d, want %d", restartRecorder.Code, http.StatusOK)
	}

	var restartResponse runtimeConnectResponse
	if err := json.Unmarshal(restartRecorder.Body.Bytes(), &restartResponse); err != nil {
		t.Fatalf("Unmarshal(restart) error = %v", err)
	}
	if restartResponse.RuntimeID == startResponse.RuntimeID {
		t.Fatal("restart should hand back a new runtime id")
	}
	if restartResponse.SessionID == "" {
		t.Fatal("restart should hand back the new session id")
	}
	if restartResponse.AttachToken == "" {
		t.Fatal("restart should hand back an attach token")
	}
}

// A device must not be able to restart (and so kill) another device's agent.
func TestRuntimeRestartRefusesAnotherDevicesRuntime(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)

	server := newConfiguredTestServerWithBaseDir(baseDir, config.Config{ListenAddr: "192.0.2.1:5788"})
	attachTestSessionService(t, server)
	owner := pairDevice(t, server)
	other := pairDevice(t, server)

	started := connectAgent(t, server, owner, "mock-acp")

	request := httptest.NewRequest(http.MethodPost, "/v1/runtimes/"+started.RuntimeID+"/restart", nil)
	request.Header.Set("Authorization", "Bearer "+other)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("restart status code = %d, want %d", recorder.Code, http.StatusForbidden)
	}
	rt, err := server.runtime.Get(started.RuntimeID)
	if err != nil {
		t.Fatalf("Get runtime: %v", err)
	}
	if rt.Status != runtime.StatusRunning {
		t.Fatalf("owner's runtime status = %q, want %q", rt.Status, runtime.StatusRunning)
	}
}

func TestRuntimeRestartWithEnvRequiresElevatedScopeByDefault(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtimeSvc := runtime.NewSupervisor(logger, baseDir, nil, nil, nil)
	server := newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "192.0.2.1:5788"},
		Logger:    logger,
		Catalog:   catalog.New(baseDir, nil),
		Runtime:   runtimeSvc,
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})
	attachTestSessionService(t, server)
	var token string
	t.Cleanup(func() {
		stopRequest := httptest.NewRequest(http.MethodPost, "/v1/agents/mock-acp/stop", nil)
		stopRequest.Header.Set("Authorization", "Bearer "+token)
		stopRecorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(stopRecorder, stopRequest)
		time.Sleep(150 * time.Millisecond)
	})
	token = pairDevice(t, server)

	startResponse := connectAgent(t, server, token, "mock-acp")

	restartBody, err := json.Marshal(runtimeRestartRequest{Env: map[string]string{"FERNGEIST_TEST_ENV": "forbidden"}})
	if err != nil {
		t.Fatalf("Marshal(restart) error = %v", err)
	}
	restartRequest := httptest.NewRequest(http.MethodPost, "/v1/runtimes/"+startResponse.RuntimeID+"/restart", bytes.NewReader(restartBody))
	restartRequest.Header.Set("Authorization", "Bearer "+token)
	restartRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(restartRecorder, restartRequest)
	if restartRecorder.Code != http.StatusForbidden {
		t.Fatalf("restart status code = %d, want %d", restartRecorder.Code, http.StatusForbidden)
	}
}

func TestExternalStdioRuntimeLifecycleEndpoints(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	binDir := filepath.Join(baseDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	buildMockStdioAgent(t, filepath.Join(binDir, namedBinary("codex-acp")))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	server := newTestServerWithBaseDirAndRegistry(baseDir, fakeCatalogRegistrySource{
		snapshot: acpregistry.Snapshot{
			Version: "1.0.0",
			Agents: map[string]acpregistry.AgentEntry{
				"codex-acp": {
					ID:      "codex-acp",
					Name:    "Codex CLI",
					Version: "0.10.0",
					// Force this test down the PATH-binary external launch path. If
					// npx is available on the host, the catalog prefers that over a
					// discovered binary and the test stops exercising the mock agent.
					DistributionKinds: []string{"binary"},
					CurrentBinary: &acpregistry.BinaryTarget{
						CommandName: "codex-acp",
					},
				},
			},
		},
	})
	attachTestSessionService(t, server)
	token := pairDevice(t, server)

	startResponse := connectAgent(t, server, token, "codex-acp")
	info, err := server.runtime.Get(startResponse.RuntimeID)
	if err != nil {
		t.Fatalf("runtime.Get() error = %v", err)
	}
	if info.LaunchMode != "external" {
		t.Fatalf("LaunchMode = %q, want %q", info.LaunchMode, "external")
	}
	if startResponse.WebSocketPath == "" {
		t.Fatal("WebSocketPath should not be empty")
	}
	t.Cleanup(func() {
		stopReq := httptest.NewRequest(http.MethodPost, "/v1/agents/codex-acp/stop", nil)
		stopReq.Header.Set("Authorization", "Bearer "+token)
		stopRec := httptest.NewRecorder()
		server.Handler().ServeHTTP(stopRec, stopReq)
	})
}

func dialTestWebSocket(t *testing.T, wsURL string) *websocket.Conn {
	t.Helper()

	conn, _, err := dialTestWebSocketConn(wsURL)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	return conn
}

func dialTestWebSocketConn(wsURL string) (*websocket.Conn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return websocket.Dial(ctx, wsURL, nil)
}

func newTestServer() *Server {
	return newConfiguredTestServer(config.Config{ListenAddr: "192.0.2.1:5788"})
}

func newConfiguredTestServer(cfg config.Config) *Server {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "192.0.2.1:5788"
	}
	return newTestServerFromDeps(Deps{
		Config:  cfg,
		Logger:  logger,
		Catalog: catalog.New(".", nil),
		Runtime: runtime.NewSupervisor(logger, ".", nil, nil, nil),
		Pairing: pairing.NewServiceWithOptions(logger, nil, pairing.Options{
			ArmTTL:                 cfg.PairingArmTTL,
			CredentialTTL:          cfg.CredentialTTL,
			GracePeriod:            cfg.CredentialGracePeriod,
			AllowDiagnosticsExport: cfg.AllowDiagnosticsExport,
			AllowRuntimeRestartEnv: cfg.AllowRuntimeRestartEnv,
		}),
		Discovery: discovery.New(logger),
	})
}

func newTestServerWithBaseDir(baseDir string) *Server {
	return newConfiguredTestServerWithBaseDir(baseDir, config.Config{ListenAddr: "192.0.2.1:5788"})
}

func newConfiguredTestServerWithBaseDir(baseDir string, cfg config.Config) *Server {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "192.0.2.1:5788"
	}
	return newTestServerFromDeps(Deps{
		Config:  cfg,
		Logger:  logger,
		Catalog: catalog.New(baseDir, nil),
		Runtime: runtime.NewSupervisor(logger, baseDir, nil, nil, nil),
		Pairing: pairing.NewServiceWithOptions(logger, nil, pairing.Options{
			ArmTTL:                 cfg.PairingArmTTL,
			CredentialTTL:          cfg.CredentialTTL,
			GracePeriod:            cfg.CredentialGracePeriod,
			AllowDiagnosticsExport: cfg.AllowDiagnosticsExport,
			AllowRuntimeRestartEnv: cfg.AllowRuntimeRestartEnv,
		}),
		Discovery: discovery.New(logger),
	})
}

func newTestServerWithBaseDirAndRegistry(baseDir string, registrySource catalog.RegistrySource) *Server {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return newTestServerFromDeps(Deps{
		Config:    config.Config{ListenAddr: "192.0.2.1:5788"},
		Logger:    logger,
		Catalog:   catalog.New(baseDir, registrySource),
		Runtime:   runtime.NewSupervisor(logger, baseDir, nil, nil, nil),
		Pairing:   pairing.NewService(logger, nil),
		Discovery: discovery.New(logger),
	})
}

func newTestServerWithStore(baseDir string, store *storage.SQLiteStore) *Server {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	catalogSvc := catalog.New(baseDir, nil)
	runtimeSvc := runtime.NewSupervisor(logger, baseDir, store, nil, nil)
	server := newTestServerFromDeps(Deps{
		Config:       config.Config{ListenAddr: "192.0.2.1:5788"},
		Logger:       logger,
		Catalog:      catalogSvc,
		Runtime:      runtimeSvc,
		Pairing:      pairing.NewService(logger, store),
		Discovery:    discovery.New(logger),
		CustomAgents: customagents.New(store, catalogSvc, runtimeSvc.List, logger),
		Push:         push.NewDispatcher(store, nil, logger),
	})
	server.workspaceSvc = testWorkspaceService(server, store)
	return server
}

type fakeRegistryStatusProvider struct {
	status acpregistry.Status
}

type fakeCatalogRegistrySource struct {
	snapshot acpregistry.Snapshot
	err      error
}

func (f fakeCatalogRegistrySource) Snapshot(context.Context) (acpregistry.Snapshot, error) {
	return f.snapshot, f.err
}

func (f fakeRegistryStatusProvider) Status() acpregistry.Status {
	return f.status
}

func pairDevice(t *testing.T, server *Server) string {
	t.Helper()
	return pairDeviceResponse(t, server).Token
}

func pairDeviceResponse(t *testing.T, server *Server) pairCompleteResponse {
	t.Helper()

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)
	if startRecorder.Code != http.StatusOK {
		t.Fatalf("pair start status = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	var startResponse pairStartResponse
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &startResponse); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}

	challengeStatusRequest := httptest.NewRequest(http.MethodGet, "/admin/v1/pairings/"+startResponse.ChallengeID, nil)
	challengeStatusRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(challengeStatusRecorder, challengeStatusRequest)
	if challengeStatusRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing status = %d, want %d", challengeStatusRecorder.Code, http.StatusOK)
	}

	var challengeStatus adminPairingResponse
	if err := json.Unmarshal(challengeStatusRecorder.Body.Bytes(), &challengeStatus); err != nil {
		t.Fatalf("Unmarshal(admin pairing status) error = %v", err)
	}

	body, err := json.Marshal(pairCompleteRequest{
		ChallengeID: startResponse.ChallengeID,
		Code:        challengeStatus.Code,
		DeviceName:  "Pixel 9",
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	completeRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
	completeRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(completeRecorder, completeRequest)

	if completeRecorder.Code != http.StatusOK {
		t.Fatalf("pair complete status = %d, want %d", completeRecorder.Code, http.StatusOK)
	}

	var completeResponse pairCompleteResponse
	if err := json.Unmarshal(completeRecorder.Body.Bytes(), &completeResponse); err != nil {
		t.Fatalf("Unmarshal(complete) error = %v", err)
	}
	return completeResponse
}

type proofTestCredential struct {
	token      string
	privateKey *ecdsa.PrivateKey
}

func pairDeviceWithProof(t *testing.T, server *Server) proofTestCredential {
	t.Helper()

	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	publicKeyBytes, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey() error = %v", err)
	}

	armRequest := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRecorder, armRequest)
	if armRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing start status = %d, want %d", armRecorder.Code, http.StatusOK)
	}

	startRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(startRecorder, startRequest)
	if startRecorder.Code != http.StatusOK {
		t.Fatalf("pair start status = %d, want %d", startRecorder.Code, http.StatusOK)
	}

	var startResponse pairStartResponse
	if err := json.Unmarshal(startRecorder.Body.Bytes(), &startResponse); err != nil {
		t.Fatalf("Unmarshal(start) error = %v", err)
	}

	challengeStatusRequest := httptest.NewRequest(http.MethodGet, "/admin/v1/pairings/"+startResponse.ChallengeID, nil)
	challengeStatusRecorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(challengeStatusRecorder, challengeStatusRequest)
	if challengeStatusRecorder.Code != http.StatusOK {
		t.Fatalf("admin pairing status = %d, want %d", challengeStatusRecorder.Code, http.StatusOK)
	}

	var challengeStatus adminPairingResponse
	if err := json.Unmarshal(challengeStatusRecorder.Body.Bytes(), &challengeStatus); err != nil {
		t.Fatalf("Unmarshal(admin pairing status) error = %v", err)
	}

	body, err := json.Marshal(pairCompleteRequest{
		ChallengeID:    startResponse.ChallengeID,
		Code:           challengeStatus.Code,
		DeviceName:     "Pixel 9",
		ProofPublicKey: base64.RawURLEncoding.EncodeToString(publicKeyBytes),
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	completeRequest := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body))
	completeRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(completeRecorder, completeRequest)
	if completeRecorder.Code != http.StatusOK {
		t.Fatalf("pair complete status = %d, want %d", completeRecorder.Code, http.StatusOK)
	}

	var completeResponse pairCompleteResponse
	if err := json.Unmarshal(completeRecorder.Body.Bytes(), &completeResponse); err != nil {
		t.Fatalf("Unmarshal(complete) error = %v", err)
	}
	return proofTestCredential{token: completeResponse.Token, privateKey: privateKey}
}

func signProofRequest(t *testing.T, request *http.Request, credential proofTestCredential, body []byte, proofTime time.Time, nonce string) {
	t.Helper()
	request.Header.Set("Authorization", "Bearer "+credential.token)
	timestamp := fmt.Sprintf("%d", proofTime.UTC().Unix())
	bodyHash := sha256.Sum256(body)
	message := buildProofMessage(request.Method, requestPathWithRawQuery(request), credential.token, timestamp, nonce, base64.RawURLEncoding.EncodeToString(bodyHash[:]))
	digest := sha256.Sum256([]byte(message))
	signature, err := ecdsa.SignASN1(rand.Reader, credential.privateKey, digest[:])
	if err != nil {
		t.Fatalf("SignASN1() error = %v", err)
	}
	request.Header.Set(proofHeaderTimestamp, timestamp)
	request.Header.Set(proofHeaderNonce, nonce)
	request.Header.Set(proofHeaderSignature, base64.RawURLEncoding.EncodeToString(signature))
}

func buildMockAgent(t *testing.T, baseDir string) {
	t.Helper()

	binDir := filepath.Join(baseDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	outputPath := filepath.Join(binDir, mockAgentBinaryName())
	command := exec.Command("go", "build", "-o", outputPath, "./cmd/mock-stdio-agent")
	command.Dir = filepath.Join("..", "..")
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		t.Fatalf("go build mock agent error = %v", err)
	}
}

func buildMockStdioAgent(t *testing.T, outputPath string) {
	t.Helper()

	command := exec.Command("go", "build", "-o", outputPath, "./cmd/mock-stdio-agent")
	command.Dir = filepath.Join("..", "..")
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		t.Fatalf("go build mock stdio agent error = %v", err)
	}
}

func mockAgentBinaryName() string {
	if os.PathSeparator == '\\' {
		return "mock-stdio-agent.exe"
	}
	return "mock-stdio-agent"
}

func namedBinary(name string) string {
	if os.PathSeparator == '\\' {
		return name + ".exe"
	}
	return name
}

func findAgentState(t *testing.T, agents []agentRuntimeState, id string) agentRuntimeState {
	t.Helper()

	for _, agent := range agents {
		if agent.ID == id {
			return agent
		}
	}
	t.Fatalf("agent %q not found", id)
	return agentRuntimeState{}
}

// ---- Session test harness ----

type sessionTestHarness struct {
	t         *testing.T
	server    *Server
	token     string
	deviceID  string
	runtimeID string
	tokenSvc  *session.TokenService
}

// newHarnessBaseDir creates a temp dir for test harnesses whose cleanup is
// tolerant of transient RemoveAll failures.
//
// On Linux CI runners /tmp is an overlayfs, where os.RemoveAll can transiently
// fail with "directory not empty" (ENOTEMPTY) if a concurrent process creates
// an entry in the tree mid-walk — Go's built-in single retry is not always
// enough under heavy parallel load. t.TempDir() has no retry, so a flaky CI
// fails on cleanup of the mock-agent tree. This helper retries the removal.
func newHarnessBaseDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ferngeist-harness-*")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() {
		for attempt := 0; attempt < 5; attempt++ {
			if err := os.RemoveAll(dir); err == nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Logf("cleanup: RemoveAll(%s) error = %v", dir, err)
		}
	})
	return dir
}

// attachTestSessionService wires a real session service, backed by an ephemeral
// store, onto a test server so the agent connect/stop/restart endpoints (which
// launch and own the agent process) work. Shutdown stops every agent process the
// service launched, so tests need no separate process cleanup.
func attachTestSessionService(t *testing.T, server *Server) *session.RuntimeSession {
	t.Helper()

	store, err := storage.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessionSvc := session.NewRuntimeSession(logger, store, server.runtime, session.NewTokenService(logger), session.Config{
		MaxDisconnected: 5 * time.Minute,
		MaxPerDevice:    3,
	})
	server.sessionSvc = sessionSvc
	t.Cleanup(sessionSvc.Shutdown)
	return sessionSvc
}

// connectAgent POSTs the agent connect endpoint, which starts the agent and
// creates its resilient session in one step, and returns the parsed response.
func connectAgent(t *testing.T, server *Server, token, agentID string) runtimeConnectResponse {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/v1/agents/"+agentID+"/connect", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("connect %s status = %d, body=%s", agentID, rec.Code, rec.Body.String())
	}

	var resp runtimeConnectResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("Unmarshal(connect) error = %v", err)
	}
	return resp
}

func newSessionTestHarness(t *testing.T) *sessionTestHarness {
	t.Helper()

	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)

	store, err := storage.Open(filepath.Join(baseDir, "test.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { store.Close() })

	server := newTestServerWithStore(baseDir, store)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tokenSvc := session.NewTokenService(logger)
	sessionSvc := session.NewRuntimeSession(logger, store, server.runtime, tokenSvc, session.Config{
		MaxDisconnected: 5 * time.Minute,
		MaxPerDevice:    3,
	})
	server.sessionSvc = sessionSvc
	t.Cleanup(sessionSvc.Shutdown)

	armReq := httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil)
	armRec := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(armRec, armReq)
	if armRec.Code != http.StatusOK {
		t.Fatalf("admin pairing start status = %d", armRec.Code)
	}

	startPairReq := httptest.NewRequest(http.MethodPost, "/v1/pair/start", nil)
	startPairRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(startPairRec, startPairReq)
	if startPairRec.Code != http.StatusOK {
		t.Fatalf("pair start status = %d", startPairRec.Code)
	}
	var startPairResp pairStartResponse
	if err := json.Unmarshal(startPairRec.Body.Bytes(), &startPairResp); err != nil {
		t.Fatalf("Unmarshal(pair start) error = %v", err)
	}

	challengeReq := httptest.NewRequest(http.MethodGet, "/admin/v1/pairings/"+startPairResp.ChallengeID, nil)
	challengeRec := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(challengeRec, challengeReq)
	if challengeRec.Code != http.StatusOK {
		t.Fatalf("admin challenge status = %d", challengeRec.Code)
	}
	var challengeResp adminPairingResponse
	if err := json.Unmarshal(challengeRec.Body.Bytes(), &challengeResp); err != nil {
		t.Fatalf("Unmarshal(challenge) error = %v", err)
	}

	completeBody, err := json.Marshal(pairCompleteRequest{
		ChallengeID: startPairResp.ChallengeID,
		Code:        challengeResp.Code,
		DeviceName:  "Session Test Device",
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	completeReq := httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(completeBody))
	completeRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(completeRec, completeReq)
	if completeRec.Code != http.StatusOK {
		t.Fatalf("pair complete status = %d", completeRec.Code)
	}
	var completeResp pairCompleteResponse
	if err := json.Unmarshal(completeRec.Body.Bytes(), &completeResp); err != nil {
		t.Fatalf("Unmarshal(complete) error = %v", err)
	}
	return &sessionTestHarness{
		t:        t,
		server:   server,
		token:    completeResp.Token,
		deviceID: completeResp.DeviceID,
		tokenSvc: tokenSvc,
	}
}

// createSession launches the mock agent and creates its session directly
// through the session service, recording the session's runtime id for the
// WebSocket path used by the handler tests.
func (h *sessionTestHarness) createSession() string {
	h.t.Helper()

	agent, err := h.server.catalog.Get("mock-acp")
	if err != nil {
		h.t.Fatalf("catalog.Get(mock-acp) error = %v", err)
	}
	sess, _, err := h.server.sessionSvc.Create(context.Background(), agent, h.deviceID, nil)
	if err != nil {
		h.t.Fatalf("session.Create() error = %v", err)
	}
	h.runtimeID = sess.RuntimeID
	return sess.ID
}

// ---- Session handler tests ----

func TestSessionListReturnsCreatedSessions(t *testing.T) {
	h := newSessionTestHarness(t)
	sessionID := h.createSession()

	request := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
	request.Header.Set("Authorization", "Bearer "+h.token)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var resp sessionListResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if len(resp.Sessions) != 1 {
		t.Fatalf("len(sessions) = %d, want 1", len(resp.Sessions))
	}
	if resp.Sessions[0].SessionID != sessionID {
		t.Fatalf("SessionID = %q, want %q", resp.Sessions[0].SessionID, sessionID)
	}
}

func TestSessionResumeReturnsAttachToken(t *testing.T) {
	h := newSessionTestHarness(t)
	sessionID := h.createSession()

	request := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sessionID+"/resume", nil)
	request.Header.Set("Authorization", "Bearer "+h.token)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d, body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}

	var resp sessionResumeResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if len(resp.AttachToken) != 64 {
		t.Fatalf("AttachToken = %q, want 64-char hex string", resp.AttachToken)
	}
}

func TestSessionResumeHandler_Unauthorized(t *testing.T) {
	h := newSessionTestHarness(t)

	request := httptest.NewRequest(http.MethodPost, "/v1/sessions/nonexistent/resume", nil)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}

func TestSessionResumeHandler_NotFound(t *testing.T) {
	h := newSessionTestHarness(t)

	request := httptest.NewRequest(http.MethodPost, "/v1/sessions/nonexistent/resume", nil)
	request.Header.Set("Authorization", "Bearer "+h.token)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusBadRequest)
	}

	var errResp errorResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if errResp.Error != session.ErrSessionNotFound.Error() {
		t.Fatalf("error = %q, want %q", errResp.Error, session.ErrSessionNotFound.Error())
	}
}

func TestSessionListReturnsEmptyListWhenNoSessions(t *testing.T) {
	h := newSessionTestHarness(t)

	request := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
	request.Header.Set("Authorization", "Bearer "+h.token)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusOK)
	}

	var resp sessionListResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if len(resp.Sessions) != 0 {
		t.Fatalf("len(sessions) = %d, want 0", len(resp.Sessions))
	}
}

func TestSessionCloseReturnsNoContent(t *testing.T) {
	h := newSessionTestHarness(t)
	sessionID := h.createSession()

	request := httptest.NewRequest(http.MethodDelete, "/v1/sessions/"+sessionID, nil)
	request.Header.Set("Authorization", "Bearer "+h.token)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status code = %d, want %d, body=%s", recorder.Code, http.StatusNoContent, recorder.Body.String())
	}
}

func TestSessionCloseHandler_Unauthorized(t *testing.T) {
	h := newSessionTestHarness(t)

	request := httptest.NewRequest(http.MethodDelete, "/v1/sessions/nonexistent", nil)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}

func TestSessionCloseHandler_NotFound(t *testing.T) {
	h := newSessionTestHarness(t)
	token := pairDevice(t, h.server)
	// Use a different device token to avoid matching the session harness device
	request := httptest.NewRequest(http.MethodDelete, "/v1/sessions/nonexistent", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
}

func TestSessionWebSocketRejectsInvalidAttachToken(t *testing.T) {
	h := newSessionTestHarness(t)

	// The invalid attach token is rejected before the runtime path is checked,
	// so any non-empty runtime id reaches the 401 branch.
	request := httptest.NewRequest(http.MethodGet, "/v1/acp/runtime-id?sessionId=xxx&attachToken=yyy", nil)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status code = %d, want %d, body=%s", recorder.Code, http.StatusUnauthorized, recorder.Body.String())
	}
}

func TestSessionWebSocketHandler_SessionNotFound(t *testing.T) {
	h := newSessionTestHarness(t)

	attachToken, _ := h.tokenSvc.Mint("nonexistent", h.deviceID, 5*time.Minute)

	request := httptest.NewRequest(http.MethodGet, "/v1/acp/runtime-id?sessionId=nonexistent&attachToken="+attachToken, nil)
	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status code = %d, want %d, body=%s", recorder.Code, http.StatusConflict, recorder.Body.String())
	}
}

func TestSessionEndpointsReturnServiceUnavailableWhenNoSessionService(t *testing.T) {
	server := newTestServer()
	token := pairDevice(t, server)

	t.Run("Resume", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/v1/sessions/xxx/resume", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
		}
	})

	t.Run("List", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
		}
	})

	t.Run("Close", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodDelete, "/v1/sessions/xxx", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status code = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
		}
	})
}

func TestSessionWebSocketRuntimeMismatch(t *testing.T) {
	h := newSessionTestHarness(t)
	sessionID := h.createSession()

	resumeReq := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sessionID+"/resume", nil)
	resumeReq.Header.Set("Authorization", "Bearer "+h.token)
	resumeRec := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(resumeRec, resumeReq)
	if resumeRec.Code != http.StatusOK {
		t.Fatalf("resume status = %d, want %d", resumeRec.Code, http.StatusOK)
	}

	var resumeResp sessionResumeResponse
	if err := json.Unmarshal(resumeRec.Body.Bytes(), &resumeResp); err != nil {
		t.Fatalf("Unmarshal(resume) error = %v", err)
	}

	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") +
		"/v1/acp/wrong-runtime-id" +
		"?sessionId=" + sessionID +
		"&attachToken=" + resumeResp.AttachToken

	_, _, err := dialTestWebSocketConn(wsURL)
	if err == nil {
		t.Fatal("expected WebSocket dial to fail (runtime ID mismatch)")
	}
}

func TestSessionWebSocketReconnect(t *testing.T) {
	h := newSessionTestHarness(t)
	sessionID := h.createSession()

	resumeReq := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sessionID+"/resume", nil)
	resumeReq.Header.Set("Authorization", "Bearer "+h.token)
	resumeRec := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(resumeRec, resumeReq)
	if resumeRec.Code != http.StatusOK {
		t.Fatalf("resume status = %d, want %d", resumeRec.Code, http.StatusOK)
	}

	var resumeResp sessionResumeResponse
	if err := json.Unmarshal(resumeRec.Body.Bytes(), &resumeResp); err != nil {
		t.Fatalf("Unmarshal(resume) error = %v", err)
	}

	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") +
		"/v1/acp/" + h.runtimeID +
		"?sessionId=" + sessionID +
		"&attachToken=" + resumeResp.AttachToken

	conn := dialTestWebSocket(t, wsURL)
	defer func() { _ = conn.CloseNow() }()

	readCtx, readCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer readCancel()

	if err := conn.Write(readCtx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"1","method":"ping"}`)); err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	_ = conn.CloseNow()
}

func TestDeviceRevocationEndsACPAccess(t *testing.T) {
	h := newSessionTestHarness(t)
	active := connectAgent(t, h.server, h.token, "mock-acp")
	pending := connectAgent(t, h.server, h.token, "mock-acp")
	other := connectAgent(t, h.server, pairDevice(t, h.server), "mock-acp")
	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()

	wsURL := func(resp runtimeConnectResponse) string {
		return "ws" + strings.TrimPrefix(ts.URL, "http") + resp.WebSocketPath +
			"?sessionId=" + resp.SessionID + "&attachToken=" + resp.AttachToken
	}
	conn := dialTestWebSocket(t, wsURL(active))
	t.Cleanup(func() { _ = conn.CloseNow() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)); err != nil {
		t.Fatalf("initialize write: %v", err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("initialize response: %v", err)
	}

	revoke := httptest.NewRecorder()
	h.server.AdminHandler().ServeHTTP(revoke, httptest.NewRequest(http.MethodDelete, "/admin/v1/devices/"+h.deviceID, nil))
	if revoke.Code != http.StatusOK {
		t.Fatalf("revoke status = %d, body = %s", revoke.Code, revoke.Body.String())
	}

	t.Run("active socket closes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
			t.Fatalf("revoked socket read = %v, want server disconnect", err)
		}
		if _, err := h.server.sessionSvc.GetPump(active.SessionID); err != nil {
			t.Fatalf("revocation removed the agent session: %v", err)
		}
	})
	t.Run("pending token is rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, wsURL(pending), nil)
		rec := httptest.NewRecorder()
		h.server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attach status = %d, want 401", rec.Code)
		}
	})
	otherConn := dialTestWebSocket(t, wsURL(other))
	_ = otherConn.CloseNow()
}

func TestAgentConnectReturnsSessionIDAndAttachToken(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)

	server := newTestServerWithBaseDir(baseDir)
	attachTestSessionService(t, server)
	bearerToken := pairDevice(t, server)

	connectResp := connectAgent(t, server, bearerToken, "mock-acp")
	if connectResp.RuntimeID == "" {
		t.Fatal("RuntimeID should not be empty")
	}
	if len(connectResp.SessionID) != 32 {
		t.Fatalf("SessionID = %q, want 32-char hex string", connectResp.SessionID)
	}
	if len(connectResp.AttachToken) != 64 {
		t.Fatalf("AttachToken = %q, want 64-char hex string", connectResp.AttachToken)
	}
}

func TestColdRegistryConnectReportsRetryAndProgress(t *testing.T) {
	downloadStopped := make(chan struct{}, 1)
	artifact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "12345") // Leave half the artifact pending.
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		<-r.Context().Done()
		select {
		case downloadStopped <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(artifact.Close)
	server := newColdRegistryTestServer(t, artifact.URL+"/mock")
	token := pairDevice(t, server)

	check := func(ctx context.Context) int64 {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/agents/cold-registry-probe/connect", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		var body struct {
			Code          string `json:"code"`
			BytesReceived int64  `json:"bytesReceived"`
			BytesTotal    int64  `json:"bytesTotal"`
		}
		err := json.Unmarshal(rec.Body.Bytes(), &body)
		if err != nil || rec.Code != http.StatusServiceUnavailable || body.Code != "agent_installing" ||
			rec.Header().Get("Retry-After") != "2" {
			t.Fatalf("connect status=%d headers=%v body=%s", rec.Code, rec.Header(), rec.Body)
		}
		if body.BytesReceived > 0 && (body.BytesReceived != 5 || body.BytesTotal != 10) {
			t.Fatalf("progress = %d/%d, want 5/10", body.BytesReceived, body.BytesTotal)
		}
		return body.BytesReceived
	}

	ctx, cancel := context.WithCancel(t.Context())
	check(ctx)
	cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(2 * time.Second)
	for check(t.Context()) == 0 {
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatal("install made no progress after the first request was cancelled")
		}
	}

	server.runtime.Close()
	select {
	case <-downloadStopped:
	case <-time.After(2 * time.Second):
		t.Fatal("closing the runtime left the download running")
	}
}

func newColdRegistryTestServer(t *testing.T, artifactURL string) *Server {
	t.Helper()
	baseDir := t.TempDir()
	registry := fakeCatalogRegistrySource{snapshot: acpregistry.Snapshot{
		Version: "1.0.0",
		Agents: map[string]acpregistry.AgentEntry{
			"cold-registry-probe": {
				ID:                "cold-registry-probe",
				Version:           "1.0.0",
				DistributionKinds: []string{"binary"},
				CurrentBinary: &acpregistry.BinaryTarget{
					CommandName: "ferngeist-cold-test-agent",
					Command:     "mock",
					ArchiveURL:  artifactURL,
				},
			},
		},
	}}
	server := newTestServerWithBaseDirAndRegistry(baseDir, registry)
	installer := acquire.New(server.logger, t.TempDir(), nil, nil)
	server.runtime = runtime.NewSupervisor(server.logger, baseDir, nil, installer, nil)
	t.Cleanup(server.runtime.Close)
	attachTestSessionService(t, server)
	return server
}

func TestAgentConnectLogsLaunchFailure(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)
	server := newTestServerWithBaseDir(baseDir)
	store, err := storage.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server.sessionSvc = session.NewRuntimeSession(logger, store, server.runtime, session.NewTokenService(logger), session.Config{})
	t.Cleanup(server.sessionSvc.Shutdown)
	token := pairDevice(t, server)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	server.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	req := httptest.NewRequest(http.MethodPost, "/v1/agents/mock-acp/connect", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != "{\"error\":\"failed to start agent\"}\n" {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
	var record struct {
		Level   string `json:"level"`
		AgentID string `json:"agent_id"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(bytes.NewReader(logs.Bytes())).Decode(&record); err != nil {
		t.Fatalf("decode log %q: %v", logs.String(), err)
	}
	if record.Level != "ERROR" || record.AgentID != "mock-acp" || !strings.Contains(record.Error, "database is closed") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
	if strings.Contains(logs.String(), token) {
		t.Fatal("log contains bearer token")
	}
}

func TestAgentLaunchErrorOmitsDownloadURL(t *testing.T) {
	var logs bytes.Buffer
	server := newTestServer()
	server.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	rec := httptest.NewRecorder()
	server.writeAgentLaunchError(rec, "agent", &url.Error{Op: "Get", URL: "https://example.com/?token=secret", Err: context.DeadlineExceeded})
	if rec.Code != http.StatusInternalServerError || !strings.Contains(logs.String(), "context deadline exceeded") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("response = %d, log = %s", rec.Code, logs.String())
	}
}

func TestAgentLaunchWithoutMemoryTellsTheClientWhy(t *testing.T) {
	server := newTestServer()
	rec := httptest.NewRecorder()
	server.writeAgentLaunchError(rec, "agent", fmt.Errorf("%w: stop other agents", acquire.ErrOutOfMemory))
	want := "{\"error\":\"out of memory: stop other agents\",\"code\":\"out_of_memory\"}\n"
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != want || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
}

// Agent control endpoints that need the session service must fail loudly (503)
// when the server was built without one, instead of silently doing nothing.
func TestAgentControlEndpointsReturnServiceUnavailableWithoutSessionSvc(t *testing.T) {
	baseDir := newHarnessBaseDir(t)
	buildMockAgent(t, baseDir)

	server := newTestServerWithBaseDir(baseDir)
	token := pairDevice(t, server)

	for _, tc := range []struct {
		name   string
		method string
		path   string
	}{
		{"Connect", http.MethodPost, "/v1/agents/mock-acp/connect"},
		{"Stop", http.MethodPost, "/v1/agents/mock-acp/stop"},
		{"Restart", http.MethodPost, "/v1/runtimes/some-runtime/restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
			}
		})
	}
}

func TestAuthRefreshRecoversExpiredCredentialWithinGrace(t *testing.T) {
	server := newConfiguredTestServer(config.Config{
		ListenAddr:            "192.0.2.1:5788",
		CredentialTTL:         time.Hour,
		CredentialGracePeriod: 24 * time.Hour,
	})
	credential := pairDeviceWithProof(t, server)

	// Pairing happened at real time, so ExpiresAt = real + 1h (CredentialTTL).
	// Move both clocks to 2h past expiry — within the 24h grace window.
	recoveredAt := time.Now().UTC().Add(2 * time.Hour)
	server.pairing.SetClockForTesting(func() time.Time { return recoveredAt })
	server.now = func() time.Time { return recoveredAt }

	// Any request now 401s (soft-expired, not deleted).
	expiredRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, expiredRequest, credential, nil, recoveredAt, "nonce-expired-check")
	expiredRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(expiredRecorder, expiredRequest)
	if expiredRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("expired status code = %d, want %d", expiredRecorder.Code, http.StatusUnauthorized)
	}

	// Refresh with the old (expired) bearer + fresh proof: succeeds within grace.
	refreshRequest := httptest.NewRequest(http.MethodPost, "/v1/auth/refresh", nil)
	signProofRequest(t, refreshRequest, credential, nil, recoveredAt, "nonce-recover")
	refreshRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(refreshRecorder, refreshRequest)
	if refreshRecorder.Code != http.StatusOK {
		t.Fatalf("refresh status code = %d, want %d", refreshRecorder.Code, http.StatusOK)
	}

	var refreshed pairCompleteResponse
	if err := json.Unmarshal(refreshRecorder.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("Unmarshal(refresh) error = %v", err)
	}
	if refreshed.Token == "" {
		t.Fatal("refreshed token should not be empty")
	}
	if refreshed.Token == credential.token {
		t.Fatal("refresh should rotate the token")
	}
	if !refreshed.ExpiresAt.After(recoveredAt) {
		t.Fatalf("ExpiresAt = %v, want after %v", refreshed.ExpiresAt, recoveredAt)
	}

	// Old token is dead; new token works with proof.
	oldRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, oldRequest, credential, nil, recoveredAt, "nonce-old")
	oldRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(oldRecorder, oldRequest)
	if oldRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("old token status code = %d, want %d", oldRecorder.Code, http.StatusUnauthorized)
	}

	credential.token = refreshed.Token
	newRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, newRequest, credential, nil, recoveredAt, "nonce-new")
	newRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(newRecorder, newRequest)
	if newRecorder.Code != http.StatusOK {
		t.Fatalf("new token status code = %d, want %d", newRecorder.Code, http.StatusOK)
	}
}

func TestAuthRefreshRejectsPastGraceWithDistinctError(t *testing.T) {
	server := newConfiguredTestServer(config.Config{
		ListenAddr:            "192.0.2.1:5788",
		CredentialTTL:         time.Hour,
		CredentialGracePeriod: time.Hour,
	})
	credential := pairDeviceWithProof(t, server)

	// Pairing at real time -> ExpiresAt = real + 1h. Advance to 3h after pairing
	// (2h past expiry), which is past the 1h grace window.
	pastGrace := time.Now().UTC().Add(3 * time.Hour)
	server.pairing.SetClockForTesting(func() time.Time { return pastGrace })
	server.now = func() time.Time { return pastGrace }

	refreshRequest := httptest.NewRequest(http.MethodPost, "/v1/auth/refresh", nil)
	signProofRequest(t, refreshRequest, credential, nil, pastGrace, "nonce-past-grace")
	refreshRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(refreshRecorder, refreshRequest)

	if refreshRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("refresh status code = %d, want %d", refreshRecorder.Code, http.StatusUnauthorized)
	}
	var response errorResponse
	if err := json.Unmarshal(refreshRecorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response.Error != pairing.ErrCredentialGraceExpired.Error() {
		t.Fatalf("error = %q, want %q", response.Error, pairing.ErrCredentialGraceExpired.Error())
	}
}

// A refresh whose response never reached the client must not brick the pairing.
// The app still holds the token it had; answering "credential invalid" is the
// one error it acts on by deleting the gateway and its agent bindings, so the
// gateway exchanges the rotated token for the live one instead.
func TestAuthRefreshExchangesRotatedTokenWithinOverlap(t *testing.T) {
	server := newConfiguredTestServer(config.Config{
		ListenAddr:    "192.0.2.1:5788",
		CredentialTTL: 24 * time.Hour,
	})
	credential := pairDeviceWithProof(t, server)

	refreshAt := time.Now().UTC()
	server.pairing.SetClockForTesting(func() time.Time { return refreshAt })
	server.now = func() time.Time { return refreshAt }

	first := httptest.NewRequest(http.MethodPost, "/v1/auth/refresh", nil)
	signProofRequest(t, first, credential, nil, refreshAt, "nonce-lost-response")
	firstRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(firstRecorder, first)
	if firstRecorder.Code != http.StatusOK {
		t.Fatalf("refresh status code = %d, want %d", firstRecorder.Code, http.StatusOK)
	}
	var lost pairCompleteResponse
	if err := json.Unmarshal(firstRecorder.Body.Bytes(), &lost); err != nil {
		t.Fatalf("Unmarshal(refresh) error = %v", err)
	}
	if lost.Token == credential.token {
		t.Fatal("refresh should rotate the token")
	}

	// The client never received that response and retries with the token it has,
	// with a fresh proof nonce.
	retry := httptest.NewRequest(http.MethodPost, "/v1/auth/refresh", nil)
	signProofRequest(t, retry, credential, nil, refreshAt, "nonce-lost-response-retry")
	retryRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(retryRecorder, retry)
	if retryRecorder.Code != http.StatusOK {
		t.Fatalf("retry status code = %d, want %d", retryRecorder.Code, http.StatusOK)
	}
	var retried pairCompleteResponse
	if err := json.Unmarshal(retryRecorder.Body.Bytes(), &retried); err != nil {
		t.Fatalf("Unmarshal(retry) error = %v", err)
	}
	if retried.Token != lost.Token {
		t.Fatalf("retry token = %q, want the live token %q", retried.Token, lost.Token)
	}

	// The recovered token is the live one: it authenticates with proof.
	credential.token = retried.Token
	liveRequest := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	signProofRequest(t, liveRequest, credential, nil, refreshAt, "nonce-recovered")
	liveRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(liveRecorder, liveRequest)
	if liveRecorder.Code != http.StatusOK {
		t.Fatalf("recovered token status code = %d, want %d", liveRecorder.Code, http.StatusOK)
	}
}

func TestAdminListenerRequiresConfiguredToken(t *testing.T) {
	const token = "test-admin-token-123"
	t.Setenv("FERNGEIST_GATEWAY_ADMIN_TOKEN", token)
	t.Setenv("FERNGEIST_GATEWAY_ADMIN_ADDR", "127.0.0.1:0")
	handler := newConfiguredTestServer(config.Load()).adminServer.Handler
	cases := []struct {
		name, authorization string
		want                int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"malformed", "Basic " + token, http.StatusUnauthorized},
		{"wrong length", "Bearer short", http.StatusUnauthorized},
		{"wrong token", "Bearer " + strings.Repeat("x", len(token)), http.StatusUnauthorized},
		{"correct", "Bearer " + token, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/admin/v1/status", nil)
			if tc.authorization != "" {
				request.Header.Set("Authorization", tc.authorization)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != tc.want || strings.Contains(recorder.Body.String(), token) {
				t.Fatalf("status = %d, want %d, and response must omit the token", recorder.Code, tc.want)
			}
		})
	}
}

func TestAdminListenerRejectsBrowserRequests(t *testing.T) {
	server := newConfiguredTestServer(config.Config{AdminListenAddr: "127.0.0.1:0"})
	handler := server.adminServer.Handler
	cases := []struct {
		name, host, origin string
		want               int
	}{
		{"loopback ip", "127.0.0.1:5789", "", http.StatusOK},
		{"localhost", "localhost:5789", "", http.StatusOK},
		{"ipv6", "[::1]:5789", "", http.StatusOK},
		{"rebound hostname", "attacker.example:5789", "", http.StatusForbidden},
		{"cross-site origin", "127.0.0.1:5789", "https://attacker.example", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/admin/v1/devices", nil)
			request.Host = tc.host
			if tc.origin != "" {
				request.Header.Set("Origin", tc.origin)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != tc.want {
				t.Fatalf("status = %d, want %d", recorder.Code, tc.want)
			}
		})
	}
}

func newTestServerFromDeps(deps Deps) *Server {
	if deps.CustomAgents == nil {
		deps.CustomAgents = customagents.New(nil, deps.Catalog, deps.Runtime.List, deps.Logger)
	}
	server := NewServer(deps)
	server.workspaceSvc = testWorkspaceService(server, nil)
	return server
}

func testWorkspaceService(server *Server, store *storage.SQLiteStore) *workspace.Service {
	return workspace.New(func() *storage.SQLiteStore { return store }, server.logger, func() time.Time { return server.now() }, func(match func(string) bool) []string {
		if server.sessionSvc == nil {
			return nil
		}
		return server.sessionSvc.ChatsUsing(match)
	}, nil)
}

func TestPairingUsesLiveTunnelURL(t *testing.T) {
	for _, bootURL := range []string{"", "https://gateway-a.tail.ts.net"} {
		t.Run(bootURL, func(t *testing.T) {
			server := newTestServer()
			server.cfg.ListenAddr = "127.0.0.1:5788"
			server.cfg.EnableLAN = false
			server.cfg.PublicBaseURL = bootURL
			server.cfg.TailscaleMode = "auto"
			server.SetPublicURL("https://gateway-b.tail.ts.net")
			recorder := httptest.NewRecorder()
			server.AdminHandler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil))
			var response adminPairingResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusOK || response.Host != "gateway-b.tail.ts.net" {
				t.Fatalf("status=%d pairing host=%q; want 200 and live gateway-b endpoint", recorder.Code, response.Host)
			}
		})
	}
}

func TestManagedPairingRejectsRememberedURLUntilProvisioned(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot *remote.RemoteSetupSnapshot
		message  string
	}{
		{"pending", nil, "provision"},
		{"blocked", &remote.RemoteSetupSnapshot{Hint: "enable Funnel"}, "enable Funnel"},
		{"failed", &remote.RemoteSetupSnapshot{LastErr: "connection refused"}, "connection refused"},
		{"login", &remote.RemoteSetupSnapshot{AuthRequired: true, AuthURL: "https://login.example"}, "https://login.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer()
			server.cfg.TailscaleMode = "auto"
			server.cfg.PublicBaseURL = "https://old.tail.ts.net"
			server.SetRemoteSetup(func() *remote.RemoteSetupSnapshot { return tc.snapshot })
			status := httptest.NewRecorder()
			server.AdminHandler().ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/admin/v1/status", nil))
			var response adminStatusResponse
			if err := json.Unmarshal(status.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.PairingTarget.Reachable || !strings.Contains(response.PairingTarget.Error, tc.message) {
				t.Fatalf("pairing target = %+v", response.PairingTarget)
			}
			var wire struct {
				PairingTarget struct {
					Pending bool `json:"pending"`
				} `json:"pairingTarget"`
			}
			if err := json.Unmarshal(status.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			if !wire.PairingTarget.Pending {
				t.Fatal("managed provisioning should be reported as pending")
			}
			start := httptest.NewRecorder()
			server.AdminHandler().ServeHTTP(start, httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil))
			if start.Code != http.StatusServiceUnavailable || !strings.Contains(start.Body.String(), tc.message) {
				t.Fatalf("start = %d %s", start.Code, start.Body.String())
			}
			if _, ok := server.pairing.ActiveChallenge(); ok {
				t.Fatal("created a challenge without a usable target")
			}
		})
	}
}

func TestPairingStartReportsInvalidTarget(t *testing.T) {
	server := newTestServer()
	server.cfg.PublicBaseURL = "://invalid"
	recorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/admin/v1/pairings/start", nil))
	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "public base URL is invalid") {
		t.Fatalf("start = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestFailedNonRetryingRemoteSetupIsNotPending(t *testing.T) {
	server := newTestServer()
	server.cfg.TailscaleMode = "auto"
	server.cfg.TailscaleAuthKey = "test-key"
	server.SetRemoteSetup(func() *remote.RemoteSetupSnapshot {
		return &remote.RemoteSetupSnapshot{LastErr: "setup failed"}
	})
	recorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/admin/v1/status", nil))
	var response adminStatusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.PairingTarget.Pending || !strings.Contains(response.PairingTarget.Error, "setup failed") {
		t.Fatalf("pairing target = %+v", response.PairingTarget)
	}
}
