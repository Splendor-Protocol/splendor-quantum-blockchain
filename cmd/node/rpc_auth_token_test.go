package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRPCAuthTokenReadsRestrictedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rpc-auth-token")
	if err := os.WriteFile(path, []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prevFlag, prevFile := flagRPCAuthToken, flagRPCAuthTokenFile
	t.Cleanup(func() {
		flagRPCAuthToken, flagRPCAuthTokenFile = prevFlag, prevFile
	})
	flagRPCAuthToken = ""
	flagRPCAuthTokenFile = path
	t.Setenv("SQC_RPC_AUTH_TOKEN", "env-token")
	t.Setenv("SQC_RPC_AUTH_TOKEN_FILE", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")

	got, err := rpcAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	if got != "file-token" {
		t.Fatalf("token = %q, want file contents", got)
	}

	flagRPCAuthToken = "flag-token"
	got, err = rpcAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	if got != "flag-token" {
		t.Fatalf("explicit flag should win, got %q", got)
	}
}

func TestRPCAuthTokenReadsSystemdCredential(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rpc-auth-token"), []byte("cred-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prevFlag, prevFile := flagRPCAuthToken, flagRPCAuthTokenFile
	t.Cleanup(func() {
		flagRPCAuthToken, flagRPCAuthTokenFile = prevFlag, prevFile
	})
	flagRPCAuthToken = ""
	flagRPCAuthTokenFile = ""
	t.Setenv("SQC_RPC_AUTH_TOKEN_FILE", "")
	t.Setenv("SQC_RPC_AUTH_TOKEN", "")
	t.Setenv("CREDENTIALS_DIRECTORY", dir)

	got, err := rpcAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	if got != "cred-token" {
		t.Fatalf("token = %q, want credential contents", got)
	}
}

func TestRPCAuthTokenRejectsEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rpc-auth-token")
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prevFlag, prevFile := flagRPCAuthToken, flagRPCAuthTokenFile
	t.Cleanup(func() {
		flagRPCAuthToken, flagRPCAuthTokenFile = prevFlag, prevFile
	})
	flagRPCAuthToken = ""
	flagRPCAuthTokenFile = path

	if _, err := rpcAuthToken(); err == nil {
		t.Fatal("empty token file was accepted")
	}
}
