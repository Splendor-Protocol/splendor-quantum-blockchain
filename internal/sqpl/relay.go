package sqpl

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

type RelayConfig struct {
	GatewayURL     string
	GatewayRoots   *x509.CertPool
	Certificate    tls.Certificate
	Limits         Limits
	MaxClientIPs   int
	AllowedOrigins []string
}

type relay struct {
	target  url.URL
	client  *http.Client
	limits  Limits
	quota   *quota
	slots   chan struct{}
	origins map[string]struct{}
}

func NewRelay(cfg RelayConfig) (http.Handler, error) {
	target, err := fixedURL(cfg.GatewayURL, GatewayPath, false)
	if err != nil {
		return nil, err
	}
	if err := cfg.Limits.validate(); err != nil {
		return nil, err
	}
	if len(cfg.Certificate.Certificate) == 0 || cfg.Certificate.PrivateKey == nil || cfg.MaxClientIPs <= 0 || cfg.MaxClientIPs > 100000 {
		return nil, errors.New("relay client certificate and a client quota table size of 1–100000 are required")
	}
	origins := make(map[string]struct{}, len(cfg.AllowedOrigins))
	for _, raw := range cfg.AllowedOrigins {
		origin := strings.TrimSpace(raw)
		if origin == "" {
			continue
		}
		if !validBrowserOrigin(origin) {
			return nil, errors.New("relay browser origins must be explicit origins without a path, query or fragment")
		}
		origins[origin] = struct{}{}
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: cfg.GatewayRoots,
		Certificates: []tls.Certificate{cfg.Certificate}}
	return &relay{target: target, client: upstreamClient(cfg.Limits.Timeout, tlsConfig), limits: cfg.Limits,
		quota: newQuota(cfg.Limits, cfg.MaxClientIPs), slots: make(chan struct{}, cfg.Limits.Concurrency),
		origins: origins}, nil
}

func (h *relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.browserPreflight(w, r) {
		return
	}
	if !envelope(w, r, RelayPath) {
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip, ipErr := netip.ParseAddr(host)
	if err != nil || ipErr != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !h.quota.allow(ip.Unmap().String(), time.Now()) {
		limited(w, http.StatusTooManyRequests)
		return
	}
	if !acquire(w, h.slots) {
		return
	}
	defer func() { <-h.slots }()
	body, ok := readEnvelope(w, r, h.limits.RequestBytes)
	if !ok {
		return
	}
	upstream, err := upstreamRequest(r.Context(), http.MethodPost, h.target, body)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	upstream.Header.Set("Content-Type", RequestContentType)
	upstream.Header.Set("Accept", ResponseContentType)
	resp, err := h.client.Do(upstream)
	if err != nil {
		w.WriteHeader(upstreamErrorStatus(err))
		return
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		w.WriteHeader(resp.StatusCode)
		return
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		limited(w, resp.StatusCode)
		return
	case http.StatusOK:
		// The gateway response is relayed as opaque bytes.
	default:
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if !hasContentType(resp.Header, ResponseContentType) || len(resp.Header.Values("Content-Encoding")) != 0 {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	response, err := readBounded(resp.Body, resp.ContentLength, h.limits.ResponseBytes)
	if err != nil {
		w.WriteHeader(upstreamErrorStatus(err))
		return
	}
	if len(response) == 0 {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	writeEnvelope(w, response)
}

func validBrowserOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || origin != u.Scheme+"://"+u.Host || strings.Contains(u.Host, "*") {
		return false
	}
	switch u.Scheme {
	case "https", "http", "chrome-extension", "moz-extension":
		return true
	default:
		return false
	}
}

func (h *relay) browserPreflight(w http.ResponseWriter, r *http.Request) bool {
	if len(h.origins) == 0 || !matchesEndpoint(r, RelayPath) {
		return false
	}
	w.Header().Add("Vary", "Origin")
	origin := r.Header.Get("Origin")
	_, allowed := h.origins[origin]
	preflight := r.Method == http.MethodOptions && origin != ""
	if !preflight {
		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
		}
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	requestedHeaders := r.Header.Values("Access-Control-Request-Headers")
	if !allowed || r.Header.Get("Access-Control-Request-Method") != http.MethodPost ||
		len(requestedHeaders) != 1 || !strings.EqualFold(requestedHeaders[0], "Content-Type") {
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Methods", http.MethodPost)
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.WriteHeader(http.StatusNoContent)
	return true
}
