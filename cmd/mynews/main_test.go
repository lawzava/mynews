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

const cliMarker = "--"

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

	for _, args := range [][]string{{"-create"}, {"-import-opml", opml}} {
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

	const configFlag = "-config"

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

	for _, args := range [][]string{{configFlag, path}, {configFlag, path, "-validate"}} {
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
	args := []string{"-config", path, "-storage", state}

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
