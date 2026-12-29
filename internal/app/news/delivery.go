package news

import (
	"context"
	"errors"
	"fmt"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/logger"
	"slices"
	"time"
)

const (
	maxRetries     = 256 // per target, including any interrupted first attempt
	retriesPerPoll = 8   // yield to other destinations during recovery
	retryAge       = 24 * time.Hour
	retryBase      = time.Minute
	dropPrefix     = "_dropped:"
)

var errBackpressure = errors.New("delivery queue full")

func retryDelay(failures int) time.Duration {
	const maxShift = 6 // 2^6 minutes exceeds an hour

	return min(retryBase<<min(failures-1, maxShift), time.Hour)
}

func (n *News) dropped(name, id string) (bool, error) {
	found, err := n.cfg.Store.KeyExists(dropPrefix+name, id)
	if err != nil {
		n.metrics.StorageFailure()

		return false, fmt.Errorf("checking terminal delivery: %w", err)
	}

	return found, nil
}

func (n *News) admit(ctx context.Context, target broadcast.Broadcast, entry *digestEntry, log *logger.Log) error {
	// After switching off digest mode, drain sealed winners before fresh work.
	if len(n.queue(target.Name()).Ready) != 0 {
		return errBackpressure
	}

	return n.enqueue(ctx, target, entry, time.Now(), log)
}

// Reserve retry space and checkpoint the unsent payload before any network
// call. The caller has already checked capacity and removed any Ready copy.
func (n *News) enqueue(ctx context.Context, target broadcast.Broadcast, entry *digestEntry,
	queuedAt time.Time, log *logger.Log,
) error {
	queue := n.queue(target.Name())
	work := new(attempt)
	work.Entry = entry
	work.QueuedAt = queuedAt
	queue.Retries = append(queue.Retries, work)

	if len(queue.Retries) > 1 {
		// Only the next retry flush can reopen a blocked destination.
		// Commit unattempted stories together at the end of the feed.
		return nil
	}

	err := n.saveQueue()
	if err != nil {
		return err
	}

	return n.send(ctx, target, work, log)
}

// send is the only outbound path. A stale snapshot after a successful mark
// must not cause another send. Cancellation never charges a failed attempt.
func (n *News) send(ctx context.Context, target broadcast.Broadcast, work *attempt, log *logger.Log) error {
	name, entry := target.Name(), work.Entry

	sent, err := n.cfg.Store.KeyExists(name, entry.StoryID)
	if err != nil {
		n.metrics.StorageFailure()

		return fmt.Errorf("checking queued story: %w", err)
	}

	dropped, err := n.dropped(name, entry.StoryID)
	if err != nil {
		return err
	}

	if sent || dropped {
		return n.finish(name, work)
	}

	entry.Story.Summary = n.deliverySummary(ctx, target, entry.Story, log)
	if ctx.Err() != nil {
		return fmt.Errorf("preparing delivery: %w", ctx.Err())
	}

	if work.Failures != 0 {
		n.metrics.Retries.Add(1)
	}

	delivery := broadcast.Delivery{ID: entry.StoryID, PublishedAt: entry.Published}

	err = target.Send(broadcast.WithDelivery(ctx, delivery), entry.Story)
	if err == nil {
		n.metrics.Delivered.Add(1)

		err = n.delivered(target, work)
	} else if ctx.Err() == nil {
		n.metrics.DeliveryFailures.Add(1)

		err = errors.Join(err, n.failed(name, work, err, log))
	}

	n.throttle(ctx, target)

	if err != nil {
		return fmt.Errorf("broadcasting story: %w", err)
	}

	return nil
}

func (n *News) deliverySummary(
	ctx context.Context, target broadcast.Broadcast, story broadcast.Story, log *logger.Log,
) string {
	// Mirroring must not delay notifications by fetching articles for every
	// candidate, including those that will never make the digest.
	if target == n.cfg.Feed && n.cfg.Feed.IsPrivate() {
		return story.Summary
	}

	return n.storySummary(ctx, story, log)
}

func (n *News) throttle(ctx context.Context, target broadcast.Broadcast) {
	if target != n.cfg.Feed {
		sleep(ctx, n.cfg.SleepDurationBetweenBroadcasts)
	}
}

func (n *News) delivered(target broadcast.Broadcast, work *attempt) error {
	err := n.markSent(target, work.Entry.StoryID)
	if err != nil {
		return err
	}

	return n.finish(target.Name(), work)
}

func (n *News) failed(name string, work *attempt, cause error, log *logger.Log) error {
	work.Failures++

	if !broadcast.IsPermanent(cause) {
		now := time.Now()
		if work.FirstFailure.IsZero() {
			work.FirstFailure = now
		}

		work.After = now.Add(retryDelay(work.Failures))

		return n.saveQueue()
	}

	log.WarnErr(fmt.Sprintf("dropping story %s for %s after %d attempts", work.Entry.StoryID, name, work.Failures), cause)

	err := n.cfg.Store.PutKey(dropPrefix+name, work.Entry.StoryID)
	if err != nil {
		n.metrics.StorageFailure()

		return fmt.Errorf("recording terminal delivery: %w", err)
	}

	n.metrics.Drops.Add(1)

	return n.finish(name, work)
}

func (n *News) finish(name string, work *attempt) error {
	q := n.queue(name)
	q.Retries = slices.DeleteFunc(q.Retries, func(item *attempt) bool { return item == work })

	return n.checkpoint()
}

func (n *News) flushTarget(ctx context.Context, target broadcast.Broadcast, dig *digest, log *logger.Log) {
	queue := n.queue(target.Name())
	now := time.Now()

	// Release capacity without marking success or terminal rejection.
	queue.Retries = slices.DeleteFunc(queue.Retries, func(work *attempt) bool {
		return now.Sub(work.QueuedAt) >= retryAge
	})

	queue.expireReady(now)

	budget := retriesPerPoll
	if !queue.cooling(now) {
		budget -= n.flushRetries(ctx, target, log)
	}

	// Never accumulate unbounded batches behind a full retry queue. Hold
	// the next window open until the previous sealed batch has drained.
	if dig != nil && len(queue.Ready) == 0 {
		queue.Ready = dig.drainIfDue(now)
		queue.ReadyAt = now
		budget = len(queue.Ready) // a new digest is not a retry backlog
	}

	n.flushReady(ctx, target, budget, log)
	n.observeDepth()
}

func (n *News) flushRetries(ctx context.Context, target broadcast.Broadcast, log *logger.Log) int {
	pending := n.queue(target.Name()).Retries

	batch := slices.Clone(pending[:min(len(pending), retriesPerPoll)])
	for idx, work := range batch {
		if ctx.Err() != nil || n.persistErr != nil {
			return idx
		}

		err := n.send(ctx, target, work, log)
		if err != nil {
			log.WarnErr("retrying queued delivery", err)

			if !broadcast.IsPermanent(err) {
				return idx + 1
			}
		}
	}

	return len(batch)
}

func (n *News) flushReady(ctx context.Context, target broadcast.Broadcast, budget int, log *logger.Log) {
	queue := n.queue(target.Name())

	for len(queue.Ready) != 0 && ctx.Err() == nil && n.persistErr == nil {
		if len(queue.Retries) != 0 || budget == 0 {
			n.metrics.DigestsHeld.Add(1)
			log.Warn("delivery unavailable; retaining digest for " + target.Name())

			return
		}

		next := queue.Ready[0]
		queue.Ready = queue.Ready[1:]
		budget--

		err := n.enqueue(ctx, target, next, queue.ReadyAt, log)
		if err != nil {
			log.WarnErr("broadcasting digest story", err)
		}
	}
}
