package news

import (
	"encoding/json"
	"errors"
	"fmt"
	"mynews/internal/pkg/storage"
	"os"
	"slices"
	"time"
)

const (
	deliveryVersion = 1
	deliverySuffix  = ".delivery.json"
)

var errInvalidState = errors.New("invalid or incompatible delivery snapshot")

// Never serialize the broadcaster or config: keys are the same stable,
// credential-free destination names used by the dedup store.
type snapshot struct {
	Version int                     `json:"version"`
	Targets map[string]*targetQueue `json:"targets"`
}

type targetQueue struct {
	Pending *window        `json:"pending"`
	Ready   []*digestEntry `json:"ready"` // sealed winners, no longer subject to ranking
	ReadyAt time.Time      `json:"readyAt"`
	Retries []*attempt     `json:"retries"`
}

// A batch starts aging only when sealed, not during the digest window.
func (q *targetQueue) expireReady(now time.Time) {
	if q.ReadyAt.IsZero() {
		q.ReadyAt = now // legacy snapshots
	} else if now.Sub(q.ReadyAt) >= retryAge {
		q.Ready = nil
		q.ReadyAt = now
	}
}

type attempt struct {
	Entry        *digestEntry `json:"entry"`
	QueuedAt     time.Time    `json:"queuedAt"`
	Failures     int          `json:"failures"`
	After        time.Time    `json:"after"`
	FirstFailure time.Time    `json:"firstFailure"`
}

// A transient failure's persisted deadline gates the whole destination,
// including fresh feed entries, until a retry is due.
func (q *targetQueue) cooling(now time.Time) bool {
	return slices.ContainsFunc(q.Retries, func(a *attempt) bool { return now.Before(a.After) })
}

func (q *targetQueue) contains(id string) bool {
	return slices.ContainsFunc(q.Ready, func(e *digestEntry) bool { return e.StoryID == id }) ||
		slices.ContainsFunc(q.Retries, func(a *attempt) bool { return a.Entry.StoryID == id })
}

func (a *attempt) valid() bool {
	if a == nil || a.Failures < 0 {
		return false
	}

	if a.Failures == 0 {
		if a.QueuedAt.IsZero() {
			// Legacy waiting entries have no admission or attempt timestamp.
			a.QueuedAt = time.Now()
		}

		return a.After.IsZero() && a.FirstFailure.IsZero()
	}

	if a.After.IsZero() {
		return false
	}

	if a.FirstFailure.IsZero() {
		// Earlier snapshots only recorded the scheduled retry deadline.
		a.FirstFailure = a.After.Add(-retryDelay(a.Failures))
	}

	if a.QueuedAt.IsZero() {
		a.QueuedAt = a.FirstFailure
	}

	return a.FirstFailure.Before(a.After)
}

type seenIDs map[string]bool

func (seen seenIDs) invalid(e *digestEntry) bool {
	if e == nil || e.StoryID == "" || e.Published.IsZero() || seen[e.StoryID] {
		return true
	}

	seen[e.StoryID] = true

	return false
}

func (q *targetQueue) valid() bool {
	if q == nil || len(q.Retries) > maxRetries {
		return false
	}

	seen := make(seenIDs)

	for _, a := range q.Retries {
		if !a.valid() || seen.invalid(a.Entry) {
			return false
		}
	}

	if slices.ContainsFunc(q.Ready, seen.invalid) {
		return false
	}

	return q.Pending == nil || (!q.Pending.NextFlush.IsZero() && !slices.ContainsFunc(q.Pending.Entries, seen.invalid))
}

func loadSnapshot(path string) (snapshot, error) {
	empty := snapshot{Version: deliveryVersion, Targets: make(map[string]*targetQueue)}
	if path == "" {
		return empty, nil
	}

	raw, err := os.ReadFile(path + deliverySuffix)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}

	if err != nil {
		return snapshot{}, fmt.Errorf("reading delivery state: %w", err)
	}

	var state snapshot

	err = json.Unmarshal(raw, &state)
	if err != nil {
		return snapshot{}, fmt.Errorf("decoding delivery state: %w", err)
	}

	if state.Version != deliveryVersion || state.Targets == nil {
		return snapshot{}, errInvalidState
	}

	for name, queue := range state.Targets {
		if name == "" || !queue.valid() {
			return snapshot{}, errInvalidState
		}
	}

	return state, nil
}

// Removed destinations stay dormant. Shorter intervals can advance a deadline,
// never postpone it. Apply a smaller TopN to the open window only. Disabling a
// digest seals its existing winners for the next poll.
func (n *News) restoreQueues() {
	for idx, app := range n.cfg.Apps {
		queue := n.queue(app.Broadcast.Name())
		dig := n.digests[idx]

		if dig == nil {
			if queue.Pending != nil {
				queue.expireReady(time.Now())

				if len(queue.Ready) == 0 {
					queue.ReadyAt = time.Now()
				}

				slices.SortFunc(queue.Pending.Entries, rank)
				queue.Ready = append(queue.Ready, queue.Pending.Entries...)
				queue.Pending = nil
			}

			continue
		}

		if queue.Pending != nil {
			if queue.Pending.NextFlush.Before(dig.NextFlush) {
				dig.NextFlush = queue.Pending.NextFlush
			}

			for _, entry := range queue.Pending.Entries {
				dig.add(entry)
			}
		}

		queue.Pending = dig.window
	}
}

func (n *News) queue(name string) *targetQueue {
	if n.state.Targets == nil {
		n.state = snapshot{Version: deliveryVersion, Targets: make(map[string]*targetQueue)}
	}

	if n.state.Targets[name] == nil {
		n.state.Targets[name] = new(targetQueue)
	}

	return n.state.Targets[name]
}

func (n *News) observeDepth() {
	var depth int

	for _, app := range n.cfg.Apps {
		q := n.queue(app.Broadcast.Name())
		depth += len(q.Ready) + len(q.Retries)

		if q.Pending != nil {
			depth += len(q.Pending.Entries)
		}
	}

	n.metrics.QueueDepth.Store(int64(depth))
}

func (n *News) saveQueue() error {
	n.observeDepth()

	if n.cfg.StorageFilePath == "" {
		return nil
	}

	err := storage.WriteSnapshot(n.cfg.StorageFilePath+deliverySuffix, n.state)
	if err != nil {
		n.metrics.StorageFailure()
		n.persistErr = fmt.Errorf("saving delivery state: %w", err)
	}

	return n.persistErr
}

// Commit sent and terminal keys before removing work from the durable queue.
// On an interrupted pair of writes, the next poll checks those keys again.
func (n *News) checkpoint() error {
	if n.cfg.StorageFilePath == "" {
		return nil
	}

	err := n.cfg.Store.DumpToFile(n.cfg.StorageFilePath)
	if err != nil {
		n.metrics.StorageFailure()
		n.persistErr = fmt.Errorf("saving delivery keys: %w", err)

		return n.persistErr
	}

	n.persistErr = nil

	return n.saveQueue()
}
