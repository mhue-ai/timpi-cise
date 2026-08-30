package desk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testHash = "9E1A2B3C4D5E6F70819A2B3C4D5E6F70819A2B3C4D5E6F70819A2B3C4D5E6F70"

// txJSON builds an LCD GetTx response in the shape Neutaro actually returns
// (Cosmos SDK v0.47, protobuf JSON with @type discriminators).
func txJSON(memo, from, to, denom, amount string, code int) string {
	return fmt.Sprintf(`{
	  "tx": {
	    "body": {
	      "messages": [
	        {
	          "@type": "/cosmos.bank.v1beta1.MsgSend",
	          "from_address": %q,
	          "to_address": %q,
	          "amount": [{"denom": %q, "amount": %q}]
	        }
	      ],
	      "memo": %q,
	      "timeout_height": "0"
	    }
	  },
	  "tx_response": {
	    "height": "16727550",
	    "txhash": %q,
	    "code": %d,
	    "raw_log": "",
	    "timestamp": "2026-08-21T09:15:31Z"
	  }
	}`, from, to, denom, amount, memo, testHash, code)
}

// lcdStub serves one canned transaction, counting the requests it receives.
func lcdStub(t *testing.T, body string, status int) (*httptest.Server, *int) {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch {
		case strings.HasPrefix(r.URL.Path, "/cosmos/tx/v1beta1/txs/"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprint(w, body)
		case r.URL.Path == "/cosmos/base/tendermint/v1beta1/blocks/latest":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"block":{"header":{"chain_id":%q,"height":"16727550"}}}`, ChainID)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestLookupDepositReadsASend(t *testing.T) {
	srv, _ := lcdStub(t, txJSON("NT-7K3DQFA", realNeutaro2, realNeutaro1, BaseDenom, "25000000000", 0), http.StatusOK)
	c := NewChain([]string{srv.URL}, 5*time.Second)

	dep, err := c.LookupDeposit(context.Background(), testHash, realNeutaro1)
	if err != nil {
		t.Fatalf("LookupDeposit: %v", err)
	}
	if !dep.Succeeded {
		t.Error("a code-0 transaction should be reported as succeeded")
	}
	if dep.AmountMicro != 25_000_000_000 {
		t.Errorf("AmountMicro = %d, want 25000000000", dep.AmountMicro)
	}
	if dep.Memo != "NT-7K3DQFA" {
		t.Errorf("Memo = %q", dep.Memo)
	}
	if dep.Sender != realNeutaro2 {
		t.Errorf("Sender = %q, want %q", dep.Sender, realNeutaro2)
	}
	if dep.Height != 16727550 {
		t.Errorf("Height = %d", dep.Height)
	}
	if dep.Time.IsZero() {
		t.Error("Time was not parsed")
	}
}

func TestLookupDepositIgnoresSendsToOtherAddresses(t *testing.T) {
	// The transaction is real and successful, but it paid someone else. It must
	// count as zero, not as a deposit.
	srv, _ := lcdStub(t, txJSON("NT-7K3DQFA", realNeutaro1, realNeutaro2, BaseDenom, "25000000000", 0), http.StatusOK)
	c := NewChain([]string{srv.URL}, 5*time.Second)

	dep, err := c.LookupDeposit(context.Background(), testHash, realNeutaro1)
	if err != nil {
		t.Fatalf("LookupDeposit: %v", err)
	}
	if dep.AmountMicro != 0 {
		t.Errorf("AmountMicro = %d for a send to a different address, want 0", dep.AmountMicro)
	}
}

func TestLookupDepositFlagsForeignDenoms(t *testing.T) {
	srv, _ := lcdStub(t, txJSON("NT-7K3DQFA", realNeutaro2, realNeutaro1, "ibc/ABCDEF", "1000", 0), http.StatusOK)
	c := NewChain([]string{srv.URL}, 5*time.Second)

	dep, err := c.LookupDeposit(context.Background(), testHash, realNeutaro1)
	if err != nil {
		t.Fatalf("LookupDeposit: %v", err)
	}
	if dep.AmountMicro != 0 {
		t.Errorf("AmountMicro = %d for a non-%s token, want 0", dep.AmountMicro, BaseDenom)
	}
	if len(dep.ForeignDenoms) != 1 || dep.ForeignDenoms[0] != "ibc/ABCDEF" {
		t.Errorf("ForeignDenoms = %v, want [ibc/ABCDEF]", dep.ForeignDenoms)
	}
}

func TestLookupDepositReportsFailedTransactions(t *testing.T) {
	srv, _ := lcdStub(t, txJSON("NT-7K3DQFA", realNeutaro2, realNeutaro1, BaseDenom, "25000000000", 11), http.StatusOK)
	c := NewChain([]string{srv.URL}, 5*time.Second)

	dep, err := c.LookupDeposit(context.Background(), testHash, realNeutaro1)
	if err != nil {
		t.Fatalf("LookupDeposit: %v", err)
	}
	if dep.Succeeded {
		t.Error("a non-zero result code must not be reported as succeeded")
	}
	if dep.Code != 11 {
		t.Errorf("Code = %d, want 11", dep.Code)
	}
}

func TestLookupDepositRejectsMalformedHashes(t *testing.T) {
	srv, hits := lcdStub(t, "{}", http.StatusOK)
	c := NewChain([]string{srv.URL}, 5*time.Second)

	bad := []string{"", "abc", strings.Repeat("z", 64), testHash + "00"}
	for _, h := range bad {
		if _, err := c.LookupDeposit(context.Background(), h, realNeutaro1); err == nil {
			t.Errorf("LookupDeposit(%q) accepted a malformed hash", h)
		}
	}
	if *hits != 0 {
		t.Errorf("a malformed hash reached the network %d times, want 0", *hits)
	}
}

func TestLookupDepositAcceptsLowerCaseAndPrefixedHashes(t *testing.T) {
	srv, _ := lcdStub(t, txJSON("NT-7K3DQFA", realNeutaro2, realNeutaro1, BaseDenom, "1000000", 0), http.StatusOK)
	c := NewChain([]string{srv.URL}, 5*time.Second)

	for _, h := range []string{strings.ToLower(testHash), "0x" + testHash, "  " + testHash + "  "} {
		dep, err := c.LookupDeposit(context.Background(), h, realNeutaro1)
		if err != nil {
			t.Errorf("LookupDeposit(%q): %v", h, err)
			continue
		}
		if dep.Hash != testHash {
			t.Errorf("Hash = %q, want the canonical upper-case form", dep.Hash)
		}
	}
}

func TestLookupDepositNotFound(t *testing.T) {
	srv, _ := lcdStub(t, `{"code":5,"message":"tx not found"}`, http.StatusNotFound)
	c := NewChain([]string{srv.URL}, 5*time.Second)

	_, err := c.LookupDeposit(context.Background(), testHash, realNeutaro1)
	if !errors.Is(err, ErrTxNotFound) {
		t.Errorf("err = %v, want ErrTxNotFound", err)
	}
}

func TestLookupDepositFailsOverToTheNextEndpoint(t *testing.T) {
	// A lagging or broken endpoint must not turn into a failed verification
	// while a healthy one is configured behind it.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream is unwell", http.StatusBadGateway)
	}))
	defer dead.Close()
	good, hits := lcdStub(t, txJSON("NT-7K3DQFA", realNeutaro2, realNeutaro1, BaseDenom, "5000000", 0), http.StatusOK)

	c := NewChain([]string{dead.URL, good.URL}, 5*time.Second)
	dep, err := c.LookupDeposit(context.Background(), testHash, realNeutaro1)
	if err != nil {
		t.Fatalf("LookupDeposit did not fail over: %v", err)
	}
	if dep.AmountMicro != 5_000_000 {
		t.Errorf("AmountMicro = %d, want 5000000", dep.AmountMicro)
	}
	if *hits == 0 {
		t.Error("the healthy endpoint was never reached")
	}
}

func TestHeightRejectsTheWrongChain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"block":{"header":{"chain_id":"osmosis-1","height":"123"}}}`)
	}))
	defer srv.Close()

	c := NewChain([]string{srv.URL}, 5*time.Second)
	if _, err := c.Height(context.Background()); err == nil {
		t.Error("Height accepted an endpoint serving a different chain")
	}
}

func TestHeightReadsTheTip(t *testing.T) {
	srv, _ := lcdStub(t, "{}", http.StatusOK)
	c := NewChain([]string{srv.URL}, 5*time.Second)

	h, err := c.Height(context.Background())
	if err != nil {
		t.Fatalf("Height: %v", err)
	}
	if h != 16727550 {
		t.Errorf("Height = %d, want 16727550", h)
	}
}

func TestNewChainFallsBackToRegistryEndpoints(t *testing.T) {
	c := NewChain(nil, 0)
	if len(c.Endpoints()) == 0 {
		t.Fatal("NewChain(nil) left no endpoints configured")
	}
	c = NewChain([]string{"  ", "https://api.example.com/"}, 0)
	if got := c.Endpoints(); len(got) != 1 || got[0] != "https://api.example.com" {
		t.Errorf("Endpoints() = %v, want the trimmed single endpoint", got)
	}
}
