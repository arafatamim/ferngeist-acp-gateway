package runtime

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/acquire"
)

func newSpareSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	baseDir := t.TempDir()
	buildMockAgent(t, baseDir)
	supervisor := NewSupervisor(slog.New(slog.NewTextHandler(io.Discard, nil)), baseDir, nil, nil, nil)
	supervisor.EnableSpares()
	t.Cleanup(supervisor.Close)
	return supervisor
}

// waitSpare returns the agent's spare process once it has been spawned.
func waitSpare(t *testing.T, s *Supervisor, agentID string) *Process {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		var proc *Process
		if sp := s.spares[agentID]; sp != nil {
			proc = sp.proc
		}
		s.mu.Unlock()
		if proc != nil {
			return proc
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("spare never spawned")
	return nil
}

// launchReady launches the mock agent and reports it ready, which starts the
// next spare.
func launchReady(t *testing.T, s *Supervisor) *Process {
	t.Helper()
	proc := launchMock(t, s)
	proc.Ready()
	return proc
}

func TestSpareWaitsUntilTheLaunchedAgentIsReady(t *testing.T) {
	supervisor := newSpareSupervisor(t)
	proc := launchMock(t, supervisor)
	supervisor.mu.Lock()
	early := len(supervisor.spares)
	supervisor.mu.Unlock()
	if early != 0 {
		t.Fatal("a spare started while the launched agent was still starting")
	}
	proc.Ready()
	waitSpare(t, supervisor, "mock-acp")
}

func TestLaunchClaimsPrebootedSpare(t *testing.T) {
	supervisor := newSpareSupervisor(t)
	first := launchReady(t, supervisor)
	spare := waitSpare(t, supervisor, "mock-acp")
	if got := len(supervisor.List()); got != 1 {
		t.Fatalf("len(List()) = %d with a spare waiting, want 1: spares stay unlisted", got)
	}

	second := launchReady(t, supervisor)
	if second != spare || second.Runtime.PID != spare.Runtime.PID {
		t.Fatalf("second Launch got pid %d, want the spare's pid %d", second.Runtime.PID, spare.Runtime.PID)
	}
	if second.Runtime.ID == first.Runtime.ID || second.Runtime.Status != StatusRunning {
		t.Fatalf("claimed runtime = %+v, want a distinct running runtime", second.Runtime)
	}
	if _, err := supervisor.Get(second.Runtime.ID); err != nil {
		t.Fatalf("claimed spare is not tracked: %v", err)
	}
	if next := waitSpare(t, supervisor, "mock-acp"); next == spare {
		t.Fatal("claiming a spare must start the next one")
	}
}

func TestLaunchSkipsSpareForChangedLaunch(t *testing.T) {
	supervisor := newSpareSupervisor(t)
	launchReady(t, supervisor)
	stale := waitSpare(t, supervisor, "mock-acp")

	agent := mockAgent()
	agent.Launch.Args = []string{"--new-flag"}
	proc, err := supervisor.Launch(agent, nil)
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	t.Cleanup(func() { _ = proc.Stop(2 * time.Second) })
	if proc == stale {
		t.Fatal("a spare launched with other args must not be handed out")
	}
	select {
	case <-stale.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("stale spare was not stopped")
	}
}

func TestLaunchWithEnvOverridesNeverUsesSpare(t *testing.T) {
	supervisor := newSpareSupervisor(t)
	launchReady(t, supervisor)
	spare := waitSpare(t, supervisor, "mock-acp")

	proc, err := supervisor.Launch(mockAgent(), map[string]string{"TOKEN": "x"})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	t.Cleanup(func() { _ = proc.Stop(2 * time.Second) })
	if proc == spare {
		t.Fatal("a spare runs on the daemon and profile env; an env override must launch cold")
	}
}

func TestLaunchStartsNoSpareWhenMemoryIsShort(t *testing.T) {
	supervisor := newSpareSupervisor(t)
	supervisor.cgroup = acquire.Cgroup(t.TempDir())
	for name, bytes := range map[string]string{"memory.max": "2147483648", "memory.current": "104857600"} {
		if err := os.WriteFile(filepath.Join(string(supervisor.cgroup), name), []byte(bytes), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	launchReady(t, supervisor)
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	if len(supervisor.spares) != 0 {
		t.Fatal("started a spare without room for it")
	}
}

func TestCrowdedOnlyWhileAnAgentRunsShortOfMemory(t *testing.T) {
	baseDir := t.TempDir()
	buildMockAgent(t, baseDir)
	supervisor := NewSupervisor(slog.New(slog.NewTextHandler(io.Discard, nil)), baseDir, nil, nil, nil)
	supervisor.cgroup = acquire.Cgroup(t.TempDir())
	use := func(current string) {
		t.Helper()
		for name, bytes := range map[string]string{"memory.max": "2147483648", "memory.current": current} {
			if err := os.WriteFile(filepath.Join(string(supervisor.cgroup), name), []byte(bytes), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	use("1610612736")
	if supervisor.Crowded() {
		t.Fatal("crowded with no agent running")
	}
	proc := launchMock(t, supervisor)
	if !supervisor.Crowded() {
		t.Fatal("not crowded with an agent running and 512 MB free")
	}
	use("536870912")
	if supervisor.Crowded() {
		t.Fatal("crowded with 1.5 GB free")
	}
	use("1610612736")
	_ = proc.Stop(2 * time.Second)
	supervisor.RecordExit(proc.Runtime.ID, nil, true)
	if supervisor.Crowded() {
		t.Fatal("crowded after the agent stopped")
	}
}

func TestCloseStopsSpares(t *testing.T) {
	supervisor := newSpareSupervisor(t)
	launchReady(t, supervisor)
	spare := waitSpare(t, supervisor, "mock-acp")

	supervisor.Close()
	select {
	case <-spare.Done():
	default:
		t.Fatal("Close returned with the spare still running")
	}
	proc := launchMock(t, supervisor)
	if proc == spare {
		t.Fatal("Launch after Close handed out a stopped spare")
	}
}
