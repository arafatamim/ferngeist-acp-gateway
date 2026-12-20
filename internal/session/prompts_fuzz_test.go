package session

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"testing"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/runtime"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/turns"
	"github.com/coder/websocket"
)

// FuzzPromptsReachTheAgentOnceAndEndOnTheAttachedClient drives a pump hosting
// two chats with an arbitrary interleaving of client and agent traffic and
// checks it against a model of the reattach protocol:
//   - a prompt's clientId reaches the agent at most once per chat, unless the
//     agent rejected it; a resend is answered "already delivered";
//   - an agent reply reaches the attached client as the reply to its own
//     request when that connection sent the prompt, and as turn_ended when an
//     earlier connection did;
//   - the latest-started turn that ended successfully while no client was
//     attached is replayed as turn_result on the chat's next load or resume,
//     unless a newer prompt superseded it (each reply's inputTokens names it);
//   - an agent request reaches every connection that loads or resumes its chat
//     until the client answers it or a turn in the chat ends, and never after;
//   - session/cancel and answers to agent requests pass to the agent unchanged.
//
// The client is the pump's writer queue, drained after every step; the socket
// a bound pump holds is never written to because no writer goroutine runs.
func FuzzPromptsReachTheAgentOnceAndEndOnTheAttachedClient(f *testing.F) {
	f.Add([]byte{0, 0, 0, 0, 3, 0})                               // resend after delivery
	f.Add([]byte{0, 0, 1, 0, 3, 0})                               // reply after a reconnect
	f.Add([]byte{0, 0, 4, 0, 0, 0, 3, 0})                         // resend after a rejection
	f.Add([]byte{0, 0, 0, 0, 1, 0, 2, 0, 3, 0, 1, 0, 5, 0})       // missed turn from an earlier connection
	f.Add([]byte{0, 0, 0, 1, 2, 0, 3, 1, 3, 0, 1, 0, 5, 0, 5, 1}) // two chats, overlapping turns
	f.Add([]byte{2, 0, 6, 0, 1, 0, 5, 0, 7, 0, 1, 0, 5, 2})       // request while away, answered, resumed
	f.Add([]byte{0, 0, 6, 0, 8, 0, 3, 0, 1, 0, 5, 0})             // cancel, then the turn ends
	server, _ := wsPipe(f, websocket.CompressionDisabled, nil)
	f.Fuzz(func(t *testing.T, ops []byte) {
		type prompt struct {
			gen      int64
			reqID    int
			chat     string
			clientID string
			agentID  string
			seq      int
		}
		var toAgent [][]byte
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		p := &StdioPump{
			ctx:                ctx,
			proc:               &runtime.Process{Stdin: recordingWriteCloser{record: func(b []byte) { toAgent = append(toAgent, bytes.Clone(b)) }}},
			logger:             logger,
			onPushNotification: func(PushEvent) {},
			onTurnFinished:     func(turns.Status) {},
			loadRecovery:       newLoadRecovery(logger),
		}
		var gen int64
		attached, nextReq := false, 1
		delivered := map[string]bool{}   // chat + clientId the agent holds
		var live []prompt                // prompts the agent has not answered
		missed := map[string]int{}       // chat -> seq of its kept unheard turn
		seq := 0                         // prompts delivered so far
		pending := map[string]string{}   // agent request id -> its chat, while answerable
		receivedOn := map[string]int64{} // agent request id -> connection that last got it
		bind := func() {
			gen = p.Attach()
			p.clientMu.Lock()
			p.client, p.writerQ = server, newClientQueue()
			p.clientMu.Unlock()
			attached, nextReq = true, 1
		}
		// received drains what the client got and checks every agent request in
		// it is still answerable.
		received := func() []string {
			if !attached {
				return nil
			}
			p.clientMu.Lock()
			q := p.writerQ
			p.clientMu.Unlock()
			got := q.take()
			for _, id := range agentRequestIDs(got) {
				if _, ok := pending[id]; !ok {
					t.Fatalf("client got agent request %s after it was answered or its turn ended: %q", id, got)
				}
				receivedOn[id] = gen
			}
			return got
		}
		// toAgentOnce runs write and checks it forwards frame to the agent as is.
		toAgentOnce := func(frame string) {
			before := len(toAgent)
			_ = p.WriteToAgent(gen, []byte(frame))
			if wrote := toAgent[before:]; len(wrote) != 1 || !jsonEqual(bytes.TrimSpace(wrote[0]), []byte(frame)) {
				t.Fatalf("%s reached the agent as %q", frame, wrote)
			}
			received()
		}
		bind()
		for i := 0; i+1 < len(ops); i += 2 {
			op, arg := ops[i]%9, int(ops[i+1])
			chat := "s" + strconv.Itoa(arg&1)
			switch op {
			case 0: // the client sends a prompt; a repeated clientId is a resend
				if !attached {
					continue
				}
				pr := prompt{gen: gen, reqID: nextReq, chat: chat, clientID: "p" + strconv.Itoa(arg>>1%6)}
				nextReq++
				before := len(toAgent)
				_ = p.WriteToAgent(gen, []byte(`{"jsonrpc":"2.0","id":`+strconv.Itoa(pr.reqID)+`,"method":"session/prompt","params":{"sessionId":"`+chat+`","prompt":[],"_meta":{"ferngeist/clientId":"`+pr.clientID+`"}}}`))
				wrote, got := toAgent[before:], received()
				if delivered[chat+"/"+pr.clientID] {
					if len(wrote) != 0 {
						t.Fatalf("prompt %s/%s reached the agent twice", chat, pr.clientID)
					}
					if !hasReply(got, pr.reqID, promptDeliveredCode) {
						t.Fatalf("resent prompt %s/%s (id %d) not answered as delivered: %q", chat, pr.clientID, pr.reqID, got)
					}
					continue
				}
				if len(wrote) != 1 {
					t.Fatalf("prompt %s/%s wrote %d frames to the agent, want 1", chat, pr.clientID, len(wrote))
				}
				pr.agentID = frameID(t, bytes.TrimSpace(wrote[0]))
				seq++
				pr.seq = seq
				delivered[chat+"/"+pr.clientID] = true
				live = append(live, pr)
				missed[chat] = 0 // the new turn supersedes the missed one
			case 1: // the client reconnects
				bind()
			case 2: // the client goes away
				if attached {
					p.Detach(gen)
					attached = false
				}
			case 3, 4: // the agent ends a live prompt's turn, or rejects the prompt
				if len(live) == 0 {
					continue
				}
				k := arg % len(live)
				pr := live[k]
				live = append(live[:k], live[k+1:]...)
				body, code := `"result":{"stopReason":"end_turn","usage":{"inputTokens":`+strconv.Itoa(pr.seq)+`,"outputTokens":1,"totalTokens":2}}`, 0
				if op == 4 {
					body, code = `"error":{"code":-32603,"message":"rejected"}`, -32603
					delete(delivered, pr.chat+"/"+pr.clientID) // a rejected prompt may be sent again
				}
				for id, c := range pending {
					if c == pr.chat {
						delete(pending, id) // the turn is over: its requests cannot be answered
					}
				}
				p.handleStdoutLine(`{"jsonrpc":"2.0","id":` + pr.agentID + `,` + body + `}`)
				got := received()
				switch {
				case !attached:
					newest := 0
					for _, other := range live {
						if other.chat == pr.chat {
							newest = max(newest, other.seq)
						}
					}
					if op == 3 && newest < pr.seq && missed[pr.chat] < pr.seq {
						missed[pr.chat] = pr.seq
					}
				case pr.gen == gen && !hasReply(got, pr.reqID, code):
					t.Fatalf("reply to prompt %s/%s (id %d) missing on its connection: %q", pr.chat, pr.clientID, pr.reqID, got)
				case pr.gen != gen && !hasTurnEnded(got, pr.chat):
					t.Fatalf("prompt %s/%s from connection %d ended without turn_ended on connection %d: %q", pr.chat, pr.clientID, pr.gen, gen, got)
				}
			case 5: // the client loads or resumes a chat
				if !attached {
					continue
				}
				method := "session/load"
				if arg&2 != 0 {
					method = "session/resume"
				}
				reqID := nextReq
				nextReq++
				before := len(toAgent)
				_ = p.WriteToAgent(gen, []byte(`{"jsonrpc":"2.0","id":`+strconv.Itoa(reqID)+`,"method":"`+method+`","params":{"sessionId":"`+chat+`","cwd":"/w","mcpServers":[]}}`))
				got := received()
				for _, w := range toAgent[before:] {
					p.handleStdoutLine(`{"jsonrpc":"2.0","id":` + frameID(t, bytes.TrimSpace(w)) + `,"result":null}`)
					got = append(got, received()...)
				}
				if !hasReply(got, reqID, 0) {
					continue // not a completed load: nothing is restored
				}
				if replayed := replayedTurn(got, chat); replayed != missed[chat] {
					t.Fatalf("%s %d of %s replays turn %d, want %d: %q", method, reqID, chat, replayed, missed[chat], got)
				}
				missed[chat] = 0
				for id, c := range pending {
					if c == chat && receivedOn[id] != gen {
						t.Fatalf("%s of %s on connection %d left agent request %s undelivered: %q", method, chat, gen, id, got)
					}
				}
			case 6: // the agent asks the client for permission
				id := "perm-" + strconv.Itoa(arg>>1%8)
				pending[id] = chat
				delete(receivedOn, id) // a reused id is a new request
				p.handleStdoutLine(`{"jsonrpc":"2.0","id":"` + id + `","method":"session/request_permission","params":{"sessionId":"` + chat + `","options":[],"toolCall":{"toolCallId":"t"}}}`)
				received()
				if attached && receivedOn[id] != gen {
					t.Fatalf("agent request %s not delivered to the attached client", id)
				}
			case 7: // the client answers an agent request it holds
				var held []string
				for id := range pending {
					if attached && receivedOn[id] == gen {
						held = append(held, id)
					}
				}
				if len(held) == 0 {
					continue
				}
				slices.Sort(held)
				id := held[arg%len(held)]
				delete(pending, id)
				toAgentOnce(`{"jsonrpc":"2.0","id":"` + id + `","result":{"outcome":{"outcome":"cancelled"}}}`)
			case 8: // the client cancels a chat's turn
				if attached {
					toAgentOnce(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"` + chat + `"}}`)
				}
			}
		}
	})
}

// hasReply reports whether frames hold the reply to request id: a result when
// code is 0, else an error with that code.
func hasReply(frames []string, id, code int) bool {
	for _, frame := range frames {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(frame), &msg) != nil || msg.Method != "" || string(msg.ID) != strconv.Itoa(id) {
			continue
		}
		if (code == 0 && msg.Result != nil && msg.Error == nil) || (msg.Error != nil && msg.Error.Code == code) {
			return true
		}
	}
	return false
}

func hasTurnEnded(frames []string, sessionID string) bool {
	for _, frame := range frames {
		var msg struct {
			Method string `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(frame), &msg) == nil && msg.Method == turnEndedMethod && msg.Params.SessionID == sessionID {
			return true
		}
	}
	return false
}

// replayedTurn is the inputTokens of sessionID's turn_result in frames, or 0.
func replayedTurn(frames []string, sessionID string) int {
	for _, frame := range frames {
		var msg struct {
			Method string `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
				Usage     struct {
					InputTokens int `json:"inputTokens"`
				} `json:"usage"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(frame), &msg) == nil && msg.Method == turnResultMethod && msg.Params.SessionID == sessionID {
			return msg.Params.Usage.InputTokens
		}
	}
	return 0
}

// agentRequestIDs returns the ids of the permission requests in frames.
func agentRequestIDs(frames []string) []string {
	var ids []string
	for _, frame := range frames {
		var msg struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal([]byte(frame), &msg) == nil && msg.Method == "session/request_permission" {
			ids = append(ids, msg.ID)
		}
	}
	return ids
}
