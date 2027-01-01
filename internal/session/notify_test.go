package session

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/storage"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/workspace"
)

func TestFormatPushDuration(t *testing.T) {
	cases := map[time.Duration]string{
		3 * time.Second:                "3s",
		12 * time.Second:               "12s",
		59 * time.Second:               "59s",
		4 * time.Minute:                "4m",
		4*time.Minute + 30*time.Second: "4m",
		65 * time.Minute:               "1h 5m",
		time.Hour:                      "1h",
	}
	for d, want := range cases {
		if got := formatPushDuration(d); got != want {
			t.Errorf("formatPushDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

// turnCompletePush runs the notification stage for one prompt result and
// reports the pushed bodies.
func turnCompletePush(stopReason string, startedAt time.Time) []PushEvent {
	p := newRecoveryPump()
	var fired []PushEvent
	p.onPushNotification = func(e PushEvent) { fired = append(fired, e) }
	line := `{"jsonrpc":"2.0","id":1,"result":{"stopReason":"` + stopReason + `"}}`
	probe, ok := parseFrameProbe([]byte(line))
	p.notifyFrame(&frame{
		line:   line,
		raw:    []byte(line),
		probe:  probe,
		ok:     ok,
		origin: pendingRequest{method: "session/prompt", startedAt: startedAt},
		out:    []string{line},
	})
	return fired
}

func TestNotifyTurnCompleteIncludesDuration(t *testing.T) {
	fired := turnCompletePush("end_turn", time.Now().Add(-4*time.Minute))
	if len(fired) != 1 || fired[0].Body != "Your agent finished in 4m." {
		t.Fatalf("long turn push = %+v, want finished-in-4m body", fired)
	}
}

func TestNotifyTurnCompleteLeavesShortTurnsAlone(t *testing.T) {
	for _, startedAt := range []time.Time{time.Now().Add(-3 * time.Second), {}} {
		fired := turnCompletePush("end_turn", startedAt)
		if len(fired) != 1 || fired[0].Body != "Your agent has finished processing." {
			t.Fatalf("short turn push = %+v, want legacy body", fired)
		}
	}
}

func TestNotifyTurnCompleteSkipsCancelled(t *testing.T) {
	if fired := turnCompletePush("cancelled", time.Now().Add(-4*time.Minute)); len(fired) != 0 {
		t.Fatalf("cancelled turn pushed %+v, want nothing", fired)
	}
}

// Progress pushes are titled with the chat's latest ACP title, per chat,
// falling back to the agent's working title.
func TestProgressPushTitleIsChatTitle(t *testing.T) {
	r := newSummaryRig(t)
	feedInitialize(r.StdioPump, `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1,"agentInfo":{"name":"claude-code-acp","title":"Claude Code","version":"1"}}}`)
	r.update("s", "session_info_update", `,"title":"Fix login"`)
	r.maybeNotifyProgress(&progressEvent{acpSessionID: "s", toolCallID: "c1", kind: "read", status: "in_progress"})
	r.maybeNotifyProgress(&progressEvent{acpSessionID: "other", toolCallID: "c2", kind: "read", status: "in_progress"})
	if len(r.pushes) != 2 || r.pushes[0].Title != "Fix login (Claude Code)" || r.pushes[1].Title != "Claude Code working" {
		t.Fatalf("progress push titles = %+v", r.pushes)
	}
}

// The turn-complete push is titled with the chat's latest ACP title, per chat,
// falling back to the generic title until one is set or after it is cleared.
func TestTurnCompletePushTitleIsChatTitle(t *testing.T) {
	r := newSummaryRig(t)
	feedInitialize(r.StdioPump, `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1,"agentInfo":{"name":"claude-code-acp","title":"Claude Code","version":"1"}}}`)
	pushFor := func(sid string) PushEvent {
		t.Helper()
		r.pushes = nil
		id, _ := r.send("session/prompt", sid, "hi")
		r.chunk(sid, "agent_message_chunk", "done")
		r.reply(id, endTurn)
		if len(r.pushes) != 1 {
			t.Fatalf("pushes for %s = %+v, want one", sid, r.pushes)
		}
		return r.pushes[0]
	}
	if p := pushFor("s"); p.Title != "Claude Code finished" {
		t.Fatalf("untitled push title = %q, want agent title", p.Title)
	}
	r.update("s", "session_info_update", `,"title":"Fix login"`)
	r.update("other", "session_info_update", `,"title":"Other chat"`)
	if p := pushFor("s"); p.Title != "Fix login (Claude Code)" {
		t.Fatalf("s push title = %q, want Fix login (Claude Code)", p.Title)
	}
	if p := pushFor("other"); p.Title != "Other chat (Claude Code)" {
		t.Fatalf("other push title = %q, want Other chat (Claude Code)", p.Title)
	}
	title, _ := json.Marshal("Fix login " + request[:60] + "…")
	r.update("s", "session_info_update", `,"title":`+string(title))
	if p := pushFor("s"); p.Title != "Fix login (Claude Code)" {
		t.Fatalf("instruction-bearing title push = %q, want Fix login (Claude Code)", p.Title)
	}
	r.update("s", "session_info_update", `,"updatedAt":"2027-01-01T00:00:00Z"`)
	if p := pushFor("s"); p.Title != "Fix login (Claude Code)" {
		t.Fatalf("partial update changed push title to %q", p.Title)
	}
	r.update("s", "session_info_update", `,"title":null`)
	if p := pushFor("s"); p.Title != "Claude Code finished" {
		t.Fatalf("cleared title push = %q, want agent title", p.Title)
	}
}

func TestWorktreeBranch(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "branch_test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	rec := storage.WorktreeRecord{ID: "wt1", Repo: "/r", Path: "/r/.worktrees/feat-x", Branch: "feat/x", CreatedAt: time.Now()}
	if err := store.SaveWorktree(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rs := &RuntimeSession{
		store:  store,
		logger: logger,
		cfg:    Config{BranchOf: workspace.New(func() *storage.SQLiteStore { return store }, logger, time.Now, nil, nil).BranchOf},
	}
	for cwd, want := range map[string]string{
		"/r/.worktrees/feat-x":       "feat/x",
		"/r/.worktrees/feat-x/sub":   "feat/x",
		"/r":                         "",
		"/r/.worktrees/feat-x-other": "",
		"":                           "",
	} {
		if got := rs.worktreeBranch(context.Background(), cwd); got != want {
			t.Errorf("worktreeBranch(%q) = %q, want %q", cwd, got, want)
		}
	}

	// Without a wired lookup a push goes out without a branch.
	rs.cfg.BranchOf = nil
	if got := rs.worktreeBranch(context.Background(), "/r/.worktrees/feat-x"); got != "" {
		t.Errorf("worktreeBranch with nil lookup = %q, want empty", got)
	}
}
