package repository

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/shyim/go-composer/internal/testassert"
)

// newRetryRepo answers each request with respond(n), n counting from 1, and
// records the waits between attempts.
func newRetryRepo(t *testing.T, respond func(w http.ResponseWriter, r *http.Request, n int)) (*Client, *atomic.Int32, *[]time.Duration) {
	t.Helper()
	var calls atomic.Int32
	repo, _ := newTestRepo(t, func(w http.ResponseWriter, r *http.Request) {
		respond(w, r, int(calls.Add(1)))
	}, nil)
	var delays []time.Duration
	repo.sleepFunc = func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	}
	return repo, &calls, &delays
}

func TestGetRetriesRetryableStatus(t *testing.T) {
	repo, calls, delays := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})

	body, status, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusOK, status)
	testassert.Equal(t, `{}`, string(body))
	testassert.Equal(t, int32(3), calls.Load())
	testassert.Equal(t, []time.Duration{0, 100 * time.Millisecond}, *delays)
}

func TestGetReturnsLastResponseAfterMaxRetries(t *testing.T) {
	repo, calls, delays := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusBadGateway)
	})

	_, status, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusBadGateway, status)
	testassert.Equal(t, int32(4), calls.Load())
	testassert.Equal(t, []time.Duration{0, 100 * time.Millisecond, 500 * time.Millisecond}, *delays)
}

func TestGetDoesNotRetryOtherStatus(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				w.WriteHeader(status)
			})

			_, got, err := repo.get(context.Background(), repo.URL()+"/packages.json")
			testassert.RequireNoError(t, err)
			testassert.Equal(t, status, got)
			testassert.Equal(t, int32(1), calls.Load())
		})
	}
}

func TestGetHonorsRetryAfter(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		retryAfter string
		calls      int32
		delays     []time.Duration
	}{
		{"rate limit with delay", http.StatusTooManyRequests, "2", 2, []time.Duration{2 * time.Second}},
		{"rate limit beyond the cap", http.StatusTooManyRequests, "120", 1, nil},
		{"retryable status beyond the cap", http.StatusServiceUnavailable, "120", 2, []time.Duration{0}},
		{"zero delay", http.StatusServiceUnavailable, "0", 2, []time.Duration{0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, calls, delays := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				if n == 1 {
					w.Header().Set("Retry-After", tc.retryAfter)
					w.WriteHeader(tc.status)
					return
				}
				_, _ = w.Write([]byte(`{}`))
			})

			_, _, err := repo.get(context.Background(), repo.URL()+"/packages.json")
			testassert.RequireNoError(t, err)
			testassert.Equal(t, tc.calls, calls.Load())
			testassert.Equal(t, tc.delays, *delays)
		})
	}
}

func TestGetWaitsWithoutSleepFunc(t *testing.T) {
	repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	repo.sleepFunc = nil

	_, status, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusOK, status)
	testassert.Equal(t, int32(2), calls.Load())
}

func TestGetRetriesTruncatedBody(t *testing.T) {
	repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			w.Header().Set("Content-Length", "10")
		}
		_, _ = w.Write([]byte(`{}`))
	})

	body, status, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusOK, status)
	testassert.Equal(t, `{}`, string(body))
	testassert.Equal(t, int32(2), calls.Load())
}

func TestGetReturnsLastErrorWhenBodyStaysTruncated(t *testing.T) {
	repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte(`{}`))
	})

	_, status, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	testassert.Contains(t, err.Error(), "gave up after 4 attempts")
	testassert.Equal(t, http.StatusOK, status)
	testassert.Equal(t, int32(4), calls.Load())
}

func TestPostIsNotRetried(t *testing.T) {
	repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	_, status, err := repo.post(context.Background(), repo.URL()+"/advisories.json", url.Values{"packages[]": {"acme/lib"}})
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusServiceUnavailable, status)
	testassert.Equal(t, int32(1), calls.Load())
}

func TestGetIsNotRetriedWhenRetriesAreDisabled(t *testing.T) {
	repo, calls, delays := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	repo.DisableRetries = true

	_, status, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusServiceUnavailable, status)
	testassert.Equal(t, int32(1), calls.Load())
	testassert.Empty(t, *delays)
}

func TestGetReturnsErrorAsItIsWhenRetriesAreDisabled(t *testing.T) {
	repo, calls, delays := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		conn, _, err := http.NewResponseController(w).Hijack()
		testassert.RequireNoError(t, err)
		_ = conn.Close()
	})
	repo.DisableRetries = true

	_, _, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	// The error of the HTTP client itself, not one wrapped with the attempts.
	_, isURLError := err.(*url.Error)
	testassert.True(t, isURLError)
	testassert.Equal(t, int32(1), calls.Load())
	testassert.Empty(t, *delays)
}

func TestGetRetriesResetConnection(t *testing.T) {
	repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			conn, _, err := http.NewResponseController(w).Hijack()
			testassert.RequireNoError(t, err)
			// A zero linger closes with RST instead of FIN.
			testassert.RequireNoError(t, conn.(*net.TCPConn).SetLinger(0))
			_ = conn.Close()
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})

	_, status, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusOK, status)
	testassert.Equal(t, int32(2), calls.Load())
}

func TestGetRetriesConnectionClosedWithoutResponse(t *testing.T) {
	repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			conn, _, err := http.NewResponseController(w).Hijack()
			testassert.RequireNoError(t, err)
			_ = conn.Close()
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})

	_, status, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusOK, status)
	testassert.Equal(t, int32(2), calls.Load())
}

func TestGetDoesNotRetryUntrustedCertificate(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the server logs the handshake the client rejects
	srv.StartTLS()
	t.Cleanup(srv.Close)

	repo := New(srv.URL, nil)
	repo.HTTPClient = &http.Client{Transport: &http.Transport{}} // does not trust the test certificate
	waits := 0
	repo.sleepFunc = func(context.Context, time.Duration) error {
		waits++
		return nil
	}

	_, _, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	var certErr *tls.CertificateVerificationError
	testassert.True(t, errors.As(err, &certErr))
	testassert.NotContains(t, err.Error(), "gave up")
	testassert.Equal(t, 0, waits)
}

func TestGetRetriesTimeout(t *testing.T) {
	repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 {
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	repo.HTTPClient.Timeout = 100 * time.Millisecond

	_, status, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusOK, status)
	testassert.Equal(t, int32(2), calls.Load())
}

func TestGetReportsAttemptsWhenGivingUp(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	testassert.RequireNoError(t, err)
	addr := listener.Addr().String()
	testassert.RequireNoError(t, listener.Close())

	repo := New("http://"+addr, nil)
	waits := 0
	repo.sleepFunc = func(context.Context, time.Duration) error {
		waits++
		return nil
	}

	_, _, err = repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.Error(t, err)
	testassert.Contains(t, err.Error(), "gave up after 4 attempts")
	// The errno of a refused connect differs by platform, the failed dial does not.
	var opErr *net.OpError
	testassert.True(t, errors.As(err, &opErr))
	testassert.Equal(t, "dial", opErr.Op)
	testassert.Equal(t, 3, waits)
}

func TestGetStopsWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo, calls, delays := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	_, _, _ = repo.get(ctx, repo.URL()+"/packages.json")
	testassert.Equal(t, int32(1), calls.Load())
	testassert.Empty(t, *delays)
}

func TestGetDoesNotReportRetriesAsExhaustedWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		cancel()
		<-r.Context().Done()
	})

	_, _, err := repo.get(ctx, repo.URL()+"/packages.json")
	testassert.ErrorIs(t, err, context.Canceled)
	testassert.NotContains(t, err.Error(), "gave up")
	testassert.Equal(t, int32(2), calls.Load())
}

func TestGetRetriesRefusedProxyConnect(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	testassert.RequireNoError(t, err)
	proxyURL := &url.URL{Scheme: "http", Host: listener.Addr().String()}
	testassert.RequireNoError(t, listener.Close())

	repo := New("http://repo.example", nil)
	repo.HTTPClient = &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	waits := 0
	repo.sleepFunc = func(context.Context, time.Duration) error {
		waits++
		return nil
	}

	_, _, err = repo.get(context.Background(), repo.URL()+"/packages.json")
	var opErr *net.OpError
	testassert.True(t, errors.As(err, &opErr))
	testassert.Equal(t, "proxyconnect", opErr.Op)
	testassert.Equal(t, 3, waits)
}

func TestGetStopsWhenWaitIsCanceled(t *testing.T) {
	repo, calls, _ := newRetryRepo(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	repo.sleepFunc = func(context.Context, time.Duration) error { return context.Canceled }

	_, _, err := repo.get(context.Background(), repo.URL()+"/packages.json")
	testassert.ErrorIs(t, err, context.Canceled)
	testassert.Equal(t, int32(1), calls.Load())
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return false }

func TestIsRetryableError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"unresolvable host", &url.Error{Op: "Get", Err: &net.DNSError{Err: "no such host", Name: "repo.example"}}, true},
		{"refused connect", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, true},
		{"refused proxy connect", &url.Error{Op: "Get", Err: &net.OpError{Op: "proxyconnect", Err: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}}, true},
		{"reset connection", &net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, true},
		{"timeout", &url.Error{Op: "Get", Err: timeoutError{}}, true},
		{"closed without a response", &url.Error{Op: "Get", Err: io.EOF}, true},
		{"truncated body", io.ErrUnexpectedEOF, true},
		{"any other error", errors.New("stream error: stream ID 1; INTERNAL_ERROR"), true},
		{"untrusted certificate", &url.Error{Op: "Get", Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testassert.Equal(t, tc.want, isRetryableError(tc.err))
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{"", 0, false},
		{"5", 5 * time.Second, true},
		{"999999999", 999999999 * time.Second, true},
		{"1000000000", 0, false},
		{"-1", 0, false},
		{"soon", 0, false},
		{"Fri, 04 Dec 2026 12:00:30 GMT", 30 * time.Second, true},
		{"Friday, 04-Dec-26 12:00:30 GMT", 30 * time.Second, true},
		{"Fri Dec  4 12:00:30 2026", 30 * time.Second, true},
		{"Fri, 04 Dec 2026 11:00:00 GMT", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			got, ok := parseRetryAfter(tc.value, now)
			testassert.Equal(t, tc.ok, ok)
			testassert.Equal(t, tc.want, got)
		})
	}
}

func TestSleepContext(t *testing.T) {
	testassert.NoError(t, sleepContext(context.Background(), 0))
	testassert.NoError(t, sleepContext(context.Background(), time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	testassert.ErrorIs(t, sleepContext(ctx, 0), context.Canceled)
	testassert.ErrorIs(t, sleepContext(ctx, time.Hour), context.Canceled)
}

type wrappedTransport struct{ http.RoundTripper }

func TestDefaultHTTPClient(t *testing.T) {
	var cache defaultClientCache
	base := &http.Transport{}

	client := cache.get(base)
	testassert.Equal(t, 30*time.Second, client.Timeout)
	transport, ok := client.Transport.(*http.Transport)
	testassert.True(t, ok)
	testassert.RequireNotNil(t, transport)
	testassert.True(t, transport != base, "the base transport is cloned, not changed")
	testassert.NotNil(t, transport.DialContext)
	testassert.Nil(t, base.DialContext)
	testassert.Same(t, client, cache.get(base))

	testassert.Same(t, defaultClients.get(http.DefaultTransport), New(PackagistURL, nil).client())
}

func TestDefaultHTTPClientFollowsReplacedTransport(t *testing.T) {
	var cache defaultClientCache
	first := cache.get(&http.Transport{})

	replacement := &http.Transport{MaxIdleConns: 7}
	second := cache.get(replacement)
	testassert.True(t, second != first, "a replaced transport is cloned again")
	testassert.Equal(t, 7, second.Transport.(*http.Transport).MaxIdleConns)
	testassert.Same(t, second, cache.get(replacement))
}

func TestDefaultHTTPClientUsesWrappedTransportAsItIs(t *testing.T) {
	var cache defaultClientCache
	client := cache.get(wrappedTransport{http.DefaultTransport})
	testassert.Same(t, plainHTTPClient, client)
	testassert.Nil(t, client.Transport)
	testassert.Equal(t, 30*time.Second, client.Timeout)
}

func TestDefaultHTTPClientKeepsDialer(t *testing.T) {
	var cache defaultClientCache
	var left time.Duration
	errDialed := errors.New("dialed")
	base := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		deadline, ok := ctx.Deadline()
		testassert.True(t, ok)
		left = time.Until(deadline)
		return nil, errDialed
	}}

	transport := cache.get(base).Transport.(*http.Transport)
	_, err := transport.DialContext(context.Background(), "tcp", "repo.example:443")
	testassert.ErrorIs(t, err, errDialed)
	testassert.True(t, left > 0 && left <= connectTimeout, "the dialer gets the connect timeout as its deadline")
}

func TestDefaultHTTPClientKeepsDeprecatedDial(t *testing.T) {
	var cache defaultClientCache
	base := &http.Transport{Dial: func(string, string) (net.Conn, error) { return nil, errors.New("dialed") }}

	transport := cache.get(base).Transport.(*http.Transport)
	testassert.Nil(t, transport.DialContext)
	testassert.NotNil(t, transport.Dial)
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A transport installed after this package was initialized, as a mock or a
// tracing wrapper is, must receive the requests.
func TestDefaultHTTPClientSendsThroughReplacedDefaultTransport(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })

	hits := 0
	http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		hits++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})

	body, status, err := New("http://repo.invalid", nil).get(context.Background(), "http://repo.invalid/packages.json")
	testassert.RequireNoError(t, err)
	testassert.Equal(t, http.StatusOK, status)
	testassert.Equal(t, `{}`, string(body))
	testassert.Equal(t, 1, hits)
}
