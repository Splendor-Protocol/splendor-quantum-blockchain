package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/internal/sqpl"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 0 && args[0] == "keygen" {
		return keygen(args[1:], out)
	}
	flags := flag.NewFlagSet("sqpl-gateway", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:8443", "HTTPS listen address")
	cert := flags.String("tls-cert", "", "gateway server TLS certificate")
	key := flags.String("tls-key", "", "gateway server TLS private key")
	relayCA := flags.String("relay-ca", "", "CA in PEM format for relay client certificates")
	relayName := flags.String("relay-name", "", "expected DNS SAN on the relay client certificate")
	rpcOrigin := flags.String("rpc-origin", "", "fixed devnet node origin over HTTPS or loopback HTTP")
	rpcCA := flags.String("rpc-ca", "", "node CA in PEM format (defaults to system roots)")
	authority := flags.String("target-authority", "", "expected HTTPS authority inside private RPC requests")
	requireHybrid := flags.Bool("require-hybrid", false, "Require X-Wing for every OHTTP key")
	keyFile := flags.String("keys", "", "gateway OHTTP private key file")
	replayDir := flags.String("replay-dir", "", "private replay database directory (enables submission)")
	replayCapacity := flags.Int("replay-capacity", 100000, "maximum retained submission envelopes")
	limits := sqpl.LimitFlags(flags)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *cert == "" || *key == "" || *relayCA == "" || *keyFile == "" {
		return errors.New("gateway requires server TLS, a relay client CA and an OHTTP key file")
	}
	relayRoots, err := sqpl.LoadRoots(*relayCA)
	if err != nil {
		return err
	}
	nodeRoots, err := sqpl.LoadRoots(*rpcCA)
	if err != nil {
		return err
	}
	keys, err := sqpl.ReadGatewayKeyFile(*keyFile)
	if err != nil {
		return err
	}
	var replay *sqpl.ReplayStore
	if *replayDir != "" {
		replay, err = sqpl.OpenReplayStore(*replayDir, *replayCapacity)
		if err != nil {
			return err
		}
		defer func() { _ = replay.Close() }()
	}
	h, err := sqpl.NewGateway(sqpl.GatewayConfig{RPCOrigin: *rpcOrigin, TargetAuthority: *authority,
		RelayName: *relayName, NodeRoots: nodeRoots, Keys: keys, RequireHybrid: *requireHybrid, Replay: replay, Limits: *limits})
	if err != nil {
		return err
	}
	return sqpl.ServeTLS(ctx, *listen, *cert, *key, relayRoots, h, limits.Timeout)
}

func keygen(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("sqpl-gateway keygen", flag.ContinueOnError)
	kem := flags.String("kem", sqpl.HybridKEM, "OHTTP KEM: xwing or x25519")
	id := flags.Uint("id", 256, "unused key identifier (0–255)")
	expires := flags.String("expires", "", "public expiry in RFC3339 format")
	path := flags.String("out", "", "new private key file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *id > 255 || *path == "" {
		return errors.New("keygen requires an unused key ID, expiry and output file")
	}
	expiry, err := time.Parse(time.RFC3339, *expires)
	if err != nil {
		return errors.New("key expiry must be an RFC3339 timestamp")
	}
	private, public, err := sqpl.GenerateGatewayKey(uint8(*id), expiry, *kem)
	if err != nil {
		return err
	}
	if err := sqpl.WriteGatewayKeyFile(*path, private); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(public)
}
