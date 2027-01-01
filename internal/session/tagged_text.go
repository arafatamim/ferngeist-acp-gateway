package session

import (
	"encoding/json"
	"strings"
)

// This file removes tagged blocks from streamed message text. A tag can be
// split across chunks anywhere, so text that may belong to one waits here.

// chunkPiece is part of one message chunk's text.
type chunkPiece struct {
	src   *frame
	text  string
	whole int // length of the chunk's full text
}

// frame is the piece as a chunk of its own, with its source's metadata; a
// chunk that was not split keeps its exact bytes.
func (c chunkPiece) frame() *frame {
	if len(c.text) == c.whole {
		return c.src
	}
	raw, ok := rewriteUpdate(c.src.raw, func(update map[string]json.RawMessage) bool {
		var content map[string]json.RawMessage
		if json.Unmarshal(update["content"], &content) != nil {
			return false
		}
		content["text"], _ = json.Marshal(c.text)    // a string always marshals
		update["content"], _ = json.Marshal(content) // decoded RawMessages remain valid JSON
		return true
	})
	if !ok {
		return c.src // unreachable: the chunk's text was read from this content
	}
	f := *c.src
	f.replaceBody(raw)
	return &f
}

func pieceFrames(pieces []chunkPiece) []*frame {
	frames := make([]*frame, 0, len(pieces)+1) // +1: callers append the current frame
	for _, piece := range pieces {
		frames = append(frames, piece.frame())
	}
	return frames
}

// tagFilter removes open…close blocks from one stream of message chunks.
type tagFilter struct {
	open, close string
	// limit is the longest block removed; a longer one is ordinary text.
	limit int
	// anywhere removes a block wherever it stands. Otherwise a block stays only
	// when it was quoted: see quotedBy.
	anywhere bool

	held      []chunkPiece
	text      string // the held pieces' text, starting at a possible tag
	closed    bool   // text is one complete block, waiting for the message to end
	removed   string // content of the last block removed before the message ended
	messageID string
}

// push adds a chunk's text and returns the text that can be sent on.
func (t *tagFilter) push(src *frame, text string) []chunkPiece {
	t.held = append(t.held, chunkPiece{src: src, text: text, whole: len(text)})
	t.text += text
	t.closed = false
	var out []chunkPiece
	for {
		start, size := t.scan()
		out = t.take(start, out)
		switch {
		case size == 0 && len(t.text) <= t.limit:
			return out
		case size == 0 || size > t.limit:
			out = t.take(len(t.open), out)
		case t.anywhere:
			t.take(size, nil)
		default:
			switch quoted, known := quotedBy(t.text[size:]); {
			case !known:
				t.closed = strings.TrimSpace(t.text[size:]) == ""
				return out
			case quoted:
				out = t.take(size, out)
			default:
				t.removed = t.body()
				t.take(size, nil)
			}
		}
	}
}

// quotedBy reports whether the text after a block shows the agent quoted it:
// the block's line goes on, or a code fence closes around it. Anything else on
// later lines, such as a chart or a file link, leaves it the agent's summary.
// known is false until enough text has arrived to tell.
func quotedBy(after string) (quoted, known bool) {
	rest := strings.TrimLeft(after, " \t\r")
	if rest == "" {
		return false, false
	}
	if rest[0] != '\n' {
		return true, true
	}
	next := strings.TrimLeft(rest, " \t\r\n")
	tail := strings.TrimLeft(next, "`")
	if tail == "" {
		return false, false
	}
	// A closing fence has no info string; an opening one usually does.
	return len(next)-len(tail) >= 3 && strings.ContainsRune(" \t\r\n", rune(tail[0])), true
}

// body is the content of the complete block that starts text.
func (t *tagFilter) body() string {
	body, _, _ := strings.Cut(t.text[len(t.open):], t.close)
	return body
}

// scan returns where the next block starts in text and its size, 0 while it is
// incomplete. Without a block, start is where a partial opening tag begins.
func (t *tagFilter) scan() (start, size int) {
	start = strings.Index(t.text, t.open)
	if start < 0 {
		return partialSuffix(t.text, t.open), 0
	}
	start += len(t.open)
	body, _, complete := strings.Cut(t.text[start:], t.close)
	// An opening tag inside the body starts the real block; the one before it
	// was only mentioned.
	if again := strings.LastIndex(body, t.open); again >= 0 {
		again += len(t.open)
		start, body = start+again, body[again:]
	}
	start -= len(t.open)
	if !complete {
		return start, 0
	}
	return start, len(t.open) + len(body) + len(t.close)
}

// partialSuffix returns where the longest suffix of text that begins tag
// starts, or len(text).
func partialSuffix(text, tag string) int {
	for n := min(len(text), len(tag)-1); n > 0; n-- {
		if strings.HasSuffix(text, tag[:n]) {
			return len(text) - n
		}
	}
	return len(text)
}

// take moves the first n bytes of the held text onto out, joining the parts of
// one chunk again.
func (t *tagFilter) take(n int, out []chunkPiece) []chunkPiece {
	t.text = t.text[n:]
	for n > 0 {
		piece := t.held[0]
		size := min(n, len(piece.text))
		n -= size
		if t.held[0].text = piece.text[size:]; t.held[0].text == "" {
			t.held = t.held[1:]
		}
		piece.text = piece.text[:size]
		if last := len(out) - 1; last >= 0 && out[last].src == piece.src {
			out[last].text += piece.text
			continue
		}
		out = append(out, piece)
	}
	return out
}

// finish ends the message. It returns the text still to be sent and the content
// of the message's last removed block. A block the turn's end cut off is
// dropped.
func (t *tagFilter) finish(turnEnd bool) (out []chunkPiece, content string) {
	content = t.removed
	_, size := t.scan()
	switch {
	case t.closed:
		content = t.body()
	case turnEnd && !t.anywhere && size == 0 && strings.HasPrefix(t.text, t.open):
	default:
		out = t.take(len(t.text), nil)
	}
	t.held, t.text, t.closed, t.removed, t.messageID = nil, "", false, "", ""
	return out, content
}
