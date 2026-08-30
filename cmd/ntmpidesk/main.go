// Command ntmpidesk runs a small over-the-counter swap desk: a public website
// where someone sells NTMPI (on the Neutaro chain) and the operator pays them
// USDC by hand.
//
// The desk is deliberately one-sided and non-custodial on the payout leg. It
// holds no private keys, signs nothing, and cannot move a single token. Its
// whole job is to quote a price, hand out a deposit address and memo, verify
// the incoming NTMPI transaction against the Neutaro chain, and keep a ledger
// of what the operator owes. Sending the USDC is a human action taken in the
// operator's own wallet and recorded here afterwards.
//
// Usage:
//
//	ntmpidesk -init                 write a starter config and exit
//	ntmpidesk -config desk.json     run the desk
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mhue-ai/timpi-cise/internal/desk"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ntmpidesk: "+err.Error())
		os.Exit(1)
	}
}

func run() error {
	var (
		configPath = flag.String("config", "ntmpidesk.json", "path to the desk configuration file")
		initConfig = flag.Bool("init", false, "write a starter configuration file and exit")
		addr       = flag.String("addr", "", "override the listen address from the config")
		showVer    = flag.Bool("version", false, "print the version and exit")
		verbose    = flag.Bool("verbose", false, "log at debug level")
	)
	flag.Parse()

	if *showVer {
		fmt.Println("ntmpidesk " + version)
		return nil
	}

	if *initConfig {
		if _, err := os.Stat(*configPath); err == nil {
			return fmt.Errorf("%s already exists — refusing to overwrite it", *configPath)
		}
		if err := desk.WriteExample(*configPath); err != nil {
			return err
		}
		fmt.Printf(`Wrote %s.

Before starting the desk, fill in:

  deposit_address   the neutaro1… address customers send %s to
  rate              your price in USDC per %s
  public_url        the URL customers will actually visit

and set the admin token in the environment:

  export %s="$(head -c 24 /dev/urandom | base64)"

Then run:  ntmpidesk -config %s
`, *configPath, desk.Symbol, desk.Symbol, desk.EnvAdminToken, *configPath)
		return nil
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := desk.Load(*configPath)
	if err != nil {
		return fmt.Errorf("%w\n\nRun `ntmpidesk -init -config %s` to write a starter file", err, *configPath)
	}
	if *addr != "" {
		cfg.Addr = *addr
		if err := cfg.Validate(); err != nil {
			return err
		}
	}

	store, err := desk.OpenStore(cfg.DataFile)
	if err != nil {
		return err
	}
	chain := desk.NewChain(cfg.RESTEndpoints, 20*time.Second)

	// Fail fast on a chain that cannot be reached: a desk that cannot verify
	// deposits is worse than one that refuses to start, because it silently
	// takes orders it can never settle.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	height, err := chain.Height(ctx)
	cancel()
	if err != nil {
		log.Warn("could not reach the Neutaro chain at startup — deposit checks will fail until it recovers", "err", err)
	} else {
		log.Info("connected to Neutaro", "chain_id", desk.ChainID, "height", height)
	}

	srv := desk.NewServer(cfg, *configPath, store, chain, log)

	log.Info("desk ready",
		"version", version,
		"orders", store.Count(),
		"deposit_address", cfg.DepositAddress,
		"rate", cfg.Rate,
		"spread_bps", cfg.SpreadBPS,
		"paused", cfg.Paused,
		"ledger", cfg.DataFile,
	)
	if cfg.Paused {
		log.Warn("the desk is PAUSED and will not accept new orders")
	}

	// Sweep lapsed quotes in the background so the ledger stays truthful even
	// if nobody opens the console for a while.
	stopSweep := make(chan struct{})
	go sweepExpired(store, log, stopSweep)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start() }()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		close(stopSweep)
		return err
	case s := <-sig:
		log.Info("shutting down", "signal", s.String())
		close(stopSweep)
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		if err := srv.Shutdown(shutCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return nil
	}
}

// sweepExpired periodically expires quotes whose deadline has passed.
func sweepExpired(store *desk.Store, log *slog.Logger, stop <-chan struct{}) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			n, err := store.ExpireLapsed(time.Now().UTC())
			if err != nil {
				log.Warn("could not expire lapsed quotes", "err", err)
				continue
			}
			if n > 0 {
				log.Info("expired lapsed quotes", "count", n)
			}
		}
	}
}
