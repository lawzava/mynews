package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"mynews/internal/pkg/feed"
	"mynews/internal/pkg/logger"
	"net/netip"
	"strings"
)

const (
	feedOnlyFlag    = "feed-only"
	privateAddrFlag = "private-feed-addr"
	privatePeerFlag = "private-feed-peer"
)

var (
	errPrivateFlags = errors.New("use -private-feed-addr and -private-feed-peer once each in notification mode")
	errPrivateAddr  = errors.New("-private-feed-addr requires a literal IP:port with a separate nonzero port")
	errPrivatePeer  = errors.New("-private-feed-peer requires a single unicast IP")
	errPrivateFile  = errors.New("private feed requires a valid notification config without feedAddr or a feed app")
)

func privateFeedCLI(path, base, addr, peer string, validate bool, log *logger.Log) (*Config, error) {
	if countFlag(feedOnlyFlag) != 0 || countFlag(privateAddrFlag) != 1 || countFlag(privatePeerFlag) != 1 ||
		checkFeedFlags(path) != nil {
		return nil, errPrivateFlags
	}

	cfg, err := privateFeedConfig(configPath(path), base, addr, peer)
	if err != nil {
		return nil, err
	}

	if validate {
		n := len(cfg.Apps) - 1
		log.Info(fmt.Sprintf("Configuration is valid: %d destinations, %d sources", n, len(cfg.Apps[n].Sources)))

		return nil, ErrValidated
	}

	return cfg, nil
}

func privateFeedConfig(path, base, addr, peer string) (*Config, error) {
	listener, err := netip.ParseAddrPort(addr)
	if err != nil || listener.Port() == 0 || !validBind(listener.Addr()) {
		return nil, errPrivateAddr
	}

	allowed, err := netip.ParseAddr(peer)
	if err != nil || allowed.Zone() != "" || !unicast(allowed.Unmap()) {
		return nil, errPrivatePeer
	}

	cfg, err := notificationConfig(path, base, addr)
	if err != nil {
		return nil, err
	}

	cfg.FeedAddr = addr
	cfg.Feed = feed.NewPrivate(allowed, listener.Port())
	mirror := App{Broadcast: cfg.Feed, Sources: nil, Digest: nil}

	for _, app := range cfg.Apps {
		mirror.Sources = append(mirror.Sources, app.Sources...)
	}

	cfg.Apps = append(cfg.Apps, mirror)

	return cfg, nil
}

func notificationConfig(path, base, addr string) (*Config, error) {
	// Shadow feedAddr to reject even an explicit empty string or null. Do
	// not include decoder errors, URLs or destination settings in diagnostics.
	var file struct {
		fileStructure

		FeedAddr json.RawMessage `json:"feedAddr"`
	}

	quiet := logger.New(logger.Error)

	err := decodeConfigFile(path, quiet, &file)
	if err != nil || file.FeedAddr != nil || strings.EqualFold(file.LegacyBroadcastType, feedBroadcastType) {
		return nil, errPrivateFile
	}

	cfg, err := file.toConfig(base, quiet)
	if err != nil {
		return nil, errPrivateFile
	}

	file.fileStructure.FeedAddr = addr

	err = file.validateListeners()
	if err != nil {
		return nil, errPrivateAddr
	}

	return cfg, nil
}

func unicast(addr netip.Addr) bool {
	// IPv6 link-local addresses require a zone, which the peer check rejects.
	return addr.IsLoopback() || addr.IsGlobalUnicast() || (addr.Is4() && addr.IsLinkLocalUnicast())
}

func validBind(addr netip.Addr) bool {
	return addr.Zone() == "" && (addr.IsUnspecified() || unicast(addr.Unmap()))
}
