//go:build integration

package coingecko_test

import (
	"context"
	"os"
	"testing"
	"time"

	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/store"
)

// Chamada real a Coingecko (1 requisicao, /ping). Roda com:
//
//	make test-integration
//
// A chave vem do ambiente (COINGECKO_API_KEY); o Makefile a le do .env sem
// imprimir.
func TestPingReal(t *testing.T) {
	key := os.Getenv("COINGECKO_API_KEY")
	if key == "" {
		t.Skip("COINGECKO_API_KEY nao definida")
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c, err := coingecko.New(coingecko.Config{BaseURL: os.Getenv("COINGECKO_BASE_URL"), APIKey: key, Recorder: st})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rec, err := c.Get(ctx, "/ping", nil)
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if rec.Status != 200 || rec.BodySHA256 == "" || len(rec.Body) == 0 {
		t.Fatalf("registro inesperado: status=%d bytes=%d", rec.Status, len(rec.Body))
	}
	back, err := st.GetCall(ctx, rec.ID)
	if err != nil || back.BodySHA256 != rec.BodySHA256 {
		t.Fatalf("registro nao voltou do banco: %v", err)
	}
	t.Logf("HTTP %d, %d bytes, sha256=%s, %d ms, tentativas=%d, chamadas HTTP=%d",
		rec.Status, len(rec.Body), rec.BodySHA256, rec.DurationMs, rec.Attempts, c.Calls())
}
