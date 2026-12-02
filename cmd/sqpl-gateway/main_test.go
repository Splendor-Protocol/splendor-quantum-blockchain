package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/internal/sqpl"
)

func TestKeygenWritesPrivateKeyAndPrintsPublicConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	expiry := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	args := []string{"keygen", "--id", "7", "--expires", expiry.Format(time.RFC3339), "--out", path}
	var output bytes.Buffer
	if err := run(t.Context(), args, &output); err != nil {
		t.Fatal(err)
	}
	keys, err := sqpl.ReadGatewayKeyFile(path)
	if err != nil || len(keys) != 1 || keys[0].ID != 7 || !keys[0].ExpiresAt.Equal(expiry) {
		t.Fatalf("failed to load the generated key file: %v", err)
	}
	if strings.Contains(output.String(), keys[0].PrivateKey) || strings.Contains(output.String(), "private_key") {
		t.Fatal("keygen wrote private key material to stdout")
	}
	var public sqpl.PublicKeyConfig
	if err := json.Unmarshal(output.Bytes(), &public); err != nil || public.Keys == "" || !public.ExpiresAt.Equal(expiry) {
		t.Fatalf("failed to load the public configuration: %v", err)
	}
}
