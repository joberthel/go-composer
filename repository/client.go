package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shyim/go-composer"
)

// ErrPackageNotFound is returned when a repository does not know a package.
var ErrPackageNotFound = errors.New("package not found")

// ErrListingNotSupported is returned by PackageNames and GetPackages when the
// repository does not expose a finite package list. Composer marks those
// repositories as lazy (metadata-url only, no available-packages and no inline
// root packages map). Callers should fall back to asking for packages by name
// via GetPackage, or use a repository that advertises its catalog.
var ErrListingNotSupported = errors.New("repository does not support package listing")

// Client is a client for a single Composer "type": "composer" repository (such
// as packagist.org or a private Satis/Packagist instance) speaking the V2
// metadata protocol.
type Client struct {
	// HTTPClient is used for all requests. When nil a client with a 10s
	// connect timeout and a 30s timeout per attempt is used. GET requests are
	// retried on transient failures with either client, and a retry first
	// closes the client's idle connections.
	HTTPClient *http.Client

	url  string         // canonical base URL, no trailing slash
	auth *composer.Auth // optional credentials applied per origin

	sleepFunc func(context.Context, time.Duration) error // waits between retries, nil = sleepContext

	mu   sync.Mutex
	root *RootFile
}

// New creates a client for the repository at repoURL. auth may be nil; when
// provided, credentials matching the request origin are attached.
func New(repoURL string, auth *composer.Auth) *Client {
	return &Client{
		url:  strings.TrimRight(repoURL, "/"),
		auth: auth,
	}
}

// URL returns the repository's canonical base URL.
func (c *Client) URL() string { return c.url }

var defaultHTTPClient = newDefaultHTTPClient(http.DefaultTransport)

// newDefaultHTTPClient gives up on an unanswered connect after 10s, as
// Composer does, so a retry starts before the 30s request timeout runs out.
// When base is not an *http.Transport, such as a wrapper an application
// installed as http.DefaultTransport, it is used as it is.
func newDefaultHTTPClient(base http.RoundTripper) *http.Client {
	transport, ok := base.(*http.Transport)
	if !ok {
		return &http.Client{Transport: base, Timeout: 30 * time.Second}
	}
	transport = transport.Clone()
	transport.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}

func (c *Client) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return defaultHTTPClient
}

// packagesJSONURL returns the URL of the repository root file, appending
// /packages.json unless the configured URL already points at a .json file.
func (c *Client) packagesJSONURL() string {
	if u, err := url.Parse(c.url); err == nil && strings.Contains(u.Path, ".json") {
		return c.url
	}
	return c.url + "/packages.json"
}

// canonicalizeURL resolves a possibly-relative URL advertised in the root file
// against the repository origin, matching Composer's behavior: a leading "/"
// is joined to scheme+host, everything else is returned unchanged.
func (c *Client) canonicalizeURL(raw string) string {
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "/") {
		if u, err := url.Parse(c.url); err == nil {
			return u.Scheme + "://" + u.Host + raw
		}
		return c.url
	}
	return raw
}

// loadRoot fetches and caches the repository root (packages.json).
func (c *Client) loadRoot(ctx context.Context) (*RootFile, error) {
	c.mu.Lock()
	if c.root != nil {
		root := c.root
		c.mu.Unlock()
		return root, nil
	}
	c.mu.Unlock()

	body, status, err := c.get(ctx, c.packagesJSONURL())
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("loading repository root %s: unexpected status %d", c.packagesJSONURL(), status)
	}

	var r RootFile
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("parsing repository root %s: %w", c.packagesJSONURL(), err)
	}

	r.MetadataURL = c.canonicalizeURL(r.MetadataURL)
	r.SearchURL = c.canonicalizeURL(r.SearchURL)
	r.ListURL = c.canonicalizeURL(r.ListURL)
	if r.SecurityAdvisories != nil {
		r.SecurityAdvisories.APIURL = c.canonicalizeURL(r.SecurityAdvisories.APIURL)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.root == nil {
		c.root = &r
	}
	return c.root, nil
}

// matchPackagePattern matches a name against a pattern using "*" as a wildcard
// for any substring (e.g. "vendor/*"), as used by available-package-patterns.
func matchPackagePattern(pattern, name string) bool {
	name = strings.ToLower(name)
	parts := strings.Split(strings.ToLower(pattern), "*")
	pos := 0
	for i, part := range parts {
		if part == "" {
			continue
		}
		idx := strings.Index(name[pos:], part)
		if idx < 0 {
			return false
		}
		if i == 0 && idx != 0 {
			return false
		}
		pos += idx + len(part)
	}
	// A pattern with no trailing wildcard must consume the whole name.
	if !strings.HasSuffix(pattern, "*") {
		return pos == len(name)
	}
	return true
}
