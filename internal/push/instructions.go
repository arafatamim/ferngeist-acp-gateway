package push

import "strings"

// Tags around the text Ferngeist adds for an agent to read, whether the gateway
// or a client wrote it. The gateway removes every such block from what it sends
// to clients.
const (
	InstructionsOpen  = "<ferngeist-instructions>"
	InstructionsClose = "</ferngeist-instructions>"
)

// Instructions is body as a tagged block.
func Instructions(body string) string {
	return InstructionsOpen + "\n" + body + "\n" + InstructionsClose
}

// TitleWithoutInstructions removes instruction blocks from a chat title an
// agent made out of its first prompt, which it may have cut anywhere.
func TitleWithoutInstructions(title string) string {
	unclosed := strings.TrimSuffix(InstructionsOpen, ">")
	for {
		before, rest, found := strings.Cut(title, unclosed)
		if !found {
			break
		}
		_, after, _ := strings.Cut(rest, InstructionsClose)
		title = strings.TrimSpace(before + after)
	}
	// Cut inside the opening tag. A lone "<" is left: it may be the user's.
	cut := strings.TrimRight(title, ".… ")
	if i := strings.LastIndexByte(cut, '<'); i >= 0 && len(cut)-i > 1 && strings.HasPrefix(unclosed, cut[i:]) {
		return strings.TrimSpace(title[:i])
	}
	return title
}
