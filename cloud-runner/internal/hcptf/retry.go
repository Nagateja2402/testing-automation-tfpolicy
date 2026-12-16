package hcptf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"time"
)

// Retry policy for every HCP Terraform request. HCP rate-limits per token
// (about 30 req/s), and a Stacks suite running many tests at once goes over
// it; a 429 must slow the request down, not fail the test.
const (
	retryMaxAttempts = 8
	retryBaseWait    = 1 * time.Second
	retryMaxWait     = 30 * time.Second
)

// retryTransport retries rate-limited (429), transient server errors
// (500, 502, 503, 504) and transient network errors with exponential backoff
// and jitter, honouring Retry-After when HCP sends it.
type retryTransport struct {
	base        http.RoundTripper
	maxAttempts int
	baseWait    time.Duration
	maxWait     time.Duration
}

func newRetryHTTPClient() *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	return &http.Client{Transport: &retryTransport{
		base:        base,
		maxAttempts: retryMaxAttempts,
		baseWait:    retryBaseWait,
		maxWait:     retryMaxWait,
	}}
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Buffer the body once so every attempt can replay it.
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		b, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("buffering request body: %w", err)
		}
		body = b
	}

	for attempt := 1; ; attempt++ {
		r := req.Clone(req.Context())
		if body != nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		}

		resp, err := t.base.RoundTrip(r)
		if !shouldRetry(req.Context(), resp, err) || attempt >= t.maxAttempts {
			return resp, err
		}

		wait := t.backoff(attempt, resp)
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(wait):
		}
	}
}

func shouldRetry(ctx context.Context, resp *http.Response, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		var nerr net.Error
		return errors.As(err, &nerr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// backoff returns Retry-After when present, else base*2^(attempt-1) capped at
// maxWait, with up to 50% jitter so parallel tests do not retry in lockstep.
func (t *retryTransport) backoff(attempt int, resp *http.Response) time.Duration {
	if resp != nil {
		if s := resp.Header.Get("Retry-After"); s != "" {
			if secs, err := strconv.Atoi(s); err == nil && secs >= 0 {
				return min(time.Duration(secs)*time.Second, t.maxWait) + jitter(t.baseWait)
			}
			if at, err := http.ParseTime(s); err == nil {
				return min(max(time.Until(at), 0), t.maxWait) + jitter(t.baseWait)
			}
		}
	}
	d := min(t.baseWait<<(attempt-1), t.maxWait)
	return d/2 + jitter(d/2)
}

func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(d)))
}

// isTransient reports whether err is worth another try at the call-site
// level (rate limiting / server errors that outlived the transport retries,
// or network errors).
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	var ae *apiError
	if errors.As(err, &ae) {
		switch ae.Status {
		case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	var nerr net.Error
	return errors.As(err, &nerr) || errors.Is(err, io.ErrUnexpectedEOF)
}
