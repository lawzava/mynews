package broadcast

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

type Story struct {
	Title   string  `json:"title"`
	URL     string  `json:"url"`
	Summary string  `json:"summary,omitempty"`
	Score   float64 `json:"score,omitempty"`
	Reason  string  `json:"scoreReason,omitempty"`
}

// Delivery metadata belongs to one queued send, never to the serialized Story.
type Delivery struct {
	ID          string
	PublishedAt time.Time
}

type deliveryKey struct{}

func WithDelivery(ctx context.Context, delivery Delivery) context.Context {
	return context.WithValue(ctx, deliveryKey{}, delivery)
}

func DeliveryFrom(ctx context.Context) Delivery {
	delivery, _ := ctx.Value(deliveryKey{}).(Delivery)

	return delivery
}

type Broadcast interface {
	Send(ctx context.Context, message Story) error
	Name() string
}

// PermanentError means replaying the same request cannot fix a rejected payload
// or invalid destination. Unknown errors are retryable unless the caller stopped.
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

func IsPermanent(err error) bool {
	var permanent *PermanentError

	return errors.As(err, &permanent)
}

func classifyStatus(code int, err error) error {
	if code >= http.StatusMultipleChoices && code < http.StatusBadRequest {
		return &PermanentError{Err: fmt.Errorf("%w: redirect refused; use the final URL", err)}
	}

	if code >= http.StatusBadRequest && code < http.StatusInternalServerError &&
		code != http.StatusRequestTimeout && code != http.StatusTooManyRequests && code != http.StatusTooEarly {
		return &PermanentError{Err: err}
	}

	return err
}

const sendTimeout = 30 * time.Second

var (
	errInvalidRequest = errors.New("invalid broadcast request URL")
	errBadStatus      = errors.New("broadcast returned a non-2xx status")
)

func post(ctx context.Context, endpoint string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil || req.URL.Host == "" || (req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		return nil, &PermanentError{Err: errInvalidRequest}
	}

	req.Header.Set("Content-Type", "application/json")

	client := new(http.Client)
	client.Timeout = sendTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	resp, err := client.Do(req)
	if err != nil {
		// net/http wraps transport errors with the full secret-bearing URL.
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}

		return nil, fmt.Errorf("posting broadcast: %w", err)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_ = resp.Body.Close()

		return nil, classifyStatus(resp.StatusCode, fmt.Errorf("%w: %d", errBadStatus, resp.StatusCode))
	}

	return resp, nil
}
