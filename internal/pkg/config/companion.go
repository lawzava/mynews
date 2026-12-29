package config

import (
	"errors"
	"flag"
	"fmt"
	"mynews/internal/pkg/logger"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
)

var (
	errFeedMode    = errors.New("-feed-only is incompatible with -create, -import-opml or positional arguments")
	errFeedAddr    = errors.New("-feed-only requires a literal IP:port with a nonzero port")
	errFeedStorage = errors.New("-feed-only requires an explicit -storage PATH isolated from primary files")
	errFeedConfig  = errors.New("cannot read or decode the configuration for -feed-only")
)

const companionState = "data.json"

// Check the original arguments: flag.Parse stops at a positional argument and
// can consume a flag as another option's string value. Never fall back to sends.
func countFlag(key string) int {
	var count int

	for _, arg := range os.Args[1:] {
		name, _, _ := strings.Cut(arg, "=")
		if name == "-"+key || name == "--"+key {
			count++
		}
	}

	return count
}

func feedOnlyCLI(path, base, addr string, validate bool, log *logger.Log) (*Config, error) {
	err := checkFeedFlags(path)
	if err != nil {
		return nil, err
	}

	cfg, err := feedOnlyConfig(configPath(path), base, addr)
	if err != nil {
		return nil, err
	}

	if validate {
		log.Info(fmt.Sprintf("Configuration is valid: %d sources", len(cfg.Apps[0].Sources)))

		return nil, ErrValidated
	}

	return cfg, nil
}

func checkFeedFlags(path string) error {
	var conflict, emptyConfig bool

	flag.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "create", "import-opml":
			conflict = true
		case configFlag:
			emptyConfig = strings.TrimSpace(path) == ""
		}
	})

	if conflict || flag.NArg() != 0 {
		return errFeedMode
	}

	if emptyConfig {
		return errFeedConfig
	}

	return nil
}

func feedOnlyConfig(path, base, addr string) (*Config, error) {
	listener, err := netip.ParseAddrPort(addr)
	if err != nil || listener.Port() == 0 || listener.Addr().Zone() != "" {
		return nil, errFeedAddr
	}

	// Decoder and validation errors can contain private config values. Only
	// expose the stage that failed, not the underlying error or source list.
	quiet := logger.New(logger.Error)

	file, err := readConfigFile(path, quiet)
	if err != nil {
		return nil, errFeedConfig
	}

	dir := filepath.Clean(base) + ".feed-only"
	if !validBase(base) || !isolatedStorage(dir, path, file.StorageFilePath, resolveStorageFilePath("", "")) {
		return nil, errFeedStorage
	}

	file.StorageFilePath = filepath.Join(dir, companionState)
	file.MetricsAddr = ""
	file.FeedAddr = addr

	if file.Scoring != nil {
		file.Scoring.ModelDir = ""
	}

	file.Elements = []fileStructureElement{file.feedTarget()}

	cfg, err := file.toConfig("", quiet)
	if err != nil {
		return nil, errInvalidConfig
	}

	return cfg, nil
}

// Replace destinations before validation or client construction. Distinct
// filters on the same URL are separate routes, not duplicate sources.
func (file *fileStructure) feedTarget() fileStructureElement {
	var target fileStructureElement

	target.BroadcastType = feedBroadcastType

	if len(file.Elements) == 0 {
		target.Sources = file.LegacySources
	}

	for idx := range file.Elements {
		target.Sources = append(target.Sources, file.Elements[idx].Sources...)
	}

	return target
}

func validBase(base string) bool {
	_, name := filepath.Split(base)

	return strings.TrimSpace(name) != "" && name != "." && name != ".." && !strings.HasPrefix(base, "-")
}

// Resolve existing symlinks, including a symlinked parent of a new snapshot.
// Neither the store nor its parent needs to exist at validation time.
func storageLocation(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("absolute path: %w", err)
	}

	var suffix string

	for {
		resolved, resolveErr := filepath.EvalSymlinks(absolute)
		if resolveErr == nil {
			return filepath.Join(resolved, suffix), nil
		}

		parent := filepath.Dir(absolute)
		if !errors.Is(resolveErr, os.ErrNotExist) || parent == absolute {
			return "", fmt.Errorf("resolving storage ancestor: %w", resolveErr)
		}

		// A dangling link could start resolving when we create the directory.
		_, statErr := os.Lstat(absolute)
		if !errors.Is(statErr, os.ErrNotExist) {
			return "", errFeedStorage
		}

		suffix = filepath.Join(filepath.Base(absolute), suffix)
		absolute = parent
	}
}

func isolatedStorage(dir string, protected ...string) bool {
	if linkedState(dir) {
		return false
	}

	root, err := storageLocation(dir)
	if err != nil {
		return false
	}

	for _, path := range protected {
		if path == "" {
			continue
		}

		absolute, err := storageLocation(path)
		if err != nil || absolute == root || strings.HasPrefix(absolute, root+string(filepath.Separator)) {
			return false
		}
	}

	return true
}

// Atomic replacement must not first import another process's seen or queued
// stories through a symlink, including one whose target does not exist yet.
func linkedState(dir string) bool {
	for _, name := range []string{
		"", companionState, companionState + ".feed.json", companionState + ".delivery.json", "models",
	} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}

	return false
}
