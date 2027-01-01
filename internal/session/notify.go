package session

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/push"
	"github.com/coder/acp-go-sdk"
)

// This file turns agent frames into push notifications: turn complete,
// permission request, elicitation, prompt error, and throttled live progress.
// It never talks to a client — a notification is a platform-neutral PushEvent
// the session layer hands to the push dispatcher.

// PushEvent carries all context for a push notification fired by the pump.
// The client decides whether to display it based on its own foreground state.
type PushEvent struct {
	SessionID    string
	AcpSessionID string
	Category     string
	Title        string
	Body         string
	// Plan is set on progress events while the agent has a plan step in progress.
	Plan push.PlanPosition
}

// progressEvent is a tool call's status change from an agent's session/update
// notification. kind is empty when the frame omits it (usual for updates).
type progressEvent struct {
	toolCallID string
	kind       string
	status     string
	// The ACP session the push deep-links to; filled in by the notifier.
	acpSessionID string
}

// progressEventFromProbe reads a session/update tool_call or tool_call_update
// event from the shared parse, or nil for any other frame.
func progressEventFromProbe(probe frameProbe) *progressEvent {
	if probe.Method != "session/update" ||
		probe.Params == nil || probe.Params.Update == nil {
		return nil
	}
	u := probe.Params.Update
	switch u.Discriminator {
	case "tool_call", "tool_call_update":
	default:
		return nil
	}
	return &progressEvent{toolCallID: u.ToolCallID, kind: u.Kind, status: u.Status}
}

// isPlanUpdate reports whether the frame is a session/update replacing the
// agent's plan.
func isPlanUpdate(probe frameProbe) bool {
	return probe.Method == "session/update" && probe.Params != nil &&
		probe.Params.Update != nil && probe.Params.Update.Discriminator == "plan"
}

// planStep is the first in_progress entry of a plan update as push text, and
// where it is in the plan. Both are zero without one.
func planStep(raw []byte) (string, push.PlanPosition) {
	var msg struct {
		Params struct {
			Update struct {
				Entries []struct {
					Content string `json:"content"`
					Status  string `json:"status"`
				} `json:"entries"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return "", push.PlanPosition{}
	}
	entries := msg.Params.Update.Entries
	step := ""
	pos := push.PlanPosition{PlanTotal: len(entries)}
	for i, e := range entries {
		switch {
		case e.Status == "completed":
			pos.PlanCompleted++
		case e.Status == "in_progress" && pos.PlanStep == 0:
			step, pos.PlanStep = push.SummaryBody(e.Content), i+1
		}
	}
	if step == "" {
		return "", push.PlanPosition{}
	}
	return step, pos
}

// verbForKind maps a ToolKind to the generic verb of one running call, worded
// like the app's tool group summary.
func verbForKind(kind string) string {
	switch kind {
	case "read":
		return "Reading a file"
	case "edit":
		return "Editing a file"
	case "delete":
		return "Deleting a file"
	case "move":
		return "Moving a file"
	case "search":
		return "Searching"
	case "execute":
		return "Running a command"
	case "think":
		return "Thinking"
	case "fetch":
		return "Fetching a URL"
	case "switch_mode":
		return "Switching mode"
	default:
		return "Using a tool"
	}
}

// notifyFrame is the notification stage: it fires a push when the agent emits a
// notable event (turn complete, permission request, elicitation, prompt error)
// or progress on a running tool call. It runs regardless of client attachment;
// the client decides whether to display. A frame the pipeline already replaced
// is skipped — that replacement raised its own, more specific, notification.
func (p *StdioPump) notifyFrame(f *frame) {
	if p.onPushNotification == nil || !f.ok || f.replaced {
		return
	}
	probe := f.probe
	acpID := p.pushAcpSessionID(probe, f.origin)
	switch {
	case probe.Result != nil && probe.Result.StopReason != "":
		p.endProgress(acpID)
		// The user cancelled this turn themselves; telling them it ended is noise.
		if probe.Result.StopReason != acp.StopReasonCancelled {
			p.onPushNotification(PushEvent{SessionID: p.sessionID, AcpSessionID: acpID, Category: push.CategoryTurnComplete, Title: p.pushTitle(acpID, "finished"), Body: p.turnCompleteBody(f)})
		}
	case probe.Method == "session/request_permission":
		p.onPushNotification(PushEvent{SessionID: p.sessionID, AcpSessionID: acpID, Category: push.CategoryPermissionRequest, Title: "Permission Required", Body: p.AgentName("Your agent") + " needs approval to run a tool."})
	case probe.Method == elicitationMethod:
		// ponytail: shares the permission category so clients route it without a new case.
		p.onPushNotification(PushEvent{SessionID: p.sessionID, AcpSessionID: acpID, Category: push.CategoryPermissionRequest, Title: "Input Required", Body: p.AgentName("Your agent") + " needs your input."})
	case probe.Error != nil:
		// Only a failed prompt is worth a push: errors for optional methods
		// (e.g. a redundant session/load, an unsupported set_mode) are not.
		if f.isReply && f.origin.method == "session/prompt" {
			p.endProgress(acpID)
			p.onPushNotification(PushEvent{SessionID: p.sessionID, AcpSessionID: acpID, Category: push.CategoryError, Title: "Agent Error", Body: p.AgentName("Your agent") + " encountered an unexpected error."})
		}
	default:
		ev, plan := progressEventFromProbe(probe), p.turnSummaries && isPlanUpdate(probe)
		// Only while a prompt runs: session/load replays past tool calls and
		// plans as the same updates, which would buzz the phone once per call.
		if (ev == nil && !plan) || !p.reqIDs.promptRunning(acpID) || p.reqIDs.loading(acpID) {
			return
		}
		if plan {
			step, pos := planStep(f.raw)
			p.setPlanStep(acpID, step, pos)
			return
		}
		ev.acpSessionID = acpID
		p.maybeNotifyProgress(ev)
	}
}

// pushTitle names the chat in a push: the chat title with the agent name
// appended when the agent set one, else e.g. "Claude Code working".
func (p *StdioPump) pushTitle(acpID, fallback string) string {
	agent := p.AgentName("Agent")
	if title := p.acp.title(acpID); title != "" {
		return title + " (" + agent + ")"
	}
	return agent + " " + fallback
}

// turnCompleteBody is the turn-complete push text: the agent's own summary of
// a turn it ended normally (a refusal or a token limit must not look like
// success), else the turn's length, e.g. "Claude finished in 4m", once it ran
// at least 10s. Shorter turns keep the plain body — "finished in 3s" is noise.
// f.origin carries the prompt's arrival
// time (zero for anything but a session/prompt reply).
func (p *StdioPump) turnCompleteBody(f *frame) string {
	if p.turnSummaries && f.probe.Result.StopReason == acp.StopReasonEndTurn {
		if body := push.SummaryBody(f.summary); body != "" {
			return body
		}
	}
	if !f.origin.startedAt.IsZero() {
		if d := time.Since(f.origin.startedAt); d >= 10*time.Second {
			return p.AgentName("Your agent") + " finished in " + formatPushDuration(d) + "."
		}
	}
	return p.AgentName("Your agent") + " has finished processing."
}

// formatPushDuration renders d the way the app's chat footer does: 12s, 4m,
// 1h 5m.
func formatPushDuration(d time.Duration) string {
	s := int64(d.Seconds())
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	m := s / 60
	if m < 60 {
		return fmt.Sprintf("%dm", m)
	}
	if r := m % 60; r > 0 {
		return fmt.Sprintf("%dh %dm", m/60, r)
	}
	return fmt.Sprintf("%dh", m/60)
}

// notifySwallowedFailure pushes the one notification for a turn the agent
// reported as an empty success (see observeTurn).
func (p *StdioPump) notifySwallowedFailure(probe frameProbe, origin pendingRequest) {
	if p.onPushNotification == nil {
		return
	}
	acpID := p.pushAcpSessionID(probe, origin)
	p.endProgress(acpID)
	p.onPushNotification(PushEvent{
		SessionID:    p.sessionID,
		AcpSessionID: acpID,
		Category:     push.CategoryError,
		Title:        "Agent Error",
		Body:         p.AgentName("The agent") + " finished without producing anything. This usually means the model call failed (rate limit or invalid setting). Check the gateway logs for details.",
	})
}

// pushAcpSessionID picks the ACP session a frame's push should deep-link to: the
// session the frame names, else the session of the prompt it answers, else the
// cached id. One agent process can host several chats, so the cached id alone
// would send every push to the first one.
func (p *StdioPump) pushAcpSessionID(probe frameProbe, origin pendingRequest) string {
	if probe.Params != nil && probe.Params.SessionID != "" {
		return probe.Params.SessionID
	}
	if origin.promptSession != "" {
		return origin.promptSession
	}
	return p.AcpSessionID()
}

// progressResendAfter is when unchanged progress is pushed again. The app drops a
// progress card 2 minutes after its last push and ignores a repeat before that,
// so this is a little longer.
const progressResendAfter = 130 * time.Second

type progressState struct {
	at   time.Time
	sent PushEvent
	// step and plan are the agent's current plan step, zero without one. They are
	// read when a push is sent, so a throttled push never names a finished step.
	step string
	plan push.PlanPosition
	// A throttled verb, sent when the window ends so the notification never
	// keeps naming a call the agent has moved past.
	pending string
	timer   *time.Timer
}

// progressLocked returns acpID's state, creating it. Caller holds progressMu.
func (p *StdioPump) progressLocked(acpID string) *progressState {
	st := p.progress[acpID]
	if st == nil {
		if p.progress == nil {
			p.progress = make(map[string]*progressState)
		}
		st = &progressState{}
		p.progress[acpID] = st
	}
	return st
}

// setPlanStep remembers the plan step the next progress pushes name. It does not
// push: the next tool call does.
func (p *StdioPump) setPlanStep(acpID, step string, plan push.PlanPosition) {
	p.progressMu.Lock()
	defer p.progressMu.Unlock()
	st := p.progressLocked(acpID)
	st.step, st.plan = step, plan
}

// maybeNotifyProgress pushes when a tool call starts running: the call's generic
// verb, e.g. "Reading a file", the way the app's tool group summary names running
// calls, after the agent's current plan step when it has one.
// A finished call never pushes: its verb would claim work that is already done.
// Throttled by ProgressInterval (the latest throttled verb goes out when the
// window ends) and deduplicated against the previous push.
func (p *StdioPump) maybeNotifyProgress(ev *progressEvent) {
	p.progressMu.Lock()
	defer p.progressMu.Unlock()
	if ev.acpSessionID == "" {
		ev.acpSessionID = p.AcpSessionID()
	}

	kind := p.acp.toolKindFor(ev.toolCallID, ev.kind)
	if ev.status == "completed" || ev.status == "failed" {
		p.acp.forgetTool(ev.toolCallID)
		return
	}
	if ev.status != "in_progress" {
		return
	}

	st := p.progressLocked(ev.acpSessionID)
	verb := verbForKind(kind)
	wait := p.ProgressInterval - time.Since(st.at)
	if p.ProgressInterval <= 0 || wait <= 0 {
		p.sendProgressLocked(ev.acpSessionID, st, verb)
		return
	}
	st.pending = verb
	if st.timer == nil {
		acpID := ev.acpSessionID
		st.timer = time.AfterFunc(wait, func() {
			p.progressMu.Lock()
			defer p.progressMu.Unlock()
			if p.progress[acpID] != st || st.timer == nil {
				return // the turn ended first
			}
			st.timer = nil
			p.sendProgressLocked(acpID, st, st.pending)
		})
	}
}

// sendProgressLocked pushes verb, after the plan step when there is one, unless
// it repeats a recent push. Caller holds progressMu.
func (p *StdioPump) sendProgressLocked(acpID string, st *progressState, verb string) {
	st.pending = ""
	body := verb
	if st.step != "" {
		body = st.step + ": " + verb
	}
	ev := PushEvent{
		SessionID:    p.sessionID,
		AcpSessionID: acpID,
		Category:     push.CategoryProgress,
		Title:        p.pushTitle(acpID, "working"),
		Body:         body,
		Plan:         st.plan,
	}
	if ev == st.sent && time.Since(st.at) < progressResendAfter {
		return
	}
	st.at, st.sent = time.Now(), ev
	p.onPushNotification(ev)
}

// endProgress drops a session's plan step and throttled progress at turn end: a
// push landing after the turn-complete push would claim the agent is still
// working.
func (p *StdioPump) endProgress(acpID string) {
	p.progressMu.Lock()
	defer p.progressMu.Unlock()
	if st := p.progress[acpID]; st != nil && st.timer != nil {
		st.timer.Stop()
	}
	delete(p.progress, acpID)
}
