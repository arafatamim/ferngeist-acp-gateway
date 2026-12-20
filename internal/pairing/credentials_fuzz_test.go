package pairing

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/storage"
)

// FuzzCredentialLifecycleMatchesModel drives the credential lifecycle (issue,
// validate, refresh with a live or rotated-away token, revoke, restart, and
// time passing) against a model of which tokens a client may still use:
//   - Validate accepts only a device's live token, and only until it expires;
//   - Refresh accepts a live token until the grace period ends, or a rotated-away
//     token until its overlap ends, and the token it returns validates;
//   - a revoked device's tokens never work again;
//   - a restart keeps every live token and the one rotated-away token the store
//     records per device.
//
// The first byte picks the production default grace period or none (an
// operator setting). The service reads time.Now, so the bubble's fake clock
// drives expiry.
func FuzzCredentialLifecycleMatchesModel(f *testing.F) {
	f.Add([]byte{0, 0, 0, 2, 0, 1, 0, 1, 1})             // refresh, then old and new token
	f.Add([]byte{0, 0, 0, 2, 0, 5, 0, 2, 0, 1, 1})       // refresh, restart, retry with the old token
	f.Add([]byte{0, 0, 0, 4, 4, 2, 0, 4, 6, 2, 1})       // expire, refresh within grace, then past it
	f.Add([]byte{0, 0, 0, 2, 0, 3, 0, 2, 0, 1, 1, 5, 0}) // revoke after a refresh
	f.Add([]byte{0, 0, 0, 2, 0, 4, 4, 2, 0, 5, 0, 2, 0}) // retired token after expiry and restart
	f.Add([]byte{1, 0, 0, 4, 4, 2, 0, 1, 0})             // no grace: expired tokens are gone
	f.Add([]byte{0, 0, 0, 4, 6, 4, 6, 2, 0})             // refresh long after the grace period
	f.Fuzz(func(t *testing.T, ops []byte) {
		synctest.Test(t, func(t *testing.T) {
			type device struct {
				id        string
				live      string
				expires   time.Time
				known     bool // the service still holds the live token's secret (not after a restart)
				revoked   bool
				storeTok  string // the rotated-away token the store keeps
				storeTill time.Time
			}
			type retired struct {
				dev   *device
				until time.Time
			}
			store, err := storage.Open(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			opts := Options{GracePeriod: defaultGracePeriod}
			if len(ops) > 0 && ops[0]&1 == 1 {
				opts.GracePeriod = 0
			}
			ops = ops[min(1, len(ops)):]
			svc := NewServiceWithOptions(logger, store, opts)
			var devices []*device
			var tokens []string             // every token ever issued, in order
			owner := map[string]*device{}   // token -> device it was issued to
			rotated := map[string]retired{} // rotated-away tokens the service holds
			pick := func(arg int) string { return tokens[arg%len(tokens)] }
			alive := func(d *device, now time.Time) bool {
				return !d.revoked && !now.After(d.expires.Add(opts.GracePeriod))
			}
			for i := 0; i+1 < len(ops); i += 2 {
				op, arg := ops[i]%6, int(ops[i+1])
				now := time.Now().UTC()
				switch op {
				case 0: // a device pairs
					c, err := svc.ProvisionDevice("phone", "key")
					if err != nil {
						t.Fatalf("ProvisionDevice: %v", err)
					}
					d := &device{id: c.DeviceID, live: c.Token, expires: c.ExpiresAt, known: true}
					devices = append(devices, d)
					tokens = append(tokens, c.Token)
					owner[c.Token] = d
				case 1: // a request authenticates with a token
					if len(tokens) == 0 {
						continue
					}
					tok := pick(arg)
					d := owner[tok]
					want := tok == d.live && !d.revoked && !now.After(d.expires)
					c, err := svc.ValidateCredential(tok)
					if (err == nil) != want || (err == nil && c.DeviceID != d.id) {
						t.Fatalf("ValidateCredential(token %d of %s) = %s, %v; want ok=%v", arg%len(tokens), d.id, c.DeviceID, err, want)
					}
				case 2: // the client refreshes with a token
					if len(tokens) == 0 {
						continue
					}
					tok := pick(arg)
					d := owner[tok]
					r, viaRetired := rotated[tok]
					viaRetired = viaRetired && r.dev == d && !now.After(r.until)
					want := alive(d, now) && (tok == d.live || viaRetired)
					c, err := svc.RefreshCredential(tok)
					if (err == nil) != want {
						t.Fatalf("RefreshCredential(token %d of %s) = %v; want ok=%v", arg%len(tokens), d.id, err, want)
					}
					if err != nil {
						continue
					}
					if c.DeviceID != d.id {
						t.Fatalf("refresh of %s returned device %s", d.id, c.DeviceID)
					}
					if tok != d.live && d.known && now.Before(d.expires) {
						if c.Token != d.live {
							t.Fatal("refresh with a rotated-away token did not hand back the live one")
						}
						continue
					}
					if tok != d.live {
						d.storeTok, d.storeTill = tok, r.until // the token the client holds survives a restart
					} else {
						d.storeTok, d.storeTill = d.live, now.Add(defaultRotationOverlap)
					}
					rotated[d.live] = retired{d, now.Add(defaultRotationOverlap)}
					d.live, d.expires, d.known = c.Token, c.ExpiresAt, true
					tokens = append(tokens, c.Token)
					owner[c.Token] = d
					if v, err := svc.ValidateCredential(c.Token); err != nil || v.DeviceID != d.id {
						t.Fatalf("refreshed token does not validate: %v", err)
					}
				case 3: // the device is revoked
					if len(devices) == 0 {
						continue
					}
					d := devices[arg%len(devices)]
					_, _ = svc.RevokeDevice(d.id)
					d.revoked = true
				case 4: // time passes
					time.Sleep([]time.Duration{time.Minute, time.Hour, 23 * time.Hour, 47 * time.Hour, 8 * 24 * time.Hour, 30 * 24 * time.Hour, 89 * 24 * time.Hour}[arg%7] + time.Duration(arg)*time.Second)
				case 5: // the gateway restarts
					svc = NewServiceWithOptions(logger, store, opts)
					clear(rotated)
					for _, d := range devices {
						d.known = false
						if d.storeTok != "" && now.Before(d.storeTill) {
							rotated[d.storeTok] = retired{d, d.storeTill}
						}
					}
				}
			}
		})
	})
}
