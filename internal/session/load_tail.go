package session

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/coder/websocket"
)

// This file holds tail loading: a client opts in with
// params._meta["ferngeist/tail"] on session/load, and the replay streams as it
// always does. When the agent answers the load, the updates still waiting for
// the link are weighed against the newest turns. If they are larger they are
// dropped, and the client starts over from those turns and pages older ones with
// _ferngeist/history; otherwise nothing changes. So a slow link stops holding up
// a long transcript, and a tail load never sends more of it than a full one. Once
// a backlog is bound to be dropped, replay_hold.go stops sending it.

const (
	tailMetaKey     = "ferngeist/tail"
	historyMetaKey  = "ferngeist/history"
	historyMethod   = "_ferngeist/history"
	loadResetMethod = "_ferngeist/load_reset"

	// supersededLoadCode answers a load whose connection repeated it: ACP's code
	// for a cancelled request.
	supersededLoadCode = -32800

	defaultTailTurns    = 20
	maxTailBytes        = 1 << 20  // per tail or page
	maxTailHistoryBytes = 64 << 20 // shared by an agent process's chats, see overCapLocked
)

type tailRequest struct {
	Turns int `json:"turns"`
}

// tailLoad is one session/load in flight. mark and pos are the last seq and
// buffer position assigned before the load was sent: everything after them is
// the agent's replay.
type tailLoad struct {
	sid     string
	gen     int64
	params  string // what the agent was asked for, see loadParams
	turns   int
	mark    int64
	pos     int64
	restart bool // the connection joined mid-replay, so it needs the tail regardless
	// overlapped reports that another load's replay ended while this one was
	// pending. What came before is taken to be that one's, but may not all be.
	overlapped bool
	weighAt    int  // size of the client's backlog at which to weigh it next
	neverHold  bool // see holdReplay
}

// historyCursor tells the client where its oldest update sits and whether an
// older one exists.
type historyCursor struct {
	Before  int64 `json:"before"`
	HasMore bool  `json:"hasMore"`
}

type historyPage struct {
	Updates []json.RawMessage `json:"updates"`
	historyCursor
	Gap bool `json:"gap"`
}

// beginTail remembers an opted-in session/load. f.ID must already be the
// agent-side id.
func (r *LoadRecovery) beginTail(gen int64, f *clientFrame) {
	sid, tail := f.Params.SessionID, f.Params.Meta.Tail
	if f.Method != "session/load" || tail == nil || sid == "" || f.ID == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tails == nil {
		r.tails = make(map[string]*tailLoad)
		r.tailSessions = make(map[string]bool)
	}
	r.tailSessions[sid] = true
	r.tails[responseIDKey(f.ID)] = &tailLoad{
		sid: sid, gen: gen, params: loadParams(f), turns: turnsOrDefault(tail.Turns), mark: r.seq[sid], pos: r.pos,
	}
}

// loadParams is a load's params without the tail request, for comparing what
// two loads ask of the agent.
func loadParams(f *clientFrame) string {
	var params, meta map[string]json.RawMessage
	_ = json.Unmarshal(f.fields["params"], &params) // f.Params was decoded from the same object
	_ = json.Unmarshal(params["_meta"], &meta)
	delete(meta, tailMetaKey)
	params["_meta"], _ = json.Marshal(meta)
	return string(marshalOr(params, f.fields["params"]))
}

// loadEndedLocked moves the start of sid's other pending tail loads past the
// replay that just ended. Agents run loads for a session one after another, so
// what was buffered until now belongs to the finished one. Caller holds mu.
func (r *LoadRecovery) loadEndedLocked(sid, key string) {
	hist := r.history[sid]
	if len(hist) == 0 {
		return
	}
	for other, t := range r.tails {
		if other != key && t.sid == sid && t.pos < hist[len(hist)-1].pos {
			t.mark, t.pos, t.overlapped = r.seq[sid], r.pos, true
		}
	}
}

// adoptTail points a tail load in flight at a repeat of it, so a phone that drops
// mid-replay, or asks twice, gets the replay already running. Asking the agent
// again would buffer the history twice. A load from a superseded connection is
// dropped: nobody waits for it.
func (p *StdioPump) adoptTail(gen int64, f *clientFrame) bool {
	if f.Method != "session/load" || f.Params.Meta.Tail == nil || f.ID == nil || p.loadRecovery == nil {
		return false
	}
	p.clientMu.Lock()
	if gen != p.connGen {
		p.clientMu.Unlock()
		return true
	}
	replaced, ok := p.loadRecovery.takeOver(&p.reqIDs, gen, f)
	var evict *websocket.Conn
	if replaced != nil && p.writerQ != nil {
		evict = p.queueLocked([]string{supersededLoadFrame(replaced)})
	}
	p.clientMu.Unlock()
	if evict != nil {
		_ = evict.CloseNow() // Already detached; a close error needs no further action.
	}
	if ok {
		p.acp.observeInbound(f)
	}
	return ok
}

// takeOver gives the pending tail load that asks the agent for the same as f to
// f's connection. replaced is the client's own id for it when that connection
// sent it too. Caller holds clientMu.
func (r *LoadRecovery) takeOver(ids *requestIDs, gen int64, f *clientFrame) (replaced json.RawMessage, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for agentID, t := range r.tails {
		if t.sid != f.Params.SessionID || t.params != loadParams(f) {
			continue
		}
		origin, ok := ids.adopt(agentID, gen, f.ID)
		if !ok {
			continue
		}
		if t.gen == gen {
			replaced = origin.clientID
		}
		t.restart, t.gen, t.turns, t.weighAt = true, gen, turnsOrDefault(f.Params.Meta.Tail.Turns), 0
		return replaced, true
	}
	return nil, false
}

func supersededLoadFrame(id json.RawMessage) string {
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": supersededLoadCode, "message": "superseded by a repeat of this session/load"},
	})
	return string(out)
}

func turnsOrDefault(turns int) int {
	if turns <= 0 {
		return defaultTailTurns
	}
	return turns
}

// finishTail cuts a load short when its reply arrives and q still holds more of
// the replay than the newest turns weigh. out is what the client would receive:
// the reply last, or nothing if its connection is gone. Caller holds clientMu.
func (r *LoadRecovery) finishTail(f *frame, out []string, q *clientQueue) []string {
	if !f.isReply {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := responseIDKey(*f.probe.ID)
	t, ok := r.tails[key]
	if !ok {
		return out
	}
	delete(r.tails, key)
	if q != nil {
		defer q.release() // whatever is not dropped below is sent after all
	}
	// An adoption can land after the pipeline read the origin: answer its connection.
	f.origin.gen = t.gen
	if !f.resumed && f.probe.Error != nil {
		return out
	}
	accepted := f.resumed || r.acceptReplayLocked(t)
	if len(out) == 0 || q == nil {
		return out
	}

	startOver := t.startOver()
	hist := r.history[t.sid]
	if !accepted {
		first := t.replayStart(hist)
		if first < 0 || !startOver {
			return out
		}
		hist = hist[first:]
	}
	start := windowStart(hist, t.turns)
	cursor := historyCursor{HasMore: true} // pages into a gap: what came before is uncertain
	if accepted {
		cursor = r.cursorLocked(t.sid, start)
	}
	frames := append(latestState(r.evictedState[t.sid], hist, start), frameLines(hist[start:])...)
	reply := withHistoryCursor(out[len(out)-1], cursor)
	if f.resumed { // nothing streamed: the whole replay is the gateway's to choose
		// A prompt buffered since OnFrame took its cursor is in these frames too.
		reply = withReplyCatchUp(reply, catchUpResult{Epoch: r.epoch, HeadSeq: r.seq[t.sid]}, false)
		frames = append([]string{resumedFrame(t.sid, len(frames), r.trimmed[t.sid])}, frames...)
		return append(frames, reply)
	}
	if !q.dropUpdatesIfLarger(t.sid, t.pos, totalLen(frames)) && !startOver {
		return out
	}
	return append(append([]string{loadResetFrame(t.sid, frames)}, frames...), reply)
}

// replayStart is the index of the first update buffered since the load, or -1.
func (t *tailLoad) replayStart(hist []historyFrame) int {
	return slices.IndexFunc(hist, func(h historyFrame) bool { return h.pos > t.pos })
}

// acceptReplayLocked makes the replay an answered load brought sid's history, in
// place of what was buffered before it, and reports whether there was one. An
// update that merely arrived during the load is not: an agent that answers
// before replaying, or does not replay at all, must not cost the client the
// history it has. Caller holds mu.
func (r *LoadRecovery) acceptReplayLocked(t *tailLoad) bool {
	hist := r.history[t.sid]
	start := t.replayStart(hist)
	if start < 0 {
		return false
	}
	// A prompt the gateway buffered itself has a promptID; the agent replayed the rest.
	replayed := slices.ContainsFunc(hist[start:], func(h historyFrame) bool { return h.user && h.promptID == "" })
	if start > 0 && !replayed {
		return false
	}
	r.replaceHistoryLocked(t, start)
	return true
}

// dropUpdatesIfLarger removes sid's queued updates buffered after pos when they
// outweigh limit bytes, and reports whether it did.
func (q *clientQueue) dropUpdatesIfLarger(sid string, pos int64, limit int) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.releaseLocked()
	var kept []queuedFrame
	size := 0
	for _, f := range q.frames {
		if f.sid != sid || f.pos <= pos {
			kept = append(kept, f)
			size += len(f.line)
		}
	}
	if q.bytes-size <= limit {
		return false
	}
	q.frames, q.bytes = kept, size
	return true
}

func totalLen(frames []string) int {
	n := 0
	for _, f := range frames {
		n += len(f)
	}
	return n
}

// replaceHistoryLocked drops everything buffered before the accepted load: its
// replay repeats it. Cursors into the dropped part then report a gap.
func (r *LoadRecovery) replaceHistoryLocked(t *tailLoad, replay int) {
	hist := slices.Clone(r.history[t.sid][replay:])
	size, users := 0, 0
	for _, h := range hist {
		size += len(h.line)
		if h.user {
			users++
		}
	}
	r.history[t.sid], r.histSize[t.sid], r.userFrames[t.sid] = hist, size, users
	maps.DeleteFunc(r.evictedState[t.sid], func(_ string, h historyFrame) bool { return h.pos <= t.pos })
	if r.trimmed == nil {
		r.trimmed = make(map[string]bool)
	}
	// Incomplete when it was evicted from, or may have begun before an overlapping
	// load ended.
	r.trimmed[t.sid] = r.evicted[t.sid] > t.mark || t.overlapped
	// The replay's first update is no cursor either: an older one would be handed
	// the whole replay as if the client had missed it.
	r.evicted[t.sid] = max(r.evicted[t.sid], t.mark+1)
}

// page returns the turns before the cursor. gap means the buffer no longer
// holds them, or never did: the client must load the session in full.
func (r *LoadRecovery) page(sid, epoch string, before int64, turns int) historyPage {
	r.mu.Lock()
	defer r.mu.Unlock()
	page := historyPage{Updates: []json.RawMessage{}}
	hist := r.history[sid]
	end := slices.IndexFunc(hist, func(h historyFrame) bool { return h.seq >= before })
	if epoch != r.epoch || before <= r.evicted[sid] || end < 0 || (end == 0 && r.trimmed[sid]) {
		page.Gap = true
		return page
	}
	start := pageStart(hist[:end], turnsOrDefault(turns))
	for _, h := range hist[start:end] {
		var msg struct {
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal([]byte(h.line), &msg) == nil { // buffered lines already parsed once
			page.Updates = append(page.Updates, msg.Params)
		}
	}
	page.historyCursor = r.cursorLocked(sid, start)
	return page
}

// cursorLocked is the paging position of a client whose oldest update is
// history[start]. Caller holds mu.
func (r *LoadRecovery) cursorLocked(sid string, start int) historyCursor {
	hist := r.history[sid]
	c := historyCursor{HasMore: r.trimmed[sid]}
	if start < len(hist) {
		c.Before = hist[start].seq
	}
	for _, h := range hist[:start] {
		c.HasMore = c.HasMore || !isSessionState(h.kind)
	}
	return c
}

// overCapLocked reports whether sid's buffer has to shrink. Every chat may keep
// maxLoadHistoryBytes; one loaded with a tail may go on while all of them
// together stay within maxTailHistoryBytes. Caller holds mu.
func (r *LoadRecovery) overCapLocked(sid string) bool {
	if r.histSize[sid] <= maxLoadHistoryBytes {
		return false
	}
	total := 0
	for _, size := range r.histSize {
		total += size
	}
	return !r.tailSessions[sid] || total > maxTailHistoryBytes
}

// pageStart is windowStart for a page, which splits a turn that alone exceeds
// maxTailBytes: a page is a single message, and a slow link must be able to
// carry it within the write deadline.
func pageStart(hist []historyFrame, turns int) int {
	start, size := windowStart(hist, turns), 0
	for i := len(hist) - 1; i >= start; i-- {
		if size += len(hist[i].line); size > maxTailBytes {
			return min(i+1, len(hist)-1)
		}
	}
	return start
}

// windowStart returns where the newest turns of hist begin: at most turns of
// them and maxTailBytes, but always one whole turn.
func windowStart(hist []historyFrame, turns int) int {
	start, size, found := len(hist), 0, 0
	for i := len(hist) - 1; i >= 0 && found < turns; i-- {
		size += len(hist[i].line)
		if i > 0 && !startsTurn(hist, i) {
			continue
		}
		if found > 0 && size > maxTailBytes {
			break
		}
		start = i
		found++
	}
	return start
}

// startsTurn reports whether hist[i] is the first chunk of a user message.
func startsTurn(hist []historyFrame, i int) bool {
	if !hist[i].user {
		return false
	}
	for i--; i >= 0; i-- {
		if !isSessionState(hist[i].kind) {
			return !hist[i].user
		}
	}
	return true
}

// isSessionState reports an update that replaces a session-wide value rather
// than adding to the transcript.
func isSessionState(kind string) bool {
	switch kind {
	case "available_commands_update", "current_mode_update", "config_option_update",
		"usage_update", "session_info_update", "plan":
		return true
	}
	return false
}

// stateKey names what a session-state update replaces. A session_info_update is
// partial, so one without a title does not replace one that has it.
func stateKey(h historyFrame) string {
	if h.kind == "session_info_update" && strings.Contains(h.line, `"title":`) {
		return "title"
	}
	return h.kind
}

// latestState returns the newest session-state update of each key that precedes
// hist[start], unless the window itself carries a newer one. evicted holds the
// newest ones the buffer dropped, all older than hist.
func latestState(evicted map[string]historyFrame, hist []historyFrame, start int) []string {
	seen := make(map[string]bool)
	var state []historyFrame
	for i := len(hist) - 1; i >= 0; i-- {
		if !isSessionState(hist[i].kind) || seen[stateKey(hist[i])] {
			continue
		}
		seen[stateKey(hist[i])] = true
		if i < start {
			state = append(state, hist[i])
		}
	}
	for key, h := range evicted {
		if !seen[key] {
			state = append(state, h)
		}
	}
	slices.SortFunc(state, func(a, b historyFrame) int { return cmp.Compare(a.pos, b.pos) })
	return frameLines(state)
}

func frameLines(hist []historyFrame) []string {
	lines := make([]string, len(hist))
	for i, h := range hist {
		lines[i] = h.line
	}
	return lines
}

// answerHistory answers _ferngeist/history from the buffer, never the agent.
func (p *StdioPump) answerHistory(gen int64, f *clientFrame) bool {
	if f.Method != historyMethod || p.loadRecovery == nil {
		return false
	}
	if f.ID == nil {
		return true // nobody waits for an answer, and the agent does not know the method
	}
	var params struct {
		SessionID string `json:"sessionId"`
		Epoch     string `json:"epoch"`
		Before    int64  `json:"before"`
		Turns     int    `json:"turns"`
	}
	_ = json.Unmarshal(f.fields["params"], &params) // a malformed cursor matches no epoch: gap
	p.queueClientReply(gen, func() []string {
		page := p.loadRecovery.page(params.SessionID, params.Epoch, params.Before, params.Turns)
		out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": f.ID, "result": page})
		return []string{string(out)}
	})
	return true
}

// loadResetFrame tells the client to drop the updates this load has sent: the
// newest turns follow, then the reply. Their count and size let it show progress.
func loadResetFrame(sid string, follow []string) string {
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  loadResetMethod,
		"params":  map[string]any{"sessionId": sid, "updates": len(follow), "bytes": totalLen(follow)},
	})
	return string(out)
}

// withHistoryCursor adds the cursor to the load reply's result._meta. An
// unexpected reply shape passes unchanged.
func withHistoryCursor(reply string, c historyCursor) string {
	var msg, result, meta map[string]json.RawMessage
	if json.Unmarshal([]byte(reply), &msg) != nil || msg == nil {
		return reply
	}
	if raw := msg["result"]; len(raw) > 0 && json.Unmarshal(raw, &result) != nil {
		return reply
	}
	if raw := result["_meta"]; len(raw) > 0 && json.Unmarshal(raw, &meta) != nil {
		return reply
	}
	if result == nil {
		result = make(map[string]json.RawMessage)
	}
	if meta == nil {
		meta = make(map[string]json.RawMessage)
	}
	meta[historyMetaKey], _ = json.Marshal(c)
	result["_meta"], _ = json.Marshal(meta)
	msg["result"], _ = json.Marshal(result)
	return string(marshalOr(msg, []byte(reply)))
}
