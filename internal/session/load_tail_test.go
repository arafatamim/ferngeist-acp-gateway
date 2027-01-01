package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/runtime"
	"github.com/coder/websocket"
)

const tailSID = "ses_a"

func sessionUpdate(kind, fields string) string {
	return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + tailSID + `","update":{"sessionUpdate":"` + kind + `"` + fields + `}}}`
}

func textUpdate(kind, text string) string {
	return sessionUpdate(kind, `,"content":{"type":"text","text":"`+text+`"}`)
}

// transcript is a replay of turns, each a two-chunk user message split by a
// state update, a tool call, and a reply of about size bytes.
func transcript(turns, size int) []string {
	rng := rand.NewChaCha8([32]byte{})
	raw := make([]byte, size*3/4)
	frames := []string{sessionUpdate("available_commands_update", `,"availableCommands":[]`)}
	for i := range turns {
		_, _ = rng.Read(raw)
		frames = append(frames,
			textUpdate("user_message_chunk", fmt.Sprintf("q%d", i)),
			sessionUpdate("usage_update", fmt.Sprintf(`,"used":%d,"size":9`, i)),
			textUpdate("user_message_chunk", "more"),
			sessionUpdate("tool_call", fmt.Sprintf(`,"toolCallId":"t%d","title":"run"`, i)),
			textUpdate("agent_message_chunk", base64.StdEncoding.EncodeToString(raw)))
	}
	return frames
}

type tailClient struct {
	t    *testing.T
	pump *StdioPump
	gen  int64
	conn *websocket.Conn
}

func newTailClient(t *testing.T, pump *StdioPump) tailClient {
	gen, conn := connect(t, pump)
	conn.SetReadLimit(-1)
	return tailClient{t, pump, gen, conn}
}

func tailPump() *StdioPump {
	pump := newPump()
	pump.loadRecovery = newTestLoadRecovery()
	pump.proc = &runtime.Process{Stdin: nopWriteCloser{}}
	return pump
}

// sendLoad sends a session/load and returns the id the agent sees.
func (c tailClient) sendLoad(meta string) string {
	out := c.pump.prepareOutbound(c.gen, parseClientFrame([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"session/load","params":{"sessionId":"`+tailSID+`","cwd":"/p"`+meta+`}}`,
	)))
	return string(parseClientFrame(out).ID)
}

const tail20 = `,"_meta":{"ferngeist/tail":{"turns":20}}`

// load replays frames for one session/load and returns the updates and reply
// the client got, without the progress notices.
func (c tailClient) load(meta string, frames []string, answer string) (updates []string, reply loadReply) {
	c.t.Helper()
	id := c.sendLoad(meta)
	for _, f := range frames {
		c.pump.handleStdoutLine(f)
	}
	c.pump.handleStdoutLine(`{"jsonrpc":"2.0","id":` + id + `,` + answer + `}`)
	return c.untilReply()
}

type loadReply struct {
	Result struct {
		historyPage
		Meta struct {
			CatchUp *catchUpResult `json:"ferngeist/catchUp"`
			History *historyCursor `json:"ferngeist/history"`
		} `json:"_meta"`
	} `json:"result"`
	Error *struct{ Message string } `json:"error"`
}

func (c tailClient) untilReply() (updates []string, reply loadReply) {
	c.t.Helper()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, msg, err := c.conn.Read(ctx)
		cancel()
		if err != nil {
			c.t.Fatalf("read: %v", err)
		}
		probe, _ := parseFrameProbe(msg)
		if probe.Method == loadResetMethod {
			updates = nil // the tail replaces what was streamed
		}
		if probe.Method == "session/update" {
			updates = append(updates, string(msg))
		}
		if probe.Method == "" {
			if err := json.Unmarshal(msg, &reply); err != nil {
				c.t.Fatal(err)
			}
			return updates, reply
		}
	}
}

// scrollToTop pages from the load's cursor and returns every transcript update
// the client then holds, oldest first. State updates are left out: the newest
// of each is sent ahead of the tail on purpose.
func (c tailClient) scrollToTop(tail []string, reply loadReply) []string {
	c.t.Helper()
	all := transcriptOnly(tail)
	cur := *reply.Result.Meta.History
	for cur.HasMore {
		page := c.page(reply.Result.Meta.CatchUp.Epoch, cur.Before)
		if page.Gap || len(page.Updates) == 0 {
			c.t.Fatalf("page before %d: gap %v, %d updates", cur.Before, page.Gap, len(page.Updates))
		}
		all = append(transcriptOnly(pageFrames(page)), all...)
		cur = page.historyCursor
	}
	return all
}

// pageFrames turns a page's updates back into the notifications they came from.
func pageFrames(page historyPage) []string {
	var frames []string
	for _, u := range page.Updates {
		frames = append(frames, `{"jsonrpc":"2.0","method":"session/update","params":`+string(u)+`}`)
	}
	return frames
}

func (c tailClient) page(epoch string, before int64) historyPage {
	c.t.Helper()
	req := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"_ferngeist/history","params":{"sessionId":%q,"epoch":%q,"before":%d,"turns":20}}`, tailSID, epoch, before)
	if err := c.pump.WriteToAgent(c.gen, []byte(req)); err != nil {
		c.t.Fatal(err)
	}
	_, reply := c.untilReply()
	return reply.Result.historyPage
}

// transcriptOnly drops state updates and the gateway's numbering.
func transcriptOnly(frames []string) []string {
	var out []string
	for _, f := range frames {
		probe, _ := parseFrameProbe([]byte(f))
		if isSessionState(probe.Params.Update.Discriminator) {
			continue
		}
		if i := strings.Index(f, `,"_meta":{"ferngeist/seq"`); i >= 0 {
			f = f[:i] + "}}}"
		}
		out = append(out, f)
	}
	return out
}

func requireSame(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("client holds %d transcript updates, want the %d of a full load", len(got), len(want))
	}
}

func TestTailThenPagesRebuildTheFullTranscript(t *testing.T) {
	replay := transcript(95, 16<<10)
	c := newTailClient(t, tailPump())
	tail, reply := c.load(tail20, replay, `"result":null`)
	if got := len(transcriptOnly(tail)); got != 20*4 {
		t.Fatalf("tail carries %d transcript updates, want 20 turns", got)
	}
	if first, _ := parseFrameProbe([]byte(tail[0])); first.Params.Update.Discriminator != "available_commands_update" {
		t.Fatalf("tail opens with %s, want the session state", tail[0])
	}
	requireSame(t, c.scrollToTop(tail, reply), transcriptOnly(replay))
}

// The tail would be the whole transcript, so the load is left exactly as it is.
func TestShortTranscriptIsNotCutShort(t *testing.T) {
	replay := transcript(15, 16<<10)
	c := newTailClient(t, tailPump())
	got, reply := c.load(tail20, replay, `"result":{}`)
	if reply.Result.Meta.History != nil || len(got) != len(replay) {
		t.Fatalf("got %d updates, cursor %+v", len(got), reply.Result.Meta.History)
	}
}

func TestLoadWithoutTailIsUnchanged(t *testing.T) {
	replay := transcript(30, 200)
	c := newTailClient(t, tailPump())
	got, reply := c.load("", replay, `"result":{}`)
	if reply.Result.Meta.History != nil || len(got) != len(replay) {
		t.Fatalf("got %d updates, cursor %+v", len(got), reply.Result.Meta.History)
	}
}

func TestAcceptedReloadDoesNotDuplicateHistory(t *testing.T) {
	replay := transcript(50, 16<<10)
	c := newTailClient(t, tailPump())
	_, first := c.load(tail20, replay, `"result":{}`)
	tail, second := c.load(tail20, replay, `"result":{}`)
	requireSame(t, c.scrollToTop(tail, second), transcriptOnly(replay))
	if page := c.page(first.Result.Meta.CatchUp.Epoch, first.Result.Meta.History.Before); !page.Gap {
		t.Fatal("a cursor into the replaced history must report a gap")
	}
}

func TestAlreadyLoadedAnswersWithTheSameTail(t *testing.T) {
	replay := transcript(50, 16<<10)
	c := newTailClient(t, tailPump())
	c.load(tail20, replay, `"result":{}`)
	tail, reply := c.load(tail20, nil, `"error":{"code":1,"message":"Session already loaded"}`)
	requireSame(t, c.scrollToTop(tail, reply), transcriptOnly(replay))
}

func TestFailedTailLoadDeliversTheReplayThenTheError(t *testing.T) {
	replay := transcript(30, 16<<10)
	c := newTailClient(t, tailPump())
	got, reply := c.load(tail20, replay, `"error":{"code":1,"message":"boom"}`)
	if reply.Error == nil || len(got) != len(replay) {
		t.Fatalf("got %d updates, error %+v", len(got), reply.Error)
	}
}

func TestReplayPastTheOldBufferCapStaysPageable(t *testing.T) {
	replay := transcript(300, 64<<10) // about 19 MB
	c := newTailClient(t, tailPump())
	tail, reply := c.load(tail20, replay, `"result":{}`)
	requireSame(t, c.scrollToTop(tail, reply), transcriptOnly(replay))
}

// An agent that answers the load before replaying gives the gateway nothing to
// compare: the full replay follows the reply, as it does today.
func TestAgentThatAnswersFirstFallsBackToAFullReplay(t *testing.T) {
	replay := transcript(30, 200)
	c := newTailClient(t, tailPump())
	got, reply := c.load(tail20, nil, `"result":{}`)
	if reply.Result.Meta.History != nil || len(got) != 0 {
		t.Fatalf("got %d updates, cursor %+v", len(got), reply.Result.Meta.History)
	}
	for _, f := range replay {
		c.pump.handleStdoutLine(f)
	}
	if got := readFrames(t, c.pump, c.conn, len(replay)); len(got) != len(replay) {
		t.Fatalf("got %d updates", len(got))
	}
}

// The phone drops mid-replay and loads again: the second load takes over the
// replay in flight, so the agent answers once and nothing is buffered twice.
func TestReconnectDuringTheReplay(t *testing.T) {
	replay := transcript(50, 200)
	pump := tailPump()
	id := newTailClient(t, pump).sendLoad(tail20)
	for _, f := range replay[:100] {
		pump.handleStdoutLine(f)
	}
	c := newTailClient(t, pump)
	again := `{"jsonrpc":"2.0","id":9,"method":"session/load","params":{"sessionId":"` + tailSID + `","cwd":"/p"` + tail20 + `}}`
	if err := pump.WriteToAgent(c.gen, []byte(again)); err != nil {
		t.Fatal(err)
	}
	for _, f := range replay[100:] {
		pump.handleStdoutLine(f)
	}
	pump.handleStdoutLine(`{"jsonrpc":"2.0","id":` + id + `,"result":{}}`)
	tail, reply := c.untilReply()
	requireSame(t, c.scrollToTop(tail, reply), transcriptOnly(replay))
}

// rateConn is a compressed link limited to rate bytes per second.
type rateConn struct {
	net.Conn
	rate int
}

func (c rateConn) Write(p []byte) (int, error) {
	time.Sleep(time.Duration(len(p)) * time.Second / time.Duration(c.rate))
	return c.Conn.Write(p)
}

// The load reply is what the app waits for before it shows a transcript. Cutting
// a replay short may bring it forward but never push it back, whatever the chat's
// length and the agent's pace.
func TestTailLoadIsNeverSlowerThanAFullOne(t *testing.T) {
	const slowLink = 128 << 10
	for _, turns := range []int{15, 25, 40, 400} {
		for _, agent := range []time.Duration{time.Second, 4 * time.Second} {
			t.Run(fmt.Sprintf("%d turns in %v", turns, agent), func(t *testing.T) {
				full, tail := timeLoad(t, "", turns, slowLink, agent), timeLoad(t, tail20, turns, slowLink, agent)
				if tail > full+50*time.Millisecond {
					t.Errorf("tail load took %v, a full one %v", tail, full)
				}
				if turns == 400 && tail > full/4 {
					t.Errorf("a long load took %v of the full %v: the backlog was not cut", tail, full)
				}
			})
		}
	}
}

// timeLoad returns how long the load reply takes when the agent spreads its
// replay over agent and the link carries rate bytes per second (fake clock).
func timeLoad(t *testing.T, meta string, turns, rate int, agent time.Duration) (took time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		server, client := wsPipe(t, websocket.CompressionContextTakeover, func(c net.Conn) net.Conn { return rateConn{c, rate} })
		client.SetReadLimit(-1)
		stdout, agentOut := io.Pipe()
		pump := tailPump()
		pump.proc.Stdout = stdout
		gen := pump.Attach()
		if !pump.Bind(server, gen) {
			t.Fatal("Bind after Attach should succeed")
		}
		go pump.StdoutDrainLoop(t.Context())
		started := time.Now()
		id := tailClient{t, pump, gen, client}.sendLoad(meta)
		go func() {
			frames := transcript(turns, 16<<10)
			for _, f := range frames {
				time.Sleep(agent / time.Duration(len(frames)))
				_, _ = io.WriteString(agentOut, f+"\n")
			}
			_, _ = io.WriteString(agentOut, `{"jsonrpc":"2.0","id":`+id+`,"result":{}}`+"\n")
		}()
		for {
			_, msg, err := client.Read(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if probe, _ := parseFrameProbe(msg); probe.Method == "" {
				break
			}
		}
		took = time.Since(started)
		_ = agentOut.Close()
		_ = client.CloseNow()
	})
	return took
}

// A takeover that lands while the pipeline already holds the agent's reply still
// gets a complete load reply, catch-up cursor included.
func TestReconnectWhileTheReplyIsInThePipeline(t *testing.T) {
	pump := tailPump()
	id := newTailClient(t, pump).sendLoad(tail20)
	replay := transcript(3, 200)
	for _, f := range replay {
		pump.handleStdoutLine(f)
	}
	reply := pipelineFrame(pump, `{"jsonrpc":"2.0","id":`+id+`,"result":{}}`)
	c := newTailClient(t, pump)
	if err := pump.WriteToAgent(c.gen, []byte(`{"jsonrpc":"2.0","id":9,"method":"session/load","params":{"sessionId":"`+tailSID+`","cwd":"/p"`+tail20+`}}`)); err != nil {
		t.Fatal(err)
	}
	pump.runStages(reply)
	got, answer := c.untilReply()
	requireSame(t, transcriptOnly(got), transcriptOnly(replay))
	if cursor := answer.Result.Meta.CatchUp; cursor == nil || cursor.Epoch == "" || cursor.HeadSeq != int64(len(replay)) {
		t.Fatalf("catch-up cursor = %+v", cursor)
	}
}

// A prompt that lands while the gateway answers an "already loaded" is in the
// tail it sends, so the cursor must cover it or the next catch-up repeats it.
func TestRecoveredTailCursorCoversAPromptSentMeanwhile(t *testing.T) {
	c := newTailClient(t, tailPump())
	c.load(tail20, transcript(3, 200), `"result":{}`)
	id := c.sendLoad(tail20)
	reply := pipelineFrame(c.pump, `{"jsonrpc":"2.0","id":`+id+`,"error":{"code":1,"message":"already loaded"}}`)
	c.pump.applyLoadRecovery(reply)
	c.pump.prepareOutbound(c.gen, promptRequest(tailSID, "late"))
	c.pump.forward(reply)

	got, answer := c.untilReply()
	if !strings.Contains(got[len(got)-1], `"late"`) {
		t.Fatalf("tail ends with %s, want the prompt", got[len(got)-1])
	}
	cursor := answer.Result.Meta.CatchUp
	if missed, _, gap := c.pump.loadRecovery.catchUp(tailSID, cursor.Epoch, cursor.HeadSeq); gap || len(missed) != 0 {
		t.Fatalf("catch-up from the reply's cursor: gap %v, repeats %q", gap, missed)
	}
}

// pipelineFrame is an agent frame as the pipeline holds it before its stages run.
func pipelineFrame(p *StdioPump, line string) *frame {
	f := &frame{line: line, raw: []byte(line), out: []string{line}}
	f.probe, f.ok = parseFrameProbe(f.raw)
	f.origin, f.isReply = p.reqIDs.peek(f.probe)
	return f
}

// A cursor from before a re-load points into history the replay repeats, so a
// catch-up from it must load again instead of appending the transcript twice.
func TestCatchUpFromBeforeAReloadReportsAGap(t *testing.T) {
	replay := transcript(3, 200)
	c := newTailClient(t, tailPump())
	_, first := c.load(tail20, replay, `"result":{}`)
	c.load(tail20, replay, `"result":{}`)
	old := first.Result.Meta.CatchUp
	if missed, _, gap := c.pump.loadRecovery.catchUp(tailSID, old.Epoch, old.HeadSeq); !gap {
		t.Fatalf("catch-up replays %d updates the client already holds", len(missed))
	}
}

// session_info_update is partial: a later one without a title must not cost the
// client the title an earlier one set.
func TestTailKeepsEveryOlderSessionInfoUpdate(t *testing.T) {
	replay := append([]string{
		sessionUpdate("session_info_update", `,"title":"Fix login"`),
		sessionUpdate("session_info_update", `,"updatedAt":"2027-01-01T00:00:00Z"`),
	}, transcript(50, 16<<10)...)
	c := newTailClient(t, tailPump())
	tail, _ := c.load(tail20, replay, `"result":{}`)
	if !strings.Contains(tail[0], "Fix login") || !strings.Contains(tail[1], "updatedAt") {
		t.Fatalf("tail opens with %q", tail[:2])
	}
}

// FuzzTailAndPagesRebuildTheTranscript replays an arbitrary transcript to a
// client that read an arbitrary part of it, then pages to the top: the client
// must end with every transcript update once, in order.
func FuzzTailAndPagesRebuildTheTranscript(f *testing.F) {
	f.Add([]byte{0, 1, 0, 1, 0, 1}, 1, 0)           // plain turns, nothing read
	f.Add([]byte{3, 1, 1, 0, 3, 0, 2, 1, 0}, 1, 2)  // opens mid-turn, state inside a message
	f.Add([]byte{0, 4, 0, 4, 0, 4, 0, 4, 1}, 20, 1) // turns too large for one page
	f.Fuzz(func(t *testing.T, kinds []byte, turns, read int) {
		if len(kinds) > 64 {
			return
		}
		r, q := newTestLoadRecovery(), newClientQueue()
		load := parseClientFrame([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/load","params":{"sessionId":"` + tailSID + `"}}`))
		load.Params.Meta.Tail = &tailRequest{Turns: turns}
		r.beginTail(1, load)
		var want, got []string
		for i, k := range kinds {
			text := strconv.Itoa(i)
			if k%5 == 4 {
				text += strings.Repeat("x", maxTailBytes/2)
			}
			line := textUpdate([]string{"user_message_chunk", "agent_message_chunk", "tool_call", "usage_update", "agent_message_chunk"}[k%5], text)
			want = append(want, line)
			probe, ok := parseFrameProbe([]byte(line))
			stamped, pos := r.record(line, probe, ok)
			r.holdReplay(&requestIDs{}, 1, tailSID, q)
			q.push(queuedFrame{line: stamped, sid: tailSID, pos: pos})
		}
		for range min(max(read, 0), len(kinds)) {
			if line, ok := q.next(); ok {
				got = append(got, line)
			}
		}
		answer := `{"jsonrpc":"2.0","id":1,"result":{}}`
		reply := &frame{isReply: true}
		reply.probe, _ = parseFrameProbe([]byte(answer))
		out := r.finishTail(reply, []string{answer}, q)
		for _, line := range append(q.take(), out[:len(out)-1]...) {
			if probe, _ := parseFrameProbe([]byte(line)); probe.Method == loadResetMethod {
				got = nil
				continue
			}
			got = append(got, line)
		}
		got = transcriptOnly(got)

		var decoded loadReply
		if err := json.Unmarshal([]byte(out[len(out)-1]), &decoded); err != nil {
			t.Fatal(err)
		}
		for cur := decoded.Result.Meta.History; cur != nil && cur.HasMore; {
			page := r.page(tailSID, r.epoch, cur.Before, turns)
			if page.Gap || len(page.Updates) == 0 {
				t.Fatalf("page before %d: gap %v, %d updates", cur.Before, page.Gap, len(page.Updates))
			}
			got = append(transcriptOnly(pageFrames(page)), got...)
			cur = &page.historyCursor
		}
		requireSame(t, got, transcriptOnly(want))
	})
}

// loadFrame is a tail load as client id, with extra params members.
func loadFrame(id, extra string) []byte {
	return []byte(`{"jsonrpc":"2.0","id":` + id + `,"method":"session/load","params":{"sessionId":"` + tailSID + `"` + extra + tail20 + `}}`)
}

// agentInbox records what the pump writes to its agent, by method.
func agentInbox(p *StdioPump) *[]*clientFrame {
	var inbox []*clientFrame
	p.proc = &runtime.Process{Stdin: recordingWriteCloser{record: func(b []byte) {
		inbox = append(inbox, parseClientFrame(append([]byte(nil), b...)))
	}}}
	return &inbox
}

func (c tailClient) write(frame []byte) {
	c.t.Helper()
	if err := c.pump.WriteToAgent(c.gen, frame); err != nil {
		c.t.Fatal(err)
	}
}

func (c tailClient) replay(frames []string) {
	for _, f := range frames {
		c.pump.handleStdoutLine(f)
	}
}

func (c tailClient) answer(id json.RawMessage, body string) {
	c.pump.handleStdoutLine(`{"jsonrpc":"2.0","id":` + string(id) + `,` + body + `}`)
}

// A page is one message with one write deadline, so a turn no slow link could
// carry in time has to arrive in parts.
func TestAHugeOlderTurnArrivesInSeveralPages(t *testing.T) {
	replay := []string{textUpdate("user_message_chunk", "build it")}
	for i := range 80 {
		replay = append(replay, textUpdate("agent_message_chunk", strconv.Itoa(i)+strings.Repeat("x", 64<<10)))
	}
	replay = append(replay, transcript(2, 200)...)
	c := newTailClient(t, tailPump())
	tail, reply := c.load(`,"_meta":{"ferngeist/tail":{"turns":1}}`, replay, `"result":{}`)
	requireSame(t, c.scrollToTop(tail, reply), transcriptOnly(replay))
	for cur := *reply.Result.Meta.History; cur.HasMore; {
		page := c.page(reply.Result.Meta.CatchUp.Epoch, cur.Before)
		if size := totalLen(pageFrames(page)); size > maxTailBytes+(64<<10) {
			t.Fatalf("page before %d is %d bytes", cur.Before, size)
		}
		cur = page.historyCursor
	}
}

// An agent may accept a repeat load and replay nothing, while an update it was
// about to send anyway slips in. That update is no transcript.
func TestReloadWithoutAReplayKeepsTheHistory(t *testing.T) {
	for name, stray := range map[string]string{
		"state update": sessionUpdate("available_commands_update", `,"availableCommands":[]`),
		"live chunk":   textUpdate("agent_message_chunk", "live"),
	} {
		t.Run(name, func(t *testing.T) {
			replay := transcript(5, 200)
			c := newTailClient(t, tailPump())
			c.load(tail20, replay, `"result":{}`)
			c.load(tail20, []string{stray}, `"result":{}`)
			got, _ := c.load(tail20, nil, `"error":{"code":1,"message":"already loaded"}`)
			requireSame(t, transcriptOnly(got), transcriptOnly(append(replay, stray)))
		})
	}
}

func TestReconnectDoesNotTakeOverACancelledLoad(t *testing.T) {
	pump := tailPump()
	inbox := agentInbox(pump)
	first := newTailClient(t, pump)
	first.write(loadFrame("1", ""))
	first.write([]byte(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":1}}`))
	c := newTailClient(t, pump)
	c.write(loadFrame("9", ""))
	if len(*inbox) != 3 || (*inbox)[2].Method != "session/load" {
		t.Fatalf("agent got %d frames, want the load, its cancel and the new load", len(*inbox))
	}
	replay := transcript(3, 200)
	c.answer((*inbox)[0].ID, `"error":{"code":-32800,"message":"cancelled"}`)
	c.replay(replay)
	c.answer((*inbox)[2].ID, `"result":{}`)
	got, reply := c.untilReply()
	if reply.Error != nil {
		t.Fatalf("the new load failed: %+v", reply.Error)
	}
	requireSame(t, transcriptOnly(got), transcriptOnly(replay))
}

// A repeat on the same connection takes over too, so the agent replays once; the
// request it replaces still gets an answer.
func TestRepeatedLoadOnOneConnectionReplaysOnce(t *testing.T) {
	pump := tailPump()
	inbox := agentInbox(pump)
	c := newTailClient(t, pump)
	replay := transcript(5, 200)
	c.write(loadFrame("1", ""))
	c.replay(replay[:10])
	c.write(loadFrame("2", ""))
	if len(*inbox) != 1 {
		t.Fatalf("agent got %d loads, want 1", len(*inbox))
	}
	if _, reply := c.untilReply(); reply.Error == nil {
		t.Fatal("the replaced load was not answered with an error")
	}
	c.replay(replay[10:])
	c.answer((*inbox)[0].ID, `"result":{}`)
	tail, reply := c.untilReply()
	requireSame(t, c.scrollToTop(tail, reply), transcriptOnly(replay))
}

// The agent ignores a cancel and finishes the first replay before the second.
// Nothing tells the gateway where one ends, so the top of the history is a gap
// rather than a guess, and no turn shows twice.
func TestRetryAfterACancelDoesNotDoubleTheHistory(t *testing.T) {
	pump := tailPump()
	inbox := agentInbox(pump)
	c := newTailClient(t, pump)
	replay := transcript(50, 16<<10)
	c.write(loadFrame("1", ""))
	c.replay(replay[:100])
	c.write([]byte(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":1}}`))
	c.write(loadFrame("2", ""))
	c.replay(replay[100:])
	c.answer((*inbox)[0].ID, `"result":{}`)
	c.untilReply()
	c.replay(replay)
	c.answer((*inbox)[2].ID, `"result":{}`)
	tail, reply := c.untilReply()

	got := transcriptOnly(tail)
	cur := *reply.Result.Meta.History
	for cur.HasMore {
		page := c.page(reply.Result.Meta.CatchUp.Epoch, cur.Before)
		if page.Gap {
			break
		}
		got = append(transcriptOnly(pageFrames(page)), got...)
		cur = page.historyCursor
	}
	requireSame(t, got, transcriptOnly(replay))
	if !cur.HasMore {
		t.Fatal("the top of an overlapped replay must not claim to be complete")
	}
}

// Taking over a load for another folder would leave the gateway's file views on
// a project the agent is not in.
func TestReconnectWithOtherParamsLoadsAgain(t *testing.T) {
	pump := tailPump()
	inbox := agentInbox(pump)
	newTailClient(t, pump).write(loadFrame("1", `,"cwd":"/one"`))
	newTailClient(t, pump).write(loadFrame("2", `,"cwd":"/two"`))
	if len(*inbox) != 2 || (*inbox)[1].Params.Cwd != "/two" {
		t.Fatalf("agent got %d loads, want a second one for /two", len(*inbox))
	}
}

func TestLoadFromASupersededConnectionIsDropped(t *testing.T) {
	pump := tailPump()
	inbox := agentInbox(pump)
	stale := newTailClient(t, pump)
	newTailClient(t, pump)
	stale.write(loadFrame("1", ""))
	if len(*inbox) != 0 {
		t.Fatalf("agent got %d frames from a superseded connection", len(*inbox))
	}
}

// Chats on one agent process share the larger buffer; each keeps at least what
// an ordinary load gets.
func TestTailSessionsShareOneBufferLimit(t *testing.T) {
	r := newTestLoadRecovery()
	text := strings.Repeat("x", 8<<20)
	for i, sid := range []string{"a", "b"} {
		load := parseClientFrame([]byte(`{"id":` + strconv.Itoa(i) + `,"method":"session/load","params":{"sessionId":"` + sid + `","_meta":{"ferngeist/tail":{}}}}`))
		r.beginTail(1, load)
		for range 6 {
			line := updateFrame(sid, text)
			probe, ok := parseFrameProbe([]byte(line))
			r.record(line, probe, ok)
		}
	}
	if total := r.histSize["a"] + r.histSize["b"]; total > maxTailHistoryBytes+maxLoadHistoryBytes {
		t.Fatalf("two chats buffer %d MiB", total>>20)
	}
	if r.histSize["b"] < maxLoadHistoryBytes/2 {
		t.Fatalf("the second chat keeps only %d bytes", r.histSize["b"])
	}
}

// Updates the buffer has already evicted are still unsent backlog.
func TestReplayLargerThanTheBufferIsCutWhole(t *testing.T) {
	text := strings.Repeat("x", 8<<20)
	c := newTailClient(t, tailPump())
	id := c.sendLoad(tail20)
	for range 10 {
		c.replay([]string{textUpdate("user_message_chunk", "q"), textUpdate("agent_message_chunk", text)})
	}
	c.replay(transcript(25, 200))
	c.answer(json.RawMessage(id), `"result":{}`)
	large := 0
	for {
		_, msg, err := c.conn.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(msg) > 8<<20 {
			large++
		}
		if probe, _ := parseFrameProbe(msg); probe.Method == "" {
			break
		}
	}
	if large > 1 { // one was already with the writer
		t.Fatalf("%d of 10 large updates were sent before the reset", large)
	}
}

func TestReplayOpeningWithAnUnnumberedUpdateKeepsIt(t *testing.T) {
	odd := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + tailSID + `","update":{"sessionUpdate":"user_message_chunk","_meta":[]}}}`
	replay := append([]string{odd}, transcript(50, 16<<10)...)
	c := newTailClient(t, tailPump())
	tail, reply := c.load(tail20, replay, `"result":{}`)
	requireSame(t, c.scrollToTop(tail, reply), transcriptOnly(replay))
}

// A large prompt opens its turn: it must not ride along with a page that the
// reply already filled.
func TestALargePromptIsNotAddedToAFullPage(t *testing.T) {
	big := strings.Repeat("x", 900<<10)
	replay := append([]string{textUpdate("user_message_chunk", big), textUpdate("agent_message_chunk", big)}, transcript(50, 16<<10)...)
	c := newTailClient(t, tailPump())
	tail, reply := c.load(tail20, replay, `"result":{}`)
	requireSame(t, c.scrollToTop(tail, reply), transcriptOnly(replay))
	for cur := *reply.Result.Meta.History; cur.HasMore; {
		page := c.page(reply.Result.Meta.CatchUp.Epoch, cur.Before)
		if size := totalLen(pageFrames(page)); size > maxTailBytes+(64<<10) {
			t.Fatalf("page before %d is %d bytes", cur.Before, size)
		}
		cur = page.historyCursor
	}
}

// The agent ignores a cancel, so a short chat's replay arrives twice on the new
// connection. Too little is queued to cut, but the client still has to start over.
func TestOverlappedShortLoadStartsOver(t *testing.T) {
	pump := tailPump()
	inbox := agentInbox(pump)
	first := newTailClient(t, pump)
	replay := transcript(10, 200)
	first.write(loadFrame("1", ""))
	first.replay(replay[:20])
	first.write([]byte(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":1}}`))
	c := newTailClient(t, pump)
	c.write(loadFrame("2", ""))
	c.replay(replay[20:])
	c.answer((*inbox)[0].ID, `"result":{}`)
	c.replay(replay)
	c.answer((*inbox)[2].ID, `"result":{}`)
	got, _ := c.untilReply()
	requireSame(t, transcriptOnly(got), transcriptOnly(replay))
}

// A takeover joins mid-replay, and nothing in this replay proves it is one. The
// client must learn that it lacks the beginning.
func TestTakeoverWithoutAProvenReplayReportsAGap(t *testing.T) {
	pump := tailPump()
	inbox := agentInbox(pump)
	first := newTailClient(t, pump)
	first.load(tail20, transcript(3, 200), `"result":{}`)
	first.write(loadFrame("1", ""))
	first.replay([]string{textUpdate("agent_message_chunk", "early")})
	c := newTailClient(t, pump)
	c.write(loadFrame("2", ""))
	c.replay([]string{textUpdate("agent_message_chunk", "late")})
	c.answer((*inbox)[0].ID, `"result":{}`)
	got, reply := c.untilReply()
	requireSame(t, transcriptOnly(got), []string{textUpdate("agent_message_chunk", "early"), textUpdate("agent_message_chunk", "late")})
	cursor := reply.Result.Meta.History
	if cursor == nil || !cursor.HasMore || !c.page(reply.Result.Meta.CatchUp.Epoch, cursor.Before).Gap {
		t.Fatalf("history cursor = %+v, want one that pages into a gap", cursor)
	}
}

func TestAnotherChatsUpdateIsNoOverlap(t *testing.T) {
	r := newTestLoadRecovery()
	r.pendingLoads = map[string]string{"1": tailSID}
	r.beginTail(1, parseClientFrame(loadFrame("2", "")))
	line := updateFrame("ses_other", "hi")
	probe, ok := parseFrameProbe([]byte(line))
	r.record(line, probe, ok)
	onFrame(t, r, `{"jsonrpc":"2.0","id":1,"error":{"code":-32800,"message":"cancelled"}}`)
	if r.tails["2"].overlapped {
		t.Fatal("another chat's update marked this chat's load as overlapped")
	}
}

// The title and the commands can be older than anything the buffer still holds.
func TestTailCarriesSessionStateTheBufferEvicted(t *testing.T) {
	c := newTailClient(t, tailPump())
	replay := []string{sessionUpdate("session_info_update", `,"title":"Fix login"`), sessionUpdate("available_commands_update", `,"availableCommands":[]`)}
	for range 9 {
		replay = append(replay, textUpdate("user_message_chunk", "q"), textUpdate("agent_message_chunk", strings.Repeat("x", 8<<20)))
	}
	tail, _ := c.load(tail20, append(replay, transcript(25, 200)[1:]...), `"result":{}`)
	if !strings.Contains(tail[0], "Fix login") || !strings.Contains(tail[1], "availableCommands") {
		t.Fatalf("tail opens with %.200q", tail[:2])
	}
}
