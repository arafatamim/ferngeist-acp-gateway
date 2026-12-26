package session

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"
)

func TestInitializeAnswerStartsTheNextSpare(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("counts agent starts with a shell script")
	}
	rs, store, agent, _, ctx := setupTest(t, Config{})
	defer store.Close()
	rs.runtimeSvc.EnableSpares()
	defer rs.runtimeSvc.Close()
	defer rs.Shutdown()

	dir := t.TempDir()
	log := filepath.Join(dir, "starts")
	agent.Launch.Command = filepath.Join(dir, "agent.sh")
	script := fmt.Sprintf("#!/bin/sh\necho start >> '%s'\nexec '%s'\n", log, mockAgentPath)
	if err := os.WriteFile(agent.Launch.Command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	waitStarts := func(want int) {
		t.Helper()
		var got int
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			data, _ := os.ReadFile(log) // Absent until the first start.
			if got = bytes.Count(data, []byte("\n")); got == want {
				return
			}
		}
		t.Fatalf("agent started %d times, want %d", got, want)
	}

	sess, _, err := rs.Create(ctx, agent, "dev-spare", nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitStarts(1)
	if _, err := io.WriteString(sess.proc.Stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	waitStarts(2)
}
