package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/splendor-protocol/splendor-quantum-blockchain/internal/sqpl"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("sqpl-relay", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:7443", "HTTPS listen address")
	cert := flags.String("tls-cert", "", "relay server TLS certificate")
	key := flags.String("tls-key", "", "relay server TLS private key")
	gatewayURL := flags.String("gateway", "", "fixed HTTPS gateway URL ending in /sqpl/gateway")
	gatewayCA := flags.String("gateway-ca", "", "gateway CA in PEM format (defaults to system roots)")
	clientCert := flags.String("client-cert", "", "relay mTLS client certificate")
	clientKey := flags.String("client-key", "", "relay mTLS client key")
	maxIPs := flags.Int("max-client-ips", 4096, "maximum client IPs tracked per quota window")
	allowedOrigins := flags.String("cors-origins", "", "comma-separated browser origins allowed to call the relay")
	limits := sqpl.LimitFlags(flags)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *cert == "" || *key == "" || *clientCert == "" || *clientKey == "" {
		return errors.New("relay requires server TLS and mTLS client certificate/key pairs")
	}
	credentials, err := tls.LoadX509KeyPair(*clientCert, *clientKey)
	if err != nil {
		return err
	}
	roots, err := sqpl.LoadRoots(*gatewayCA)
	if err != nil {
		return err
	}
	h, err := sqpl.NewRelay(sqpl.RelayConfig{GatewayURL: *gatewayURL, GatewayRoots: roots,
		Certificate: credentials, MaxClientIPs: *maxIPs, Limits: *limits, AllowedOrigins: strings.Split(*allowedOrigins, ",")})
	if err != nil {
		return err
	}
	return sqpl.ServeTLS(ctx, *listen, *cert, *key, nil, h, limits.Timeout)
}
