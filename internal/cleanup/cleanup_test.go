package cleanup

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestPeriodicHandlersRunEveryIntervalUntilStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runner Runner
		var first, second int
		runner.Periodically(func() { first++ })
		runner.Periodically(func() { second++ })
		stop := runner.Start(t.Context())

		time.Sleep(2*Interval + time.Second)
		stop()
		time.Sleep(Interval)

		if first != 2 || second != 2 {
			t.Fatalf("handlers ran %d and %d times, want 2 each", first, second)
		}
	})
}

func TestStartupHandlersRunOnceInRegistrationOrder(t *testing.T) {
	var runner Runner
	var ran []string
	runner.OnStartup(func(context.Context) { ran = append(ran, "first") })
	runner.OnStartup(func(context.Context) { ran = append(ran, "second") })

	runner.RunStartup(t.Context())

	if want := []string{"first", "second"}; !slices.Equal(ran, want) {
		t.Fatalf("ran %v, want %v", ran, want)
	}
}
