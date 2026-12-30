package daemon

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestCleanupSweepsEveryIntervalUntilStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var first, second int
		stop := startCleanup(t.Context(), func() { first++ }, func() { second++ })

		time.Sleep(2*cleanupInterval + time.Second)
		stop()
		time.Sleep(cleanupInterval)

		if first != 2 || second != 2 {
			t.Fatalf("sweeps ran %d and %d times, want 2 each", first, second)
		}
	})
}
