package api

import (
	"net/url"
	"testing"
)

// FuzzSanitizeRawQueryRedactsEverySensitiveValue checks the log redaction
// contract: whatever the query, the logged form names no sensitive value.
func FuzzSanitizeRawQueryRedactsEverySensitiveValue(f *testing.F) {
	for _, seed := range []string{
		"token=abc", "access_token=a&path=/etc/x&x=1", "TOKEN=a&Token=b", "%74oken=a", "token=a;b=c",
		"acpSessionId=s&acpsessionid=t", "+token+=a", "token", "path=%zz", "a=1&&token=x&",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		out := sanitizeRawQuery(raw)
		if out == "redacted" {
			return
		}
		logged, err := url.ParseQuery(out)
		if err != nil {
			t.Fatalf("sanitizeRawQuery(%q) = %q, which does not parse: %v", raw, out, err)
		}
		for key, values := range logged {
			if !isSensitiveQueryKey(key) {
				continue
			}
			for _, v := range values {
				if v != "redacted" {
					t.Fatalf("sanitizeRawQuery(%q) logs %s=%q", raw, key, v)
				}
			}
		}
	})
}
