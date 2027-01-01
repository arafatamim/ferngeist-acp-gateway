package session

import (
	"encoding/json"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/turns"
)

// turnEndedMethod tells a client that a prompt sent by an earlier connection has
// finished. That turn's real reply carries the old connection's request id, which
// the reattached client never issued, so the reply alone would leave its
// transcript streaming forever. Underscore-prefixed per ACP's extension rule.
const turnEndedMethod = "_ferngeist/turn_ended"

// elicitationMethod is ACP's (unstable) agent->client request for user input.
const elicitationMethod = "elicitation/create"

// requestIDs gives every client request a gateway-unique id on its way to the
// agent and restores the client's own id on the reply.
//
// Each client connection numbers its requests from 1. Without translation a
// request still in flight from a dropped connection shares an id with the new
// connection's requests: the agent sees two live requests with one id, and the
// old reply lands on whichever new request reused it. The zero value is ready.
type requestIDs struct {
	mu      sync.Mutex
	next    int64
	pending map[string]pendingRequest // agent-side id -> origin
	byOwner map[string]string         // owner key -> agent-side id, for $/cancel_request

	// The agent's own requests (permission, fs/*, terminal/*) the client has not
	// answered yet, oldest first. See trackAgentRequest.
	agentReqs []agentRequest

	// turnsChanged reports that the running turns or their attention may have
	// moved. The feed samples on it. Every method that writes pending or
	// agentReqs calls changed once it unlocks, whether or not the write is
	// visible: the feed coalesces pokes, so a spare one costs a channel send,
	// while a missed one leaves a stream stale until the backstop.
	turnsChanged func()
}

// changed reports that the turn state visible through liveTurns may have moved.
func (r *requestIDs) changed() {
	if r.turnsChanged != nil {
		r.turnsChanged()
	}
}

// maxPendingAgentRequests bounds agentReqs. An agent has a handful of requests
// open at once; past the cap the oldest is forgotten (and so not re-sent).
// ponytail: a plain cap, not a per-session budget.
const maxPendingAgentRequests = 64

// agentRequest is an agent->client request awaiting the client's response.
type agentRequest struct {
	key       string // responseIDKey of the agent's id
	frame     string
	sessionID string
	// The connection generation the frame was last written to; 0 if never.
	deliveredGen int64
	// attention is the human input the request waits on (turns.Attention*),
	// "" for the rest; attentionSession is the chat it belongs to, resolved
	// through the pending prompt for a request-scoped elicitation.
	attention        string
	attentionSession string
}

type pendingRequest struct {
	gen      int64
	clientID json.RawMessage
	owner    string
	method   string
	// The ACP session a session/prompt drives; empty for every other method.
	promptSession string
	// The prompt's deduplication id, released if the agent rejects it.
	promptClientID string
	// When a session/prompt reached the gateway; zero for every other method.
	startedAt time.Time
	// The ACP session a session/load restores; empty for every other method.
	loadSession string
	// requestParams is the request's effective params JSON, retained only when
	// its reply has a BeforeDelivery transformer. paramsRelease returns the
	// engine budget it holds; paramsDropped marks params that could not be
	// retained, so presentation is skipped instead of inventing empty params.
	requestParams []byte
	paramsRelease func()
	paramsDropped bool
	// The client sent a $/cancel_request for it.
	cancelled bool
}

func ownerKey(gen int64, clientID json.RawMessage) string {
	return strconv.FormatInt(gen, 10) + ":" + string(clientID)
}

// outbound rewrites a client->agent frame for connection gen and returns the
// frame to forward: a request gets a fresh id (also set on f, for the stages
// after this one), and a $/cancel_request is pointed at the id its target was
// given; one that matches no pending request of gen returns nil, to be dropped.
// Replies to the agent's own requests carry the agent's ids and pass
// unchanged, as does anything that does not parse.
func (r *requestIDs) outbound(gen int64, f *clientFrame) []byte {
	if f.fields == nil {
		return f.raw
	}
	if f.Method == "" {
		if f.ID != nil {
			r.answerAgentRequest(f.ID)
		}
		return f.raw
	}
	if f.ID == nil {
		if f.Method == "$/cancel_request" {
			if !r.retargetCancel(gen, f) {
				// Its target was answered or sent on an earlier connection. Forwarded
				// raw, the client's id could name another live agent-side request.
				return nil
			}
			f.raw = marshalOr(f.fields, f.raw)
		}
		return f.raw
	}

	clientID := f.ID
	origin := pendingRequest{gen: gen, clientID: clientID, owner: ownerKey(gen, clientID), method: f.Method}
	switch f.Method {
	case "session/prompt":
		origin.promptSession = f.Params.SessionID
		origin.promptClientID = f.Params.Meta.ClientID
		origin.startedAt = time.Now()
	case "session/load", "session/resume":
		origin.loadSession = f.Params.SessionID
	}

	r.mu.Lock()
	r.next++
	agentID := strconv.FormatInt(r.next, 10)
	if r.pending == nil {
		r.pending = make(map[string]pendingRequest)
		r.byOwner = make(map[string]string)
	}
	r.pending[agentID] = origin
	r.byOwner[origin.owner] = agentID
	r.mu.Unlock()
	r.changed()

	f.ID = json.RawMessage(agentID)
	f.fields["id"] = f.ID
	f.raw = marshalOr(f.fields, f.raw)
	return f.raw
}

// retargetCancel points a $/cancel_request at the agent-side id of the request
// it cancels. Only a cancel that matches parses its params again, to rewrite
// them.
func (r *requestIDs) retargetCancel(gen int64, f *clientFrame) bool {
	if f.Params.RequestID == nil {
		return false
	}
	r.mu.Lock()
	agentID, ok := r.byOwner[ownerKey(gen, f.Params.RequestID)]
	if origin, pending := r.pending[agentID]; ok && pending {
		origin.cancelled = true
		r.pending[agentID] = origin
	}
	r.mu.Unlock()
	if !ok {
		return false
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(f.fields["params"], &params) != nil {
		return false
	}
	params["requestId"] = json.RawMessage(agentID)
	raw, err := json.Marshal(params)
	if err != nil {
		return false
	}
	f.fields["params"] = raw
	return true
}

// peek returns the translated request a reply answers without consuming it, so
// classifiers that run before reply can tell what the reply is for. ok is false
// for anything that is not a reply to a translated request.
func (r *requestIDs) peek(probe frameProbe) (origin pendingRequest, ok bool) {
	if probe.Method != "" || probe.ID == nil {
		return pendingRequest{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	origin, ok = r.pending[responseIDKey(*probe.ID)]
	return origin, ok
}

// cancelled reports whether the client cancelled the pending request agentID.
func (r *requestIDs) cancelled(agentID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending[agentID].cancelled
}

// trackAgentRequest remembers a request the agent sent so it can be re-sent if
// the client was away or left without answering. deliveredGen is the connection
// generation it was just written to, or 0 when no client was attached. Frames
// that are not requests are ignored.
func (r *requestIDs) trackAgentRequest(probe frameProbe, line string, deliveredGen int64) {
	if probe.Method == "" || probe.ID == nil {
		return
	}
	req := agentRequest{key: responseIDKey(*probe.ID), frame: line, deliveredGen: deliveredGen}
	if probe.Params != nil {
		req.sessionID = probe.Params.SessionID
	}
	r.mu.Lock()
	r.setAttentionLocked(&req, probe)
	r.dropAgentRequestLocked(req.key)
	if len(r.agentReqs) >= maxPendingAgentRequests {
		r.agentReqs = r.agentReqs[1:]
	}
	r.agentReqs = append(r.agentReqs, req)
	r.mu.Unlock()
	r.changed()
}

// setAttentionLocked marks a request that waits on a human. An elicitation
// counts only when it names its chat or is tied to a pending prompt; one tied
// to anything else (authenticate) belongs to no turn.
func (r *requestIDs) setAttentionLocked(req *agentRequest, probe frameProbe) {
	switch probe.Method {
	case "session/request_permission":
		req.attention, req.attentionSession = turns.AttentionPermission, req.sessionID
	case elicitationMethod:
		req.attentionSession = req.sessionID
		if req.attentionSession == "" && probe.Params != nil && probe.Params.RequestID != nil {
			req.attentionSession = r.pending[responseIDKey(probe.Params.RequestID)].promptSession
		}
		if req.attentionSession != "" {
			req.attention = turns.AttentionElicitation
		}
	}
}

// answerAgentRequest forgets the agent request a client response (result or
// error) answers.
func (r *requestIDs) answerAgentRequest(id json.RawMessage) {
	r.mu.Lock()
	ok := r.dropAgentRequestLocked(responseIDKey(id))
	r.mu.Unlock()
	if ok {
		r.changed()
	}
}

// dropAgentRequestLocked forgets the agent request with key and reports whether
// there was one.
func (r *requestIDs) dropAgentRequestLocked(key string) bool {
	for i, req := range r.agentReqs {
		if req.key == key {
			r.agentReqs = append(r.agentReqs[:i], r.agentReqs[i+1:]...)
			return true
		}
	}
	return false
}

func (r *requestIDs) dropSessionAgentRequestsLocked(sessionID string) {
	kept := r.agentReqs[:0]
	for _, req := range r.agentReqs {
		if req.sessionID != sessionID && req.attentionSession != sessionID {
			kept = append(kept, req)
		}
	}
	r.agentReqs = kept
}

// promptRunning reports whether a session/prompt for sessionID awaits its reply.
func (r *requestIDs) promptRunning(sessionID string) bool {
	_, ok := r.promptStartedAt(sessionID)
	return ok
}

// promptStartedAt reports when the latest session/prompt for sessionID still
// awaiting its reply reached the gateway.
func (r *requestIDs) promptStartedAt(sessionID string) (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var startedAt time.Time
	ok := false
	for _, req := range r.pending {
		if req.promptSession == sessionID {
			startedAt, ok = maxTime(startedAt, req.startedAt), true
		}
	}
	return startedAt, ok
}

// loading reports whether a session/load for sessionID awaits its reply, so the
// agent may be replaying history.
func (r *requestIDs) loading(sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, req := range r.pending {
		if req.method == "session/load" && req.loadSession == sessionID {
			return true
		}
	}
	return false
}

// liveTurn is one ACP session whose prompt awaits its reply.
type liveTurn struct {
	sessionID string
	startedAt time.Time
	attention []string // sorted, distinct; never nil
}

// liveTurns returns every ACP session with a pending prompt, the latest prompt
// per session, with the human input its agent requests wait on.
func (r *requestIDs) liveTurns() []liveTurn {
	r.mu.Lock()
	defer r.mu.Unlock()
	bySession := make(map[string]*liveTurn)
	var order []string
	for _, req := range r.pending {
		if req.promptSession == "" {
			continue
		}
		t, ok := bySession[req.promptSession]
		if !ok {
			t = &liveTurn{sessionID: req.promptSession, attention: []string{}}
			bySession[req.promptSession] = t
			order = append(order, req.promptSession)
		}
		t.startedAt = maxTime(t.startedAt, req.startedAt)
	}
	for _, req := range r.agentReqs {
		if t, ok := bySession[req.attentionSession]; ok && req.attention != "" {
			t.attention = append(t.attention, req.attention)
		}
	}
	out := make([]liveTurn, 0, len(order))
	for _, id := range order {
		t := bySession[id]
		slices.Sort(t.attention)
		t.attention = slices.Compact(t.attention)
		out = append(out, *t)
	}
	return out
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// takePrompts forgets every pending prompt and returns them, so a session
// being torn down records each one's outcome exactly once: a reply arriving
// after this no longer correlates.
func (r *requestIDs) takePrompts() []pendingRequest {
	r.mu.Lock()
	var prompts []pendingRequest
	for id, req := range r.pending {
		if req.promptSession != "" {
			prompts = append(prompts, req)
			delete(r.pending, id)
			delete(r.byOwner, req.owner)
			if req.paramsRelease != nil {
				defer req.paramsRelease()
			}
		}
	}
	r.mu.Unlock()
	if len(prompts) > 0 {
		r.changed()
	}
	return prompts
}

// discard forgets a translated request that never reached the agent, so a
// failed stdin write leaves no prompt looking like it runs.
func (r *requestIDs) discard(agentID json.RawMessage) {
	key := responseIDKey(agentID)
	r.mu.Lock()
	origin, ok := r.pending[key]
	if ok {
		delete(r.pending, key)
		delete(r.byOwner, origin.owner)
	}
	r.mu.Unlock()
	if origin.paramsRelease != nil {
		origin.paramsRelease()
	}
	if ok {
		r.changed()
	}
}

// setParams attaches retained params to the pending request with agentID,
// releasing them immediately when it no longer exists.
func (r *requestIDs) setParams(agentID json.RawMessage, body []byte, release func()) {
	key := responseIDKey(agentID)
	r.mu.Lock()
	origin, ok := r.pending[key]
	if ok {
		origin.requestParams, origin.paramsRelease = body, release
		r.pending[key] = origin
	}
	r.mu.Unlock()
	if !ok && release != nil {
		release()
	}
}

// markParamsDropped marks a pending request whose params could not be retained.
func (r *requestIDs) markParamsDropped(agentID json.RawMessage) {
	key := responseIDKey(agentID)
	r.mu.Lock()
	if origin, ok := r.pending[key]; ok {
		origin.paramsDropped = true
		r.pending[key] = origin
	}
	r.mu.Unlock()
}

// detachParams hands the retained params of one pending request to its reply,
// leaving the correlation entry intact for reply.
func (r *requestIDs) detachParams(agentID json.RawMessage) retainedParams {
	key := responseIDKey(agentID)
	r.mu.Lock()
	defer r.mu.Unlock()
	origin, ok := r.pending[key]
	if !ok {
		return retainedParams{}
	}
	params := retainedParams{body: origin.requestParams, release: origin.paramsRelease, dropped: origin.paramsDropped}
	origin.requestParams, origin.paramsRelease = nil, nil
	r.pending[key] = origin
	return params
}

// releasePendingParams returns every pending request's retained params to the
// budget without forgetting the request: teardown still needs the prompt
// entries to record their outcomes.
func (r *requestIDs) releasePendingParams() {
	r.mu.Lock()
	var releases []func()
	for id, req := range r.pending {
		if req.paramsRelease != nil {
			releases = append(releases, req.paramsRelease)
		}
		req.requestParams, req.paramsRelease = nil, nil
		r.pending[id] = req
	}
	r.mu.Unlock()
	for _, release := range releases {
		release()
	}
}

func (r *requestIDs) hasAgentRequests() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.agentReqs) > 0
}

// scopeElicitation points a request-scoped elicitation/create (the frame in
// frames that probe describes) at the id the client gave the request it is tied
// to. The agent only knows the translated id, which the client never issued.
// Elicitations tied to an earlier connection's request pass unchanged.
func (r *requestIDs) scopeElicitation(gen int64, probe frameProbe, frames []string) []string {
	if probe.Method != elicitationMethod || probe.Params == nil || probe.Params.RequestID == nil || len(frames) != 1 {
		return frames
	}
	r.mu.Lock()
	origin, ok := r.pending[responseIDKey(probe.Params.RequestID)]
	r.mu.Unlock()
	if !ok || origin.gen != gen {
		return frames
	}
	var msg, params map[string]json.RawMessage
	if json.Unmarshal([]byte(frames[0]), &msg) != nil || json.Unmarshal(msg["params"], &params) != nil {
		return frames
	}
	params["requestId"] = origin.clientID
	raw, err := json.Marshal(params)
	if err != nil {
		return frames
	}
	msg["params"] = raw
	return []string{string(marshalOr(msg, []byte(frames[0])))}
}

// redeliver appends, after a session/load reply, every unanswered agent request
// for sessionID that connection gen has not been sent yet, and marks them sent.
// Requests are not part of load history: a client that was away (or dropped
// before answering) would otherwise leave the agent waiting forever.
func (r *requestIDs) redeliver(gen int64, sessionID string, frames []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.agentReqs {
		if req := &r.agentReqs[i]; req.sessionID == sessionID && req.deliveredGen != gen {
			req.deliveredGen = gen
			frames = append(frames, req.frame)
		}
	}
	return frames
}

// reply routes the agent's reply to a translated request. frames is what the
// pump would send for it, the reply last. A reply for the connection that asked
// gets its client id back; one for an earlier connection is withheld, and a
// finished prompt becomes a turnEndedMethod notification instead. Frames that
// are not replies to a translated request pass unchanged.
func (r *requestIDs) reply(currentGen int64, probe frameProbe, frames []string) []string {
	if probe.Method != "" || probe.ID == nil || len(frames) == 0 {
		return frames
	}
	agentID := responseIDKey(*probe.ID)
	r.mu.Lock()
	origin, ok := r.pending[agentID]
	if ok {
		delete(r.pending, agentID)
		delete(r.byOwner, origin.owner)
		if origin.paramsRelease != nil {
			origin.paramsRelease()
		}
		if origin.promptSession != "" {
			// The turn is over, so requests it raised can no longer be answered
			// usefully; re-sending them on a later load would show stale prompts.
			r.dropSessionAgentRequestsLocked(origin.promptSession)
		}
	}
	r.mu.Unlock()
	if !ok {
		return frames
	}
	r.changed()

	if origin.gen != currentGen {
		if origin.promptSession == "" {
			return nil
		}
		return []string{turnEndedFrame(origin.promptSession, probe)}
	}
	last := len(frames) - 1
	if out, rewritten := rewriteResponseID([]byte(frames[last]), origin.clientID); rewritten {
		frames[last] = string(out)
	}
	if origin.promptSession != "" {
		frames[last] = withTurnDuration(frames[last], time.Since(origin.startedAt))
	}
	return frames
}

// adopt hands a pending request to gen, which asked for the same thing under
// clientID, so its reply goes there. It returns the request as it was; ok is
// false when it was answered already or is being cancelled.
func (r *requestIDs) adopt(agentID string, gen int64, clientID json.RawMessage) (was pendingRequest, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	was, ok = r.pending[agentID]
	if !ok || was.cancelled {
		return was, false
	}
	now := was
	now.gen, now.clientID, now.owner = gen, clientID, ownerKey(gen, clientID)
	delete(r.byOwner, was.owner)
	r.pending[agentID], r.byOwner[now.owner] = now, agentID
	return was, true
}

// withTurnDuration adds _meta.ferngeist.durationMs to a prompt's result: how long
// the turn ran, timed here on a monotonic clock. A phone that dozed hears the
// reply late, so its own clock would time the nap too. The agent's own _meta
// keys are kept. Anything that is not an object result passes unchanged.
func withTurnDuration(frame string, d time.Duration) string {
	var msg, result, meta map[string]json.RawMessage
	if json.Unmarshal([]byte(frame), &msg) != nil || json.Unmarshal(msg["result"], &result) != nil || result == nil {
		return frame
	}
	if raw, ok := result["_meta"]; ok && json.Unmarshal(raw, &meta) != nil {
		return frame
	}
	if meta == nil {
		meta = make(map[string]json.RawMessage)
	}
	ferngeist, err := json.Marshal(map[string]int64{"durationMs": d.Milliseconds()})
	if err != nil {
		return frame
	}
	meta["ferngeist"] = ferngeist
	if result["_meta"], err = json.Marshal(meta); err != nil {
		return frame
	}
	if msg["result"], err = json.Marshal(result); err != nil {
		return frame
	}
	return string(marshalOr(msg, []byte(frame)))
}

func turnEndedFrame(sessionID string, probe frameProbe) string {
	stopReason := "end_turn"
	if probe.Result != nil && probe.Result.StopReason != "" {
		stopReason = string(probe.Result.StopReason)
	}
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  turnEndedMethod,
		"params":  map[string]string{"sessionId": sessionID, "stopReason": stopReason},
	})
	return string(out)
}

func marshalOr(msg map[string]json.RawMessage, fallback []byte) []byte {
	out, err := json.Marshal(msg)
	if err != nil {
		return fallback
	}
	return out
}
