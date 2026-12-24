package acquire

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeCgroup lays out the files of a memory-limited cgroup.
func fakeCgroup(t *testing.T, files map[string]string) Cgroup {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Cgroup(dir)
}

func TestInstallMemoryRespectsTheCgroupLimit(t *testing.T) {
	const events = "oom 0\noom_kill 0\n"
	cases := map[string]struct {
		files  map[string]string
		refuse bool
	}{
		"nearly full":         {map[string]string{"memory.max": "1073741824\n", "memory.current": "968884224\n", "memory.events": events}, true},
		"over a lowered max":  {map[string]string{"memory.max": "1073741824\n", "memory.current": "2147483648\n"}, true},
		"full of page cache":  {map[string]string{"memory.max": "1073741824\n", "memory.current": "1073741824\n", "memory.stat": "anon 1\ninactive_file 536870912\nactive_file 0\n"}, false},
		"unlimited":           {map[string]string{"memory.max": "max\n", "memory.current": "968884224\n"}, false},
		"no memory interface": {nil, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := fakeCgroup(t, tc.files).checkInstallMemory()
			if errors.Is(err, ErrOutOfMemory) != tc.refuse {
				t.Fatalf("checkInstallMemory() = %v, want refused %v", err, tc.refuse)
			}
		})
	}
}

// npm exec needs as much memory as the install, so falling back to it would run
// out again.
func TestEnsureNpmReportsAnInstallKilledForMemory(t *testing.T) {
	bin := fakePath(t, "npm", "node")
	good, err := os.ReadFile(filepath.Join(bin, "npm"))
	if err != nil {
		t.Fatal(err)
	}
	i := newNpmInstaller(t, JSRuntimeNode)
	i.cgroup = fakeCgroup(t, map[string]string{"memory.events": "oom_kill 3\noom_group_kill 0\n"})
	oom := "#!/bin/sh\necho 'oom_kill 4' > " + filepath.Join(string(i.cgroup), "memory.events") + "\nkill -9 $$\n"
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(oom), 0o755); err != nil {
		t.Fatal(err)
	}
	agent := fakeNpmAgent(fakeSpec)
	var installing *AgentInstalling
	if _, err := i.EnsureNpm(agent, true); !errors.As(err, &installing) {
		t.Fatalf("first connect error = %v, want installing", err)
	}
	waitNpmInstalls(t, i)
	for _, install := range []bool{true, false} {
		if _, err := i.EnsureNpm(agent, install); !errors.Is(err, ErrOutOfMemory) {
			t.Fatalf("after the kill, install=%v error = %v, want out of memory", install, err)
		}
	}

	// Once the delay has passed a connect tries again, and can succeed.
	if err := os.WriteFile(filepath.Join(bin, "npm"), good, 0o755); err != nil {
		t.Fatal(err)
	}
	for dir, failure := range i.npmFailed {
		failure.retryAt = time.Now()
		i.npmFailed[dir] = failure
	}
	if _, err := i.EnsureNpm(agent, true); !errors.As(err, &installing) {
		t.Fatalf("retry error = %v, want installing", err)
	}
	waitNpmInstalls(t, i)
	if got, err := i.EnsureNpm(agent, true); err != nil || got.Launch.Command != filepath.Join(bin, "node") {
		t.Fatalf("after the retry = %q, %v, want the installed agent", got.Launch.Command, err)
	}
}

func TestEnsureNpmDoesNotInstallWithoutMemory(t *testing.T) {
	fakePath(t, "npm", "node")
	i := newNpmInstaller(t, JSRuntimeNode)
	i.cgroup = fakeCgroup(t, map[string]string{"memory.max": "1073741824", "memory.current": "1073741824"})
	for _, install := range []bool{true, false} {
		if _, err := i.EnsureNpm(fakeNpmAgent(fakeSpec), install); !errors.Is(err, ErrOutOfMemory) {
			t.Fatalf("install=%v error = %v, want out of memory", install, err)
		}
	}
	if _, err := os.Stat(filepath.Join(i.managedDir, "npm")); err == nil {
		t.Fatal("started an install without memory for it")
	}
}
