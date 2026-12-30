package api

import (
	"fmt"
	"testing"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/config"
)

func testRateLimiterConfig() config.Config {
	return config.Config{
		PairingBurstPerIP:     2,
		PairingBurstGlobal:    10000,
		PairingStartRefill:    time.Second,
		PairingCompleteRefill: time.Second,
		ListenAddr:            "127.0.0.1:0",
	}
}

// TestStaleIPBucketsAreSwept fails while per-IP buckets are never evicted:
// two IPs seen minutes apart must not both occupy the map.
func TestStaleIPBucketsAreSwept(t *testing.T) {
	l := newPairingRateLimiter(testRateLimiterConfig())
	t0 := time.Now().UTC()
	if !l.allow("10.0.0.1", true, t0) {
		t.Fatal("first allow = false, want true")
	}
	if got := len(l.ipStartBuckets); got != 1 {
		t.Fatalf("len(ipStartBuckets) = %d, want 1", got)
	}
	// Idle far past the full-refill window (2 tokens x 1s): a sweep must drop
	// the stale entry.
	later := t0.Add(2 * time.Minute)
	l.sweep(later)
	if !l.allow("10.0.0.2", true, later) {
		t.Fatal("second allow = false, want true")
	}
	if got := len(l.ipStartBuckets); got != 1 {
		t.Fatalf("len(ipStartBuckets) = %d after sweep, want 1 (stale entry evicted)", got)
	}
}

// TestStaleCompleteBucketsAreSwept covers the /pair/complete map symmetrically.
func TestStaleCompleteBucketsAreSwept(t *testing.T) {
	l := newPairingRateLimiter(testRateLimiterConfig())
	t0 := time.Now().UTC()
	if !l.allow("10.0.0.1", false, t0) {
		t.Fatal("first allow = false, want true")
	}
	later := t0.Add(2 * time.Minute)
	l.sweep(later)
	if !l.allow("10.0.0.2", false, later) {
		t.Fatal("second allow = false, want true")
	}
	if got := len(l.ipDoneBuckets); got != 1 {
		t.Fatalf("len(ipDoneBuckets) = %d after sweep, want 1 (stale entry evicted)", got)
	}
}

// A lockout that ran out is dropped; a key still counting failures is not, or
// sweeping would reset an attacker's count.
func TestPairingAttemptSweepKeepsCountingKeys(t *testing.T) {
	tracker := newPairingAttemptTracker(config.Config{PairingMaxAttempts: 2, PairingLockoutWindow: time.Minute})
	t0 := time.Now().UTC()
	tracker.recordFailure("locked", "", t0)
	tracker.recordFailure("locked", "", t0)
	tracker.recordFailure("counting", "", t0)

	tracker.sweep(t0.Add(2 * time.Minute))

	if _, ok := tracker.ipAttempts["locked"]; ok {
		t.Error("expired lockout survived the sweep")
	}
	if _, ok := tracker.ipAttempts["counting"]; !ok {
		t.Error("failure count was swept")
	}
}

// TestEvictedBucketComesBackFull verifies eviction is rate-limit neutral: an
// idle bucket would have refilled to capacity anyway, so a returning IP must
// get a full burst after its entry was swept.
func TestEvictedBucketComesBackFull(t *testing.T) {
	l := newPairingRateLimiter(testRateLimiterConfig())
	t0 := time.Now().UTC()
	for i := 0; i < 2; i++ {
		if !l.allow("10.0.0.1", true, t0) {
			t.Fatalf("burst request %d should be allowed", i+1)
		}
	}
	if l.allow("10.0.0.1", true, t0) {
		t.Fatal("third immediate request should be rate-limited")
	}
	later := t0.Add(2 * time.Minute)
	if !l.allow("10.0.0.1", true, later) {
		t.Fatal("returning IP after idle window should get a fresh burst")
	}
}

// TestIPBucketCountIsCapped bounds memory under a distinct-IP flood inside a
// single sweep window (all entries fresh, so sweeping alone cannot help).
func TestIPBucketCountIsCapped(t *testing.T) {
	l := newPairingRateLimiter(testRateLimiterConfig())
	t0 := time.Now().UTC()
	total := pairingMaxIPBuckets + 500
	for i := 0; i < total; i++ {
		l.allow(fmt.Sprintf("10.1.%d.%d", i>>8, i&0xff), true, t0)
		l.allow(fmt.Sprintf("10.1.%d.%d", i>>8, i&0xff), false, t0)
	}
	if got := len(l.ipStartBuckets); got > pairingMaxIPBuckets {
		t.Fatalf("len(ipStartBuckets) = %d, want <= %d", got, pairingMaxIPBuckets)
	}
	if got := len(l.ipDoneBuckets); got > pairingMaxIPBuckets {
		t.Fatalf("len(ipDoneBuckets) = %d, want <= %d", got, pairingMaxIPBuckets)
	}
}
