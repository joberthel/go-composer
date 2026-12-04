package repository

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// The status codes, the delays and the Retry-After handling follow Composer's
// CurlDownloader, so a repository that Composer copes with does not fail here.
// Transport errors are retried more freely than Composer does, see
// isRetryableError.
const (
	maxRetries = 3

	// maxRetryAfter caps how long a Retry-After header may hold a request.
	maxRetryAfter = 60 * time.Second

	connectTimeout = 10 * time.Second
)

var retryableStatusCodes = []int{
	http.StatusLocked,
	http.StatusTooEarly,
	http.StatusInternalServerError,
	http.StatusBadGateway,
	http.StatusServiceUnavailable,
	http.StatusGatewayTimeout,
	http.StatusInsufficientStorage,
	http.StatusNotExtended,
}

// backoff returns the default wait before the given retry, counted from 1.
func backoff(retry int) time.Duration {
	switch {
	case retry >= 3:
		return 500 * time.Millisecond
	case retry == 2:
		return 100 * time.Millisecond
	default:
		return 0
	}
}

// isRetryableError reports whether a transport error is worth another attempt.
// Every one is, except a certificate that fails verification, which a retry
// cannot change. Composer retries only a list of errors, which leaves out a
// connection closed without a response and a truncated body, though a GET can
// be repeated after either.
func isRetryableError(err error) bool {
	var certErr *tls.CertificateVerificationError
	return !errors.As(err, &certErr)
}

// statusRetryDelay decides whether a response is retried and how long to wait
// first. A 429 is only retried when the server said when to come back.
func statusRetryDelay(status int, header http.Header, retry int, now time.Time) (time.Duration, bool) {
	retryAfter, hasRetryAfter := parseRetryAfter(header.Get("Retry-After"), now)
	retryableByStatus := slices.Contains(retryableStatusCodes, status)
	retryableByHeader := status == http.StatusTooManyRequests && hasRetryAfter
	if !retryableByStatus && !retryableByHeader {
		return 0, false
	}

	if hasRetryAfter && retryAfter > maxRetryAfter {
		if !retryableByStatus {
			return 0, false
		}
		hasRetryAfter = false
	}

	if hasRetryAfter && retryAfter > 0 {
		return retryAfter, true
	}
	return backoff(retry), true
}

// parseRetryAfter reads a Retry-After value in either form RFC 9110 allows,
// delay-seconds or an HTTP-date, as the time left to wait.
func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	if value == "" {
		return 0, false
	}

	// More digits would overflow, and are no interval anyone can mean.
	if len(value) <= 9 && isDigits(value) {
		seconds, _ := strconv.Atoi(value)
		return time.Duration(seconds) * time.Second, true
	}

	if at, err := http.ParseTime(value); err == nil {
		return max(0, at.Sub(now).Truncate(time.Second)), true
	}
	return 0, false
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
