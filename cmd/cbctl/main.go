// Comando cbctl: utilitarios de operacao do Circuit Breaker.
//
//	cbctl token new            gera token de agente (imprime o hash para o cadastro)
//	cbctl anchor               ancora na devnet o que ainda nao foi ancorado
//	cbctl verify <id> [--offline]   confere um registro de ponta a ponta
//
// Configuracao so por ambiente. A URL do RPC (pode carregar chave do provedor)
// e o conteudo do keypair nunca sao impressos; o caminho do keypair aparece so
// no erro de permissao, para quem precisa corrigir.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/app"
	"circuitbreaker/internal/gateway"
	"circuitbreaker/internal/store"
	"circuitbreaker/internal/verify"
)

// Codigos de saida de `verify`: 0 verificado, 1 reprovado, 2 incompleto/uso.
const (
	exitOK         = 0
	exitFailed     = 1
	exitIncomplete = 2
)

// newChain existe para os testes trocarem a rede.
var newChain = func(rawURL string) (anchor.Chain, error) { return anchor.NewRPCChain(rawURL) }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, out, errw io.Writer) int {
	if len(args) == 0 {
		return usage(errw)
	}
	switch {
	case args[0] == "token" && len(args) == 2 && args[1] == "new":
		return cmdToken(out, errw)
	case args[0] == "anchor" && len(args) == 1:
		return cmdAnchor(ctx, getenv, out, errw)
	case args[0] == "verify":
		return cmdVerify(ctx, args[1:], getenv, out, errw)
	}
	return usage(errw)
}

func usage(w io.Writer) int {
	fmt.Fprintln(w, "uso: cbctl token new | cbctl anchor | cbctl verify <id> [--offline]")
	return exitIncomplete
}

func cmdToken(out, errw io.Writer) int {
	token, hash, err := gateway.GenerateToken()
	if err != nil {
		fmt.Fprintln(errw, "erro:", err)
		return exitFailed
	}
	// O token vai para stdout (copie para o agente); o hash e a linha do cadastro.
	fmt.Fprintln(out, "token (entregue ao agente, nao guarde em arquivo versionado):")
	fmt.Fprintln(out, token)
	fmt.Fprintln(out)
	fmt.Fprintln(out, "linha para config/agents.yaml:")
	fmt.Fprintf(out, "    token_sha256: %q\n", hash)
	return exitOK
}

// openDB abre um banco que ja existe: cbctl nunca cria banco por engano (um
// caminho errado viraria um banco vazio e um "verify" enganoso).
func openDB(getenv func(string) string) (*store.Store, error) {
	path := strings.TrimSpace(getenv("CB_DB"))
	if path == "" {
		path = app.DefaultDB
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("banco %q nao existe ou nao e arquivo (CB_DB)", path)
	}
	return store.Open(path)
}

func pubkeyFromEnv(getenv func(string) string) (solana.PublicKey, error) {
	v := strings.TrimSpace(getenv("CB_ANCHOR_PUBKEY"))
	if v == "" {
		return solana.PublicKey{}, errors.New("CB_ANCHOR_PUBKEY ausente: a chave publica que deve assinar as ancoras e a raiz de confianca")
	}
	pk, err := solana.PublicKeyFromBase58(v)
	if err != nil {
		return solana.PublicKey{}, errors.New("CB_ANCHOR_PUBKEY invalida")
	}
	return pk, nil
}

func cmdAnchor(ctx context.Context, getenv func(string) string, out, errw io.Writer) int {
	rpcURL := strings.TrimSpace(getenv("SOLANA_RPC_URL"))
	keyPath := strings.TrimSpace(getenv("GATEWAY_KEYPAIR_PATH"))
	if rpcURL == "" || keyPath == "" {
		fmt.Fprintln(errw, "erro: SOLANA_RPC_URL e GATEWAY_KEYPAIR_PATH sao obrigatorios (veja .env.example)")
		return exitFailed
	}
	key, err := anchor.LoadKeypair(keyPath)
	if err != nil {
		fmt.Fprintln(errw, "erro:", err)
		return exitFailed
	}
	// Se a chave publica esperada esta configurada, o keypair carregado tem que ser ela.
	if strings.TrimSpace(getenv("CB_ANCHOR_PUBKEY")) != "" {
		want, err := pubkeyFromEnv(getenv)
		if err != nil {
			fmt.Fprintln(errw, "erro:", err)
			return exitFailed
		}
		if !key.PublicKey().Equals(want) {
			fmt.Fprintln(errw, "erro: o keypair do gateway nao e a chave publica de CB_ANCHOR_PUBKEY; recusado")
			return exitFailed
		}
	}
	chain, err := newChain(rpcURL)
	if err != nil {
		fmt.Fprintln(errw, "erro:", err)
		return exitFailed
	}
	st, err := openDB(getenv)
	if err != nil {
		fmt.Fprintln(errw, "erro:", err)
		return exitFailed
	}
	defer st.Close()

	svc := &anchor.Service{Chain: chain, Signer: key, Ledger: st, Cluster: "devnet"}
	n, err := svc.AnchorPending(ctx)
	fmt.Fprintf(out, "ancoras gravadas: %d (assinante %s, devnet)\n", n, key.PublicKey())
	if err != nil {
		fmt.Fprintln(errw, "parou no primeiro erro:", err)
		return exitFailed
	}
	return exitOK
}

func cmdVerify(ctx context.Context, args []string, getenv func(string) string, out, errw io.Writer) int {
	offline := false
	var id string
	for _, a := range args {
		switch {
		case a == "--offline":
			offline = true
		case strings.HasPrefix(a, "-") || id != "":
			return usage(errw)
		default:
			id = a
		}
	}
	if id == "" {
		return usage(errw)
	}
	signer, err := pubkeyFromEnv(getenv)
	if err != nil {
		fmt.Fprintln(errw, "erro:", err)
		return exitIncomplete
	}
	opt := verify.Options{Signer: signer}
	if !offline {
		rpcURL := strings.TrimSpace(getenv("SOLANA_RPC_URL"))
		if rpcURL == "" {
			fmt.Fprintln(errw, "erro: SOLANA_RPC_URL ausente (ou use --offline, que confere menos)")
			return exitIncomplete
		}
		if opt.Chain, err = newChain(rpcURL); err != nil {
			fmt.Fprintln(errw, "erro:", err)
			return exitIncomplete
		}
	}
	st, err := openDB(getenv)
	if err != nil {
		fmt.Fprintln(errw, "erro:", err)
		return exitIncomplete
	}
	defer st.Close()

	vctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	rep := verify.Verify(vctx, st, id, opt)
	for _, c := range rep.Checks {
		fmt.Fprintf(out, "[%-7s] %s: %s\n", c.Status, c.Name, c.Detail)
	}
	v := rep.Verdict()
	fmt.Fprintf(out, "\nveredito: %s\n", v)
	if v == verify.VerifiedOffline {
		fmt.Fprintln(out, "aviso: modo offline nao consulta a rede; um registro e uma ancora forjados juntos so caem online")
	}
	switch v {
	case verify.Verified, verify.VerifiedOffline:
		return exitOK
	case verify.Failed:
		return exitFailed
	}
	return exitIncomplete
}
