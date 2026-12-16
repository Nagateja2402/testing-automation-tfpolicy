package hcptf

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testRetryClient() *http.Client {
	return &http.Client{Transport: &retryTransport{
		base:        http.DefaultTransport,
		maxAttempts: 4,
		baseWait:    time.Millisecond,
		maxWait:     5 * time.Millisecond,
	}}
}

func TestRetryTransportRetries429AndReplaysBody(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if string(b) != "payload" {
			t.Errorf("attempt %d: body = %q, want %q", calls.Load()+1, b, "payload")
		}
		if calls.Add(1) <= 2 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	resp, err := testRetryClient().Post(srv.URL, "text/plain", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || calls.Load() != 3 {
		t.Fatalf("status %d after %d calls, want 200 after 3", resp.StatusCode, calls.Load())
	}
}

func TestRetryTransportGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	resp, err := testRetryClient().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || calls.Load() != 4 {
		t.Fatalf("status %d after %d calls, want 503 after 4", resp.StatusCode, calls.Load())
	}
}

func TestRetryTransportDoesNotRetryClientErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	resp, err := testRetryClient().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if calls.Load() != 1 {
		t.Fatalf("404 retried: %d calls", calls.Load())
	}
}

func TestPollToleratesTransientErrors(t *testing.T) {
	n := 0
	err := poll(t.Context(), time.Millisecond, time.Second, "thing", func() (bool, error) {
		n++
		if n < 3 {
			return false, &apiError{Status: http.StatusTooManyRequests}
		}
		return true, nil
	})
	if err != nil || n != 3 {
		t.Fatalf("poll err=%v after %d calls, want nil after 3", err, n)
	}
}
