// Comando gateway: sobe o Circuit Breaker. Configuracao so por ambiente (veja
// .env.example); a chave da Coingecko nunca vai para argumento de linha de
// comando nem para log.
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
		logger.Fatalf("configuracao: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a, err := app.Build(ctx, cfg, logger, nil)
	if err != nil {
		logger.Fatalf("subida recusada: %v", err)
	}
	defer a.Store.Close()
	logger.Printf("politica %s v%d hash=%s (mudou nesta subida: %v)", a.Policy.Name, a.Policy.Version, a.Policy.Hash(), a.PolicyChanged)
	logger.Printf("escutando em %s (execucao devnet, valoracao mainnet); config=%+v", cfg.Listen, cfg)
	if err := a.Serve(ctx); err != nil {
		logger.Fatalf("servidor: %v", err)
	}
	logger.Printf("encerrado")
}
