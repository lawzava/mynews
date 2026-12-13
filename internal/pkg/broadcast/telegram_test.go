//nolint:testpackage // uses the unexported baseURL seam to point at a test server
package broadcast

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testTargets(t *testing.T, endpoint string) []Broadcast {
	t.Helper()

	webhook, err := NewWebhookClient(endpoint)
	if err != nil {
		t.Fatal(err)
	}

	return []Broadcast{webhook, Telegram{BotAPIToken: "token", ChatID: "chat", baseURL: endpoint}}
}

func TestSendFailureClass(t *testing.T) {
	t.Parallel()

	for status, permanent := range map[int]bool{400: true, 413: true, 422: true, 408: false, 429: false, 503: false} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer server.Close()

			var story Story

			for _, target := range testTargets(t, server.URL) {
				err := target.Send(t.Context(), story)
				if err == nil || IsPermanent(err) != permanent {
					t.Errorf("%s status %d: unexpected error %v", target.Name(), status, err)
				}
			}
		})
	}
}

func TestSendDeadline(t *testing.T) {
	t.Parallel()

	var story Story

	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer server.Close()

	for _, target := range testTargets(t, server.URL) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		err := target.Send(ctx, story)

		cancel()

		if !errors.Is(err, context.DeadlineExceeded) || IsPermanent(err) {
			t.Fatalf("%s: expected deadline, got %v", target.Name(), err)
		}
	}

	for _, target := range testTargets(t, "http://%zz") {
		if !IsPermanent(target.Send(t.Context(), story)) {
			t.Fatalf("%s: invalid request should fail permanently", target.Name())
		}
	}
}

func TestTransportFailure(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()

	var story Story

	for _, target := range testTargets(t, server.URL) {
		err := target.Send(t.Context(), story)
		if err == nil || IsPermanent(err) || strings.Contains(err.Error(), "token") {
			t.Errorf("%s: expected retryable network error without request URL, got %v", target.Name(), err)
		}
	}
}

func TestPostRedirect(t *testing.T) {
	t.Parallel()

	var (
		redirected atomic.Bool
		story      Story
	)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/other" {
			redirected.Store(true)

			_, _ = writer.Write([]byte(`{"ok":true}`))

			return
		}

		http.Redirect(writer, request, "/other?secret=hidden", http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	for _, target := range testTargets(t, server.URL) {
		err := target.Send(t.Context(), story)
		if !IsPermanent(err) || redirected.Load() || !strings.Contains(err.Error(), "final URL") ||
			strings.Contains(err.Error(), "hidden") || strings.Contains(err.Error(), "token") {
			t.Errorf("%s: unexpected redirect handling: %v", target.Name(), err)
		}
	}
}

func TestTelegramKeyboardRequiresLink(t *testing.T) {
	t.Parallel()

	for _, link := range []string{"", "https://example.org/story"} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var payload map[string]json.RawMessage

			err := json.NewDecoder(request.Body).Decode(&payload)
			if _, present := payload["reply_markup"]; err != nil || present != (link != "") {
				t.Errorf("link %q: reply markup present=%t, err=%v", link, present, err)
			}

			_, _ = writer.Write([]byte(`{"ok":true}`))
		}))
		client := Telegram{BotAPIToken: "t", ChatID: "c", baseURL: server.URL}

		var story Story

		story.Title, story.URL = "story", link
		err := client.Send(t.Context(), story)

		server.Close()

		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestTelegramSendPayload(t *testing.T) {
	t.Parallel()

	var gotPath, gotBody string

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		gotPath = request.URL.Path
		raw, _ := io.ReadAll(request.Body)
		gotBody = string(raw)

		_, _ = writer.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	const testChatID = "chat42"

	client := &Telegram{BotAPIToken: "secret-token", ChatID: testChatID, baseURL: server.URL}

	message := Story{Title: "AI wins. Big!", URL: "https://ex.com/a", Summary: "recap", Score: 0.9, Reason: "ai"}

	err := client.Send(t.Context(), message)
	if err != nil {
		t.Fatalf("send: %v", err)
	}

	if gotPath != "/botsecret-token/sendMessage" {
		t.Errorf("request path = %q, want /botsecret-token/sendMessage", gotPath)
	}

	var payload struct {
		ChatID    string `json:"chat_id"`    //nolint:tagliatelle // telegram API schema
		ParseMode string `json:"parse_mode"` //nolint:tagliatelle // telegram API schema
		Text      string `json:"text"`
	}

	err = json.Unmarshal([]byte(gotBody), &payload)
	if err != nil {
		t.Fatalf("body not JSON: %v (%q)", err, gotBody)
	}

	if payload.ChatID != testChatID {
		t.Errorf("chat_id = %q, want %q", payload.ChatID, testChatID)
	}

	if payload.ParseMode != telegramParseMode {
		t.Errorf("parse_mode = %q, want %q", payload.ParseMode, telegramParseMode)
	}

	// MarkdownV2 reserved characters in the title must be backslash-escaped.
	if !strings.Contains(payload.Text, `Big\!`) || !strings.Contains(payload.Text, `wins\.`) {
		t.Errorf("text not MarkdownV2-escaped: %q", payload.Text)
	}
}

func TestTelegramSendAPIError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(`{"ok":false,"description":"chat not found"}`))
	}))
	defer server.Close()

	client := &Telegram{BotAPIToken: "t", ChatID: "c", baseURL: server.URL}

	err := client.Send(t.Context(), Story{Title: "x", URL: "y", Summary: "", Score: 0, Reason: ""})
	if err == nil {
		t.Fatal("expected an error when Telegram responds ok:false")
	}
}

func TestTelegramPermanentAPIError(t *testing.T) {
	t.Parallel()

	var story Story

	for body, permanent := range map[string]bool{
		`{"ok":false,"error_code":400}`: true,
		`{"ok":false,"error_code":429}`: false,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte(body))
		}))
		client := &Telegram{BotAPIToken: "t", ChatID: "c", baseURL: server.URL}

		err := client.Send(t.Context(), story)

		server.Close()

		if err == nil || IsPermanent(err) != permanent {
			t.Errorf("Telegram API response %s: unexpected error %v", body, err)
		}
	}
}
