package sqpl

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

func LimitFlags(flags *flag.FlagSet) *Limits {
	l := DefaultLimits()
	flags.Int64Var(&l.RequestBytes, "request-bytes", l.RequestBytes, "maximum request envelope size")
	flags.Int64Var(&l.ResponseBytes, "response-bytes", l.ResponseBytes, "maximum response envelope size")
	flags.DurationVar(&l.Timeout, "timeout", l.Timeout, "upstream request and inbound read timeout")
	flags.IntVar(&l.Concurrency, "concurrency", l.Concurrency, "maximum concurrent requests")
	flags.IntVar(&l.Requests, "requests", l.Requests, "requests allowed per quota window")
	flags.DurationVar(&l.Window, "window", l.Window, "quota window duration")
	return &l
}

func LoadRoots(path string) (*x509.CertPool, error) {
	if path == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("CA file must contain a PEM certificate")
	}
	return pool, nil
}

func ServeTLS(ctx context.Context, addr, certFile, keyFile string, clientRoots *x509.CertPool, h http.Handler, timeout time.Duration) error {
	config := &tls.Config{MinVersion: tls.VersionTLS13}
	if clientRoots != nil {
		config.ClientAuth = tls.RequireAndVerifyClientCert
		config.ClientCAs = clientRoots
	}
	srv := &http.Server{
		Addr: addr, Handler: h, TLSConfig: config,
		ReadHeaderTimeout: min(5*time.Second, timeout), ReadTimeout: timeout,
		WriteTimeout: 2 * timeout, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		// net/http diagnostics can include source addresses and request data.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	stopped := make(chan error, 1)
	go func() { stopped <- srv.ListenAndServeTLS(certFile, keyFile) }()
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		deadline, cancel := context.WithTimeout(context.Background(), 2*timeout)
		defer cancel()
		shutdownErr := srv.Shutdown(deadline)
		serveErr := <-stopped
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		return errors.Join(shutdownErr, serveErr)
	}
}
