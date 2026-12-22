package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/coder/acp-go-sdk"
)

// bulkyStringCap is the longest payload a forwarded update carries inline when
// it has a cheaper form. Agents put bulky results in session updates: Codex
// sends every generated image's base64 in a tool call's content and again in
// its rawOutput, so one image call was an ~8 MB frame and a long image session
// replayed ~90 MB on session/load, more than a phone could receive in time.
const bulkyStringCap = 64 << 10 // 64 KiB

// slimBulkyUpdate is the bulky-update stage: before a session/update is
// buffered or forwarded, an inline image the agent also saved to a host file
// becomes a resource_link to that file, and long strings in a tool call's
// rawOutput become size placeholders. The client renders content and fetches
// linked files through /v1/files; rawOutput is only a debugging view. Every
// other frame, and an update with nothing to slim, keeps its exact bytes.
func (p *StdioPump) slimBulkyUpdate(f *frame) {
	if len(f.raw) <= bulkyStringCap || f.probe.Method != "session/update" || f.probe.Params == nil || f.probe.Params.Update == nil {
		return
	}
	d := f.probe.Params.Update.Discriminator
	out, ok := slimUpdateFrame(f.raw, d == "tool_call" || d == "tool_call_update")
	if !ok {
		return
	}
	f.replaceBody(out)
}

// slimUpdateFrame rewrites params.update of a session/update frame; ok is false
// when the frame has nothing to slim.
func slimUpdateFrame(raw []byte, toolCall bool) (_ []byte, ok bool) {
	return rewriteUpdate(raw, func(update map[string]json.RawMessage) bool {
		changed := false
		if content, linked := linkSavedImages(update["content"]); linked {
			update["content"], changed = content, true
		}
		if toolCall {
			if rawOutput, elided := elideLongStrings(update["rawOutput"]); elided {
				update["rawOutput"], changed = rawOutput, true
			}
		}
		return changed
	})
}

// rewriteUpdate lets edit change params.update of a session/update frame; ok is
// false when the frame has no object update or edit reports no change.
func rewriteUpdate(raw []byte, edit func(update map[string]json.RawMessage) bool) (_ []byte, ok bool) {
	var msg, params, update map[string]json.RawMessage
	if json.Unmarshal(raw, &msg) != nil || json.Unmarshal(msg["params"], &params) != nil || json.Unmarshal(params["update"], &update) != nil {
		return nil, false
	}
	if update == nil || !edit(update) {
		return nil, false
	}
	var err error
	if params["update"], err = json.Marshal(update); err != nil {
		return nil, false
	}
	if msg["params"], err = json.Marshal(params); err != nil {
		return nil, false
	}
	out, err := json.Marshal(msg)
	return out, err == nil
}

// linkSavedImages swaps saved images in an update's content: a single block
// (message chunks) or a tool call's list of {"type":"content"} items.
func linkSavedImages(content json.RawMessage) (_ json.RawMessage, linked bool) {
	if len(content) <= bulkyStringCap {
		return nil, false
	}
	if content[0] != '[' {
		return linkSavedImage(content)
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(content, &items) != nil {
		return nil, false
	}
	for _, item := range items {
		if string(item["type"]) != `"content"` {
			continue
		}
		if block, ok := linkSavedImage(item["content"]); ok {
			item["content"], linked = block, true
		}
	}
	if !linked {
		return nil, false
	}
	out, err := json.Marshal(items)
	return out, err == nil
}

// linkSavedImage returns a resource_link for a large image block whose uri
// names a regular file on this host; the agent saved the image there, so the
// client can fetch it instead of receiving it inline.
func linkSavedImage(block json.RawMessage) (json.RawMessage, bool) {
	var img acp.ContentBlockImage
	if len(block) <= bulkyStringCap || json.Unmarshal(block, &img) != nil || img.Type != "image" || len(img.Data) <= bulkyStringCap || img.Uri == nil {
		return nil, false
	}
	path := hostPath(*img.Uri)
	info, err := os.Stat(path)
	if path == "" || err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	size := info.Size()
	link := acp.ContentBlockResourceLink{
		Meta:        img.Meta,
		Annotations: img.Annotations,
		MimeType:    &img.MimeType,
		Name:        filepath.Base(path),
		Size:        &size,
		Type:        "resource_link",
		Uri:         (&url.URL{Scheme: "file", Path: urlPath(path)}).String(),
	}
	out, err := json.Marshal(link)
	return out, err == nil
}

// hostPath is the clean absolute host path a uri names (a bare path, as Codex
// sends, or a file: URI), or "" when it names none.
func hostPath(uri string) string {
	if strings.HasPrefix(uri, "file:") {
		u, err := url.Parse(uri)
		if err != nil {
			return ""
		}
		uri = filepath.FromSlash(strings.TrimPrefix(u.Path, "/"))
		if !filepath.IsAbs(uri) {
			uri = string(filepath.Separator) + uri
		}
	}
	if !filepath.IsAbs(uri) || filepath.Clean(uri) != uri {
		return ""
	}
	return uri
}

// urlPath is path as a file URL path: slash-separated, rooted ("/C:/..." on Windows).
func urlPath(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// elideLongStrings replaces every string longer than bulkyStringCap inside a
// tool call's rawOutput with a size placeholder.
func elideLongStrings(rawOutput json.RawMessage) (_ json.RawMessage, elided bool) {
	if len(rawOutput) <= bulkyStringCap {
		return nil, false
	}
	// rawOutput is whatever JSON the agent chose; UseNumber keeps its numbers exact.
	dec := json.NewDecoder(bytes.NewReader(rawOutput))
	dec.UseNumber()
	var value any
	if dec.Decode(&value) != nil {
		return nil, false
	}
	out, err := json.Marshal(elideValue(value))
	return out, err == nil
}

func elideValue(v any) any {
	switch t := v.(type) {
	case string:
		if len(t) > bulkyStringCap {
			return fmt.Sprintf("[%d bytes elided by gateway]", len(t))
		}
	case []any:
		for i := range t {
			t[i] = elideValue(t[i])
		}
	case map[string]any:
		for k := range t {
			t[k] = elideValue(t[k])
		}
	}
	return v
}
