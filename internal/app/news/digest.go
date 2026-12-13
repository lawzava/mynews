package news

import (
	"cmp"
	"mynews/internal/pkg/broadcast"
	"mynews/internal/pkg/config"
	"slices"
	"time"
)

type digestEntry struct {
	Story     broadcast.Story `json:"story"`
	StoryID   string          `json:"storyID"`
	Published time.Time       `json:"published"`
}

func rank(left, right *digestEntry) int {
	// Syndicated copies can share a key and timestamp but differ in content.
	// Do not let network completion order choose the delivered payload.
	return cmp.Or(cmp.Compare(right.Story.Score, left.Story.Score),
		right.Published.Compare(left.Published), cmp.Compare(left.StoryID, right.StoryID),
		cmp.Compare(left.Story.Title, right.Story.Title), cmp.Compare(left.Story.URL, right.Story.URL),
		cmp.Compare(left.Story.Summary, right.Story.Summary), cmp.Compare(left.Story.Reason, right.Story.Reason))
}

// Only the polling goroutine touches delivery state. Feed workers return items
// to it as they finish; they never read or write a queue.
type digest struct {
	*window

	every  time.Duration
	topN   int
	target broadcast.Broadcast
}

type window struct {
	Entries   []*digestEntry `json:"entries"`
	NextFlush time.Time      `json:"nextFlush"`
}

func buildDigests(cfg *config.Config) []*digest {
	digests := make([]*digest, len(cfg.Apps))
	now := time.Now()

	for idx := range cfg.Apps {
		if cfg.Apps[idx].Digest != nil {
			digests[idx] = newDigest(cfg.Apps[idx].Digest, cfg.Apps[idx].Broadcast, now)
		}
	}

	return digests
}

func newDigest(cfg *config.DigestConfig, target broadcast.Broadcast, now time.Time) *digest {
	return &digest{
		every: cfg.Every, topN: cfg.TopN, target: target,
		window: &window{Entries: nil, NextFlush: now.Add(cfg.Every)},
	}
}

func (d *digest) add(entry *digestEntry) {
	for idx, old := range d.Entries {
		if old.StoryID == entry.StoryID {
			if rank(entry, old) < 0 {
				d.Entries[idx] = entry
			}

			return
		}
	}

	if len(d.Entries) < d.topN {
		d.Entries = append(d.Entries, entry)

		return
	}

	worst := slices.MaxFunc(d.Entries, rank)
	if rank(entry, worst) < 0 {
		*worst = *entry
	}
}

func (d *digest) drainIfDue(now time.Time) []*digestEntry {
	if now.Before(d.NextFlush) {
		return nil
	}

	entries := d.Entries
	d.Entries = nil
	d.NextFlush = now.Add(d.every)

	slices.SortFunc(entries, rank)

	return entries
}
