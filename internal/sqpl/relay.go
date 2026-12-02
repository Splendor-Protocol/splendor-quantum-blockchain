package sqpl

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

type RelayConfig struct {
	GatewayURL   string
	GatewayRoots *x509.CertPool
	Certificate  tls.Certificate
	Limits       Limits
	MaxClientIPs int
}

type relay struct {
	target url.URL
	client *http.Client
	limits Limits
	quota  *quota
	slots  chan struct{}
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
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: cfg.GatewayRoots,
		Certificates: []tls.Certificate{cfg.Certificate}}
	return &relay{target: target, client: upstreamClient(cfg.Limits.Timeout, tlsConfig), limits: cfg.Limits,
		quota: newQuota(cfg.Limits, cfg.MaxClientIPs), slots: make(chan struct{}, cfg.Limits.Concurrency)}, nil
}

func (h *relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
