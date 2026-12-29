package config

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"mynews/internal/pkg/feed"
	"mynews/internal/pkg/logger"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

const (
	feedOnlyFlag    = "feed-only"
	privateAddrFlag = "private-feed-addr"
	privatePeerFlag = "private-feed-peer"
	publicAddrFlag  = "public-feed-addr"
	publicProxyFlag = "public-feed-proxy"
)

var (
	errPrivateFlags = errors.New("use -private-feed-addr and -private-feed-peer once each in notification mode")
	errPrivateAddr  = errors.New("-private-feed-addr requires a literal IP:port with a separate nonzero port")
	errPrivatePeer  = errors.New("-private-feed-peer requires a single unicast IP")
	errPrivateFile  = errors.New("private feed requires a valid notification config without feedAddr or a feed app")
	errPublicFlags  = errors.New("use -public-feed-addr once with the private mirror and at most one -public-feed-proxy")
	errPublicAddr   = errors.New("-public-feed-addr requires a literal IP:port and distinct nonzero listener ports")
	errPublicProxy  = errors.New("-public-feed-proxy requires a single unicast IP")
)

type mirrorFlags struct {
	addr, peer, public, proxy string
}

func (m *mirrorFlags) register() {
	flag.StringVar(&m.addr, privateAddrFlag, "", "Mirror notifications on IP:port with -private-feed-peer.")
	flag.StringVar(&m.peer, privatePeerFlag, "", "Allow one socket peer IP on -private-feed-addr.")
	flag.StringVar(&m.public, publicAddrFlag, "", "Serve sanitized JSON and RSS from the private mirror on IP:port.")
	flag.StringVar(&m.proxy, publicProxyFlag, "", "Trust one public proxy IP to append the client to X-Forwarded-For.")
}

func (m *mirrorFlags) requested() bool {
	return countFlag(privateAddrFlag)+countFlag(privatePeerFlag)+countFlag(publicAddrFlag)+countFlag(publicProxyFlag) > 0
}

func (m *mirrorFlags) configure(path, base string, validate bool, log *logger.Log) (*Config, error) {
	if countFlag(feedOnlyFlag) != 0 || countFlag(privateAddrFlag) != 1 || countFlag(privatePeerFlag) != 1 ||
		checkFeedFlags(path) != nil {
		return nil, errPrivateFlags
	}

	if !validPublicFlags(path, base) {
		return nil, errPublicFlags
	}

	cfg, err := privateFeedConfig(configPath(path), base, m.addr, m.peer)
	if err != nil {
		return nil, err
	}

	if countFlag(publicAddrFlag) != 0 {
		err = m.enablePublic(cfg)
		if err != nil {
			return nil, err
		}
	}

	if validate {
		n := len(cfg.Apps) - 1
		log.Info(fmt.Sprintf("Configuration is valid: %d destinations, %d sources", n, len(cfg.Apps[n].Sources)))

		return nil, ErrValidated
	}

	return cfg, nil
}

// Check raw occurrences as well as parsed values. A string flag can swallow
// the next flag, even -validate, and repeated flags normally use the last value.
func validPublicFlags(path, base string) bool {
	if countFlag(publicAddrFlag)+countFlag(publicProxyFlag) == 0 {
		return true
	}

	if countFlag(publicAddrFlag) != 1 || countFlag(publicProxyFlag) > 1 || countFlag("create") != 0 ||
		countFlag("import-opml") != 0 || countFlag("validate") > 1 {
		return false
	}

	return validPathFlag(configFlag, path) && validPathFlag("storage", base)
}

func validPathFlag(name, value string) bool {
	count := countFlag(name)

	return count == 0 || (count == 1 && strings.TrimSpace(value) != "" && !strings.HasPrefix(value, "-"))
}

func (m *mirrorFlags) enablePublic(cfg *Config) error {
	listener, err := netip.ParseAddrPort(m.public)
	if err != nil || !validBind(listener.Addr()) || !separatePort(cfg, listener.Port()) {
		return errPublicAddr
	}

	var proxy netip.Addr

	if countFlag(publicProxyFlag) != 0 {
		proxy, err = netip.ParseAddr(m.proxy)
		if err != nil || proxy.Zone() != "" || !unicast(proxy.Unmap()) {
			return errPublicProxy
		}
	}

	cfg.PublicFeedAddr = m.public
	cfg.PublicFeed = cfg.Feed.EnablePublic(proxy)

	return nil
}

// privateFeedConfig already validated the private and metrics addresses.
func separatePort(cfg *Config, port uint16) bool {
	private, _ := netip.ParseAddrPort(cfg.FeedAddr)
	if port == 0 || port == private.Port() {
		return false
	}

	if cfg.MetricsAddr == "" {
		return true
	}

	_, raw, _ := net.SplitHostPort(cfg.MetricsAddr)
	metrics, _ := strconv.ParseUint(raw, 10, 16)

	return metrics != 0 && metrics != uint64(port)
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
