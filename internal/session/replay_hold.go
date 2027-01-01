package session

import (
	"slices"
	"time"
)

// This file stops a tail load's replay from going out once its backlog is so
// large that finishTail will drop it: whatever is sent meanwhile only delays the
// newest turns behind turns the client then discards. The reply decides, so the
// updates are held rather than dropped, and released if the load is not cut.
//
// It is a prediction. A link that would have caught up before the agent answered
// loses the time the newest turns take to send; holdMargin keeps that rare.

const (
	// holdMargin is how far the backlog must exceed the newest turns.
	holdMargin = 1 << 20

	// holdInterval is how often a held replay still lets an update through, and
	// how long the agent may pause before all of it is released. The app fails a
	// load after 10 s without an update, and the two can add up.
	holdInterval = 3 * time.Second
)

// replayHold keeps back sid's updates buffered after pos.
type replayHold struct {
	sid     string
	pos     int64
	sentAt  time.Time // when one was last let through
	addedAt time.Time // when the agent last added one
}

// holdReplay decides whether q, the queue of connection gen, holds back sid's
// pending tail load. The pump calls it under clientMu before queueing one of
// sid's updates.
//
// Only a replay may wait. Live output has to go out at once: its approvals and
// its end are not updates and would overtake it, and a load left by another
// connection, or cancelled, may never be answered.
func (r *LoadRecovery) holdReplay(ids *requestIDs, gen int64, sid string, q *clientQueue) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var load *tailLoad
	found := false
	for key, t := range r.tails {
		if t.sid != sid {
			continue
		}
		found = true
		if t.gen == gen && !ids.cancelled(key) {
			load = t
		}
	}
	if !found {
		return
	}
	held, size := q.state()
	// Past the buffer's own limit a fast link must drain again, or the backlog
	// reaches maxClientQueueBytes and disconnects the client. A turn that ran
	// during the load stays queued after it ends, its end included.
	if load != nil && (size > maxTailHistoryBytes || ids.promptRunning(sid)) {
		load.neverHold = true
	}
	if load == nil || load.neverHold {
		q.release()
		return
	}
	if !held && r.doomedLocked(load, q, size) {
		q.holdBack(load.sid, load.pos)
	}
}

// doomedLocked reports whether the reply to t will drop what q holds of its
// replay. size is all q holds. Caller holds mu.
func (r *LoadRecovery) doomedLocked(t *tailLoad, q *clientQueue, size int) bool {
	if t.startOver() {
		return true
	}
	if size < max(t.weighAt, holdMargin) {
		return false
	}
	t.weighAt = size + holdMargin/4 // weighing scans the replay, so not for every update
	hist := r.history[t.sid]
	first := t.replayStart(hist)
	if first < 0 {
		return false
	}
	newest := 0
	for _, h := range hist[first+windowStart(hist[first:], t.turns):] {
		newest += len(h.line)
	}
	return q.unsent(t.sid, t.pos) > newest+holdMargin
}

// startOver reports that the client holds another load's updates, or not the
// first ones of this, so the reply resets it whatever the backlog.
func (t *tailLoad) startOver() bool { return t.restart || t.overlapped }

func (q *clientQueue) state() (held bool, size int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.hold != nil, q.bytes
}

// unsent is the size of sid's queued updates buffered after pos.
func (q *clientQueue) unsent(sid string, pos int64) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, f := range q.frames {
		if f.sid == sid && f.pos > pos {
			n += len(f.line)
		}
	}
	return n
}

// holdBack starts holding sid's updates buffered after pos, unless older ones of
// the chat are still queued: a release would put the replay ahead of them.
func (q *clientQueue) holdBack(sid string, pos int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	oldest := slices.IndexFunc(q.frames, func(f queuedFrame) bool { return f.sid == sid })
	if oldest >= 0 && q.frames[oldest].pos <= pos {
		return
	}
	q.hold = &replayHold{sid: sid, pos: pos, sentAt: time.Now(), addedAt: time.Now()}
	var rest []queuedFrame
	for _, f := range q.frames {
		if q.holds(f) {
			q.held = append(q.held, f)
		} else {
			rest = append(rest, f)
		}
	}
	q.frames = rest
}

// holds reports whether f has to wait. Caller holds mu.
func (q *clientQueue) holds(f queuedFrame) bool {
	return q.hold != nil && f.sid == q.hold.sid && f.pos > q.hold.pos
}

// nudgeLocked returns the held update that is due as a sign of life. Caller
// holds mu.
func (q *clientQueue) nudgeLocked() (queuedFrame, bool) {
	if len(q.held) == 0 || time.Since(q.hold.sentAt) < holdInterval {
		return queuedFrame{}, false
	}
	f := q.held[0]
	q.held[0] = queuedFrame{}
	q.held = q.held[1:]
	q.hold.sentAt = time.Now()
	return f, true
}

// release queues what was held, ahead of the frames that overtook it.
func (q *clientQueue) release() {
	q.mu.Lock()
	q.releaseLocked()
	q.mu.Unlock()
	q.wake()
}

func (q *clientQueue) releaseLocked() {
	if q.hold == nil {
		return
	}
	q.frames = append(q.held, q.frames...)
	q.held, q.hold = nil, nil
}

// agentPaused fires once the agent has added nothing to a held replay for
// holdInterval. It is nil, and never fires, when nothing is held.
func (q *clientQueue) agentPaused() <-chan time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.hold == nil {
		return nil
	}
	return time.After(time.Until(q.hold.addedAt.Add(holdInterval)))
}
