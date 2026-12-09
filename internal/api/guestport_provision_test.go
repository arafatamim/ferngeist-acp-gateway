package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/pairing"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/storage"
)

func TestAdminProvisionRequiresLocalBearerAndBindsProof(t *testing.T) {
	dir := t.TempDir()
	store, err := storage.Open(filepath.Join(dir, "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server := newTestServerWithStore(dir, store)
	adminToken := "provisioning-test-bearer"
	server.cfg.ListenAddr = "127.0.0.1:5788"
	server.cfg.AdminListenAddr = "127.0.0.1:5789"
	server.cfg.AdminToken = &adminToken
	server.configureHTTPServers()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	validBody := `{"deviceName":"GuestPort client","proofPublicKey":"` + base64.RawURLEncoding.EncodeToString(der) + `"}`
	provision := func(handler http.Handler, token, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/admin/v1/devices/provision", bytes.NewBufferString(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("provision status = %d, want %d", rec.Code, want)
		}
		return rec
	}
	provision(server.Handler(), adminToken, validBody, http.StatusNotFound)
	provision(server.adminServer.Handler, "", validBody, http.StatusUnauthorized)
	provision(server.adminServer.Handler, "wrong", validBody, http.StatusUnauthorized)
	provision(server.adminServer.Handler, adminToken, `{"deviceName":"GuestPort client"}`, http.StatusBadRequest)
	wrongCurve, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrongDER, err := x509.MarshalPKIXPublicKey(&wrongCurve.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	provision(server.adminServer.Handler, adminToken, `{"deviceName":"client","proofPublicKey":"`+
		base64.RawURLEncoding.EncodeToString(wrongDER)+`"}`, http.StatusBadRequest)
	provision(server.adminServer.Handler, adminToken, `{"deviceName":"  ","proofPublicKey":"`+
		base64.RawURLEncoding.EncodeToString(der)+`"}`, http.StatusBadRequest)
	server.cfg.EnableLAN = true
	provision(server.adminServer.Handler, adminToken, validBody, http.StatusForbidden)
	server.cfg.EnableLAN = false
	server.cfg.ListenAddr = "0.0.0.0:5788"
	provision(server.adminServer.Handler, adminToken, validBody, http.StatusForbidden)
	server.cfg.ListenAddr = "127.0.0.1:5788"
	server.cfg.TailscaleMode = "auto"
	provision(server.adminServer.Handler, adminToken, validBody, http.StatusForbidden)
	server.cfg.TailscaleMode = "off"
	server.cfg.PublicBaseURL = "https://gateway.example.com"
	provision(server.adminServer.Handler, adminToken, validBody, http.StatusForbidden)
	server.cfg.PublicBaseURL = "http://127.0.0.1:5788"
	server.SetPublicURL("https://gateway.example.com")
	provision(server.adminServer.Handler, adminToken, validBody, http.StatusForbidden)
	server.SetPublicURL("")

	challenge, err := server.pairing.StartPairingWithLocalApproval()
	if err != nil {
		t.Fatal(err)
	}

	response := provision(server.adminServer.Handler, adminToken, validBody, http.StatusOK)
	var device pairCompleteResponse
	if err := json.Unmarshal(response.Body.Bytes(), &device); err != nil {
		t.Fatal(err)
	}
	completePublicPairing(t, server, challenge, http.StatusOK)

	// Reload persisted credentials before verifying the proof binding.
	server.pairing = pairing.NewService(server.logger, store)
	req := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+device.Token)
	unsigned := httptest.NewRecorder()
	server.Handler().ServeHTTP(unsigned, req)
	if unsigned.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned token status = %d", unsigned.Code)
	}
	signProofRequest(t, req, proofTestCredential{token: device.Token, privateKey: key}, nil, server.now(), "provisioned-device")
	signed := httptest.NewRecorder()
	server.Handler().ServeHTTP(signed, req)
	if signed.Code != http.StatusOK {
		t.Fatalf("signed token status = %d: %s", signed.Code, signed.Body)
	}
}

func completePublicPairing(t *testing.T, server *Server, challenge pairing.Challenge, want int) {
	t.Helper()
	body, err := json.Marshal(pairCompleteRequest{
		ChallengeID: challenge.ID, Code: challenge.Code, DeviceName: "public client",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/pair/complete", bytes.NewReader(body)))
	if rec.Code != want {
		t.Fatalf("public pairing status = %d, want %d: %s", rec.Code, want, rec.Body)
	}
}

func TestPublicPairingCanRetryAfterFailedSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	store, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server := newTestServerWithStore(dir, store)
	challenge, err := server.pairing.StartPairingWithLocalApproval()
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TRIGGER block_pair BEFORE INSERT ON paired_devices BEGIN SELECT RAISE(ABORT, 'disk failure'); END`); err != nil {
		t.Fatal(err)
	}
	completePublicPairing(t, server, challenge, http.StatusInternalServerError)
	if server.pairing.ActiveDeviceCount() != 0 {
		t.Fatal("failed save registered a device")
	}
	if _, err := db.Exec(`DROP TRIGGER block_pair`); err != nil {
		t.Fatal(err)
	}
	completePublicPairing(t, server, challenge, http.StatusOK)
}

func TestAdminRevocationDoesNotAcknowledgeFailedDelete(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	store, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server := newTestServerWithStore(dir, store)
	device := pairDeviceResponse(t, server)
	lifetime, err := server.pairing.DeviceContext(device.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TRIGGER block_revoke BEFORE DELETE ON paired_devices BEGIN SELECT RAISE(ABORT, 'disk failure'); END`); err != nil {
		t.Fatal(err)
	}
	revoke := func(want int) {
		t.Helper()
		request := httptest.NewRequest(http.MethodDelete, "/admin/v1/devices/"+device.DeviceID, nil)
		response := httptest.NewRecorder()
		server.AdminHandler().ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("revoke status = %d, want %d: %s", response.Code, want, response.Body)
		}
	}
	revoke(http.StatusInternalServerError)
	if _, err := server.pairing.ValidateCredential(device.Token); err != nil {
		t.Fatalf("failed revoke discarded the device: %v", err)
	}
	if lifetime.Err() != nil {
		t.Fatal("failed revoke cancelled the device lifetime")
	}
	if _, err := db.Exec(`DROP TRIGGER block_revoke`); err != nil {
		t.Fatal(err)
	}
	revoke(http.StatusOK)
	server.pairing = pairing.NewService(server.logger, store)
	revoke(http.StatusNotFound)
	if _, err := server.pairing.ValidateCredential(device.Token); err == nil {
		t.Fatal("revoked device returned after reloading the store")
	}
}

// A load the gateway cannot complete must not look like an empty device list:
// an empty 200 or a 404 from the admin surface is the broker's proof that no
// credential survives, and a durable row that only failed to parse is neither.
func TestAdminDevicesFailClosedWhenPersistedCredentialsCannotLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	store, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server := newTestServerWithStore(dir, store)
	device := pairDeviceResponse(t, server)

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`UPDATE paired_devices SET expires_at = 'not-a-timestamp' WHERE device_id = ?`, device.DeviceID); err != nil {
		t.Fatal(err)
	}
	server.pairing = pairing.NewService(server.logger, store)

	devices := func(want int) adminDevicesResponse {
		t.Helper()
		response := httptest.NewRecorder()
		server.AdminHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/v1/devices", nil))
		if response.Code != want {
			t.Fatalf("device list status = %d, want %d: %s", response.Code, want, response.Body)
		}
		var listed adminDevicesResponse
		if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
			t.Fatal(err)
		}
		return listed
	}
	revoke := func(want int) {
		t.Helper()
		response := httptest.NewRecorder()
		server.AdminHandler().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/admin/v1/devices/"+device.DeviceID, nil))
		if response.Code != want {
			t.Fatalf("revoke status = %d, want %d: %s", response.Code, want, response.Body)
		}
	}

	devices(http.StatusServiceUnavailable)
	revoke(http.StatusServiceUnavailable)

	// Repairing the row must be enough: the next list retries the load, so the
	// refused revoke is visible instead of silently reported as absence.
	if _, err := db.Exec(`UPDATE paired_devices SET expires_at = ? WHERE device_id = ?`,
		device.ExpiresAt.UTC().Format(time.RFC3339Nano), device.DeviceID); err != nil {
		t.Fatal(err)
	}
	if listed := devices(http.StatusOK); len(listed.Devices) != 1 || listed.Devices[0].DeviceID != device.DeviceID {
		t.Fatalf("devices after repaired load = %+v, want the paired device", listed.Devices)
	}
	revoke(http.StatusOK)
	revoke(http.StatusNotFound)
	server.pairing = pairing.NewService(server.logger, store)
	if listed := devices(http.StatusOK); len(listed.Devices) != 0 {
		t.Fatalf("devices after confirmed revoke and restart = %+v, want none", listed.Devices)
	}
}
