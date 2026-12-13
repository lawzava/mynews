package parser

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
)

// Cache owns at most one snapshot per configured URL. The map is immutable;
// concurrent callers serialize only requests for the same URL.
type Cache struct {
	feeds map[string]*slot
}

type slot struct {
	busy chan struct{}
	last *snapshot
}

type snapshot struct {
	result       Result
	etag         string
	lastModified string
}

var errNoSnapshot = errors.New("304 without a conditional feed snapshot")

func NewCache(urls []string) *Cache {
	feeds := make(map[string]*slot, len(urls))
	for _, address := range urls {
		feeds[address] = &slot{busy: make(chan struct{}, 1), last: nil}
	}

	return &Cache{feeds: feeds}
}

// Fetch returns caller-owned items, including on 304. Unconfigured URLs
// are fetched unconditionally and never added to the cache.
func (cache *Cache) Fetch(ctx context.Context, address string) (Result, error) {
	entry := cache.feeds[address]
	if entry != nil {
		select {
		case entry.busy <- struct{}{}:
			defer func() { <-entry.busy }()
		case <-ctx.Done():
			return Result{}, fmt.Errorf("waiting for feed: %w", ctx.Err())
		}
	}

	return fetch(ctx, address, entry)
}

func fetch(ctx context.Context, address string, entry *slot) (Result, error) {
	var previous *snapshot
	if entry != nil {
		previous = entry.last
	}

	response, err := fromURL(ctx, feedClient, address, previous)
	if err != nil {
		return Result{}, err
	}

	if response.status == http.StatusNotModified {
		if previous == nil {
			return Result{}, errNoSnapshot
		}

		result := previous.result
		result.Items = slices.Clone(result.Items)
		result.NotModified = true

		return result, nil
	}

	result, err := parse(response.body, response.base)
	if err != nil {
		return Result{}, fmt.Errorf("parsing feed: %w", err)
	}

	if entry != nil {
		entry.last = nil

		if response.etag != "" || response.lastModified != "" {
			entry.last = &snapshot{result: result, etag: response.etag, lastModified: response.lastModified}
			result.Items = slices.Clone(result.Items)
		}
	}

	return result, nil
}
