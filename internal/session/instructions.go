package session

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/push"
)

// This file gets instructions to an agent without the user seeing them: it adds
// a tagged block to the system prompt or the first prompt of each ACP session,
// and keeps such blocks, its own and a client's, out of what clients receive.

// maxInstructionsBlock is the longest instructions block held back from the
// client. A client's own block runs to several KiB, and an agent may re-wrap it.
const maxInstructionsBlock = 16 << 10

// instructedChats remembers which client request carried the instructions to
// each ACP session of this agent process. The zero value is ready.
// shortcut: never pruned, bounded by the sessions one agent process opens.
type instructedChats struct {
	mu   sync.Mutex
	sent map[string]string // acpSessionId -> agent-side request id
	// opening holds the unanswered session/new, load and resume requests that
	// carry them in their system prompt.
	opening map[string]bool // agent-side request id
}

func (c *instructedChats) open(requestID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.opening == nil {
		c.opening = make(map[string]bool)
	}
	c.opening[requestID] = true
}

// answered settles an opening request: sessionID is the session it opened, or
// "" when it failed, which leaves the session's next prompt to carry them.
func (c *instructedChats) answered(requestID, sessionID string) {
	c.mu.Lock()
	carried := c.opening[requestID]
	delete(c.opening, requestID)
	c.mu.Unlock()
	if carried && sessionID != "" {
		c.claim(sessionID, requestID)
	}
}

// claim records that requestID instructs sessionID, unless one already did.
func (c *instructedChats) claim(sessionID, requestID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, sent := c.sent[sessionID]; sent {
		return false
	}
	if c.sent == nil {
		c.sent = make(map[string]string)
	}
	c.sent[sessionID] = requestID
	return true
}

// release forgets a request whose prompt failed, so the next prompt carries the
// instructions.
func (c *instructedChats) release(sessionID, promptID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sent[sessionID] == promptID {
		delete(c.sent, sessionID)
	}
}

// addInstructions adds text to a frame that should carry it and returns the
// payload to write. The system prompt of the request that opens a session
// carries it when the agent takes one; otherwise the session's first prompt
// does.
func (p *StdioPump) addInstructions(f *clientFrame, payload []byte, text string) []byte {
	if f.ID == nil {
		return payload
	}
	var params map[string]json.RawMessage
	switch f.Method {
	case "session/new", "session/load", "session/resume":
		if !p.acp.takesSystemPrompt() || json.Unmarshal(f.fields["params"], &params) != nil || !addToSystemPrompt(params, instructionsBlock(text)) {
			return payload
		}
		p.instructed.open(responseIDKey(f.ID))
	case "session/prompt":
		if f.Params.SessionID == "" || len(f.Params.Prompt) == 0 || isCommand(f.Params.Prompt) ||
			json.Unmarshal(f.fields["params"], &params) != nil ||
			// Before the write: the agent can reject the prompt before it returns.
			!p.instructed.claim(f.Params.SessionID, responseIDKey(f.ID)) {
			return payload
		}
		// After the user's blocks: agents title a chat from the start of its
		// first prompt.
		params["prompt"], _ = json.Marshal(append(slices.Clip(f.Params.Prompt), instructionsBlock(text)))
	default:
		return payload
	}
	f.fields["params"], _ = json.Marshal(params) // decoded RawMessages remain valid JSON
	return marshalOr(f.fields, payload)
}

func instructionsBlock(text string) json.RawMessage {
	block, _ := json.Marshal(textBlock{Type: "text", Text: push.Instructions(text)}) // strings always marshal
	return block
}

// addToSystemPrompt appends block to the systemPrompt of a session request,
// keeping the client's own mode and content. It reports false, changing nothing,
// for one it cannot extend. The older _meta.systemPrompt is left alone:
// claude-agent-acp ignores it once the standard field is set.
func addToSystemPrompt(params map[string]json.RawMessage, block json.RawMessage) bool {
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
	system["content"], _ = json.Marshal(append(content, block))
	params["systemPrompt"], _ = json.Marshal(system)
	return true
}

// settleInstructions records whether the reply to a session request opened a
// session that got the instructions.
func (p *StdioPump) settleInstructions(f *frame) {
	sid := f.origin.loadSession
	if f.origin.method == "session/new" && f.probe.Result != nil {
		sid = f.probe.Result.SessionID
	}
	if f.probe.Error != nil {
		sid = ""
	}
	p.instructed.answered(responseIDKey(*f.probe.ID), sid)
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

// isInstructionsBlock reports whether a content block is nothing but
// instructions.
func isInstructionsBlock(raw json.RawMessage) bool {
	var block textBlock
	if !bytes.Contains(raw, []byte("ferngeist-instructions")) || json.Unmarshal(raw, &block) != nil || block.Type != "text" {
		return false
	}
	text := strings.TrimSpace(block.Text)
	return strings.HasPrefix(text, push.InstructionsOpen) && strings.HasSuffix(text, push.InstructionsClose)
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// stripTitle removes instructions from an object's title. A title that was
// nothing else becomes null.
func stripTitle(object map[string]json.RawMessage) bool {
	var title string
	if json.Unmarshal(object["title"], &title) != nil {
		return false
	}
	clean := push.TitleWithoutInstructions(title)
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
