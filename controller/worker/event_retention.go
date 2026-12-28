package main

import (
	"context"
	"time"

	"github.com/inconshreveable/log15"
)

const (
	// The first time is a while after the start: an update of the cluster starts the worker
	// again, and the deployments come first.
	eventPruneDelay = 10 * time.Minute
	eventPruneEvery = 24 * time.Hour
	eventPrunePause = 200 * time.Millisecond
)

type eventRetention interface{ GetEventRetention() (int, error) }

type eventPruner interface {
	Prune(ctx context.Context, days int, pause time.Duration) (int64, error)
}

// pruneEvents deletes the old events once a day until ctx ends. It reads the setting each time.
func pruneEvents(ctx context.Context, settings eventRetention, events eventPruner, delay, every time.Duration, log log15.Logger) {
	log = log.New("fn", "pruneEvents")
	for wait := delay; ; wait = every {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		days, err := settings.GetEventRetention()
		if err != nil {
			log.Error("error reading how long events are kept", "err", err)
			continue
		}
		start := time.Now()
		n, err := events.Prune(ctx, days, eventPrunePause)
		if err != nil {
			log.Error("error deleting old events", "days", days, "deleted", n, "err", err)
		} else if n > 0 {
			log.Info("deleted old events", "days", days, "deleted", n, "duration", time.Since(start))
		}
	}
}
