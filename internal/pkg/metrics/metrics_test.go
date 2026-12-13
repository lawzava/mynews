package metrics_test

import (
	"mynews/internal/pkg/metrics"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestFirstStall(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		met := metrics.New(time.Minute)
		check := func(path string, want int) {
			t.Helper()

			rec := httptest.NewRecorder()
			met.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))

			if rec.Code != want {
				t.Fatalf("%s=%d want %d", path, rec.Code, want)
			}
		}

		const health, ready = "/healthz", "/readyz"

		check(health, http.StatusOK)
		check(ready, http.StatusServiceUnavailable)
		time.Sleep(2 * time.Minute)
		check(health, http.StatusServiceUnavailable)
		met.CycleCompleted(time.Now(), time.Now())
		check(health, http.StatusOK)
		check(ready, http.StatusOK)
		time.Sleep(2 * time.Minute)
		check(ready, http.StatusServiceUnavailable)
		check(health, http.StatusServiceUnavailable)
		met.CycleCompleted(time.Now(), time.Time{})
		check(health, http.StatusOK)
		check(ready, http.StatusServiceUnavailable)
	})
}
