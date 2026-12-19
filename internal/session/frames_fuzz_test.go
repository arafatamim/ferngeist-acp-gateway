package session

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/runtime"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/turns"
)

// Fuzzed frames name a bulky string as "@@" and a saved file as @@FILE: the
// fuzzer cannot grow inputs past bulkyStringCap or guess a real path.
func expandFrame(frame, file string) string {
	frame = strings.ReplaceAll(frame, `"@@"`, `"`+strings.Repeat("A", bulkyStringCap+1)+`"`)
	return strings.ReplaceAll(frame, "@@FILE", file)
}

var agentFrameSeeds = []string{
	`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`,
	`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","_meta":{"a":1,"ferngeist":{"x":2}}}}`,
	`{"jsonrpc":"2.0","id":3,"result":null}`,
	`{"jsonrpc":"2.0","id":3,"error":{"code":-1,"message":"no"}}`,
	`null`, `[]`, `{}`, `{"id":1,"id":2}`,
	`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"t","rawOutput":{"out":"@@","n":12345678901234567890,"list":["@@",1]}}}}`,
	`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"t","content":[{"type":"content","content":{"type":"image","mimeType":"image/png","data":"@@","uri":"@@FILE"}}]}}}`,
	`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"image","mimeType":"image/png","data":"@@","uri":"file://@@FILE"}}}}`,
	`{"jsonrpc":"2.0","id":0,"method":"session/request_permission","params":{"sessionId":"s","options":[]}}`,
}

// FuzzAgentFrameRewritesKeepTheRest checks the stages that rewrite agent
// frames: each changes only its own member and returns valid JSON, and none
// panics on any input.
func FuzzAgentFrameRewritesKeepTheRest(f *testing.F) {
	for _, seed := range agentFrameSeeds {
		f.Add(seed)
	}
	file := filepath.Join(f.TempDir(), "saved.png")
	if err := os.WriteFile(file, []byte("png"), 0o600); err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, frame string) {
		in := []byte(expandFrame(frame, file))

		if out, ok := rewriteResponseID(in, json.RawMessage(`7`)); ok {
			got := mustObject(t, out)
			if string(got["id"]) != "7" {
				t.Fatalf("rewriteResponseID id = %s, want 7", got["id"])
			}
			sameExcept(t, "rewriteResponseID", mustObject(t, in), got, "id")
		}

		if out := withTurnDuration(string(in), 1500*time.Millisecond); out != string(in) {
			msg, got := mustObject(t, in), mustObject(t, []byte(out))
			sameExcept(t, "withTurnDuration", msg, got, "result")
			result, gotResult := mustObject(t, msg["result"]), mustObject(t, got["result"])
			sameExcept(t, "withTurnDuration result", result, gotResult, "_meta")
			meta, gotMeta := map[string]json.RawMessage{}, mustObject(t, gotResult["_meta"])
			if raw, ok := result["_meta"]; ok {
				meta = mustObject(t, raw)
			}
			sameExcept(t, "withTurnDuration _meta", meta, gotMeta, "ferngeist")
			if !jsonEqual(gotMeta["ferngeist"], []byte(`{"durationMs":1500}`)) {
				t.Fatalf("withTurnDuration ferngeist = %s", gotMeta["ferngeist"])
			}
		}

		if out, ok := slimUpdateFrame(in, true); ok {
			msg, got := mustObject(t, in), mustObject(t, out)
			sameExcept(t, "slimUpdateFrame", msg, got, "params")
			params, gotParams := mustObject(t, msg["params"]), mustObject(t, got["params"])
			sameExcept(t, "slimUpdateFrame params", params, gotParams, "update")
			sameExcept(t, "slimUpdateFrame update", mustObject(t, params["update"]), mustObject(t, gotParams["update"]), "content", "rawOutput")
			if raw := mustObject(t, gotParams["update"])["rawOutput"]; raw != nil {
				var v any
				_ = json.Unmarshal(raw, &v)
				if longestString(v) > bulkyStringCap {
					t.Fatal("slimUpdateFrame left a bulky string in rawOutput")
				}
			}
		}
	})
}

// FuzzPumpSurvivesAnyFrames runs a script of client frames ("c <json>"),
// reconnects ("r") and agent stdout lines through the pump. The pump has no
// recover: a panic here takes down the gateway and every session on it. Every
// write it sends the agent must also be one JSON value when the client's was.
func FuzzPumpSurvivesAnyFrames(f *testing.F) {
	for _, seed := range []string{
		"c {\"jsonrpc\":\"2.0\",\"id\":0,\"method\":\"initialize\",\"params\":{\"protocolVersion\":1}}\n{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1,\"agentInfo\":{\"name\":\"a\"}}}\nc {\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{}}",
		"c {\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"session/new\",\"params\":{\"cwd\":\"/w\"}}\n{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"sessionId\":\"s\"}}\nc {\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"session/prompt\",\"params\":{\"sessionId\":\"s\",\"prompt\":[{\"type\":\"text\",\"text\":\"hi\"}],\"_meta\":{\"ferngeist/clientId\":\"p1\"}}}\n{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s\",\"update\":{\"sessionUpdate\":\"agent_message_chunk\",\"content\":{\"type\":\"text\",\"text\":\"yo\"}}}}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"stopReason\":\"end_turn\"}}",
		"c {\"jsonrpc\":\"2.0\",\"id\":5,\"method\":\"session/load\",\"params\":{\"sessionId\":\"s\",\"cwd\":\"/w\"}}\nr\nc {\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"session/load\",\"params\":{\"sessionId\":\"s\",\"cwd\":\"/w\"}}\n{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":null}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{}}",
		"{\"jsonrpc\":\"2.0\",\"id\":0,\"method\":\"session/request_permission\",\"params\":{\"sessionId\":\"s\",\"options\":[]}}\nc {\"jsonrpc\":\"2.0\",\"id\":0,\"result\":{\"outcome\":{\"outcome\":\"cancelled\"}}}\n{\"jsonrpc\":\"2.0\",\"id\":9,\"method\":\"elicitation/create\",\"params\":{\"requestId\":2}}",
		"c {\"jsonrpc\":\"2.0\",\"method\":\"$/cancel_request\",\"params\":{\"requestId\":2}}\nc {\"jsonrpc\":\"2.0\",\"method\":\"session/cancel\",\"params\":{\"sessionId\":\"s\"}}\nnot json\nc not json\nnull\nc null",
		"{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"stopReason\":\"end_turn\",\"usage\":{\"inputTokens\":0,\"outputTokens\":0,\"totalTokens\":0}}}",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, script string) {
		var written [][]byte
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		p := &StdioPump{
			ctx:                ctx,
			proc:               &runtime.Process{Stdin: recordingWriteCloser{record: func(b []byte) { written = append(written, bytes.Clone(b)) }}},
			runtimeID:          "rt",
			sessionID:          "gs",
			agentID:            "agent",
			logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
			onPushNotification: func(PushEvent) {},
			onTurnFinished:     func(turns.Status) {},
			loadRecovery:       newLoadRecovery(slog.New(slog.NewTextHandler(io.Discard, nil))),
		}
		gen := p.Attach()
		for line := range strings.SplitSeq(script, "\n") {
			switch {
			case line == "r":
				gen = p.Attach()
			case strings.HasPrefix(line, "c "):
				before := len(written)
				_ = p.WriteToAgent(gen, []byte(line[2:]))
				if json.Valid([]byte(line[2:])) {
					for _, w := range written[before:] {
						if !json.Valid(bytes.TrimSpace(w)) {
							t.Fatalf("client frame %q reached the agent as %q", line[2:], w)
						}
					}
				}
			default:
				p.handleStdoutLine(line)
			}
		}
	})
}

func mustObject(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		t.Fatalf("not a JSON object: %.200s (%v)", raw, err)
	}
	return m
}

// sameExcept fails unless before and after hold the same members, by JSON
// value, other than the skipped keys.
func sameExcept(t *testing.T, stage string, before, after map[string]json.RawMessage, skip ...string) {
	t.Helper()
	before, after = maps.Clone(before), maps.Clone(after)
	for _, k := range skip {
		delete(before, k)
		delete(after, k)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after))) {
		t.Fatalf("%s changed the members: %v -> %v", stage, slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	}
	for k, v := range before {
		if !jsonEqual(v, after[k]) {
			t.Fatalf("%s changed %q: %.200s -> %.200s", stage, k, v, after[k])
		}
	}
}

func jsonEqual(a, b []byte) bool {
	decode := func(raw []byte) (any, error) {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var v any
		return v, dec.Decode(&v)
	}
	va, errA := decode(a)
	vb, errB := decode(b)
	return errA == nil && errB == nil && reflect.DeepEqual(va, vb)
}

func longestString(v any) int {
	n := 0
	switch t := v.(type) {
	case string:
		n = len(t)
	case []any:
		for _, e := range t {
			n = max(n, longestString(e))
		}
	case map[string]any:
		for _, e := range t {
			n = max(n, longestString(e))
		}
	}
	return n
}
