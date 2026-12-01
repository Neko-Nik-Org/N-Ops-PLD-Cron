// Package fetch downloads HIBP Pwned Passwords range responses.
package fetch

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/Neko-Nik-Org/N-Ops-PLD-Cron/internal/sha1t48"
)

const (
	DefaultBaseURL = "https://api.pwnedpasswords.com/range/"
	maxBodyBytes   = 8 << 20 // a range response is ~80 KB; cap protects memory
	maxBackoff     = 60 * time.Second
)

type Config struct {
	BaseURL    string
	UserAgent  string
	Workers    int           // sizes the connection pool
	Timeout    time.Duration // per attempt
	MaxRetries int           // attempts after the first
}

type Client struct {
	cfg       Config
	http      *http.Client
	wireBytes atomic.Int64 // compressed bytes actually received
}

// Result of one prefix fetch.
type Result struct {
	Body        []byte // decompressed body (nil when NotModified)
	ETag        string
	NotModified bool // server answered 304 to our If-None-Match
}

func New(cfg Config) *Client {
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        cfg.Workers * 2,
		MaxIdleConnsPerHost: cfg.Workers * 2,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
		// We request gzip ourselves so we can count wire bytes.
		DisableCompression: true,
	}
	return &Client{cfg: cfg, http: &http.Client{Transport: tr}}
}

// WireBytes is the total number of (compressed) body bytes received so far.
func (c *Client) WireBytes() int64 { return c.wireBytes.Load() }

// Range fetches one prefix, retrying transient failures with exponential
// backoff + jitter. If etag is non-empty it is sent as If-None-Match.
func (c *Client) Range(ctx context.Context, prefix uint32, etag string) (Result, error) {
	var lastErr error
	for attempt := 0; attempt <= c.cfg.MaxRetries; attempt++ {
		if attempt > 0 {
			wait := backoff(attempt)
			var re *retryAfterError
			if errors.As(lastErr, &re) && re.after > wait {
				wait = re.after
			}
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-time.After(wait):
			}
		}
		res, err := c.once(ctx, prefix, etag)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		var pe *permanentError
		if errors.As(err, &pe) {
			return Result{}, err
		}
		lastErr = err
	}
	return Result{}, fmt.Errorf("prefix %05X: giving up after %d attempts: %w", prefix, c.cfg.MaxRetries+1, lastErr)
}

func (c *Client) once(ctx context.Context, prefix uint32, etag string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.BaseURL+sha1t48.PrefixHex(prefix), nil)
	if err != nil {
		return Result{}, &permanentError{err}
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Accept-Encoding", "gzip")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotModified:
		io.Copy(io.Discard, resp.Body)
		return Result{ETag: etag, NotModified: true}, nil
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return Result{}, &retryAfterError{status: resp.StatusCode, after: parseRetryAfter(resp.Header.Get("Retry-After"))}
	default:
		return Result{}, &permanentError{fmt.Errorf("prefix %05X: HTTP %s", prefix, resp.Status)}
	}

	cr := &countingReader{r: io.LimitReader(resp.Body, maxBodyBytes)}
	var body io.Reader = cr
	if resp.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(cr)
		if err != nil {
			c.wireBytes.Add(cr.n)
			return Result{}, fmt.Errorf("prefix %05X: gzip: %w", prefix, err)
		}
		defer zr.Close()
		body = zr
	}
	data, err := io.ReadAll(io.LimitReader(body, maxBodyBytes))
	c.wireBytes.Add(cr.n)
	if err != nil {
		return Result{}, fmt.Errorf("prefix %05X: read body: %w", prefix, err)
	}
	return Result{Body: data, ETag: resp.Header.Get("ETag")}, nil
}

func backoff(attempt int) time.Duration {
	d := 250 * time.Millisecond << min(attempt-1, 8)
	d = min(d, maxBackoff)
	return d/2 + rand.N(d/2+1) // jitter in [d/2, d]
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil {
		return min(time.Duration(s)*time.Second, 5*time.Minute)
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(time.Until(t), 5*time.Minute)
	}
	return 0
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

type retryAfterError struct {
	status int
	after  time.Duration
}

func (e *retryAfterError) Error() string { return fmt.Sprintf("HTTP %d", e.status) }
