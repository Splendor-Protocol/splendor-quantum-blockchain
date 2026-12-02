package sqpl

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"time"
)

const maxMessageBytes = 16 << 20

var errBodyTooLarge = errors.New("body too large")

type Limits struct {
	RequestBytes  int64
	ResponseBytes int64
	Timeout       time.Duration
	Concurrency   int
	Requests      int
	Window        time.Duration
}

func DefaultLimits() Limits {
	return Limits{RequestBytes: 1 << 20, ResponseBytes: 1 << 20, Timeout: 10 * time.Second,
		Concurrency: 32, Requests: 60, Window: time.Minute}
}

func (l Limits) validate() error {
	if l.RequestBytes < 128 || l.RequestBytes > maxMessageBytes || l.ResponseBytes < 256 || l.ResponseBytes > maxMessageBytes {
		return fmt.Errorf("request and response limits must be within 128–%d and 256–%d bytes", maxMessageBytes, maxMessageBytes)
	}
	if l.Timeout <= 0 || l.Timeout > 5*time.Minute || l.Concurrency <= 0 || l.Concurrency > 4096 || l.Requests <= 0 || l.Window <= 0 {
		return errors.New("invalid timeout, concurrency or request quota")
	}
	return nil
}

func readBounded(r io.Reader, length, limit int64) ([]byte, error) {
	if length > limit {
		return nil, errBodyTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(b)) > limit {
		return nil, errBodyTooLarge
	}
	return b, err
}

func envelope(w http.ResponseWriter, r *http.Request, path string) bool {
	w.Header().Set("Cache-Control", "no-store")
	if !matchesEndpoint(r, path) {
		w.WriteHeader(http.StatusNotFound)
		return false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return false
	}
	if !hasContentType(r.Header, RequestContentType) || len(r.Header.Values("Content-Encoding")) != 0 {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return false
	}
	return true
}

func matchesEndpoint(r *http.Request, path string) bool {
	return r.URL.EscapedPath() == path && r.URL.RawQuery == "" && !r.URL.ForceQuery
}

func hasContentType(h http.Header, want string) bool {
	values := h.Values("Content-Type")
	if len(values) != 1 {
		return false
	}
	mediaType, params, err := mime.ParseMediaType(values[0])
	return err == nil && mediaType == want && len(params) == 0
}

func readEnvelope(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	b, err := readBounded(r.Body, r.ContentLength, limit)
	switch {
	case errors.Is(err, errBodyTooLarge):
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	case err != nil || len(b) == 0:
		w.WriteHeader(http.StatusBadRequest)
	default:
		return b, true
	}
	return nil, false
}

func writeEnvelope(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", ResponseContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func limited(w http.ResponseWriter, status int) {
	w.Header().Set("Retry-After", "1")
	w.WriteHeader(status)
}

func fixedURL(raw string, path string, allowLoopbackHTTP bool) (url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.Fragment != "" || u.RawFragment != "" || u.RawQuery != "" || u.ForceQuery || u.RawPath != "" ||
		(u.Path != path && (path != "" || u.Path != "/")) {
		return url.URL{}, errors.New("invalid fixed upstream URL")
	}
	host, _ := netip.ParseAddr(u.Hostname())
	permittedHTTP := allowLoopbackHTTP && u.Scheme == "http" && host.IsLoopback()
	if u.Scheme != "https" && !permittedHTTP {
		return url.URL{}, errors.New("upstream requires HTTPS or an explicitly allowed loopback HTTP origin")
	}
	return *u, nil
}

func upstreamClient(timeout time.Duration, config *tls.Config) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:     (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
			TLSClientConfig: config, TLSHandshakeTimeout: timeout,
			ForceAttemptHTTP2: true, DisableCompression: true,
			MaxIdleConns: 32, MaxIdleConnsPerHost: 32, IdleConnTimeout: 90 * time.Second,
			MaxResponseHeaderBytes: 16 << 10,
		},
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func upstreamRequest(ctx context.Context, method string, dest url.URL, body []byte) (*http.Request, error) {
	r, err := http.NewRequestWithContext(ctx, method, dest.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// The transport must not replay a POST on a stale pooled connection.
	r.GetBody = nil
	r.Header["User-Agent"] = nil
	return r, nil
}

func upstreamErrorStatus(err error) int {
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

type quota struct {
	mu      sync.Mutex
	end     time.Time
	counts  map[string]int
	limit   int
	window  time.Duration
	maxKeys int
}

func newQuota(l Limits, maxKeys int) *quota {
	return &quota{limit: l.Requests, window: l.Window, maxKeys: maxKeys, counts: make(map[string]int)}
}

func (q *quota) allow(key string, now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !now.Before(q.end) {
		clear(q.counts)
		q.end = now.Add(q.window)
	}
	count := q.counts[key]
	if count >= q.limit || (count == 0 && len(q.counts) >= q.maxKeys) {
		return false
	}
	q.counts[key] = count + 1
	return true
}

func acquire(w http.ResponseWriter, slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		limited(w, http.StatusServiceUnavailable)
		return false
	}
}
