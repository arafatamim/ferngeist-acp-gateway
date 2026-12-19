package session

import (
	"encoding/json"
	"strconv"
	"testing"
)

// FuzzRequestIDsNeverCrossWireConnections drives requestIDs with an arbitrary
// interleaving of client requests, reconnects, cancels and out-of-order agent
// replies, and checks it against a model of who owns each agent-side id:
//   - a reply reaches only the connection that sent the request, with that
//     request's own id; a reply for a dropped connection is not delivered;
//   - a forwarded $/cancel_request names a live agent-side id only when that id
//     belongs to the request the client cancelled.
func FuzzRequestIDsNeverCrossWireConnections(f *testing.F) {
	f.Add([]byte{0, 0, 2, 0, 1, 0, 2, 0, 2, 1})
	f.Add([]byte{0, 0, 0, 0, 2, 0, 3, 0, 3, 1})
	f.Add([]byte{0, 0, 1, 0, 0, 0, 0, 3, 0})
	f.Fuzz(func(t *testing.T, ops []byte) {
		type origin struct {
			gen      int64
			clientID int
		}
		var r requestIDs
		gen := int64(1)
		nextClientID := 1           // a valid client never reuses an id on one connection
		live := map[string]origin{} // agent-side id -> request that owns it
		var order []string          // live agent ids, oldest first
		for i := 0; i+1 < len(ops); i += 2 {
			op, arg := ops[i]%4, int(ops[i+1])
			switch op {
			case 0: // client request
				id := nextClientID
				nextClientID++
				out := r.outbound(gen, parseClientFrame([]byte(`{"jsonrpc":"2.0","id":`+strconv.Itoa(id)+`,"method":"test/echo"}`)))
				agentID := frameID(t, out)
				if _, taken := live[agentID]; taken {
					t.Fatalf("agent id %s reused while still live", agentID)
				}
				live[agentID] = origin{gen, id}
				order = append(order, agentID)
			case 1: // the client reconnects
				gen++
				nextClientID = 1
			case 2: // the agent answers a live request
				if len(order) == 0 {
					continue
				}
				k := arg % len(order)
				agentID := order[k]
				order = append(order[:k], order[k+1:]...)
				want := live[agentID]
				delete(live, agentID)
				reply := `{"jsonrpc":"2.0","id":` + agentID + `,"result":{}}`
				probe, _ := parseFrameProbe([]byte(reply))
				got := r.reply(gen, probe, []string{reply})
				if want.gen != gen {
					if len(got) != 0 {
						t.Fatalf("reply for connection %d delivered on connection %d: %q", want.gen, gen, got)
					}
					continue
				}
				if len(got) != 1 || frameID(t, []byte(got[0])) != strconv.Itoa(want.clientID) {
					t.Fatalf("reply to client id %d delivered as %q", want.clientID, got)
				}
			case 3: // the client cancels one of its ids, live or not
				target := arg%8 + 1
				out := r.outbound(gen, parseClientFrame([]byte(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":`+strconv.Itoa(target)+`}}`)))
				if out == nil {
					continue
				}
				var cancel struct {
					Params struct {
						RequestID json.RawMessage `json:"requestId"`
					} `json:"params"`
				}
				if err := json.Unmarshal(out, &cancel); err != nil {
					t.Fatalf("forwarded cancel is not JSON: %s", out)
				}
				if owner, ok := live[string(cancel.Params.RequestID)]; ok && owner != (origin{gen, target}) {
					t.Fatalf("cancel of client id %d on connection %d reaches agent id %s, owned by client id %d on connection %d",
						target, gen, cancel.Params.RequestID, owner.clientID, owner.gen)
				}
			}
		}
	})
}

func frameID(t *testing.T, frame []byte) string {
	t.Helper()
	var msg struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(frame, &msg); err != nil {
		t.Fatalf("frame is not JSON: %s", frame)
	}
	return string(msg.ID)
}
