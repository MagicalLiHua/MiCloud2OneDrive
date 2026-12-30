package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/httpapi"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/provider"
)

func TestCLI(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), []string{"version"}, &out); err != nil || out.String() != httpapi.Version+"\n" {
		t.Fatal("version", err)
	}
	for _, args := range [][]string{nil, {"version", "--config"}, {"unknown"}, {"serve"}, {"probe"}, {"verify-ledger"}} {
		if err := run(t.Context(), args, io.Discard); err != usage {
			t.Fatal("expected usage", args)
		}
	}
}

func TestVerifyDoesNotBootstrapOrWrite(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "m2od-core.json")
	verify := func() {
		t.Helper()
		if err := run(t.Context(), []string{"verify-ledger", "--config", file}, io.Discard); err == nil {
			t.Fatal("unexpected success with no authorized ledger")
		}
	}
	verify()
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatal("created config")
	}
	data, err := json.Marshal(config.Default(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err = config.WritePrivateFile(file, data); err != nil {
		t.Fatal(err)
	}
	verify()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "m2od-core.json" {
		t.Fatal("verification wrote local state")
	}
}

func TestServeRejectsInvalidConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "m2od-core.json")
	if err := config.WritePrivateFile(file, []byte("{")); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"serve", "--config", file}, io.Discard); err == nil {
		t.Fatal("expected setup failure")
	}
	if raw, err := os.ReadFile(file); err != nil || string(raw) != "{" {
		t.Fatal("overwrote existing config")
	}
}

func TestClassifyVerifyLedgerErrorIsRedacted(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{ledger.ErrDelta, "verify-ledger: ledger integrity failure"},
		{&provider.Error{Status: 401, Stage: "graph", Code: "graph_rejected"}, "verify-ledger: authorization missing or expired"},
		{errors.New("storage unavailable"), "verify-ledger: storage unavailable"},
	} {
		if got := classifyVerifyLedgerError(tc.err).Error(); got != tc.want {
			t.Fatalf("classification = %q, want %q", got, tc.want)
		}
	}
}
