package repository

import (
	"context"
	"github.com/shyim/go-composer"
	"github.com/shyim/go-composer/internal/testassert"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// newTestRepo wires a Client to an httptest server. Retries do not wait.
func newTestRepo(t *testing.T, handler http.HandlerFunc, auth *composer.Auth) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	repo := New(srv.URL, auth)
	repo.HTTPClient = srv.Client()
	repo.sleepFunc = func(context.Context, time.Duration) error { return nil }
	return repo, srv
}

func mustHost(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	testassert.RequireNoError(t, err)
	return u.Host
}
