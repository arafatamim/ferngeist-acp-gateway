package push

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSummaryBodyIsOneCappedLine(t *testing.T) {
	if got := SummaryBody(" The tests\n\tpass. "); got != "The tests pass." {
		t.Fatalf("SummaryBody = %q, want one trimmed line", got)
	}
	exact := strings.Repeat("é", 120)
	if got := SummaryBody(exact); got != exact {
		t.Fatalf("SummaryBody shortened a 120-character summary to %q", got)
	}
	got := SummaryBody(exact + "é")
	if utf8.RuneCountInString(got) != 120 || !strings.HasSuffix(got, "é…") || !utf8.ValidString(got) {
		t.Fatalf("SummaryBody = %q, want 119 characters and an ellipsis", got)
	}
}

func TestTitleWithoutRequestAtAnyCut(t *testing.T) {
	full := "Fix login\n" + SummaryRequest
	for cut := len("Fix login\n<f"); cut < len(full); cut++ {
		for _, ellipsis := range []string{"", "…", "..."} {
			if got := TitleWithoutRequest(full[:cut] + ellipsis); got != "Fix login" {
				t.Fatalf("cut at %d%s: title = %q", cut, ellipsis, got)
			}
		}
	}
	if got := TitleWithoutRequest(full); got != "Fix login" {
		t.Fatalf("title with the whole request = %q", got)
	}
	for _, title := range []string{"", "Fix a < b", "Use <form> tags...", "Wait…"} {
		if got := TitleWithoutRequest(title); got != title {
			t.Fatalf("TitleWithoutRequest(%q) = %q, want it unchanged", title, got)
		}
	}
	if got := TitleWithoutRequest(SummaryRequest); got != "" {
		t.Fatalf("a title that is only the request became %q, want empty", got)
	}
}
