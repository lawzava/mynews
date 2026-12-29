package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const handshake = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
`

func TestSearchNews(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		calls.Add(1)

		if r.RequestURI != feedPath {
			t.Errorf("unexpected upstream path: %s", r.RequestURI)
		}

		_, _ = fmt.Fprint(writer, `{"version":1,"extra":true,"items":[
			{"id":"00000000000000000000000000000001","title":"Other","url":"https://example.org/a",
			"publishedAt":"2026-03-05T00:00:00Z"},
			{"id":"00000000000000000000000000000002","title":"Wanted","summary":"Linux","url":"https://example.org/b",
			"extra":{"value":"ignored"},
			"publishedAt":"2026-03-04T00:00:00Z"},
			{"id":"00000000000000000000000000000003","title":"Linux old","url":"https://example.org/c",
			"publishedAt":"2026-02-03T00:00:00Z"}]}`)
	}))
	defer server.Close()

	const input = handshake + `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search_news",` +
		`"arguments":{"query":"linux","since":"2026-03-01T00:00:00Z","limit":2}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search_news","arguments":{"url":"http://bad"}}}
{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"search_news","arguments":{"limit":999}}}
{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"search_news","arguments":{"limit":1}}}
{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"search_news","arguments":{"since":null}}}
`

	var output bytes.Buffer

	err := serve(t.Context(), server.URL+feedPath, strings.NewReader(input), &output)
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 7 || calls.Load() != 1 {
		t.Fatal(output.String())
	}

	checkReplies(t, lines)
}

func checkReplies(t *testing.T, lines []string) {
	t.Helper()

	const (
		invalid = "-32602"
		match   = "Wanted"
		other   = "Other"
	)

	for i, expected := range []string{
		`"protocolVersion":"2025-06-18"`, "search_news", match, invalid, invalid, other, invalid,
	} {
		if !strings.Contains(lines[i], expected) {
			t.Fatalf("expected %s in %s", expected, lines[i])
		}
	}

	if strings.Contains(lines[2], other) || strings.Contains(lines[2], "old") || strings.Contains(lines[5], match) {
		t.Fatal(lines[2])
	}

	for _, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Fatal(line)
		}
	}
}

func TestNoRedirect(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != feedPath {
			t.Error("followed a redirect")
		}

		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer server.Close()

	const input = handshake + `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search_news"}}`

	var output bytes.Buffer

	err := serve(t.Context(), server.URL+feedPath, strings.NewReader(input), &output)

	body := output.String()
	if err != nil || !strings.Contains(body, `"isError":true`) || strings.Contains(body, server.URL) {
		t.Fatalf("%v: %s", err, output.String())
	}
}
