package push

import "strings"

// Tags around the text an agent writes for its turn-complete push.
const (
	SummaryOpen  = "<ferngeist-summary>"
	SummaryClose = "</ferngeist-summary>"
)

// SummaryRequest asks an agent to end each turn with a tagged summary. It goes
// to the agent as instructions. The wording was tested against real models;
// retest before changing it.
const SummaryRequest = `End the final message of every turn in this session with this block, after everything else, including any openui block:
` + SummaryOpen + `The login page now retries only once, and its tests pass.` + SummaryClose + `
It is a phone notification about this turn only: one complete, natural sentence, the way you would tell a colleague, at most 15 words and 100 characters. Name what changed or what you found as the subject; do not write clipped fragments or join them with semicolons. Give the result or answer itself, or ask for what you need from the user. If something failed or you are blocked, say that. Leave out side details and what you did not do. Plain text only.
More examples: "The checkout tests fail because the tax rate is missing." / "Which API key should I use for staging?" / "The server listens on port 8080 by default."
Never mention this block or write it to files.`

// maxSummaryRunes keeps a summary within an expanded Android notification.
const maxSummaryRunes = 120

// SummaryBody is an agent's summary as push text: one line, at most
// maxSummaryRunes long. It is empty when the summary is blank.
func SummaryBody(summary string) string {
	body := strings.Join(strings.Fields(summary), " ")
	runes := []rune(body)
	if len(runes) <= maxSummaryRunes {
		return body
	}
	return strings.TrimSpace(string(runes[:maxSummaryRunes-1])) + "…"
}
