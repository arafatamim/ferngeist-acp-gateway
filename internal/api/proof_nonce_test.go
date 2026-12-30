package api

import (
	"strconv"
	"testing"
	"time"
)

// A device flooding proofs must not evict another device's live nonce (its
// captured request would then replay), and is itself refused at its cap until
// its own nonces expire.
func TestProofNonceFloodStallsOnlyTheFloodingDevice(t *testing.T) {
	tracker := newProofNonceTracker()
	t0 := time.Unix(1_800_000_000, 0)
	if fresh, _ := tracker.use("victim", "n1", t0); !fresh {
		t.Fatal("victim's first nonce refused")
	}
	for i := range maxProofNoncesPerDevice {
		if fresh, full := tracker.use("flooder", strconv.Itoa(i), t0.Add(time.Second)); !fresh || full {
			t.Fatalf("flooder nonce %d refused below its cap", i)
		}
	}
	later := t0.Add(61 * time.Second)
	tracker.sweep(later)
	if _, full := tracker.use("flooder", "one-more", later); !full {
		t.Fatal("flooder past its cap was not refused")
	}
	if fresh, _ := tracker.use("victim", "n1", later); fresh {
		t.Fatal("victim's live nonce was evicted: its request replays")
	}
	if fresh, full := tracker.use("victim", "n2", later); !fresh || full {
		t.Fatal("victim stalled by another device's flood")
	}
	afterWindow := t0.Add(time.Second + proofReplayWindow)
	if fresh, full := tracker.use("flooder", "one-more", afterWindow); !fresh || full {
		t.Fatal("flooder still refused after its nonces expired")
	}
}
