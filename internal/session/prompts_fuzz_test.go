package session

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strconv"
	"testing"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/runtime"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/turns"
	"github.com/coder/websocket"
)

// FuzzPromptsReachTheAgentOnceAndEndOnTheAttachedClient drives a pump with an
// arbitrary interleaving of prompts (resends reuse a clientId), reconnects,
// detaches and agent replies, and checks it against a model:
//   - a clientId reaches the agent at most once, unless the agent rejected it;
//     a resend is answered "already delivered" on the connection that sent it;
//   - an agent reply reaches the attached client as the reply to its own
//     request when that connection sent the prompt, and as turn_ended when an
//     earlier connection did;
//   - the latest-started turn that ended successfully while no client was
//     attached is replayed as turn_result on the next session/load, unless a
//     newer prompt superseded it. Each reply's inputTokens names its prompt.
//
// The client is the pump's writer queue, drained after every step; the socket
// a bound pump holds is never written to because no writer goroutine runs.
func FuzzPromptsReachTheAgentOnceAndEndOnTheAttachedClient(f *testing.F) {
	f.Add([]byte{0, 1, 0, 1, 3, 0})                   // resend after delivery
	f.Add([]byte{0, 1, 1, 0, 3, 0})                   // reply after a reconnect
	f.Add([]byte{0, 1, 4, 0, 0, 1, 3, 0})             // resend after a rejection
	f.Add([]byte{0, 1, 2, 0, 3, 0, 1, 0, 0, 1, 3, 0}) // reply while detached
	f.Add([]byte{0, 1, 2, 0, 3, 0, 1, 0, 5, 0})       // load after a missed turn
	server, _ := wsPipe(f, websocket.CompressionDisabled, nil)
	f.Fuzz(func(t *testing.T, ops []byte) {
		type prompt struct {
			gen      int64
			reqID    int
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
		bind := func() {
			gen = p.Attach()
			p.clientMu.Lock()
			p.client, p.writerQ = server, newClientQueue()
			p.clientMu.Unlock()
			attached, nextReq = true, 1
		}
		received := func() []string {
			if !attached {
				return nil
			}
			p.clientMu.Lock()
			q := p.writerQ
			p.clientMu.Unlock()
			return q.take()
		}
		bind()
		delivered := map[string]bool{} // clientIds the agent holds
		missed, seq := 0, 0            // seq of the kept unheard turn (0: none); prompts sent
		var live []prompt              // prompts the agent has not answered, oldest first
		for i := 0; i+1 < len(ops); i += 2 {
			op, arg := ops[i]%6, int(ops[i+1])
			switch op {
			case 0: // the client sends a prompt; a repeated clientId is a resend
				if !attached {
					continue
				}
				pr := prompt{gen: gen, reqID: nextReq, clientID: "p" + strconv.Itoa(arg%6)}
				nextReq++
				before := len(toAgent)
				_ = p.WriteToAgent(gen, []byte(`{"jsonrpc":"2.0","id":`+strconv.Itoa(pr.reqID)+`,"method":"session/prompt","params":{"sessionId":"s","prompt":[],"_meta":{"ferngeist/clientId":"`+pr.clientID+`"}}}`))
				wrote, got := toAgent[before:], received()
				if delivered[pr.clientID] {
					if len(wrote) != 0 {
						t.Fatalf("prompt %s reached the agent twice", pr.clientID)
					}
					if !hasReply(got, pr.reqID, promptDeliveredCode) {
						t.Fatalf("resent prompt %s (id %d) not answered as delivered: %q", pr.clientID, pr.reqID, got)
					}
					continue
				}
				if len(wrote) != 1 {
					t.Fatalf("prompt %s wrote %d frames to the agent, want 1", pr.clientID, len(wrote))
				}
				pr.agentID = frameID(t, bytes.TrimSpace(wrote[0]))
				seq++
				pr.seq = seq
				delivered[pr.clientID] = true
				missed = 0 // the new turn supersedes the missed one
				live = append(live, pr)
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
					delete(delivered, pr.clientID) // a rejected prompt may be sent again
				}
				p.handleStdoutLine(`{"jsonrpc":"2.0","id":` + pr.agentID + `,` + body + `}`)
				got := received()
				switch {
				case !attached:
					newest := 0
					for _, other := range live {
						newest = max(newest, other.seq)
					}
					if op == 3 && newest < pr.seq && missed < pr.seq {
						missed = pr.seq
					}
				case pr.gen == gen && !hasReply(got, pr.reqID, code):
					t.Fatalf("reply to prompt %s (id %d) missing on its connection: %q", pr.clientID, pr.reqID, got)
				case pr.gen != gen && !hasTurnEnded(got, "s"):
					t.Fatalf("prompt %s from connection %d ended without turn_ended on connection %d: %q", pr.clientID, pr.gen, gen, got)
				}
			case 5: // the client reloads the chat
				if !attached {
					continue
				}
				reqID := nextReq
				nextReq++
				before := len(toAgent)
				_ = p.WriteToAgent(gen, []byte(`{"jsonrpc":"2.0","id":`+strconv.Itoa(reqID)+`,"method":"session/load","params":{"sessionId":"s","cwd":"/w","mcpServers":[]}}`))
				got := received()
				for _, w := range toAgent[before:] {
					p.handleStdoutLine(`{"jsonrpc":"2.0","id":` + frameID(t, bytes.TrimSpace(w)) + `,"result":null}`)
					got = append(got, received()...)
				}
				if !hasReply(got, reqID, 0) {
					continue // not a completed load: nothing is flushed
				}
				if replayed := replayedTurn(got); replayed != missed {
					t.Fatalf("load %d replays turn %d, want %d: %q", reqID, replayed, missed, got)
				}
				missed = 0
			}
		}
	})
}

// replayedTurn is the inputTokens of the turn_result in frames, or 0 if none.
func replayedTurn(frames []string) int {
	for _, frame := range frames {
		var msg struct {
			Method string `json:"method"`
			Params struct {
				Usage struct {
					InputTokens int `json:"inputTokens"`
				} `json:"usage"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(frame), &msg) == nil && msg.Method == turnResultMethod {
			return msg.Params.Usage.InputTokens
		}
	}
	return 0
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
