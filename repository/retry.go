package repository

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"
	"syscall"
	"time"
)

// The retry policy follows Composer's CurlDownloader, so a repository that
// Composer copes with does not fail here.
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

// isRetryableError reports whether a transport error is one of the failures
// Composer retries: an unresolvable host, a failed connect, a timeout, or a
// connection that was reset or broke while sending.
func isRetryableError(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	if isDialError(err) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isDialError reports whether a failed connect is anywhere in err. A proxied
// request wraps it as OpError{Op: "proxyconnect", Err: OpError{Op: "dial"}},
// and errors.As stops at the outer OpError.
func isDialError(err error) bool {
	for {
		var opErr *net.OpError
		if !errors.As(err, &opErr) {
			return false
		}
		if opErr.Op == "dial" {
			return true
		}
		err = opErr.Err
	}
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
