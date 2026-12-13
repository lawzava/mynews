package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"mynews/internal/pkg/logger"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Storage struct {
	store map[string]map[string]time.Time
	mux   *sync.RWMutex
}

// The old reader skips empty buckets when rewriting snapshots. Keep a
// timestamp in the version bucket so rollback preserves current identities.
const (
	keyVersion    = "_story_keys_v2"
	legacyPrefix  = "legacy:"
	claimedPrefix = "claimed:"
)

func New() Storage {
	var s Storage

	s.store = make(map[string]map[string]time.Time)
	s.mux = &sync.RWMutex{}

	return s
}

func (s *Storage) PutKey(app, key string) error {
	s.mux.Lock()

	if s.store[keyVersion] == nil {
		s.store[keyVersion] = map[string]time.Time{keyVersion: time.Now()}
	}

	if s.store[app] == nil {
		s.store[app] = make(map[string]time.Time)
	}

	s.store[app][key] = time.Now()
	delete(s.store[app], claimedPrefix+key)
	delete(s.store[app], legacyPrefix+key)

	s.mux.Unlock()

	return nil
}

func (s *Storage) KeyExists(app, key string) (bool, error) {
	return s.ClaimKey(app, key, key)
}

// ClaimKey consumes at most one old hash under lock. A legacy URL could have
// represented several ref/source variants: the first match inherits its seen
// state. Others may be resent, but a newly sent base URL never hides a variant.
// Unclaimed hashes age out under the usual retention policy.
func (s *Storage) ClaimKey(app, key, legacy string) (bool, error) {
	s.mux.Lock()
	defer s.mux.Unlock()

	keys := s.store[app]

	// Keep the raw hash for old binaries. Until the base is sent under
	// current rules it is only a rollback copy, not a current dedup key.
	_, current := keys[key]
	_, alias := keys[legacyPrefix+key]
	_, claimed := keys[claimedPrefix+key]

	if !current || alias || claimed {
		if _, found := keys[legacyPrefix+legacy]; legacy == "" || !found {
			return false, nil
		}

		delete(keys, legacyPrefix+legacy)

		if key != legacy {
			keys[claimedPrefix+legacy] = keys[legacy]
		}
	}

	delete(keys, claimedPrefix+key)
	keys[key] = time.Now()

	return true, nil
}

// CleanupAllBefore removes keys last seen before the cutoff across every app,
// bounding storage growth. KeyExists refreshes a key's last-seen time, so keys
// for stories still appearing in a feed are never pruned.
func (s *Storage) CleanupAllBefore(before time.Time) {
	s.mux.Lock()
	defer s.mux.Unlock()

	for app, keys := range s.store {
		if app == keyVersion {
			continue
		}

		for key, lastSeenAt := range keys {
			if lastSeenAt.Before(before) {
				delete(s.store[app], key)
			}
		}
	}
}

// DumpToFile atomically persists the store to filePath. It writes to a temporary
// file in the same directory and renames it into place, so an interrupted dump
// never leaves a truncated or partial data file.
func (s *Storage) DumpToFile(filePath string) error {
	s.mux.RLock()
	defer s.mux.RUnlock()

	return WriteSnapshot(filePath, s.store)
}

// WriteSnapshot replaces a JSON snapshot atomically. The caller owns the data
// for the duration of the write.
func WriteSnapshot(filePath string, data any) error {
	const privateDir = 0o700

	err := os.MkdirAll(filepath.Dir(filePath), privateDir)
	if err != nil {
		return fmt.Errorf("creating storage directory: %w", err)
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(filePath), ".mynews-data-*.tmp")
	if err != nil {
		return fmt.Errorf("initializing data file: %w", err)
	}

	tmpName := tmpFile.Name()

	defer func() { _ = os.Remove(tmpName) }() // no-op once the rename below succeeds

	err = json.NewEncoder(tmpFile).Encode(data)
	if err == nil {
		err = tmpFile.Sync()
	}

	if err != nil {
		_ = tmpFile.Close()

		return fmt.Errorf("writing to data file: %w", err)
	}

	err = tmpFile.Close()
	if err != nil {
		return fmt.Errorf("closing data file: %w", err)
	}

	err = os.Rename(tmpName, filePath)
	if err != nil {
		return fmt.Errorf("replacing data file: %w", err)
	}

	return nil
}

func (s *Storage) RecoverFromFile(filePath string, log *logger.Log, legacyAppName string) error {
	raw, err := os.ReadFile(filePath)
	if os.IsNotExist(err) {
		log.Warn(fmt.Sprintf("File '%s' does not exist", filePath))

		return nil
	}

	if err != nil {
		return fmt.Errorf("reading storage file: %w", err)
	}

	var dataFileContents map[string]any

	err = json.Unmarshal(raw, &dataFileContents)
	if err != nil {
		return fmt.Errorf("decoding storage file: %w", err)
	}

	if dataFileContents == nil {
		return ErrBadInputValue
	}

	if marker, found := dataFileContents[keyVersion]; found && !validMarker(marker) {
		return ErrBadInputValue
	}

	err = s.parseFileContents(dataFileContents, legacyAppName)
	if err == nil && len(dataFileContents) > 0 {
		s.store[keyVersion] = map[string]time.Time{keyVersion: time.Now()}
	}

	return err
}

func validMarker(marker any) bool {
	bucket, ok := marker.(map[string]any)

	return ok && (len(bucket) == 0 || (len(bucket) == 1 && bucket[keyVersion] != nil))
}

var (
	ErrBadInputValue = errors.New("bad input value")
	ErrBadTimeValue  = errors.New("bad time value")
)

func (s *Storage) parseFileContents(fileContents map[string]any, legacyAppName string) error {
	prefix := snapshotPrefix(fileContents)

	for key, value := range fileContents {
		if val, ok := value.(string); ok {
			if s.store[legacyAppName] == nil {
				s.store[legacyAppName] = make(map[string]time.Time)
			}

			timestamp, err := time.Parse(time.RFC3339, val)
			if err != nil {
				return fmt.Errorf("failed to parse time: %w", err)
			}

			s.store[legacyAppName][key] = timestamp
			s.store[legacyAppName][legacyPrefix+key] = timestamp

			continue
		}

		val, ok := value.(map[string]any)
		if !ok {
			return ErrBadInputValue
		}

		for story, timeInterface := range val {
			timeString, ok := timeInterface.(string)
			if !ok {
				return ErrBadTimeValue
			}

			timestamp, err := time.Parse(time.RFC3339, timeString)
			if err != nil {
				return fmt.Errorf("failed to parse mapped time: %w", err)
			}

			if s.store[key] == nil {
				s.store[key] = make(map[string]time.Time)
			}

			s.store[key][prefix+story] = timestamp
		}

		restoreAliases(s.store[key])
	}

	return nil
}

// A prior binary may refresh only the raw hash. Keep the two records on
// the same retention clock, including when restoring a marker-only snapshot.
func restoreAliases(keys map[string]time.Time) {
	for story, timestamp := range keys {
		raw, ok := strings.CutPrefix(story, legacyPrefix)
		if !ok {
			raw, ok = strings.CutPrefix(story, claimedPrefix)
			if !ok {
				continue
			}
		}

		if keys[raw].After(timestamp) {
			keys[story] = keys[raw]
		} else {
			keys[raw] = timestamp
		}
	}
}

func snapshotPrefix(contents map[string]any) string {
	if _, versioned := contents[keyVersion]; versioned {
		return ""
	}

	return legacyPrefix
}
