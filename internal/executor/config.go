package executor

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	solana "github.com/solana-foundation/solana-go/v2"
)

// ErrConfig: invalid executor environment.
var ErrConfig = errors.New("executor: invalid configuration")

// Config is the executor environment. It has no default for any limit: moving
// money requires saying how much and to whom.
type Config struct {
	RPCURL      string // may carry a provider key: never print it
	KeypairPath string
	GatewayKey  solana.PublicKey
	DBPath      string // shared evidence database
	JournalPath string // the executor's own state
	Limits      Limits
}

// String keeps the RPC URL out of any log line.
func (c Config) String() string {
	return fmt.Sprintf("db=%s journal=%s gateway=%s max=%d daily=%d destinations=%d",
		c.DBPath, c.JournalPath, c.GatewayKey, c.Limits.MaxLamports, c.Limits.DailyLamports, len(c.Limits.Destinations))
}

// GoString does the same for %#v.
func (c Config) GoString() string { return c.String() }

// LoadConfig reads the environment through getenv.
func LoadConfig(getenv func(string) string) (Config, error) {
	var c Config
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	req := func(k string) (string, error) {
		if v := get(k); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("%w: %s missing (see .env.example)", ErrConfig, k)
	}
	var err error
	if c.RPCURL, err = req("SOLANA_RPC_URL"); err != nil {
		return c, err
	}
	if c.KeypairPath, err = req("EXECUTOR_KEYPAIR_PATH"); err != nil {
		return c, err
	}
	pk, err := req("CB_ANCHOR_PUBKEY")
	if err != nil {
		return c, err
	}
	if c.GatewayKey, err = solana.PublicKeyFromBase58(pk); err != nil {
		return c, fmt.Errorf("%w: invalid CB_ANCHOR_PUBKEY", ErrConfig)
	}
	if c.DBPath = get("CB_DB"); c.DBPath == "" {
		c.DBPath = "data/circuit-breaker.db"
	}
	if c.JournalPath = get("CB_EXECUTOR_DB"); c.JournalPath == "" {
		c.JournalPath = "data/executor.db"
	}
	for k, dst := range map[string]*uint64{
		"EXECUTOR_MAX_LAMPORTS":   &c.Limits.MaxLamports,
		"EXECUTOR_DAILY_LAMPORTS": &c.Limits.DailyLamports,
	} {
		v, err := req(k)
		if err != nil {
			return c, err
		}
		n, err := strconv.ParseUint(v, 10, 63)
		if err != nil || n == 0 {
			return c, fmt.Errorf("%w: %s must be a positive integer of lamports", ErrConfig, k)
		}
		*dst = n
	}
	list, err := req("EXECUTOR_DESTINATIONS")
	if err != nil {
		return c, err
	}
	for _, s := range strings.Split(list, ",") {
		d, err := solana.PublicKeyFromBase58(strings.TrimSpace(s))
		if err != nil {
			return c, fmt.Errorf("%w: EXECUTOR_DESTINATIONS must be a comma-separated list of public keys", ErrConfig)
		}
		c.Limits.Destinations = append(c.Limits.Destinations, d)
	}
	return c, nil
}
