package session

import (
	"bytes"
	"encoding/json"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/push"
)

// This file gets the turn-complete push its text: it asks each agent to end a
// turn with a tagged summary, then keeps the summaries, along with any
// instructions, out of the messages a client receives.

// maxSummaryBlock is the longest summary block held back from the client.
const maxSummaryBlock = 1 << 10

// requestSummary gives the agent the summary request with the frame that should
// carry it.
func (p *StdioPump) requestSummary(f *clientFrame, payload []byte) []byte {
	if !p.turnSummaries {
		return payload
	}
	return p.addInstructions(f, payload, push.SummaryRequest)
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
			user:  tagFilter{open: push.InstructionsOpen, close: push.InstructionsClose, limit: maxInstructionsBlock, anywhere: true},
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
// place, without instructions or a summary that ended a message. It runs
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
		p.settleInstructions(f)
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
	if c.agent.closed || c.agent.removed != "" {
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
