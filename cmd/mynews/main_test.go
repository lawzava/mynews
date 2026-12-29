package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	cliMarker     = "--"
	configFlag    = "-config"
	storageFlag   = "-storage"
	validateFlag  = "-validate"
	createFlag    = "-create"
	createFalse   = "-create=false"
	importFlag    = "-import-opml"
	companionFlag = "-feed-only"
	companionAddr = "127.0.0.1:8801"
	mirrorAddr    = "-private-feed-addr="
	mirrorPeer    = "-private-feed-peer="
	mirrorBind    = mirrorAddr + "0.0.0.0:8800"
	mirrorAllow   = mirrorPeer + "172.20.0.1"
	publicAddr    = "-public-feed-addr="
	publicProxy   = "-public-feed-proxy="
	publicBind    = publicAddr + "0.0.0.0:3000"
	publicTrust   = publicProxy + "192.0.2.1"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == cliMarker {
		os.Args = os.Args[1:]

		main()

		return
	}

	os.Exit(m.Run())
}

func cli(t *testing.T, home string, success bool, args ...string) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(ctx, executable, append([]string{cliMarker}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+home, "MYNEWS_CONFIG_FILE=", "MYNEWS_STORAGE_FILE=")

	output, err := cmd.CombinedOutput()
	if (err == nil) != success || ctx.Err() != nil {
		t.Fatalf("mynews %v: %v: %s", args, err, output)
	}

	return string(output)
}

func TestPrivateFeedOffline(t *testing.T) {
	t.Parallel()

	const data = `{"apps":[{"broadcastType":"telegram","telegramBotAPIToken":"sensitive","telegramChatID":"a",
		"sources":[{"url":"https://example.org/sensitive"},{"url":"https://example.org/sensitive"}]},
		{"sources":[{"url":"https://example.org/rss"}]}]}`

	home := t.TempDir()
	path := filepath.Join(home, "config.json")
	writeFixture(t, path, data)

	output := cli(t, home, true, configFlag, path, validateFlag, mirrorBind, mirrorAllow)
	if !strings.Contains(output, "2 destinations") || !strings.Contains(output, "3 sources") ||
		strings.Contains(output, "sensitive") {
		t.Fatal(output)
	}

	cli(t, home, false, mirrorBind, mirrorAllow, createFlag)

	files, err := os.ReadDir(home)
	if err != nil || len(files) != 1 {
		t.Fatal("mirror validation touched storage")
	}

	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != data {
		t.Fatal("mirror validation changed the config")
	}
}

func TestPrivateFeedInvalidFlags(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := filepath.Join(home, "config.json")
	writeFixture(t, path, `{"sources":[{"url":"https://example.org/rss"}]}`)

	for _, args := range [][]string{
		{mirrorBind, mirrorAllow, mirrorBind},
		{mirrorBind, mirrorAllow, "-" + mirrorAllow},
		{cliMarker, mirrorBind, mirrorAllow},
		{storageFlag, mirrorBind, mirrorAllow},
		{mirrorBind, mirrorAllow, createFalse},
		{mirrorBind, mirrorAllow, importFlag + "="},
		{mirrorBind},
		{mirrorAllow},
		{mirrorAddr, mirrorPeer},
		{mirrorBind, mirrorPeer},
		{mirrorAddr, mirrorAllow},
		{mirrorAddr + "localhost:8800", mirrorAllow},
		{mirrorAddr + "127.0.0.1:0", mirrorAllow},
		{mirrorAddr + "224.0.0.1:8800", mirrorAllow},
		{mirrorAddr + "[::1%lo]:8800", mirrorAllow},
		{mirrorBind, mirrorPeer + "fe80::1%eth0"},
		{mirrorBind, mirrorPeer + "fe80::1"},
		{mirrorBind, mirrorPeer + "0.0.0.0"},
		{mirrorBind, mirrorPeer + "::"},
		{mirrorBind, mirrorPeer + "224.0.0.1"},
		{mirrorBind, mirrorPeer + "::ffff:0.0.0.0"},
		{mirrorBind, mirrorPeer + "255.255.255.255"},
		{mirrorBind, mirrorPeer + "127.0.0.1,172.20.0.1"},
		{mirrorBind, mirrorPeer + "sensitive"},
	} {
		output := cli(t, home, false, append(args, configFlag, path, validateFlag)...)
		if strings.Contains(output, "sensitive") {
			t.Fatal(output)
		}
	}

	for _, args := range [][]string{{mirrorBind}, {mirrorAllow}, {mirrorBind, mirrorAllow}} {
		cli(t, home, false, append(args, configFlag, path, storageFlag, filepath.Join(home, "state"),
			companionFlag, companionAddr, validateFlag)...)
	}
}

func TestPublicFeedOffline(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := filepath.Join(home, "config.json")
	writeFixture(t, path, `{"sources":[{"url":"https://example.org/sensitive"}]}`)

	for _, args := range [][]string{
		{publicBind},
		{"-" + publicBind, publicTrust},
		{"-public-feed-addr", "[::1]:3000", "-public-feed-proxy", "2001:db8::1"},
	} {
		output := cli(t, home, true, append(args, configFlag, path, mirrorBind, mirrorAllow, validateFlag)...)
		if !strings.Contains(output, "1 destinations, 1 sources") || strings.Contains(output, "sensitive") {
			t.Fatal(output)
		}
	}

	files, err := os.ReadDir(home)
	if err != nil || len(files) != 1 {
		t.Fatal("public feed validation touched storage")
	}
}

func TestPublicFeedInvalidFlags(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := filepath.Join(home, "config.json")
	writeFixture(t, path, `{"metricsAddr":":08000","sources":[{"url":"https://example.org/rss"}]}`)
	base := []string{configFlag, path, validateFlag}

	for _, args := range [][]string{
		{publicBind},
		{publicTrust},
		{mirrorAllow, publicBind},
		{mirrorBind, publicBind},
		{publicBind, companionFlag, companionAddr, storageFlag, filepath.Join(home, "base")},
	} {
		cli(t, home, false, append(args, base...)...)
	}

	base = append(base, mirrorBind, mirrorAllow)
	for _, args := range [][]string{
		{publicAddr},
		{publicTrust},
		{publicBind, publicProxy},
		{publicBind, "-" + publicBind},
		{publicBind, publicTrust, publicTrust},
		{publicBind, publicAddr},
		{publicBind, publicProxy, publicTrust},
		{storageFlag, publicBind},
		{publicBind, storageFlag, publicTrust},
		{publicBind, storageFlag, createFlag},
		{publicBind, "extra"},
		{cliMarker, publicBind},
		{publicBind, createFalse},
		{publicBind, importFlag + "="},
		{publicBind, validateFlag},
		{publicBind, storageFlag + "="},
		{publicBind, configFlag, path},
		{publicBind, companionFlag, companionAddr},
		{publicAddr + "127.0.0.1:8800"},
		{publicAddr + "[::1]:8000"},
		{publicAddr + "localhost:3000"},
		{publicAddr + ":3000"},
		{publicAddr + "127.0.0.1:0"},
		{publicAddr + "[::1%lo]:3000"},
		{publicAddr + "224.0.0.1:3000"},
		{publicAddr + "127.0.0.1:65536"},
		{publicBind, publicProxy + "0.0.0.0"},
		{publicBind, publicProxy + "::"},
		{publicBind, publicProxy + "ff02::1"},
		{publicBind, publicProxy + "fe80::1%lo"},
		{publicBind, publicProxy + "192.0.2.1:80"},
		{publicBind, publicProxy + "192.0.2.1,192.0.2.2"},
		{publicBind, publicProxy + "sensitive"},
	} {
		output := cli(t, home, false, append(base, args...)...)
		if strings.Contains(output, "sensitive") {
			t.Fatal(output)
		}
	}

	writeFixture(t, path, `{"metricsAddr":":0","sources":[{"url":"https://example.org/rss"}]}`)
	cli(t, home, false, append(base, publicBind)...)
}

func TestPrivateFeedConflicts(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := filepath.Join(home, "config.json")

	for _, extra := range []string{
		`"feedAddr":""`, `"feedAddr":null`, `"metricsAddr":":8800"`, `"broadcastType":"feed"`,
		`"feedAddr":"127.0.0.1:8801","broadcastType":"FEED"`, `"ignoreSensitive":"sensitive"`,
		`"sleepDurationBetweenBroadcasts":"sensitive"`,
	} {
		writeFixture(t, path, `{`+extra+`,"sources":[{"url":"https://example.org/rss"}]}`)

		output := cli(t, home, false, mirrorBind, mirrorAllow, configFlag, path, validateFlag)
		if strings.Contains(output, "sensitive") {
			t.Fatal(output)
		}
	}
}

func writeFixture(t *testing.T, path, text string) {
	t.Helper()

	err := os.WriteFile(path, []byte(text), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestFreshHome(t *testing.T) {
	t.Parallel()

	opml := filepath.Join(t.TempDir(), "feeds.opml")
	writeFixture(t, opml, `<opml><body><outline xmlUrl="https://example.org/rss"/></body></opml>`)

	for _, args := range [][]string{{createFlag}, {importFlag, opml}} {
		t.Run(args[0], func(t *testing.T) {
			t.Parallel()

			home := t.TempDir()
			cli(t, home, true, args...)
			cli(t, home, true, "-validate")

			path := filepath.Join(home, ".config", "mynews", "config.json")
			writeFixture(t, path, "preserve")

			output := cli(t, home, false, args...)
			if !strings.Contains(output, "exist") {
				t.Fatalf("expected explicit refusal, got %s", output)
			}

			data, err := os.ReadFile(path)
			if err != nil || string(data) != "preserve" {
				t.Fatalf("existing config changed: %q, %v", data, err)
			}
		})
	}
}

func TestValidateOffline(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := filepath.Join(home, "config.json")
	writeFixture(t, path, `{"scoring":{"enabled":true,"interests":["Linux"]},
		"sources":[{"url":"https://example.org/feed","matchKeywordsOrScore":true}]}`)

	output := cli(t, home, true, configFlag, path, "-validate")
	if !strings.Contains(output, "minScore") {
		t.Fatalf("missing zero threshold warning: %s", output)
	}

	_, err := os.Stat(filepath.Join(home, ".config"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("validate touched state directory: %v", err)
	}

	cli(t, home, true, configFlag, path, "-storage", home, "-validate")
	cli(t, home, false, configFlag, path, "-storage", home)
	cli(t, home, false, "-validate", "-create")

	writeFixture(t, path, `{"sources":[{"url":"not a URL"}]}`)

	for _, args := range [][]string{{configFlag, path}, {configFlag, path, validateFlag}} {
		if output := cli(t, home, false, args...); !strings.Contains(output, "HTTP(S)") {
			t.Fatalf("expected URL validation failure, got %s", output)
		}
	}
}

func TestHostedFeedOptIn(t *testing.T) {
	t.Parallel()

	const (
		sources = `"sources":[{"url":"https://example.org/public"}]`
		target  = `{"broadcastType":"feed",` + sources + `}`
		addr    = `"feedAddr":"127.0.0.1:8800",`
		apps    = `"apps":[{` + sources + `},` + target + `]`
	)

	home := t.TempDir()
	path := filepath.Join(home, "hosted.json")
	state := filepath.Join(home, "state")
	writeFixture(t, state+".feed.json", "corrupt")
	args := []string{configFlag, path, storageFlag, state}

	for _, invalid := range []string{
		`{` + apps + `}`,
		`{` + addr + sources + `}`,
		`{` + addr + `"apps":[` + target + `,` + target + `]}`,
		`{"feedAddr":":80",` + apps + `}`,
		`{"feedAddr":"127.0.0.1:65536",` + apps + `}`,
		`{` + addr + `"metricsAddr":"127.0.0.1:8800",` + apps + `}`,
		`{` + addr + `"metricsAddr":":8800",` + apps + `}`,
	} {
		writeFixture(t, path, invalid)
		cli(t, home, false, append(args, "-validate")...)
	}

	writeFixture(t, path, `{`+addr+apps+`}`)
	cli(t, home, true, append(args, "-validate")...)

	if output := cli(t, home, false, args...); !strings.Contains(output, "feed snapshot") {
		t.Fatal(output)
	}
}

func TestFeedBindFailure(t *testing.T) {
	t.Parallel()

	var config net.ListenConfig

	listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	home := t.TempDir()
	path := filepath.Join(home, "bind.json")
	writeFixture(t, path, `{"feedAddr":"`+listener.Addr().String()+`","apps":[{"broadcastType":"feed",
		"sources":[{"url":"https://example.org/rss"}]}]}`)

	output := cli(t, home, false, "-config", path)
	if !strings.Contains(output, "binding feed listener") {
		t.Fatal(output)
	}
}

func TestFeedOnlyOffline(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := filepath.Join(home, "config.json")
	base := filepath.Join(home, "state")

	writeFixture(t, path, `{"metricsAddr":":8801","scoring":{"enabled":true,"interests":["private"]},
		"apps":[{"broadcastType":"telegram","telegramBotAPIToken":"private",
		"sources":[{"url":"https://example.org/private"}]},
		{"broadcastType":"webhook","webhookURL":"private","sources":[{"url":"https://example.org/rss"}]}]}`)

	args := []string{configFlag, path, storageFlag, base, companionFlag, companionAddr, validateFlag}

	output := cli(t, home, true, args...)
	if !strings.Contains(output, "2 sources") || strings.Contains(output, "private") {
		t.Fatal(output)
	}

	files, err := os.ReadDir(home)
	if err != nil || len(files) != 1 {
		t.Fatalf("validation changed state: %v, %v", files, err)
	}

	for _, invalid := range []string{
		`{"sources":[]}`,
		`{"sources":[{"url":"private"}]}`,
		`{"sources":[{"url":"https://example.org","ignoreStoriesBefore":"private"}]}`,
		`{"private":true}`,
	} {
		writeFixture(t, path, invalid)

		if output := cli(t, home, false, args...); strings.Contains(output, "private") {
			t.Fatal(output)
		}
	}
}

func TestFeedOnlyRequiresExplicitFlags(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := filepath.Join(home, "config.json")
	base := filepath.Join(home, "state")

	writeFixture(t, path, `{"storageFilePath":"primary","sources":[{"url":"https://example.org/rss"}]}`)

	for _, args := range [][]string{
		{companionFlag, companionAddr},
		{companionFlag, companionAddr, "-storage="},
		{companionFlag, companionAddr, storageFlag, " "},
		{storageFlag, base, companionFlag, ""},
		{storageFlag, base, "-feed-only="},
		{storageFlag, base, companionFlag, "private:1234"},
		{storageFlag, base, companionFlag, ":8801"},
		{storageFlag, base, companionFlag, "127.0.0.1:0"},
		{storageFlag, base, companionFlag, "127.0.0.1:65536"},
		{storageFlag, base, companionFlag, "private", companionFlag, companionAddr},
		{storageFlag, base, "unexpected", companionFlag, companionAddr},
		{storageFlag, base, companionFlag, companionAddr, "-import-opml="},
	} {
		output := cli(t, home, false, append([]string{configFlag, path, validateFlag}, args...)...)
		if strings.Contains(output, "private") {
			t.Fatal(output)
		}
	}
}

func TestFeedOnlyCannotCreateConfig(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	opml := filepath.Join(home, "feeds.opml")
	writeFixture(t, opml, `<opml><body><outline xmlUrl="https://example.org/rss"/></body></opml>`)

	for _, args := range [][]string{{createFlag}, {importFlag, opml}} {
		output := cli(t, home, false, append([]string{companionFlag, companionAddr, storageFlag, "state"}, args...)...)
		if !strings.Contains(output, "incompatible") {
			t.Fatal(output)
		}
	}

	_, err := os.Stat(filepath.Join(home, ".config"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("configuration directory created: %v", err)
	}
}
