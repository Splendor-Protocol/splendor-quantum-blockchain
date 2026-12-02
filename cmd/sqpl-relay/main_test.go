package main

import (
	"flag"
	"testing"
)

func TestRelayRequiresTLSConfiguration(t *testing.T) {
	err := run(t.Context(), []string{"--gateway", "https://gateway.devnet.example/sqpl/gateway"})
	if err == nil || err == flag.ErrHelp {
		t.Fatal("relay accepted missing TLS credentials")
	}
}
