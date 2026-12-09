// Command gateway: starts the Circuit Breaker. Configuration only through the
// environment (see .env.example); the Coingecko key never goes into a command
// line argument or a log.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"circuitbreaker/internal/app"
)

func main() {
	logger := log.New(os.Stderr, "gateway ", log.LstdFlags|log.LUTC)
	cfg, err := app.LoadConfig(os.Getenv)
	if err != nil {
		logger.Fatalf("configuration: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a, err := app.Build(ctx, cfg, logger, nil)
	if err != nil {
		logger.Fatalf("startup refused: %v", err)
	}
	defer a.Store.Close()
	logger.Printf("policy %s v%d hash=%s (changed in this startup: %v)", a.Policy.Name, a.Policy.Version, a.Policy.Hash(), a.PolicyChanged)
	logger.Printf("listening on %s (execution devnet, valuation mainnet); config=%+v", cfg.Listen, cfg)
	if err := a.Serve(ctx); err != nil {
		logger.Fatalf("server: %v", err)
	}
	logger.Printf("stopped")
}
