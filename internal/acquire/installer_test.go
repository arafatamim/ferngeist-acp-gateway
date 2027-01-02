package acquire

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/catalog"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/storage"
)

func TestRegistryInstallDownloadsRawBinaryIntoManagedDir(t *testing.T) {
	sourceDir := t.TempDir()
	sourcePath := filepath.Join(sourceDir, namedBinary("mock-stdio-agent"))
	buildMockStdioAgent(t, sourcePath)

	server := httptest.NewServer(http.FileServer(http.Dir(sourceDir)))
	defer server.Close()

	managedDir := t.TempDir()
	store, err := storage.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("storage.Open() error = %v", err)
	}
	defer store.Close()

	installer := New(slog.New(slog.NewTextHandler(os.Stdout, nil)), managedDir, store, nil)

	agent, err := awaitBinary(t, installer, catalog.Agent{
		ID: "codex-acp",
		Launch: catalog.LaunchConfig{
			Mode:    "external",
			Command: "codex-acp",
		},
		Registry: catalog.RegistryInfo{
			CurrentBinaryPath:       namedBinary("mock-stdio-agent"),
			CurrentBinaryArchiveURL: server.URL + "/" + namedBinary("mock-stdio-agent"),
		},
	})
	if err != nil {
		t.Fatalf("installation error = %v", err)
	}
	if !agent.Detected {
		t.Fatal("agent should be marked detected after install")
	}
	if _, err := os.Stat(agent.Launch.Command); err != nil {
		t.Fatalf("installed binary missing at %q: %v", agent.Launch.Command, err)
	}

	record, err := store.GetAcquiredBinary(context.Background(), "codex-acp")
	if err != nil {
		t.Fatalf("GetAcquiredBinary() error = %v", err)
	}
	if record.Path != agent.Launch.Command {
		t.Fatalf("record.Path = %q, want %q", record.Path, agent.Launch.Command)
	}
}

func awaitBinary(t *testing.T, installer *Installer, agent catalog.Agent) (catalog.Agent, error) {
	t.Helper()
	t.Cleanup(installer.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		resolved, err := installer.ResolveBinary(ctx, agent, true)
		var installing *AgentInstalling
		if !errors.As(err, &installing) {
			return resolved, err
		}
		select {
		case <-ctx.Done():
			return catalog.Agent{}, ctx.Err()
		case <-tick.C:
		}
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

func namedBinary(name string) string {
	if os.PathSeparator == '\\' {
		return name + ".exe"
	}
	return name
}

func registryArchiveFixtures(t *testing.T, payload []byte, launchEntry string) ([]byte, []byte) {
	t.Helper()
	var tarGz bytes.Buffer
	gz := gzip.NewWriter(&tarGz)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "dist/agent", Mode: 0o644, Size: int64(len(payload))})
	_, _ = tw.Write(payload)
	_ = tw.WriteHeader(&tar.Header{Name: "dist/lib/data", Mode: 0o644, Size: 4})
	_, _ = tw.Write([]byte("data"))
	if os.PathSeparator != '\\' {
		_ = tw.WriteHeader(&tar.Header{Name: "dist/link", Typeflag: tar.TypeSymlink, Linkname: "lib/data"})
		if err := tw.WriteHeader(&tar.Header{Name: launchEntry, Typeflag: tar.TypeSymlink, Linkname: "agent"}); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	entry, _ := zw.Create("dist/agent")
	_, _ = entry.Write(payload)
	entry, _ = zw.Create("dist/lib/data")
	_, _ = entry.Write([]byte("data"))
	if os.PathSeparator != '\\' {
		linkHeader := &zip.FileHeader{Name: "dist/link"}
		linkHeader.SetMode(os.ModeSymlink | 0o777)
		entry, _ = zw.CreateHeader(linkHeader)
		_, _ = entry.Write([]byte("lib/data"))
		launchHeader := &zip.FileHeader{Name: launchEntry}
		launchHeader.SetMode(os.ModeSymlink | 0o777)
		link, err := zw.CreateHeader(launchHeader)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := link.Write([]byte("agent")); err != nil {
			t.Fatal(err)
		}
	}
	_ = zw.Close()
	return tarGz.Bytes(), zipBuf.Bytes()
}

func TestRegistryInstallExtractsArchives(t *testing.T) {
	payload := []byte("#!/bin/sh\necho agent\n")
	launchEntry := "dist/agent"
	if os.PathSeparator != '\\' {
		launchEntry = "dist/launch"
	}
	tarGz, zipBuf := registryArchiveFixtures(t, payload, launchEntry)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent.tar.gz":
			_, _ = w.Write(tarGz)
		case "/agent.zip":
			_, _ = w.Write(zipBuf)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for _, name := range []string{"agent.tar.gz", "agent.zip?sig=abc"} {
		t.Run(name, func(t *testing.T) {
			entry := launchEntry
			if name == "agent.tar.gz" {
				entry = filepath.Base(entry)
			}
			installer := New(slog.New(slog.NewTextHandler(io.Discard, nil)), t.TempDir(), nil, nil)
			agent, err := awaitBinary(t, installer, catalog.Agent{
				ID:     "archived",
				Launch: catalog.LaunchConfig{Mode: "external"},
				Registry: catalog.RegistryInfo{
					CurrentBinaryPath:       entry,
					CurrentBinaryArchiveURL: server.URL + "/" + name,
				},
			})
			if err != nil {
				t.Fatalf("installation error = %v", err)
			}
			got, err := os.ReadFile(agent.Launch.Command)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("installed archive data = %q, error = %v", got, err)
			}
			dir := filepath.Dir(agent.Launch.Command)
			if data, err := os.ReadFile(filepath.Join(dir, "lib", "data")); err != nil || string(data) != "data" {
				t.Fatalf("sibling data = %q, error = %v", data, err)
			}
			if os.PathSeparator == '\\' {
				return
			}
			info, err := os.Stat(agent.Launch.Command)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm()&0o111 == 0 {
				t.Fatalf("installed executable permissions = %v", info.Mode().Perm())
			}
			if link, err := os.Readlink(filepath.Join(dir, "link")); err != nil || link != "lib/data" {
				t.Fatalf("symlink = %q, error = %v", link, err)
			}
		})
	}
}

func TestRegistryInstallUpdatesOnVersionChange(t *testing.T) {
	body, status := "v1", http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()

	store, err := storage.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("storage.Open() error = %v", err)
	}
	defer store.Close()
	installer := New(slog.New(slog.NewTextHandler(io.Discard, nil)), t.TempDir(), store, nil)
	ensure := func(version string) string {
		t.Helper()
		agent, err := awaitBinary(t, installer, catalog.Agent{
			ID:     "versioned",
			Launch: catalog.LaunchConfig{Mode: "external"},
			Registry: catalog.RegistryInfo{
				Version:                 version,
				CurrentBinaryPath:       "agent",
				CurrentBinaryArchiveURL: server.URL + "/agent-" + version,
			},
		})
		if err != nil {
			t.Fatalf("installation of %s failed = %v", version, err)
		}
		got, err := os.ReadFile(agent.Launch.Command)
		if err != nil {
			t.Fatalf("read installed binary: %v", err)
		}
		return string(got)
	}

	if got := ensure("1.0.0"); got != "v1" {
		t.Fatalf("first install = %q, want v1", got)
	}
	body = "v2"
	if got := ensure("1.0.0"); got != "v1" {
		t.Fatalf("same version = %q, want cached v1", got)
	}
	if got := ensure("2.0.0"); got != "v2" {
		t.Fatalf("new version = %q, want v2", got)
	}
	status = http.StatusInternalServerError
	if got := ensure("3.0.0"); got != "v2" {
		t.Fatalf("failed update = %q, want installed v2 kept", got)
	}
}

func TestPruneBinariesKeepsOnlyTheRecordedVersion(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	managed := t.TempDir()
	installer := New(slog.New(slog.NewTextHandler(io.Discard, nil)), managed, store, nil)
	t.Cleanup(installer.Close)
	write := func(path ...string) string {
		t.Helper()
		file := filepath.Join(path...)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		return file
	}
	record := func(agentID, path string) {
		t.Helper()
		if err := store.SaveAcquiredBinary(t.Context(), storage.AcquiredBinaryRecord{
			AgentID: agentID, Version: "2", Path: path, ArchiveURL: "https://example.invalid/agent.zip",
			InstalledAt: time.Now().Add(time.Minute), // newer than every bundle below
		}); err != nil {
			t.Fatal(err)
		}
	}
	updated := filepath.Join(managed, "updated")
	current := write(bundleDir(updated, "2", "/agent.zip"), "agent")
	legacy := filepath.Join(managed, "legacy")
	legacyCurrent := write(legacy, "agent")
	record("updated", current)
	record("legacy", legacyCurrent)
	want := map[string]bool{
		current:                                             true,
		write(updated, "bundle-old", "agent"):               false,
		write(updated, "agent"):                             false,
		write(updated, ".download-1"):                       false,
		write(updated, ".archive-1", "agent"):               false,
		legacyCurrent:                                       true,
		write(legacy, "bundle-partial", "agent"):            false,
		write(managed, "unrecorded", "bundle-old", "agent"): true,
	}

	installer.pruneBinaries()

	for file, kept := range want {
		if _, err := os.Stat(file); (err == nil) != kept {
			t.Errorf("%s kept = %v, want %v", file, err == nil, kept)
		}
	}
}

// The record can lag behind disk: a save that failed, or a registry that rolled
// back to a cached version. Neither may cost the version in use.
func TestPruneBinariesKeepsAVersionTheRecordMissed(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	managed := t.TempDir()
	installer := New(slog.New(slog.NewTextHandler(io.Discard, nil)), managed, store, nil)
	t.Cleanup(installer.Close)
	parent := filepath.Join(managed, "agent")
	installedAt := time.Now().Add(-time.Hour)
	write := func(version string, modified time.Time) string {
		t.Helper()
		bundle := bundleDir(parent, version, "/agent.zip")
		file := filepath.Join(bundle, "agent")
		if err := os.MkdirAll(bundle, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(bundle, modified, modified); err != nil {
			t.Fatal(err)
		}
		return file
	}
	archiveURL := "https://example.invalid/agent.zip"
	older := write("0", installedAt.Add(-2*time.Hour))
	recorded := write("2", installedAt)
	unsaved := write("3", installedAt.Add(time.Minute))
	if err := store.SaveAcquiredBinary(t.Context(), storage.AcquiredBinaryRecord{
		AgentID: "agent", Version: "2", Path: recorded, ArchiveURL: archiveURL, InstalledAt: installedAt,
	}); err != nil {
		t.Fatal(err)
	}

	installer.pruneBinaries()

	if _, err := os.Stat(older); err == nil {
		t.Error("version older than the record survived")
	}
	if _, err := os.Stat(unsaved); err != nil {
		t.Errorf("version newer than the record was pruned: %v", err)
	}

	rolledBackTo := write("1", installedAt.Add(-time.Hour))
	if _, err := installer.ResolveBinary(t.Context(), catalog.Agent{
		ID:     "agent",
		Launch: catalog.LaunchConfig{Mode: "external"},
		Registry: catalog.RegistryInfo{
			Version: "1", CurrentBinaryPath: "agent", CurrentBinaryArchiveURL: archiveURL,
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	installer.pruneBinaries()

	if _, err := os.Stat(rolledBackTo); err != nil {
		t.Errorf("rolled-back version in use was pruned: %v", err)
	}
}

func TestRegistryLookupIgnoresBinaryRecordOutsideAgentDirectory(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	installer := New(slog.New(slog.NewTextHandler(io.Discard, nil)), t.TempDir(), store, nil)
	t.Cleanup(installer.Close)
	fixture := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(fixture, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	archiveURL := "https://example.invalid/agent.zip"
	if err := store.SaveAcquiredBinary(t.Context(), storage.AcquiredBinaryRecord{
		AgentID: "archived", Version: "1", Path: fixture, ArchiveURL: archiveURL,
	}); err != nil {
		t.Fatal(err)
	}
	agent := catalog.Agent{
		ID:     "archived",
		Launch: catalog.LaunchConfig{Mode: "external"},
		Registry: catalog.RegistryInfo{
			Version: "2", CurrentBinaryPath: "agent", CurrentBinaryArchiveURL: archiveURL,
		},
	}
	if _, err := installer.ResolveBinary(t.Context(), agent, false); !errors.Is(err, ErrBinaryInstallRequired) {
		t.Fatalf("ResolveBinary() error = %v, want %v", err, ErrBinaryInstallRequired)
	}
}

func TestRegistryInstallRejectsUnsafeOrIncompleteArchives(t *testing.T) {
	for _, tc := range []struct {
		name, entry, link string
		truncated         bool
	}{
		{name: "traversal", entry: "../outside"},
		{name: "symlink escape", entry: "escape", link: "../../outside"},
		{name: "truncated", entry: "sibling", truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			if err := tw.WriteHeader(&tar.Header{Name: "agent", Mode: 0o755, Size: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			header := &tar.Header{Name: tc.entry, Mode: 0o644, Size: 1}
			if tc.link != "" {
				header.Typeflag = tar.TypeSymlink
				header.Linkname = tc.link
				header.Size = 0
			}
			if err := tw.WriteHeader(header); err != nil {
				t.Fatal(err)
			}
			if header.Size > 0 {
				if _, err := tw.Write([]byte("x")); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			data := buf.Bytes()
			if tc.truncated {
				data = data[:len(data)-5]
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
			defer server.Close()
			managed := t.TempDir()
			installer := New(slog.New(slog.NewTextHandler(io.Discard, nil)), managed, nil, nil)
			agent := catalog.Agent{ID: "agent", Launch: catalog.LaunchConfig{Mode: "external"}, Registry: catalog.RegistryInfo{CurrentBinaryPath: "agent", CurrentBinaryArchiveURL: server.URL + "/agent.tar.gz"}}
			if _, err := awaitBinary(t, installer, agent); err == nil {
				t.Fatal("installation succeeded for unsafe or incomplete archive")
			}
			entries, err := os.ReadDir(filepath.Join(managed, "agent"))
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("failed extraction left install entries: %v", entries)
			}
		})
	}
}
