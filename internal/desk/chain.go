package desk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Neutaro chain constants, from the Cosmos chain registry.
const (
	// ChainID is the Neutaro mainnet chain id.
	ChainID = "Neutaro-1"
	// Bech32Prefix is the account address prefix.
	Bech32Prefix = "neutaro"
	// BaseDenom is the on-chain base denomination. One NTMPI is 1e6 uneutaro.
	BaseDenom = "uneutaro"
	// Symbol is the ticker shown to people.
	Symbol = "NTMPI"
	// MsgSendType is the protobuf type URL of a bank send.
	MsgSendType = "/cosmos.bank.v1beta1.MsgSend"
)

// DefaultRESTEndpoints are the public Neutaro LCD endpoints from the chain
// registry. They are tried in order; running your own node and putting it first
// is strongly preferred for anything beyond hobby volume.
var DefaultRESTEndpoints = []string{
	"https://api2.neutaro.io",
	"https://api3.neutaro.io",
}

// ErrTxNotFound means no endpoint could find the transaction. On a chain with
// instant finality this usually means the hash is wrong or the transaction was
// never broadcast — but it can also mean every endpoint is lagging, so it is
// reported as a retryable condition rather than a verdict.
var ErrTxNotFound = errors.New("transaction not found on chain")

// Deposit is the distilled result of looking up one transaction: everything the
// desk needs to decide whether it settles an order.
type Deposit struct {
	// Hash is the uppercase transaction hash.
	Hash string `json:"hash"`
	// Height is the block it landed in.
	Height int64 `json:"height"`
	// Time is the block timestamp.
	Time time.Time `json:"time"`
	// Succeeded is false when the transaction was included but failed
	// (non-zero result code). A failed transaction moves no funds.
	Succeeded bool `json:"succeeded"`
	// Code is the raw ABCI result code, kept for diagnostics.
	Code int `json:"code"`
	// Memo is the transaction memo, which is where the order code travels.
	Memo string `json:"memo"`
	// Sender is the from_address of the first matching send. Used as the
	// refund address of last resort.
	Sender string `json:"sender"`
	// AmountMicro is the total uneutaro sent TO the desk's deposit address by
	// this transaction. Sends to any other address are ignored.
	AmountMicro int64 `json:"amount_micro"`
	// ForeignDenoms lists any non-uneutaro denominations that were also sent to
	// the deposit address, so the operator can see (and manually return) an
	// IBC token someone shipped in by mistake.
	ForeignDenoms []string `json:"foreign_denoms,omitempty"`
}

// Chain is a read-only Neutaro client. It never signs and never broadcasts; the
// only verbs it knows are "read this transaction" and "how tall is the chain".
type Chain struct {
	endpoints []string
	http      *http.Client
}

// NewChain builds a client over the given LCD endpoints, falling back to the
// registry defaults when none are supplied.
func NewChain(endpoints []string, timeout time.Duration) *Chain {
	eps := make([]string, 0, len(endpoints))
	for _, e := range endpoints {
		if e = strings.TrimRight(strings.TrimSpace(e), "/"); e != "" {
			eps = append(eps, e)
		}
	}
	if len(eps) == 0 {
		eps = append(eps, DefaultRESTEndpoints...)
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &Chain{endpoints: eps, http: &http.Client{Timeout: timeout}}
}

// Endpoints returns the configured endpoints, for display on the health page.
func (c *Chain) Endpoints() []string { return append([]string(nil), c.endpoints...) }

// txResponse mirrors the parts of the LCD's GetTx response the desk reads.
type txResponse struct {
	Tx struct {
		Body struct {
			Messages []json.RawMessage `json:"messages"`
			Memo     string            `json:"memo"`
		} `json:"body"`
	} `json:"tx"`
	TxResponse struct {
		Height    string `json:"height"`
		TxHash    string `json:"txhash"`
		Code      int    `json:"code"`
		RawLog    string `json:"raw_log"`
		Timestamp string `json:"timestamp"`
	} `json:"tx_response"`
}

// msgSend is the shape of a bank send message inside a transaction body.
type msgSend struct {
	Type        string `json:"@type"`
	FromAddress string `json:"from_address"`
	ToAddress   string `json:"to_address"`
	Amount      []struct {
		Denom  string `json:"denom"`
		Amount string `json:"amount"`
	} `json:"amount"`
}

// LookupDeposit fetches a transaction by hash and summarises what it paid to
// depositAddr.
//
// Verification reads the transaction's own messages rather than searching the
// event index. That is deliberate: a hash lookup is a cheap point query that
// every archive node answers identically, whereas event search depends on the
// node's indexer configuration and can quietly return nothing on a node that
// indexes selectively.
func (c *Chain) LookupDeposit(ctx context.Context, hash, depositAddr string) (*Deposit, error) {
	hash = strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(hash), "0x")))
	if len(hash) != 64 {
		return nil, fmt.Errorf("a transaction hash is 64 hex characters, got %d", len(hash))
	}
	for _, r := range hash {
		isHex := (r >= '0' && r <= '9') || (r >= 'A' && r <= 'F')
		if !isHex {
			return nil, errors.New("a transaction hash must be hexadecimal")
		}
	}

	var lastErr error
	notFound := 0
	for _, ep := range c.endpoints {
		var out txResponse
		status, err := c.getJSON(ctx, ep+"/cosmos/tx/v1beta1/txs/"+url.PathEscape(hash), &out)
		if err != nil {
			lastErr = err
			continue
		}
		if status == http.StatusNotFound {
			notFound++
			continue
		}
		if status != http.StatusOK {
			lastErr = fmt.Errorf("%s returned HTTP %d", ep, status)
			continue
		}
		dep, err := summariseDeposit(&out, hash, depositAddr)
		if err != nil {
			return nil, err
		}
		return dep, nil
	}
	if notFound > 0 && lastErr == nil {
		return nil, ErrTxNotFound
	}
	if lastErr == nil {
		lastErr = ErrTxNotFound
	}
	return nil, fmt.Errorf("could not read transaction %s: %w", hash, lastErr)
}

// summariseDeposit reduces a raw transaction to a Deposit, summing only the
// value that actually reached depositAddr.
func summariseDeposit(out *txResponse, hash, depositAddr string) (*Deposit, error) {
	dep := &Deposit{
		Hash:      hash,
		Memo:      strings.TrimSpace(out.Tx.Body.Memo),
		Code:      out.TxResponse.Code,
		Succeeded: out.TxResponse.Code == 0,
	}
	if h, err := strconv.ParseInt(out.TxResponse.Height, 10, 64); err == nil {
		dep.Height = h
	}
	if t, err := time.Parse(time.RFC3339, out.TxResponse.Timestamp); err == nil {
		dep.Time = t.UTC()
	}

	seenDenom := map[string]bool{}
	for _, raw := range out.Tx.Body.Messages {
		var m msgSend
		if err := json.Unmarshal(raw, &m); err != nil {
			// A message type the desk does not model (a staking claim bundled
			// into the same transaction, say) is simply not a deposit.
			continue
		}
		if m.Type != MsgSendType || !strings.EqualFold(m.ToAddress, depositAddr) {
			continue
		}
		if dep.Sender == "" {
			dep.Sender = m.FromAddress
		}
		for _, coin := range m.Amount {
			if coin.Denom != BaseDenom {
				if !seenDenom[coin.Denom] {
					seenDenom[coin.Denom] = true
					dep.ForeignDenoms = append(dep.ForeignDenoms, coin.Denom)
				}
				continue
			}
			v, err := strconv.ParseInt(coin.Amount, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("transaction %s carries an unreadable amount %q", hash, coin.Amount)
			}
			// Guard the accumulation: a hostile or corrupt response must not be
			// able to wrap the total around into a small positive number.
			if v < 0 || dep.AmountMicro > (1<<62)-v {
				return nil, fmt.Errorf("transaction %s carries an implausible amount", hash)
			}
			dep.AmountMicro += v
		}
	}
	return dep, nil
}

// Height returns the latest block height, used as a liveness check on the
// configured endpoints.
func (c *Chain) Height(ctx context.Context) (int64, error) {
	var out struct {
		Block struct {
			Header struct {
				Height  string `json:"height"`
				ChainID string `json:"chain_id"`
			} `json:"header"`
		} `json:"block"`
	}
	var lastErr error
	for _, ep := range c.endpoints {
		status, err := c.getJSON(ctx, ep+"/cosmos/base/tendermint/v1beta1/blocks/latest", &out)
		if err != nil {
			lastErr = err
			continue
		}
		if status != http.StatusOK {
			lastErr = fmt.Errorf("%s returned HTTP %d", ep, status)
			continue
		}
		if got := out.Block.Header.ChainID; got != "" && got != ChainID {
			return 0, fmt.Errorf("endpoint %s serves chain %q, not %s", ep, got, ChainID)
		}
		h, err := strconv.ParseInt(out.Block.Header.Height, 10, 64)
		if err != nil {
			lastErr = fmt.Errorf("%s returned an unreadable height", ep)
			continue
		}
		return h, nil
	}
	return 0, fmt.Errorf("no Neutaro endpoint answered: %w", lastErr)
}

// maxChainResponseBytes caps how much a remote endpoint can make the desk read.
const maxChainResponseBytes = 4 << 20 // 4 MiB

// getJSON performs a GET and decodes the body, returning the status code so the
// caller can distinguish "not found" from "broken".
func (c *Chain) getJSON(ctx context.Context, endpoint string, into any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChainResponseBytes))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	if err := json.Unmarshal(body, into); err != nil {
		return resp.StatusCode, fmt.Errorf("unreadable JSON from %s: %w", endpoint, err)
	}
	return resp.StatusCode, nil
}
