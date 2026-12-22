package session

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/push"
)

// This file gets the turn-complete push its text: it asks each agent to end a
// turn with a tagged summary, then keeps the request and the summaries out of
// everything a client receives.

const (
	// maxSummaryBlock is the longest summary block held back from the client.
	maxSummaryBlock = 1 << 10
	// maxRequestBlock leaves room for an agent that re-wraps the request.
	maxRequestBlock = 4 << 10
)

// summaryRequests remembers which client request carried the summary request to
// each ACP session of this agent process. The zero value is ready.
// shortcut: never pruned, bounded by the sessions one agent process opens.
type summaryRequests struct {
	mu   sync.Mutex
	sent map[string]string // acpSessionId -> agent-side request id
	// opening holds the unanswered session/new, load and resume requests that
	// carry it in their system prompt.
	opening map[string]bool // agent-side request id
}

func (r *summaryRequests) open(requestID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.opening == nil {
		r.opening = make(map[string]bool)
	}
	r.opening[requestID] = true
}

// answered settles an opening request: sessionID is the session it opened, or
// "" when it failed, which leaves the session's next prompt to ask.
func (r *summaryRequests) answered(requestID, sessionID string) {
	r.mu.Lock()
	carried := r.opening[requestID]
	delete(r.opening, requestID)
	r.mu.Unlock()
	if carried && sessionID != "" {
		r.claim(sessionID, requestID)
	}
}

// claim records that requestID asks sessionID, unless it was already asked.
func (r *summaryRequests) claim(sessionID, requestID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, sent := r.sent[sessionID]; sent {
		return false
	}
	if r.sent == nil {
		r.sent = make(map[string]string)
	}
	r.sent[sessionID] = requestID
	return true
}

// release forgets a request whose prompt failed, so the next prompt carries it.
func (r *summaryRequests) release(sessionID, promptID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sent[sessionID] == promptID {
		delete(r.sent, sessionID)
	}
}

// requestSummary adds the summary request to a frame that should carry it and
// returns the payload to write. The system prompt of the request that opens a
// session carries it when the agent takes one; otherwise the session's first
// prompt does.
func (p *StdioPump) requestSummary(f *clientFrame, payload []byte) []byte {
	if !p.turnSummaries || f.ID == nil {
		return payload
	}
	var params map[string]json.RawMessage
	switch f.Method {
	case "session/new", "session/load", "session/resume":
		if !p.acp.takesSystemPrompt() || json.Unmarshal(f.fields["params"], &params) != nil || !addToSystemPrompt(params) {
			return payload
		}
		p.summaryRequests.open(responseIDKey(f.ID))
	case "session/prompt":
		if f.Params.SessionID == "" || len(f.Params.Prompt) == 0 || isCommand(f.Params.Prompt) ||
			json.Unmarshal(f.fields["params"], &params) != nil ||
			// Before the write: the agent can reject the prompt before it returns.
			!p.summaryRequests.claim(f.Params.SessionID, responseIDKey(f.ID)) {
			return payload
		}
		// After the user's blocks: agents title a chat from the start of its
		// first prompt.
		params["prompt"], _ = json.Marshal(append(slices.Clip(f.Params.Prompt), summaryRequestBlock()))
	default:
		return payload
	}
	f.fields["params"], _ = json.Marshal(params) // decoded RawMessages remain valid JSON
	return marshalOr(f.fields, payload)
}

func summaryRequestBlock() json.RawMessage {
	block, _ := json.Marshal(textBlock{Type: "text", Text: push.SummaryRequest}) // strings always marshal
	return block
}

// addToSystemPrompt appends the summary request to the systemPrompt of a
// session request, keeping the client's own mode and content. It reports false,
// changing nothing, for one it cannot extend. The older _meta.systemPrompt is
// left alone: claude-agent-acp ignores it once the standard field is set.
func addToSystemPrompt(params map[string]json.RawMessage) bool {
	var meta, system map[string]json.RawMessage
	var content []json.RawMessage
	if raw := params["_meta"]; raw != nil && json.Unmarshal(raw, &meta) != nil || meta["systemPrompt"] != nil {
		return false
	}
	if raw := params["systemPrompt"]; raw != nil && json.Unmarshal(raw, &system) != nil {
		return false
	}
	if system == nil {
		system = map[string]json.RawMessage{"mode": json.RawMessage(`"append"`)}
	} else if json.Unmarshal(system["content"], &content) != nil {
		return false
	}
	// Decoded RawMessages remain valid JSON.
	system["content"], _ = json.Marshal(append(content, summaryRequestBlock()))
	params["systemPrompt"], _ = json.Marshal(system)
	return true
}

// isCommand reports whether a prompt is a slash command, which must reach the
// agent as typed.
func isCommand(prompt []json.RawMessage) bool {
	for _, raw := range prompt {
		var block textBlock
		if json.Unmarshal(raw, &block) == nil && block.Type == "text" {
			return strings.HasPrefix(strings.TrimSpace(block.Text), "/")
		}
	}
	return false
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// chatText is one ACP session's message text in flight. Only the drain loop
// touches it.
type chatText struct {
	agent, user tagFilter
	// live marks the held summary as written by the running turn, not replayed
	// by a history load.
	live bool
	// summary is the running turn's latest summary.
	summary string
}

func (p *StdioPump) chatText(sessionID string) *chatText {
	c := p.chatTexts[sessionID]
	if c == nil {
		c = &chatText{
			agent: tagFilter{open: push.SummaryOpen, close: push.SummaryClose, limit: maxSummaryBlock},
			user:  tagFilter{open: push.SummaryRequestOpen, close: push.SummaryRequestClose, limit: maxRequestBlock, anywhere: true},
		}
		if p.chatTexts == nil {
			p.chatTexts = make(map[string]*chatText)
		}
		p.chatTexts[sessionID] = c
	}
	return c
}

// finish ends both streams' current message and returns what they held back.
func (c *chatText) finish(turnEnd bool) []*frame {
	user, _ := c.user.finish(turnEnd)
	agent, summary := c.agent.finish(turnEnd)
	if summary != "" && c.live {
		c.summary = summary
	}
	return pieceFrames(append(user, agent...))
}

// filterSummary is the summary stage: it returns the frames to process in f's
// place, without the summary request or a summary that ended a message. It runs
// before frames are numbered, so live, buffered and replayed output agree.
// Compaction summaries pass unchanged: they are prose that may quote a tag.
func (p *StdioPump) filterSummary(f *frame) []*frame {
	if f.isReply {
		return p.filterSummaryReply(f)
	}
	if f.probe.Params == nil || f.probe.Params.SessionID == "" {
		return []*frame{f}
	}
	kind := ""
	if f.probe.Method == "session/update" && f.probe.Params.Update != nil {
		kind = f.probe.Params.Update.Discriminator
	} else if f.probe.ID == nil {
		return []*frame{f} // an extension notification says nothing about the message
	}
	sid := f.probe.Params.SessionID
	switch kind {
	case "session_info_update":
		if raw, ok := rewriteUpdate(f.raw, stripTitle); ok {
			f.replaceBody(raw)
		}
		return []*frame{f}
	case "tool_call_update", "usage_update", "available_commands_update", "current_mode_update", "config_option_update":
		// These can arrive in the middle of a message; ending it there would
		// send half a tag.
		return []*frame{f}
	case "agent_message_chunk", "user_message_chunk":
		return p.filterChunk(f, sid, kind == "user_message_chunk")
	}
	if c := p.chatTexts[sid]; c != nil {
		return append(c.finish(false), f)
	}
	return []*frame{f}
}

// filterSummaryReply handles the replies that end a turn or its history, and
// the chat listing.
func (p *StdioPump) filterSummaryReply(f *frame) []*frame {
	switch f.origin.method {
	case "session/new", "session/load", "session/resume":
		sid := f.origin.loadSession
		if f.origin.method == "session/new" && f.probe.Result != nil {
			sid = f.probe.Result.SessionID
		}
		if f.probe.Error != nil {
			sid = ""
		}
		p.summaryRequests.answered(responseIDKey(*f.probe.ID), sid)
	}
	switch f.origin.method {
	case "session/prompt":
		c := p.chatTexts[f.origin.promptSession]
		if c == nil {
			return []*frame{f}
		}
		delete(p.chatTexts, f.origin.promptSession)
		out := c.finish(true)
		f.summary = c.summary
		return append(out, f)
	case "session/load":
		// A rejected load replayed nothing; held text belongs to a running turn.
		if c := p.chatTexts[f.origin.loadSession]; c != nil && f.probe.Error == nil {
			return append(c.finish(true), f)
		}
	case "session/list":
		if raw, ok := stripListTitles(f.raw); ok {
			f.replaceBody(raw)
		}
	}
	return []*frame{f}
}

// filterChunk passes one message chunk through its stream's filter.
func (p *StdioPump) filterChunk(f *frame, sid string, user bool) []*frame {
	c := p.chatTexts[sid]
	idle := c == nil || (c.agent.text == "" && c.user.text == "")
	// JSON may write "<" as an escape, whose hex digit's case varies.
	if idle && !bytes.ContainsRune(f.raw, '<') && !bytes.Contains(f.raw, []byte(`\u003`)) {
		return []*frame{f}
	}
	var msg struct {
		Params struct {
			Update struct {
				MessageID json.RawMessage `json:"messageId"`
				Content   textBlock       `json:"content"`
			} `json:"update"`
		} `json:"params"`
	}
	c = p.chatText(sid)
	if json.Unmarshal(f.raw, &msg) != nil || msg.Params.Update.Content.Type != "text" {
		return append(c.finish(false), f)
	}
	text := msg.Params.Update.Content.Text
	if text == "" {
		return []*frame{f}
	}

	stream, other := &c.agent, &c.user
	if user {
		stream, other = other, stream
	} else {
		// A reply that is only a summary still counts as the turn's output.
		p.acp.observeTurn(f.probe, f.origin, f.isReply)
	}
	var out []*frame
	id := string(msg.Params.Update.MessageID)
	if other.text != "" || (stream.text != "" && stream.messageID != id) {
		out = c.finish(user) // a user message means the turn before it ended
	}
	stream.messageID = id
	out = append(out, pieceFrames(stream.push(f, text))...)
	if c.agent.closed {
		c.live = p.reqIDs.promptRunning(sid) && !p.reqIDs.loading(sid)
	}
	return out
}

// releaseHeldText processes the text still held back when agent stdout ends.
func (p *StdioPump) releaseHeldText() {
	for _, c := range p.chatTexts {
		for _, f := range c.finish(true) {
			p.runStages(f)
		}
	}
}

// stripTitle removes the summary request from an object's title. A title that
// was nothing else becomes null.
func stripTitle(object map[string]json.RawMessage) bool {
	var title string
	if json.Unmarshal(object["title"], &title) != nil {
		return false
	}
	clean := push.TitleWithoutRequest(title)
	if clean == title {
		return false
	}
	object["title"] = json.RawMessage("null")
	if clean != "" {
		object["title"], _ = json.Marshal(clean) // a string always marshals
	}
	return true
}

// stripListTitles cleans the titles of a session/list reply; ok is false when
// none needed it.
func stripListTitles(raw []byte) (_ []byte, ok bool) {
	var msg, result map[string]json.RawMessage
	var sessions []map[string]json.RawMessage
	if json.Unmarshal(raw, &msg) != nil || json.Unmarshal(msg["result"], &result) != nil || json.Unmarshal(result["sessions"], &sessions) != nil {
		return nil, false
	}
	changed := false
	for _, session := range sessions {
		changed = stripTitle(session) || changed
	}
	if !changed {
		return nil, false
	}
	// Decoded RawMessages remain valid JSON.
	result["sessions"], _ = json.Marshal(sessions)
	msg["result"], _ = json.Marshal(result)
	out, err := json.Marshal(msg)
	return out, err == nil
}
