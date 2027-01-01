package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/push"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/runtime"
)

const (
	summaryText  = "The login page now retries only once."
	summaryBlock = push.SummaryOpen + summaryText + push.SummaryClose
	fallbackBody = "Your agent has finished processing."
)

// request is the summary request as the agent gets it.
var request = push.Instructions(push.SummaryRequest)

// summaryRig is a pump whose agent input and pushes are recorded.
type summaryRig struct {
	*StdioPump
	t        *testing.T
	toAgent  [][]byte
	pushes   []PushEvent
	writeErr error
}

func newSummaryRig(t *testing.T) *summaryRig {
	r := &summaryRig{StdioPump: newPump(), t: t}
	r.turnSummaries = true
	r.loadRecovery = newLoadRecovery(r.logger)
	r.onPushNotification = func(e PushEvent) { r.pushes = append(r.pushes, e) }
	r.proc = &runtime.Process{Stdin: r}
	return r
}

func (r *summaryRig) Write(b []byte) (int, error) {
	if r.writeErr != nil {
		return 0, r.writeErr
	}
	r.toAgent = append(r.toAgent, bytes.Clone(b))
	return len(b), nil
}

func (r *summaryRig) Close() error { return nil }

// send writes one client request and returns its agent-side id and the prompt
// texts the agent got.
func (r *summaryRig) send(method, sid string, texts ...string) (id string, got []string) {
	r.t.Helper()
	blocks := []textBlock{}
	for _, text := range texts {
		blocks = append(blocks, textBlock{Type: "text", Text: text})
	}
	prompt, _ := json.Marshal(blocks)
	frame := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{"sessionId":"` + sid + `","prompt":` + string(prompt) + `}}`
	if err := r.WriteToAgent(0, []byte(frame)); err != nil {
		if r.writeErr == nil {
			r.t.Fatal(err)
		}
		return "", nil
	}
	last := bytes.TrimSpace(r.toAgent[len(r.toAgent)-1])
	var msg struct {
		Params struct {
			Prompt []textBlock `json:"prompt"`
		} `json:"params"`
	}
	if err := json.Unmarshal(last, &msg); err != nil {
		r.t.Fatal(err)
	}
	for _, block := range msg.Params.Prompt {
		got = append(got, block.Text)
	}
	return agentIDOf(r.t, last), got
}

func (r *summaryRig) update(sid, kind, extra string) {
	r.handleStdoutLine(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + sid + `","update":{"sessionUpdate":"` + kind + `"` + extra + `}}}`)
}

func (r *summaryRig) chunk(sid, kind, text string) {
	content, _ := json.Marshal(textBlock{Type: "text", Text: text})
	r.update(sid, kind, `,"content":`+string(content)+`,"_meta":{"agent":"kept"}`)
}

func (r *summaryRig) reply(id, result string) {
	r.handleStdoutLine(`{"jsonrpc":"2.0","id":` + id + `,` + result + `}`)
}

// sent returns the text the client got in kind chunks, checking that updates
// are numbered without gaps and that every chunk kept its metadata.
func (r *summaryRig) sent(sid, kind string) string {
	r.t.Helper()
	var text strings.Builder
	for i, h := range r.loadRecovery.history[sid] {
		if h.seq != int64(i+1) {
			r.t.Fatalf("update %d is numbered %d", i+1, h.seq)
		}
		var msg struct {
			Params struct {
				Update struct {
					Kind    string    `json:"sessionUpdate"`
					Content textBlock `json:"content"`
					Meta    struct {
						Agent string `json:"agent"`
					} `json:"_meta"`
				} `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(h.line), &msg); err != nil {
			r.t.Fatal(err)
		}
		if u := msg.Params.Update; u.Kind == kind && h.promptID == "" {
			if u.Meta.Agent != "kept" {
				r.t.Fatalf("chunk lost its metadata: %s", h.line)
			}
			text.WriteString(u.Content.Text)
		}
	}
	return text.String()
}

const endTurn = `"result":{"stopReason":"end_turn"}`

// turn runs one prompt answered by chunks and returns the reply the client got
// and the turn's push.
func turn(t *testing.T, result string, chunks ...string) (string, PushEvent) {
	t.Helper()
	r := newSummaryRig(t)
	id, _ := r.send("session/prompt", "s", "hi")
	for _, chunk := range chunks {
		r.chunk("s", "agent_message_chunk", chunk)
	}
	r.reply(id, result)
	if len(r.pushes) != 1 {
		t.Fatalf("pushes = %+v, want one", r.pushes)
	}
	return r.sent("s", "agent_message_chunk"), r.pushes[0]
}

func TestSummaryBecomesThePushAtEverySplit(t *testing.T) {
	for _, tc := range []struct{ reply, sent, body string }{
		{"Done.\n\n" + summaryBlock + "\n", "Done.\n\n", summaryText},
		{"It sends " + summaryBlock + " last.", "It sends " + summaryBlock + " last.", fallbackBody},
		{"Done.\n" + summaryBlock + "\n\n```replies\n- Run it\n```", "Done.\n\n\n```replies\n- Run it\n```", summaryText},
		{"Done." + summaryBlock + " \n![shot](/tmp/shot.png)", "Done. \n![shot](/tmp/shot.png)", summaryText},
	} {
		for cut := 1; cut < len(tc.reply); cut++ {
			if sent, p := turn(t, endTurn, tc.reply[:cut], tc.reply[cut:]); sent != tc.sent || p.Body != tc.body {
				t.Fatalf("split at %d: sent %q, push %q", cut, sent, p.Body)
			}
		}
		if sent, p := turn(t, endTurn, strings.Split(tc.reply, "")...); sent != tc.sent || p.Body != tc.body {
			t.Fatalf("one byte per chunk: sent %q, push %q", sent, p.Body)
		}
	}
}

func TestOnlyABlockEndingTheMessageIsASummary(t *testing.T) {
	oversized := push.SummaryOpen + strings.Repeat("x", maxSummaryBlock) + push.SummaryClose
	fenced := "```\n" + summaryBlock + "\n```"
	for name, tc := range map[string]struct{ reply, sent, body string }{
		"summary only":         {summaryBlock, "", summaryText},
		"code fence":           {fenced, fenced, fallbackBody},
		"quoted, then written": {summaryBlock + " is it.\n" + summaryBlock, summaryBlock + " is it.\n", summaryText},
		"tag mentioned first":  {"I add " + push.SummaryOpen + " now. " + summaryBlock, "I add " + push.SummaryOpen + " now. ", summaryText},
		"unclosed":             {"Done. " + push.SummaryOpen + "The login", "Done. ", fallbackBody},
		"partial opening tag":  {"Done. <ferngeist-su", "Done. <ferngeist-su", fallbackBody},
		"oversized":            {oversized, oversized, fallbackBody},
		"blank":                {"Done." + push.SummaryOpen + " " + push.SummaryClose, "Done.", fallbackBody},
	} {
		t.Run(name, func(t *testing.T) {
			for _, chunks := range [][]string{{tc.reply}, strings.Split(tc.reply, "")} {
				if sent, p := turn(t, endTurn, chunks...); sent != tc.sent || p.Body != tc.body || p.Category != push.CategoryTurnComplete {
					t.Fatalf("%d chunks: sent %q, push %+v", len(chunks), sent, p)
				}
			}
		})
	}
}

func TestSummaryIsNotPushedForAnotherStopReason(t *testing.T) {
	for _, reason := range []string{"refusal", "max_tokens"} {
		sent, p := turn(t, `"result":{"stopReason":"`+reason+`"}`, "No.", summaryBlock)
		if sent != "No." || p.Body != fallbackBody {
			t.Fatalf("%s: sent %q, push %q", reason, sent, p.Body)
		}
	}
}

func TestReplyWithoutATagIsNeitherDelayedNorRewritten(t *testing.T) {
	r := newSummaryRig(t)
	for _, line := range []string{updateFrame("s", "a < b"), updateFrame("s", `if a \u003c b {`), updateFrame("s", "plain")} {
		f := &frame{line: line, raw: []byte(line)}
		f.probe, f.ok = parseFrameProbe(f.raw)
		if got := r.filterSummary(f); len(got) != 1 || got[0].line != line {
			t.Fatalf("%s became %+v", line, got)
		}
	}
}

func TestSummariesOfInterleavedChatsStayApart(t *testing.T) {
	r := newSummaryRig(t)
	a, _ := r.send("session/prompt", "a", "hi")
	b, _ := r.send("session/prompt", "b", "hi")
	blockA, blockB := push.SummaryOpen+"A is done."+push.SummaryClose, push.SummaryOpen+"B is done."+push.SummaryClose
	for i := range blockA {
		r.chunk("a", "agent_message_chunk", blockA[i:i+1])
		r.update("a", "usage_update", `,"used":1,"size":2`)
		r.chunk("b", "agent_message_chunk", blockB[i:i+1])
		r.update("b", "tool_call_update", `,"toolCallId":"t"`)
	}
	r.reply(b, endTurn)
	r.reply(a, endTurn)
	if len(r.pushes) != 2 || r.pushes[0].Body != "B is done." || r.pushes[1].Body != "A is done." {
		t.Fatalf("pushes = %+v", r.pushes)
	}
	if got := r.sent("a", "agent_message_chunk") + r.sent("b", "agent_message_chunk"); got != "" {
		t.Fatalf("client got %q", got)
	}
}

func TestSummaryDoesNotOutliveItsTurn(t *testing.T) {
	r := newSummaryRig(t)
	for _, want := range []string{summaryText, fallbackBody} {
		id, _ := r.send("session/prompt", "s", "hi")
		if want == summaryText {
			r.chunk("s", "agent_message_chunk", summaryBlock)
			r.update("s", "tool_call", `,"toolCallId":"t"`)
		}
		r.chunk("s", "agent_message_chunk", "Done.")
		r.reply(id, endTurn)
		if got := r.pushes[len(r.pushes)-1].Body; got != want {
			t.Fatalf("push = %q, want %q", got, want)
		}
	}
}

func TestHistoryLoadHidesTheRequestAndOldSummaries(t *testing.T) {
	const user = "Fix the login\n"
	hinted := user + request
	for cut := 1; cut < len(hinted); cut++ {
		r := newSummaryRig(t)
		prompt, _ := r.send("session/prompt", "s", "running") // a reconnect mid-turn
		load, _ := r.send("session/load", "s")
		r.chunk("s", "user_message_chunk", hinted[:cut])
		r.chunk("s", "user_message_chunk", hinted[cut:])
		r.chunk("s", "agent_message_chunk", "One."+summaryBlock)
		r.chunk("s", "user_message_chunk", "Next")
		r.chunk("s", "agent_message_chunk", "Two."+summaryBlock)
		r.reply(load, `"result":{}`)
		r.reply(prompt, endTurn)
		if got := r.sent("s", "user_message_chunk"); got != user+"Next" {
			t.Fatalf("split at %d: user text = %q", cut, got)
		}
		if got := r.sent("s", "agent_message_chunk"); got != "One.Two." {
			t.Fatalf("split at %d: agent text = %q", cut, got)
		}
		if got := r.pushes[len(r.pushes)-1].Body; got != fallbackBody {
			t.Fatalf("history set the running turn's push to %q", got)
		}
	}
}

// A client marks its own instructions with the same tags and sends them first.
func TestClientInstructionsNeverReachTheClient(t *testing.T) {
	own := push.Instructions(strings.Repeat("Draw charts. ", 600)) // larger than an app's hint
	r := newSummaryRig(t)
	id, got := r.send("session/prompt", "s", own, "hi")
	if !slices.Equal(got, []string{own, "hi", request}) {
		t.Fatalf("agent got %d blocks, want the client's, the text and the request", len(got))
	}
	if sent := r.sent("s", "user_message_chunk"); sent != "" {
		t.Fatalf("buffered prompt has %q", sent)
	}
	for _, h := range r.loadRecovery.history["s"] {
		if strings.Contains(h.line, "ferngeist-") || !strings.Contains(h.line, `"text":"hi"`) {
			t.Fatalf("replay of the prompt = %s", h.line)
		}
	}
	r.reply(id, endTurn)

	r = newSummaryRig(t)
	load, _ := r.send("session/load", "s")
	for _, chunk := range []string{own, "Fix the login", request} {
		r.chunk("s", "user_message_chunk", chunk)
	}
	r.reply(load, `"result":{}`)
	if sent := r.sent("s", "user_message_chunk"); sent != "Fix the login" {
		t.Fatalf("loaded user text = %.80q", sent)
	}
}

func TestSummaryIsRequestedOncePerChat(t *testing.T) {
	r := newSummaryRig(t)
	expect := func(sid string, want []string, texts ...string) string {
		t.Helper()
		id, got := r.send("session/prompt", sid, texts...)
		if !slices.Equal(got, want) {
			t.Fatalf("prompt %q reached %s as %q, want %q", texts, sid, got, want)
		}
		return id
	}
	expect("a", []string{"/compact"}, "/compact")
	id := expect("a", []string{"one", "two", request}, "one", "two")
	r.reply(id, `"error":{"code":-1,"message":"rejected"}`)
	id = expect("a", []string{"again", request}, "again")
	r.reply(id, `"result":{"stopReason":"end_turn","usage":{"totalTokens":1}}`)
	id = expect("a", []string{"third"}, "third")
	r.reply(id, `"error":{"code":-1,"message":"rejected"}`)
	expect("a", []string{"fourth"}, "fourth") // a later failure does not repeat it

	r.writeErr = errors.New("broken pipe")
	r.send("session/prompt", "b", "lost")
	r.writeErr = nil
	expect("b", []string{"hello", request}, "hello")

	for sid, history := range r.loadRecovery.history {
		for _, h := range history {
			if strings.Contains(h.line, "ferngeist-") {
				t.Fatalf("%s's replay carries the request: %s", sid, h.line)
			}
		}
	}
}

// openSession sends a session request and returns its agent-side id and the
// params the agent got.
func (r *summaryRig) openSession(method, params string) (id string, got map[string]json.RawMessage) {
	r.t.Helper()
	if err := r.WriteToAgent(0, []byte(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`)); err != nil {
		r.t.Fatal(err)
	}
	last := bytes.TrimSpace(r.toAgent[len(r.toAgent)-1])
	if err := json.Unmarshal(mustObject(r.t, last)["params"], &got); err != nil {
		r.t.Fatal(err)
	}
	return agentIDOf(r.t, last), got
}

const systemPromptInit = `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"systemPrompt":{}}}}}`

func TestSystemPromptCarriesTheSummaryRequest(t *testing.T) {
	block := string(instructionsBlock(push.SummaryRequest))
	for name, tc := range map[string]struct{ params, want string }{
		"none":              {`{"sessionId":"s","cwd":"/w"}`, `{"mode":"append","content":[` + block + `]}`},
		"null":              {`{"sessionId":"s","systemPrompt":null}`, `{"mode":"append","content":[` + block + `]}`},
		"the client's own":  {`{"sessionId":"s","systemPrompt":{"mode":"override","content":[{"type":"text","text":"Be brief."}]}}`, `{"mode":"override","content":[{"type":"text","text":"Be brief."},` + block + `]}`},
		"in the older form": {`{"sessionId":"s","_meta":{"systemPrompt":{"append":"x"}}}`, ``},
	} {
		for _, method := range []string{"session/new", "session/load", "session/resume"} {
			t.Run(name+" "+method, func(t *testing.T) {
				r := newSummaryRig(t)
				feedInitialize(r.StdioPump, systemPromptInit)
				id, got := r.openSession(method, tc.params)
				if tc.want == "" && got["systemPrompt"] != nil || tc.want != "" && !jsonEqual(got["systemPrompt"], []byte(tc.want)) {
					t.Fatalf("systemPrompt = %s, want %s", got["systemPrompt"], tc.want)
				}
				r.reply(id, `"result":{"sessionId":"s"}`)
				want := []string{"hi"}
				if tc.want == "" {
					want = append(want, request) // the prompt is the fallback
				}
				if _, prompt := r.send("session/prompt", "s", "hi"); !slices.Equal(prompt, want) {
					t.Fatalf("first prompt = %q, want %q", prompt, want)
				}
			})
		}
	}
}

func TestPromptAsksWhenTheSystemPromptDidNot(t *testing.T) {
	r := newSummaryRig(t)
	feedInitialize(r.StdioPump, `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1}}`)
	id, got := r.openSession("session/new", `{"cwd":"/w"}`)
	if got["systemPrompt"] != nil {
		t.Fatalf("agent without the capability got systemPrompt %s", got["systemPrompt"])
	}
	r.reply(id, `"result":{"sessionId":"s"}`)
	if _, prompt := r.send("session/prompt", "s", "hi"); !slices.Contains(prompt, request) {
		t.Fatalf("first prompt = %q, want the request in it", prompt)
	}

	r = newSummaryRig(t)
	feedInitialize(r.StdioPump, systemPromptInit)
	id, _ = r.openSession("session/load", `{"sessionId":"s","cwd":"/w"}`)
	r.reply(id, `"error":{"code":-32602,"message":"rejected"}`)
	if _, prompt := r.send("session/prompt", "s", "hi"); !slices.Contains(prompt, request) {
		t.Fatalf("prompt after a failed load = %q, want the request in it", prompt)
	}
}

func TestDisabledSummariesAreStillHidden(t *testing.T) {
	r := newSummaryRig(t)
	r.turnSummaries = false
	feedInitialize(r.StdioPump, systemPromptInit)
	if _, params := r.openSession("session/new", `{"cwd":"/w"}`); params["systemPrompt"] != nil {
		t.Fatalf("disabled, but the agent got systemPrompt %s", params["systemPrompt"])
	}
	id, got := r.send("session/prompt", "s", "hi")
	if !slices.Equal(got, []string{"hi"}) {
		t.Fatalf("agent got %q, want only the user's text", got)
	}
	r.chunk("s", "agent_message_chunk", "Done."+summaryBlock) // asked before the switch
	r.reply(id, endTurn)
	if sent := r.sent("s", "agent_message_chunk"); sent != "Done." || r.pushes[0].Body != fallbackBody {
		t.Fatalf("sent %q, push %q", sent, r.pushes[0].Body)
	}
}

func TestChatTitlesNeverCarryTheRequest(t *testing.T) {
	r := newSummaryRig(t)
	title, _ := json.Marshal("Fix login " + request[:60] + "…")
	r.update("s", "session_info_update", `,"title":`+string(title))
	if line := r.loadRecovery.history["s"][0].line; !strings.Contains(line, `"title":"Fix login"`) {
		t.Fatalf("title update = %s", line)
	}

	_, client := connect(t, r.StdioPump)
	id := listRequest(t, r.StdioPump, `{}`)
	r.reply(id, `"result":{"sessions":[{"sessionId":"s","n":12345678901234567890,"title":`+string(title)+`},{"sessionId":"u"}],"nextCursor":"c"}`)
	got := readOne(t, client)
	for _, want := range []string{`"title":"Fix login"`, `12345678901234567890`, `"nextCursor":"c"`, `{"sessionId":"u"}`} {
		if !strings.Contains(got, want) {
			t.Fatalf("list reply = %s, want %s in it", got, want)
		}
	}
}
