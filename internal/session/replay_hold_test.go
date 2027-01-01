package session

import (
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// heldLoad is what a client on a slow link saw of one tail load.
type heldLoad struct {
	stale   int           // bytes of updates sent before the reset
	quiet   time.Duration // longest wait for an update
	updates []string      // as the client holds them when the reply arrives
	reset   json.RawMessage
	reply   loadReply
}

// loadSlowly runs one tail load over a 128 KiB/s link (fake clock). step is the
// agent's pause before each frame of its replay, answer its reply's body.
func loadSlowly(t *testing.T, frames []string, step func(i int) time.Duration, answer string) (got heldLoad) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		server, client := wsPipe(t, websocket.CompressionDisabled, func(c net.Conn) net.Conn { return rateConn{c, 128 << 10} })
		client.SetReadLimit(-1)
		stdout, agentOut := io.Pipe()
		pump := tailPump()
		pump.proc.Stdout = stdout
		gen := pump.Attach()
		if !pump.Bind(server, gen) {
			t.Fatal("Bind after Attach should succeed")
		}
		go pump.StdoutDrainLoop(t.Context())
		id := tailClient{t, pump, gen, client}.sendLoad(tail20)
		go func() {
			for i, f := range frames {
				time.Sleep(step(i))
				_, _ = io.WriteString(agentOut, f+"\n")
			}
			_, _ = io.WriteString(agentOut, `{"jsonrpc":"2.0","id":`+id+`,`+answer+`}`+"\n")
		}()
		got.readLoad(t, client)
		_ = agentOut.Close()
		_ = client.CloseNow()
	})
	return got
}

func (l *heldLoad) readLoad(t *testing.T, client *websocket.Conn) {
	t.Helper()
	last, size := time.Now(), 0
	for {
		_, msg, err := client.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		probe, _ := parseFrameProbe(msg)
		switch probe.Method {
		case "session/update":
			l.quiet, last = max(l.quiet, time.Since(last)), time.Now()
			l.updates = append(l.updates, string(msg))
			size += len(msg)
		case loadResetMethod:
			l.stale, l.updates, l.reset = size, nil, msg
		case "":
			if err := json.Unmarshal(msg, &l.reply); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
}

func every(d time.Duration) func(int) time.Duration {
	return func(int) time.Duration { return d }
}

// The link could carry about 5 MB while the agent replays; almost none of it may
// go to turns the client is then told to discard.
func TestDoomedBacklogIsNotSent(t *testing.T) {
	frames := transcript(1000, 16<<10)
	got := loadSlowly(t, frames, every(40*time.Second/time.Duration(len(frames))), `"result":{}`)
	if got.reset == nil {
		t.Fatal("the load was not cut")
	}
	if got.stale > 1<<20 {
		t.Errorf("%d KiB of discarded turns were sent", got.stale>>10)
	}
}

// The app gives up on a load after 10 s without an update for its chat.
func TestHeldReplayStillShowsSignsOfLife(t *testing.T) {
	frames := transcript(1000, 16<<10)
	got := loadSlowly(t, frames, every(40*time.Second/time.Duration(len(frames))), `"result":{}`)
	if got.quiet > 7*time.Second {
		t.Errorf("the client waited %v for an update", got.quiet)
	}
}

// A slow frame-by-frame agent must not stretch the gap past the app's limit.
func TestHeldReplayOfASparseAgentShowsSignsOfLife(t *testing.T) {
	frames := transcript(150, 16<<10)
	slowTail := func(i int) time.Duration {
		if i > len(frames)-12 {
			return 2900 * time.Millisecond
		}
		return 0
	}
	got := loadSlowly(t, frames, slowTail, `"result":{}`)
	if got.quiet > 7*time.Second {
		t.Errorf("the client waited %v for an update", got.quiet)
	}
}

func TestAgentStallReleasesTheHeldReplay(t *testing.T) {
	frames := transcript(150, 16<<10)
	stall := func(i int) time.Duration {
		if i == len(frames)-1 {
			return time.Minute
		}
		return 0
	}
	got := loadSlowly(t, frames, stall, `"result":{}`)
	if got.reset != nil || len(got.updates) != len(frames) {
		t.Fatalf("client holds %d updates, want all %d: the link had a minute to send them", len(got.updates), len(frames))
	}
	requireSame(t, transcriptOnly(got.updates), transcriptOnly(frames))
}

func TestFailedLoadReleasesTheHeldReplayInOrder(t *testing.T) {
	frames := transcript(150, 16<<10)
	got := loadSlowly(t, frames, every(0), `"error":{"code":1,"message":"boom"}`)
	if got.reply.Error == nil || got.reset != nil {
		t.Fatalf("error %+v, reset %s", got.reply.Error, got.reset)
	}
	requireSame(t, transcriptOnly(got.updates), transcriptOnly(frames))
}

func TestResetSaysHowMuchFollows(t *testing.T) {
	got := loadSlowly(t, transcript(150, 16<<10), every(0), `"result":{}`)
	var reset struct {
		Params struct {
			SessionID string `json:"sessionId"`
			Updates   int    `json:"updates"`
			Bytes     int    `json:"bytes"`
		} `json:"params"`
	}
	if err := json.Unmarshal(got.reset, &reset); err != nil {
		t.Fatal(err)
	}
	p := reset.Params
	if p.SessionID != tailSID || p.Updates != len(got.updates) || p.Bytes != totalLen(got.updates) {
		t.Fatalf("reset announced %+v; %d updates of %d bytes followed", p, len(got.updates), totalLen(got.updates))
	}
}

// holdRig is a tail load on connection 1 feeding a queue nobody reads.
type holdRig struct {
	ids  *requestIDs
	r    *LoadRecovery
	q    *clientQueue
	gen  int64 // the attached connection
	load *tailLoad
}

func newHoldRig() *holdRig {
	h := &holdRig{ids: &requestIDs{}, r: newTestLoadRecovery(), q: newClientQueue(), gen: 1}
	h.startLoad()
	return h
}

func (h *holdRig) startLoad() {
	load := parseClientFrame(loadFrame("1", ""))
	h.ids.outbound(1, load)
	h.r.beginTail(1, load)
	h.load = h.r.tails[responseIDKey(load.ID)]
}

func (h *holdRig) feed(lines ...string) {
	for _, line := range lines {
		probe, ok := parseFrameProbe([]byte(line))
		stamped, pos := h.r.record(line, probe, ok)
		h.r.holdReplay(h.ids, h.gen, tailSID, h.q)
		h.q.push(queuedFrame{line: stamped, sid: tailSID, pos: pos})
	}
}

func (h *holdRig) held() bool {
	held, _ := h.q.state()
	return held
}

// Whatever ends a hold must let the chat's next update go out at once, in order.
func TestLiveOutputIsNotHeldBack(t *testing.T) {
	for name, interrupt := range map[string]func(h *holdRig){
		// The agent may never answer a load it ignored the cancel of.
		"the load was cancelled": func(h *holdRig) {
			h.ids.outbound(1, parseClientFrame([]byte(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":1}}`)))
		},
		// A newer connection did not ask for the load, so nothing will reset it.
		"another connection attached": func(h *holdRig) { h.gen = 2 },
		// Its tool approvals and its end are not updates, and would overtake them.
		"a prompt is running": func(h *holdRig) {
			h.ids.outbound(1, parseClientFrame([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"`+tailSID+`"}}`)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHoldRig()
			replay := transcript(150, 16<<10)
			h.feed(replay...)
			if !h.held() {
				t.Fatal("the replay was not held, so this test proves nothing")
			}
			interrupt(h)
			h.feed(textUpdate("agent_message_chunk", "live"))
			if h.held() || len(h.q.frames) != len(replay)+1 {
				t.Fatalf("%d updates are ready to send, want all %d", len(h.q.frames), len(replay)+1)
			}
		})
	}
}

// A finished turn's text still queued must not be held back behind its own end.
func TestFinishedTurnIsNotHeldBack(t *testing.T) {
	h := newHoldRig()
	prompt := parseClientFrame([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"` + tailSID + `"}}`))
	h.ids.outbound(1, prompt)
	h.feed(transcript(150, 16<<10)...)
	h.ids.discard(prompt.ID) // the turn is over
	h.feed(textUpdate("agent_message_chunk", "after"))
	if h.held() {
		t.Fatal("the turn's updates were held after it ended")
	}
}

// Releasing a hold must not put the replay ahead of what the chat said before it.
func TestReplayIsNotHeldWhileOlderOutputIsUnsent(t *testing.T) {
	h := &holdRig{ids: &requestIDs{}, r: newTestLoadRecovery(), q: newClientQueue(), gen: 1}
	h.feed(textUpdate("agent_message_chunk", "older"))
	h.startLoad()
	h.feed(transcript(150, 16<<10)...)
	if h.held() {
		t.Fatal("held with older output of the chat still queued")
	}
	h.q.next()
	h.feed(transcript(30, 16<<10)...) // enough to weigh the backlog again
	if !h.held() {
		t.Fatal("not held once the older output was sent")
	}
}

func TestAnotherChatDoesNotHideAnAgentPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHoldRig()
		h.feed(transcript(150, 16<<10)...)
		for range 3 {
			time.Sleep(time.Second)
			h.q.push(queuedFrame{line: "other", sid: "other", pos: 1})
		}
		synctest.Wait()
		select {
		case <-h.q.agentPaused():
		case <-time.After(time.Millisecond):
			t.Fatal("3 s without a replay update did not count as a pause")
		}
	})
}

// Every switch copies the queue, so a backlog hovering at the limit must not
// flip the hold for each update.
func TestBacklogPastTheLimitIsHeldOnlyOnce(t *testing.T) {
	h := newHoldRig()
	h.load.restart = true // certain to be reset: held without weighing
	h.feed(textUpdate("user_message_chunk", strings.Repeat("x", maxTailHistoryBytes)))
	h.feed(textUpdate("agent_message_chunk", "over"))
	h.q.take()
	h.feed(textUpdate("agent_message_chunk", "under again"))
	if h.held() {
		t.Fatal("held again after passing the limit")
	}
}
