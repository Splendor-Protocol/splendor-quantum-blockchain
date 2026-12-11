package sqpl

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openpcc/bhttp"
	"github.com/openpcc/twoway"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

type GatewayConfig struct {
	RequireHybrid   bool
	RPCOrigin       string
	TargetAuthority string
	RelayName       string
	NodeRoots       *x509.CertPool
	Keys            []GatewayKey
	Replay          *ReplayStore // A nil store leaves transaction submission disabled.
	Limits          Limits
}

type gateway struct {
	origin    url.URL
	authority string
	relayName string
	client    *http.Client
	keys      map[uint8]keyReceiver
	replay    *ReplayStore
	limits    Limits
	quota     *quota
	slots     chan struct{}
}

func NewGateway(cfg GatewayConfig) (http.Handler, error) {
	origin, err := fixedURL(cfg.RPCOrigin, "", true)
	if err != nil {
		return nil, err
	}
	if target, err := fixedURL("https://"+cfg.TargetAuthority, "", false); err != nil || target.Host != cfg.TargetAuthority {
		return nil, errors.New("gateway requires a fixed target authority")
	}
	if cfg.RelayName == "" || strings.ContainsAny(cfg.RelayName, "*: /@\t\r\n") {
		return nil, errors.New("gateway requires the relay certificate's DNS name")
	}
	if err := cfg.Limits.validate(); err != nil {
		return nil, err
	}
	if cfg.RequireHybrid {
		for _, key := range cfg.Keys {
			if key.KEM != HybridKEM {
				return nil, errors.New("hybrid-only gateway requires xwing for every configured key")
			}
		}
	}
	keys, err := receiversFor(cfg.Keys)
	if err != nil {
		return nil, err
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: cfg.NodeRoots}
	return &gateway{origin: origin, authority: cfg.TargetAuthority, relayName: cfg.RelayName,
		client: upstreamClient(cfg.Limits.Timeout, tlsConfig), keys: keys, replay: cfg.Replay,
		limits: cfg.Limits, quota: newQuota(cfg.Limits, 1), slots: make(chan struct{}, cfg.Limits.Concurrency)}, nil
}

func (h *gateway) authorizedRelay(state *tls.ConnectionState, now time.Time) bool {
	if state == nil || len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) == 0 {
		return false
	}
	leaf := state.VerifiedChains[0][0]
	return !now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter) &&
		slices.ContainsFunc(leaf.DNSNames, func(name string) bool { return strings.EqualFold(name, h.relayName) })
}

func (h *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !envelope(w, r, GatewayPath) {
		return
	}
	now := time.Now()
	if !h.authorizedRelay(r.TLS, now) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !h.quota.allow(h.relayName, now) {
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
	header, err := twoway.ParseRequestHeaderFrom(body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	key, ok := h.keys[header.KeyID]
	if !ok || !time.Now().Before(key.expiresAt) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// The receiver checks all three wire suite IDs against the pinned suite
	// before authenticating and opening the ciphertext.
	opener, err := key.receiver.NewRequestOpener(bytes.NewReader(body), []byte(requestLabel))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	resp := h.process(r, opener, body, key.expiresAt)
	h.sealResponse(w, opener, resp)
}

var errTarget = errors.New("target is outside the private RPC policy")

func (h *gateway) process(outer *http.Request, opener *twoway.RequestOpener, wire []byte, expiry time.Time) *http.Response {
	plain, err := io.ReadAll(opener)
	if err != nil {
		return innerError(http.StatusBadRequest, "invalid request")
	}
	decoder := bhttp.RequestDecoder{MapFunc: func(ctx context.Context, req *bhttp.Request) (*http.Request, error) {
		if string(req.ControlData.Scheme) != "https" || !strings.EqualFold(string(req.ControlData.Authority), h.authority) {
			return nil, errTarget
		}
		return bhttp.DefaultRequestToHTTP(ctx, req)
	}}
	req, err := decoder.DecodeRequest(outer.Context(), bytes.NewReader(explicitRequestHeaders(plain)))
	if errors.Is(err, errTarget) {
		return innerError(http.StatusForbidden, "target is outside the private RPC policy")
	}
	if err != nil {
		return innerError(http.StatusBadRequest, "invalid binary HTTP request")
	}
	defer func() { _ = req.Body.Close() }()
	route, ok := rpcRoute(req)
	if !ok {
		return innerError(http.StatusForbidden, "route is outside the private RPC policy")
	}
	content, err := readBounded(req.Body, req.ContentLength, h.limits.RequestBytes)
	if err != nil || (req.ContentLength >= 0 && req.ContentLength != int64(len(content))) {
		return innerError(http.StatusBadRequest, "invalid binary HTTP body")
	}
	if req.Method == http.MethodGet && len(content) != 0 {
		return innerError(http.StatusBadRequest, "read request must have an empty body")
	}
	if req.Method == http.MethodPost {
		if len(content) == 0 {
			return innerError(http.StatusBadRequest, "submission requires a body")
		}
		if h.replay == nil {
			return innerError(http.StatusServiceUnavailable, "private submission is disabled")
		}
		now := time.Now()
		if !now.Before(expiry) {
			return innerError(http.StatusBadRequest, "gateway key expired")
		}
		if err := h.replay.remember(wire, expiry, now); err != nil {
			if errors.Is(err, errReplay) {
				return innerError(http.StatusConflict, "submission envelope already used")
			}
			return innerError(http.StatusServiceUnavailable, "private submission is unavailable")
		}
	}
	return h.forward(req, route, content)
}

func rpcRoute(r *http.Request) (url.URL, bool) {
	u := r.URL
	if u.Host != "" || u.Scheme != "" || strings.HasPrefix(u.Path, "//") {
		return url.URL{}, false
	}
	if u.RawPath != "" && strings.ReplaceAll(u.RawPath, "%3a", "%3A") != strings.Replace(u.Path, ":", "%3A", 1) {
		return url.URL{}, false
	}
	hasQuery := u.RawQuery != "" || u.ForceQuery
	switch r.Method {
	case http.MethodGet:
		if strings.HasPrefix(u.Path, "/tx/") && strings.HasSuffix(u.Path, "/receipt") {
			const stringAmounts = "amounts=string"
			if hasQuery && u.RawQuery != stringAmounts {
				return url.URL{}, false
			}
			hash := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/tx/"), "/receipt")
			hash = strings.TrimPrefix(strings.ToLower(hash), "0x")
			if len(hash) == 64 {
				if _, err := hex.DecodeString(hash); err == nil {
					return url.URL{Path: "/tx/" + hash + "/receipt", RawQuery: u.RawQuery}, true
				}
			}
		}
		if hasQuery {
			return url.URL{}, false
		}
		for _, prefix := range []string{"/balance/", "/nonce/"} {
			if value, found := strings.CutPrefix(u.Path, prefix); found {
				addr, err := qcrypto.AddressFromString(value)
				if err == nil {
					return url.URL{Path: prefix + addr.String()}, true
				}
				return url.URL{}, false
			}
		}
	case http.MethodPost:
		if !hasQuery && u.Path == "/tx/submit" {
			return url.URL{Path: u.Path}, true
		}
	}
	return url.URL{}, false
}

func (h *gateway) forward(inner *http.Request, route url.URL, content []byte) *http.Response {
	target := h.origin
	target.Path, target.RawQuery = route.Path, route.RawQuery
	req, err := upstreamRequest(inner.Context(), inner.Method, target, content)
	if err != nil {
		return innerError(http.StatusBadGateway, "node request failed")
	}
	if inner.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return innerError(upstreamErrorStatus(err), "node request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	// Reserve space for the encapsulation and the fixed set of response headers.
	body, err := readBounded(resp.Body, resp.ContentLength, h.limits.ResponseBytes-192)
	if err != nil {
		return innerError(upstreamErrorStatus(err), "could not read node response")
	}
	if resp.StatusCode < 200 || len(resp.Header.Values("Content-Encoding")) != 0 {
		return innerError(http.StatusBadGateway, "invalid node response")
	}
	result := innerResponse(resp.StatusCode, body)
	if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) && len(resp.Header.Values("Retry-After")) == 1 {
		if seconds, err := strconv.ParseUint(resp.Header.Get("Retry-After"), 10, 32); err == nil {
			result.Header.Set("Retry-After", strconv.FormatUint(seconds, 10))
		}
	}
	return result
}

func innerResponse(status int, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Cache-Control": {"no-store"},
		"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}
}

func innerError(status int, message string) *http.Response {
	return innerResponse(status, []byte(`{"error":`+strconv.Quote(message)+`}`))
}

func (h *gateway) sealResponse(w http.ResponseWriter, opener *twoway.RequestOpener, resp *http.Response) {
	encoded, err := bhttp.NewKnownLengthResponseEncoder().EncodeResponse(resp)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	sealed, err := opener.NewResponseSealer(encoded, []byte(responseLabel))
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	body, err := readBounded(sealed, -1, h.limits.ResponseBytes)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	writeEnvelope(w, body)
}
