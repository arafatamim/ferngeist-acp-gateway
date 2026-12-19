package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// TestClientReceivesToolCallWithLongRawOutputStringsElided guards the replay
// size fix: Codex sends each generated image as base64 in both content and
// rawOutput. The client must get content intact and rawOutput with only its
// long strings replaced, while other frames reach it byte for byte.
func TestClientReceivesToolCallWithLongRawOutputStringsElided(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		link := newClientLink(t, ctx, nil)

		image := strings.Repeat("iVBORw0KGgo", 20_000) // 220 KB of base64
		imageCall := fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"ig_1","title":"Image generation","content":[{"type":"content","content":{"type":"image","mimeType":"image/png","data":%q}}],"rawOutput":{"result":%q,"seed":12345678901234567890,"status":"completed"}}}}`, image, image)
		smallCall := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"t2","rawOutput":{"stdout":"ok"}}}}`
		longText := fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}}}}`, image)
		go func() { _, _ = link.agent.Write([]byte(imageCall + "\n" + smallCall + "\n" + longText + "\n")) }()

		var got struct {
			Params struct {
				Update struct {
					Content []struct {
						Content struct {
							Data string `json:"data"`
						} `json:"content"`
					} `json:"content"`
					RawOutput struct {
						Result string      `json:"result"`
						Seed   json.Number `json:"seed"`
						Status string      `json:"status"`
					} `json:"rawOutput"`
				} `json:"update"`
			} `json:"params"`
		}
		dec := json.NewDecoder(strings.NewReader(readFrame(t, ctx, link)))
		dec.UseNumber()
		if err := dec.Decode(&got); err != nil {
			t.Fatalf("decode forwarded image call: %v", err)
		}
		u := got.Params.Update
		if len(u.Content) != 1 || u.Content[0].Content.Data != image {
			t.Fatal("content image data was not forwarded intact")
		}
		if want := fmt.Sprintf("[%d bytes elided by gateway]", len(image)); u.RawOutput.Result != want {
			t.Fatalf("rawOutput.result = %.60q, want %q", u.RawOutput.Result, want)
		}
		if u.RawOutput.Seed != "12345678901234567890" || u.RawOutput.Status != "completed" {
			t.Fatalf("rawOutput lost its other fields: seed=%s status=%q", u.RawOutput.Seed, u.RawOutput.Status)
		}
		if b := readFrame(t, ctx, link); b != smallCall {
			t.Fatalf("small tool call changed in transit: %s", b)
		}
		if b := readFrame(t, ctx, link); b != longText {
			t.Fatal("a long agent message chunk changed in transit")
		}
	})
}

func readFrame(t *testing.T, ctx context.Context, link clientLink) string {
	t.Helper()
	_, b, err := link.client.Read(ctx)
	if err != nil {
		t.Fatalf("client read: %v", err)
	}
	return string(b)
}

// TestClientReceivesSavedImagesAsLinksToTheirFiles guards the replay size fix
// for images: an image the agent also saved to a host file reaches the client
// as a resource_link to that file (fetched on view through /v1/files), not as
// base64. An image whose file is gone stays inline, so nothing is lost.
func TestClientReceivesSavedImagesAsLinksToTheirFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		link := newClientLink(t, ctx, nil)

		image := strings.Repeat("iVBORw0KGgo", 20_000) // 220 KB of base64
		saved := filepath.Join(t.TempDir(), "exec-1.png")
		if err := os.WriteFile(saved, []byte("png bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		gone := filepath.Join(t.TempDir(), "deleted.png")
		toolCall := fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"ig_1","content":[{"type":"content","content":{"type":"text","text":"prompt"}},{"type":"content","content":{"type":"image","mimeType":"image/png","data":%q,"uri":%q}},{"type":"content","content":{"type":"image","mimeType":"image/png","data":%q,"uri":%q}}]}}}`, image, saved, image, gone)
		chunk := fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"image","mimeType":"image/png","data":%q,"uri":%q}}}}`, image, saved)
		go func() { _, _ = link.agent.Write([]byte(toolCall + "\n" + chunk + "\n")) }()

		type block struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			URI      string `json:"uri"`
			Name     string `json:"name"`
			MimeType string `json:"mimeType"`
			Size     int64  `json:"size"`
		}
		var call struct {
			Params struct {
				Update struct {
					Content []struct {
						Content block `json:"content"`
					} `json:"content"`
				} `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(readFrame(t, ctx, link)), &call); err != nil {
			t.Fatalf("decode forwarded tool call: %v", err)
		}
		c := call.Params.Update.Content
		want := block{Type: "resource_link", URI: "file://" + filepath.ToSlash(saved), Name: "exec-1.png", MimeType: "image/png", Size: int64(len("png bytes"))}
		if len(c) != 3 || c[0].Content.Text != "prompt" || c[1].Content != want {
			got := make([]string, len(c))
			for i, item := range c {
				got[i] = fmt.Sprintf("%s(uri=%q, %d data bytes)", item.Content.Type, item.Content.URI, len(item.Content.Data))
			}
			t.Fatalf("tool call content = %v, want the text kept and the saved image as %+v", got, want)
		}
		if c[2].Content.Type != "image" || c[2].Content.Data != image {
			t.Fatalf("an image whose file is gone must stay inline, got type %q with %d bytes", c[2].Content.Type, len(c[2].Content.Data))
		}

		var msg struct {
			Params struct {
				Update struct {
					Content block `json:"content"`
				} `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(readFrame(t, ctx, link)), &msg); err != nil {
			t.Fatalf("decode forwarded message chunk: %v", err)
		}
		if got := msg.Params.Update.Content; got != want {
			t.Fatalf("message chunk content = %s(uri=%q, %d data bytes), want %+v", got.Type, got.URI, len(got.Data), want)
		}
	})
}
