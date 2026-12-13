package news

import (
	"net/url"
	"time"
)

const (
	hnHost     = "news.ycombinator.com"
	scoreTTL   = time.Minute
	summaryTTL = 6 * time.Hour
	cacheLimit = 1024
)

// FIFO eviction and lazy expiry. Only the polling goroutine accesses these
// caches. The key ring never grows past cacheLimit, even for expired entries.
type recent[T any] struct {
	values map[string]cached[T]
	keys   []string
	next   int
}

type cached[T any] struct {
	value   T
	expires time.Time
}

func (c *recent[T]) get(key string) (cached[T], bool) {
	entry, found := c.values[key]

	return entry, found && time.Now().Before(entry.expires)
}

func (c *recent[T]) put(key string, value T, ttl time.Duration) {
	if c.values == nil {
		c.values = make(map[string]cached[T])
	}

	if _, exists := c.values[key]; !exists {
		if len(c.keys) < cacheLimit {
			c.keys = append(c.keys, key)
		} else {
			delete(c.values, c.keys[c.next])
			c.keys[c.next] = key
			c.next = (c.next + 1) % cacheLimit
		}
	}

	c.values[key] = cached[T]{value: value, expires: time.Now().Add(ttl)}
}

// Never let an invalid comments URL reuse a valid story's score.
func scoreKey(raw string) string {
	link, err := url.Parse(raw)
	if err != nil || link.Scheme != "https" || link.Hostname() != hnHost || link.Path != "/item" {
		return ""
	}

	return link.Query().Get("id")
}
