package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/acquire"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/storage"
	"github.com/arafatamim/ferngeist-acp-gateway/internal/workspace"
)

// All routine cleanup runs from this file: each owner exposes what it can drop,
// and only the daemon decides when.

// cleanupInterval is how often the running daemon sweeps expired state.
const cleanupInterval = 30 * time.Second

// cleanUpOnStartup clears what the previous daemon left behind. It runs before
// any agent launches: a running agent may still load files from its install.
func cleanUpOnStartup(ctx context.Context, store *storage.SQLiteStore, installer *acquire.Installer, logger *slog.Logger) {
	// Reconcile sessions orphaned by a previous shutdown.
	// Any session that was active or disconnected at shutdown is now stale
	// since its backing process no longer exists.
	if err := store.ReconcileSessionsOnStartup(ctx); err != nil {
		logger.Warn("failed to reconcile stale sessions on startup", slog.String("error", err.Error()))
	}
	installer.PruneNpm()
	installer.PruneBinaries()
	workspace.New(func() *storage.SQLiteStore { return store }, logger, time.Now, nil).Prune(ctx)
}

// startCleanup runs every sweep each cleanupInterval until ctx is cancelled or
// the returned stop is called. stop waits for a sweep in progress.
func startCleanup(ctx context.Context, sweeps ...func()) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(cleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				for _, sweep := range sweeps {
					sweep()
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
