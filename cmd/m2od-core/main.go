// Command m2od-core runs the loopback service or a single diagnostic.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/httpapi"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/provider"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

var usage = errors.New("usage: m2od-core version | {serve|probe|verify-ledger} --config <path>")

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return usage
	}
	switch args[0] {
	case "version":
		if len(args) != 1 {
			return usage
		}
		_, err := fmt.Fprintln(out, httpapi.Version)
		return err
	case "serve", "probe", "verify-ledger":
	default:
		return usage
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "private configuration")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 || *path == "" {
		return usage
	}
	file, err := filepath.Abs(*path)
	if err != nil {
		return errors.New("invalid config path")
	}
	cfg, err := config.Load(file)
	// CoreServiceManager installs the binary before the first setup request.
	// Bootstrap only a missing standard config, never replace an invalid one.
	if args[0] == "serve" && os.IsNotExist(err) && filepath.Base(file) == "m2od-core.json" {
		cfg = config.Default(filepath.Dir(file))
		data, _ := json.Marshal(cfg)
		err = config.WritePrivateFile(file, data)
	}
	if err != nil {
		if args[0] == "verify-ledger" {
			if os.IsNotExist(err) {
				return errors.New("verify-ledger: configuration missing")
			}
			return errors.New("verify-ledger: invalid configuration")
		}
		return errors.New("cannot load private configuration")
	}
	switch args[0] {
	case "probe":
		rows, err := httpapi.Probe(ctx, cfg)
		if err != nil {
			return errors.New("invalid probe settings")
		}
		return json.NewEncoder(out).Encode(map[string]any{"results": rows})
	case "verify-ledger":
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		report, err := httpapi.VerifyLedger(ctx, cfg)
		if err != nil {
			return classifyVerifyLedgerError(err)
		}
		return json.NewEncoder(out).Encode(report)
	default:
		// Keep background daemon memory bounded on mobile devices unless the
		// caller explicitly tuned Go's GC environment variables.
		if os.Getenv("GOGC") == "" {
			debug.SetGCPercent(50)
		}
		if os.Getenv("GOMEMLIMIT") == "" {
			debug.SetMemoryLimit(256 << 20)
		}
		srv, err := httpapi.New(httpapi.Options{Config: cfg, ConfigPath: file,
			AlbumReader: httpapi.NativeAlbumSnapshot{DataDir: cfg.DataDir}})
		if err != nil {
			return errors.New("cannot initialize core")
		}
		return serve(ctx, srv)
	}
}

// classifyVerifyLedgerError maps internal failures to a fixed, redacted CLI
// vocabulary. Never return backend text, URLs, paths, identities, or tokens.
func classifyVerifyLedgerError(err error) error {
	if errors.Is(err, ledger.ErrDelta) {
		return errors.New("verify-ledger: ledger integrity failure")
	}
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("verify-ledger: ledger missing")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("verify-ledger: storage timeout")
	}
	var pe *provider.Error
	if errors.As(err, &pe) {
		if pe.Status == 401 {
			return errors.New("verify-ledger: authorization missing or expired")
		}
		switch pe.Code {
		case "token_unavailable", "unauthorized", "expired_token", "invalid_grant":
			return errors.New("verify-ledger: authorization missing or expired")
		case "not_found":
			return errors.New("verify-ledger: ledger missing")
		}
		return errors.New("verify-ledger: storage unavailable")
	}
	if err != nil && err.Error() == "storage unavailable" {
		return errors.New("verify-ledger: storage unavailable")
	}
	return errors.New("verify-ledger: verification unavailable")
}

func serve(ctx context.Context, srv *httpapi.Server) error {
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(drain); err != nil {
			return errors.New("core drain failed")
		}
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return errors.New("listener failed")
		}
		return nil
	case <-done:
		_ = srv.Shutdown(context.Background())
		return errors.New("listener failed")
	}
}
