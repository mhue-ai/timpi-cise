package desk

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config is the desk's runtime configuration. It is loaded from a JSON file and
// may be overridden by environment variables for the secret bits.
type Config struct {
	// Addr is the listen address, e.g. "127.0.0.1:8780". Put a TLS-terminating
	// reverse proxy in front of this for anything public.
	Addr string `json:"addr"`

	// PublicURL is the externally visible base URL ("https://swap.example.com").
	// It is used to build status links and to police cross-origin form posts,
	// so it must match what customers actually type.
	PublicURL string `json:"public_url"`

	// TrustProxyHeaders makes the desk believe X-Forwarded-For for rate
	// limiting. Enable it ONLY behind a proxy you control: otherwise anyone can
	// forge the header and evade the limiter.
	TrustProxyHeaders bool `json:"trust_proxy_headers"`

	// DepositAddress is the neutaro1… address customers send NTMPI to. Orders
	// are told apart by the memo, so a single address serves every customer.
	DepositAddress string `json:"deposit_address"`

	// Rate is the desk's price in USDC per NTMPI, as a decimal string. There is
	// no oracle: NTMPI's on-chain markets are far too thin to price against, so
	// the operator sets this by hand and is responsible for keeping it sane.
	Rate string `json:"rate"`

	// SpreadBPS is the desk's margin in basis points, taken off the customer's
	// payout. 100 = 1%.
	SpreadBPS int `json:"spread_bps"`

	// QuoteTTLMinutes is how long a quoted rate is honoured.
	QuoteTTLMinutes int `json:"quote_ttl_minutes"`

	// MinNTMPI / MaxNTMPI bound a single order, as decimal strings.
	MinNTMPI string `json:"min_ntmpi"`
	MaxNTMPI string `json:"max_ntmpi"`

	// MaxPayoutUSDC caps what one order can ever obligate the operator to pay.
	MaxPayoutUSDC string `json:"max_payout_usdc"`

	// Paused stops the desk taking new orders while leaving existing ones
	// visible and payable. Flip this before you run out of USDC, not after.
	Paused bool `json:"paused"`

	// PausedMessage is shown to customers while paused.
	PausedMessage string `json:"paused_message"`

	// AdminToken guards the operator console. Prefer setting it via the
	// NTMPIDESK_ADMIN_TOKEN environment variable so it stays out of the file.
	AdminToken string `json:"admin_token,omitempty"`

	// RESTEndpoints are the Neutaro LCD endpoints used for verification.
	RESTEndpoints []string `json:"rest_endpoints"`

	// DataFile is where the order ledger is persisted.
	DataFile string `json:"data_file"`

	// OperatorName and OperatorContact appear in the page footer so customers
	// know who they are dealing with and how to reach a human.
	OperatorName    string `json:"operator_name"`
	OperatorContact string `json:"operator_contact"`

	// PayoutHours is free text describing when payouts are actually processed
	// ("weekdays, 09:00–18:00 UTC"). Manual settlement is not instant and
	// saying so up front prevents most "where is my USDC" messages.
	PayoutHours string `json:"payout_hours"`
}

// Environment variables that override file settings.
const (
	EnvAdminToken     = "NTMPIDESK_ADMIN_TOKEN"
	EnvDepositAddress = "NTMPIDESK_DEPOSIT_ADDRESS"
	EnvAddr           = "NTMPIDESK_ADDR"
	EnvPublicURL      = "NTMPIDESK_PUBLIC_URL"
	EnvDataFile       = "NTMPIDESK_DATA_FILE"
)

// minAdminTokenLen is the shortest admin token the desk will start with. The
// console can move money-adjacent state, so a guessable token is not an option.
const minAdminTokenLen = 16

// DefaultConfig returns a configuration that is safe but not yet usable: the
// deposit address, rate and admin token must still be supplied.
func DefaultConfig() Config {
	return Config{
		Addr:            "127.0.0.1:8780",
		PublicURL:       "http://127.0.0.1:8780",
		QuoteTTLMinutes: 30,
		SpreadBPS:       200,
		Rate:            "",
		MinNTMPI:        "1000",
		MaxNTMPI:        "250000",
		MaxPayoutUSDC:   "250",
		PausedMessage:   "The desk is not accepting new orders right now. Please check back later.",
		RESTEndpoints:   append([]string(nil), DefaultRESTEndpoints...),
		DataFile:        "ntmpidesk-orders.json",
		PayoutHours:     "Payouts are sent by hand, usually within a few hours.",
	}
}

// Load reads the config file, applies environment overrides and validates the
// result. A missing file is an error: this app should never start with guessed
// financial settings.
func Load(path string) (Config, error) {
	cfg := DefaultConfig()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("could not read config %s: %w", path, err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("could not parse config %s: %w", path, err)
	}
	cfg.applyEnv()
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// applyEnv lets the environment override the settings that are either secret or
// deployment-specific.
func (c *Config) applyEnv() {
	if v := strings.TrimSpace(os.Getenv(EnvAdminToken)); v != "" {
		c.AdminToken = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvDepositAddress)); v != "" {
		c.DepositAddress = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvAddr)); v != "" {
		c.Addr = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvPublicURL)); v != "" {
		c.PublicURL = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvDataFile)); v != "" {
		c.DataFile = v
	}
}

// Validate enforces every invariant the desk depends on. It is deliberately
// strict: each check here is a mistake that would otherwise be discovered by
// paying the wrong person the wrong amount.
func (c *Config) Validate() error {
	c.Addr = strings.TrimSpace(c.Addr)
	if c.Addr == "" {
		return errors.New("addr is required")
	}
	c.PublicURL = strings.TrimRight(strings.TrimSpace(c.PublicURL), "/")
	if c.PublicURL == "" {
		return errors.New("public_url is required")
	}
	if !strings.HasPrefix(c.PublicURL, "http://") && !strings.HasPrefix(c.PublicURL, "https://") {
		return errors.New("public_url must start with http:// or https://")
	}

	c.DepositAddress = strings.TrimSpace(c.DepositAddress)
	if c.DepositAddress == "" {
		return errors.New("deposit_address is required (the neutaro1… address customers send " + Symbol + " to)")
	}
	if err := ValidateNeutaroAddress(c.DepositAddress); err != nil {
		return fmt.Errorf("deposit_address is not a valid Neutaro address: %w", err)
	}

	rate, err := ParseDecimal(strings.TrimSpace(c.Rate))
	if err != nil {
		return fmt.Errorf("rate is not a valid decimal: %w", err)
	}
	if rate.Sign() <= 0 {
		return errors.New("rate must be greater than zero")
	}
	if c.SpreadBPS < 0 || c.SpreadBPS >= 10_000 {
		return errors.New("spread_bps must be between 0 and 9999")
	}
	if c.QuoteTTLMinutes < 1 || c.QuoteTTLMinutes > 24*60 {
		return errors.New("quote_ttl_minutes must be between 1 and 1440")
	}

	minMicro, err := ParseMicro(c.MinNTMPI)
	if err != nil {
		return fmt.Errorf("min_ntmpi is invalid: %w", err)
	}
	maxMicro, err := ParseMicro(c.MaxNTMPI)
	if err != nil {
		return fmt.Errorf("max_ntmpi is invalid: %w", err)
	}
	if minMicro <= 0 {
		return errors.New("min_ntmpi must be greater than zero")
	}
	if maxMicro < minMicro {
		return errors.New("max_ntmpi must not be smaller than min_ntmpi")
	}
	payoutMicro, err := ParseMicro(c.MaxPayoutUSDC)
	if err != nil {
		return fmt.Errorf("max_payout_usdc is invalid: %w", err)
	}
	if payoutMicro <= 0 {
		return errors.New("max_payout_usdc must be greater than zero")
	}

	if len(c.AdminToken) < minAdminTokenLen {
		return fmt.Errorf("admin_token must be at least %d characters (set %s in the environment)", minAdminTokenLen, EnvAdminToken)
	}

	if c.DataFile = strings.TrimSpace(c.DataFile); c.DataFile == "" {
		return errors.New("data_file is required")
	}
	if dir := filepath.Dir(c.DataFile); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("could not create the data directory %s: %w", dir, err)
		}
	}

	eps := c.RESTEndpoints[:0]
	for _, e := range c.RESTEndpoints {
		if e = strings.TrimRight(strings.TrimSpace(e), "/"); e != "" {
			eps = append(eps, e)
		}
	}
	c.RESTEndpoints = eps
	if len(c.RESTEndpoints) == 0 {
		c.RESTEndpoints = append(c.RESTEndpoints, DefaultRESTEndpoints...)
	}
	return nil
}

// Limits returns the parsed order limits. Validate must have passed first.
func (c *Config) Limits() Limits {
	minMicro, _ := ParseMicro(c.MinNTMPI)
	maxMicro, _ := ParseMicro(c.MaxNTMPI)
	payMicro, _ := ParseMicro(c.MaxPayoutUSDC)
	return Limits{MinNTMPIMicro: minMicro, MaxNTMPIMicro: maxMicro, MaxPayoutMicro: payMicro}
}

// QuoteTTL returns the quote lifetime as a duration.
func (c *Config) QuoteTTL() time.Duration {
	return time.Duration(c.QuoteTTLMinutes) * time.Minute
}

// Save writes the config back to disk with owner-only permissions, since it may
// carry the admin token.
func (c *Config) Save(path string) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(raw, '\n'), 0o600)
}

// WriteExample writes a starter config next to the binary, with the secret
// fields left blank so the operator has to fill them in deliberately.
func WriteExample(path string) error {
	cfg := DefaultConfig()
	cfg.Rate = "0.000042"
	cfg.DepositAddress = ""
	cfg.OperatorName = "Your name or company"
	cfg.OperatorContact = "you@example.com"
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(raw, '\n'), 0o600)
}
