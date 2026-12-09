package market

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOversizedAssetFileIsRefused(t *testing.T) {
	p := filepath.Join(t.TempDir(), "assets.json")
	if err := os.WriteFile(p, []byte(strings.Repeat(" ", maxRegistryBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRegistry(p); !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), "above") {
		t.Fatalf("expected a refusal for size, got %v", err)
	}
}
