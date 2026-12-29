package news

import (
	"context"
	"errors"
	"fmt"
	"mynews/internal/pkg/config"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/parser"
	"net"
	"sync"
	"time"
)

const (
	maxConcurrentFetches = 8

	// storageRetention bounds how long a dedup key is kept once it stops being
	// seen, so storage cannot grow without bound if a source stays unreachable.
	storageRetention = 30 * 24 * time.Hour
)

// Run polls every configured feed in a loop until ctx is canceled, returning
// nil on a clean shutdown.
func (n *News) Run(ctx context.Context, log *logger.Log) error {
	if n.cfg.Feed == nil {
		return n.runLoop(ctx, log)
	}

	var bind net.ListenConfig

	listener, err := bind.Listen(ctx, "tcp", n.cfg.FeedAddr)
	if err != nil {
		return fmt.Errorf("binding feed listener: %w", err)
	}

	var public net.Listener

	if n.cfg.PublicFeed != nil {
		public, err = bind.Listen(ctx, "tcp", n.cfg.PublicFeedAddr)
		if err != nil {
			return fmt.Errorf("binding public feed listener: %w", errors.Join(err, listener.Close()))
		}
	}

	ctx, stop := context.WithCancel(ctx)
	defer stop()

	const maxListeners = 2

	done := make(chan error, maxListeners)
	serve := func(address string, listener net.Listener, start func(context.Context, net.Listener) error) {
		log.Info("Serving news feed on " + address)

		go func() {
			defer stop()

			done <- start(ctx, listener)
		}()
	}

	serve(n.cfg.FeedAddr, listener, n.cfg.Feed.Serve)

	if public != nil {
		serve(n.cfg.PublicFeedAddr, public, n.cfg.PublicFeed.Serve)
	}

	err = n.runLoop(ctx, log)

	stop()

	if public != nil {
		err = errors.Join(err, <-done)
	}

	return errors.Join(err, <-done)
}

func (n *News) runLoop(ctx context.Context, log *logger.Log) error {
	for ctx.Err() == nil {
		err := n.poll(ctx, log)
		if err != nil {
			return err
		}

		if !sleep(ctx, n.cfg.SleepDurationBetweenFeedParsing) {
			break
		}
	}

	return nil
}

func (n *News) poll(ctx context.Context, log *logger.Log) error {
	start := time.Now()
	// Seal overdue windows before new candidates can displace old winners.
	n.flushDigests(ctx, log)

	if n.persistErr != nil || ctx.Err() != nil {
		return n.persistErr
	}

	latest := n.pollFeeds(ctx, log)
	if n.persistErr != nil || ctx.Err() != nil {
		return n.persistErr
	}

	n.cfg.Store.CleanupAllBefore(time.Now().Add(-storageRetention))

	err := n.checkpoint()
	if err == nil && ctx.Err() == nil {
		n.metrics.CycleCompleted(start, latest)
	}

	return err
}

// Flush even when all sources failed or the target no longer uses digests.
func (n *News) flushDigests(ctx context.Context, log *logger.Log) {
	for idx, dig := range n.digests {
		if ctx.Err() != nil || n.persistErr != nil {
			return
		}

		if dig != nil {
			n.flushTarget(ctx, dig.target, dig, log)
		} else {
			n.flushTarget(ctx, n.cfg.Apps[idx].Broadcast, nil, log)
		}
	}
}

type subscription struct {
	app    int
	source *config.Source
}

type fetchResult struct {
	address string
	feed    parser.Result
	err     error
	at      time.Time
}

type feedPlan struct {
	urls   []string
	routes map[string][]subscription
}

func (n *News) subscriptions() feedPlan {
	plan := feedPlan{urls: nil, routes: make(map[string][]subscription)}

	for idx, app := range n.cfg.Apps {
		for _, source := range app.Sources {
			if plan.routes[source.URL] == nil {
				plan.urls = append(plan.urls, source.URL)
			}

			plan.routes[source.URL] = append(plan.routes[source.URL], subscription{app: idx, source: source})
		}
	}

	return plan
}

// Only feeds run concurrently. Score and summarize on the queue owner: at
// most one enrichment request in flight, with article fetches only at send time.
func (n *News) pollFeeds(ctx context.Context, log *logger.Log) time.Time {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if n.cache == nil {
		n.plan = n.subscriptions()
		n.cache = parser.NewCache(n.plan.urls)

		for _, address := range n.plan.urls {
			n.metrics.Source(address, time.Time{})
		}
	}

	var latest time.Time

	for result := range n.fetchSources(ctx, n.plan.urls) {
		if ctx.Err() != nil {
			continue // join all workers before returning, including on storage errors
		}

		if result.err != nil {
			n.metrics.ParseError()
			log.WarnErr("parsing feed", result.err)

			continue
		}

		n.metrics.Source(result.address, result.at)

		if !result.feed.NotModified {
			n.metrics.InvalidDates.Add(int64(result.feed.Skipped))
		}

		if result.at.After(latest) {
			latest = result.at
		}

		n.dispatch(ctx, n.plan.routes[result.address], result.feed.Items, log)

		if n.persistErr != nil {
			cancel()
		}
	}

	return latest
}

func (n *News) dispatch(ctx context.Context, routes []subscription, items []parser.Item, log *logger.Log) {
	for _, route := range routes {
		if n.persistErr != nil || ctx.Err() != nil {
			return
		}

		target := n.cfg.Apps[route.app].Broadcast

		err := n.broadcastFeed(ctx, target, n.digests[route.app], items, route.source, log)
		if err != nil {
			log.WarnErr("broadcasting items to "+target.Name(), err)
		}
	}
}

func (n *News) fetchSources(ctx context.Context, urls []string) <-chan fetchResult {
	jobs := make(chan string, len(urls))
	for _, address := range urls {
		jobs <- address
	}

	close(jobs)

	var workers sync.WaitGroup

	results := make(chan fetchResult)

	for range min(len(urls), maxConcurrentFetches) {
		workers.Go(func() {
			for address := range jobs {
				if ctx.Err() != nil {
					return
				}

				feed, err := n.cache.Fetch(ctx, address)
				select {
				case results <- fetchResult{address: address, feed: feed, err: err, at: time.Now()}:
				case <-ctx.Done():
					return
				}
			}
		})
	}

	go func() {
		workers.Wait()
		close(results)
	}()

	return results
}

// sleep waits for d or until ctx is canceled, reporting whether d fully elapsed.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
