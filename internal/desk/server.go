package desk

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

// maxBodyBytes caps a request body. Every endpoint here takes a small JSON
// object; anything larger is a mistake or an attack.
const maxBodyBytes = 64 << 10

// sessionCookie is the operator console's session cookie name.
const sessionCookie = "ntmpidesk_session"

// sessionTTL is how long an operator login lasts.
const sessionTTL = 12 * time.Hour

// Server is the desk's HTTP front end: a public order flow and a
// token-protected operator console.
type Server struct {
	mu      sync.RWMutex // guards cfg
	cfg     Config
	cfgPath string

	store *Store
	chain *Chain
	log   *slog.Logger

	srv *http.Server

	// sessions holds live operator sessions, keyed by an opaque token.
	sessions   sync.Map // string -> time.Time (expiry)
	orderLimit *limiter
	checkLimit *limiter
	loginLimit *limiter
	now        func() time.Time
}

// NewServer wires the desk together.
func NewServer(cfg Config, cfgPath string, store *Store, chain *Chain, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{
		cfg:     cfg,
		cfgPath: cfgPath,
		store:   store,
		chain:   chain,
		log:     log,
		// A person opening the site places at most a couple of orders; a script
		// trying to fill the ledger hits this immediately.
		orderLimit: newLimiter(5, time.Minute),
		// Deposit checks reach out to a public Neutaro endpoint, so they are
		// held to a tighter budget than page views.
		checkLimit: newLimiter(10, 20*time.Second),
		loginLimit: newLimiter(5, 30*time.Second),
		now:        func() time.Time { return time.Now().UTC() },
	}

	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	files := http.FileServer(http.FS(sub))

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { files.ServeHTTP(w, r) })
	mux.Handle("GET /style.css", files)
	mux.Handle("GET /app.js", files)
	mux.Handle("GET /admin.js", files)
	// The status page is a static shell; the order code in the path is read by
	// the page's own script and fetched over the API.
	mux.HandleFunc("GET /order/{code}", s.serveFile("order.html"))
	mux.HandleFunc("GET /admin", s.serveFile("admin.html"))

	mux.HandleFunc("GET /api/desk", s.handleDeskInfo)
	mux.HandleFunc("GET /api/quote", s.handleQuote)
	mux.HandleFunc("POST /api/orders", s.handleCreateOrder)
	mux.HandleFunc("GET /api/orders/{code}", s.handleGetOrder)
	mux.HandleFunc("POST /api/orders/{code}/deposit", s.handleSubmitDeposit)

	mux.HandleFunc("POST /api/admin/login", s.handleLogin)
	mux.HandleFunc("POST /api/admin/logout", s.handleLogout)
	mux.HandleFunc("GET /api/admin/orders", s.requireAdmin(s.handleAdminOrders))
	mux.HandleFunc("GET /api/admin/health", s.requireAdmin(s.handleAdminHealth))
	mux.HandleFunc("POST /api/admin/settings", s.requireAdmin(s.handleAdminSettings))
	mux.HandleFunc("POST /api/admin/orders/{code}/recheck", s.requireAdmin(s.handleAdminRecheck))
	mux.HandleFunc("POST /api/admin/orders/{code}/paid", s.requireAdmin(s.handleAdminMarkPaid))
	mux.HandleFunc("POST /api/admin/orders/{code}/cancel", s.requireAdmin(s.handleAdminCancel))
	mux.HandleFunc("POST /api/admin/orders/{code}/note", s.requireAdmin(s.handleAdminNote))

	mux.HandleFunc("GET /healthz", s.handleHealthz)

	s.srv = &http.Server{
		Addr:              cfg.Addr,
		Handler:           s.middleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	return s
}

// Start begins serving and blocks until the server stops.
func (s *Server) Start() error {
	s.log.Info("desk listening", "addr", s.srv.Addr, "public_url", s.config().PublicURL)
	err := s.srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops the server gracefully.
func (s *Server) Shutdown(ctx context.Context) error { return s.srv.Shutdown(ctx) }

// config returns a snapshot of the current configuration.
func (s *Server) config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// serveFile returns a handler that serves one embedded page.
func (s *Server) serveFile(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := webFS.ReadFile("web/" + name)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(raw)
	}
}

// middleware applies security headers, body limits and the cross-origin check
// that protects every state-changing endpoint.
func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		// The pages ship with the binary and load nothing from anywhere else,
		// so the policy can be maximally strict.
		w.Header().Set("Content-Security-Policy",
			"default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")

		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !s.originAllowed(r) {
				s.log.Warn("rejected cross-origin request", "origin", r.Header.Get("Origin"), "path", r.URL.Path)
				writeError(w, http.StatusForbidden, "This request did not come from the desk's own pages.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// originAllowed implements the CSRF check: a state-changing request must either
// carry no Origin header (a non-browser client such as curl) or an Origin that
// matches the desk's own public URL or the Host it was reached on.
func (s *Server) originAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" || origin == "null" {
		// Browsers always send Origin on cross-origin state-changing requests,
		// so an absent header means a same-origin navigation or a direct API
		// client. Sec-Fetch-Site, where present, settles it either way.
		return r.Header.Get("Sec-Fetch-Site") != "cross-site"
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if pub, err := url.Parse(s.config().PublicURL); err == nil && pub.Host != "" {
		if strings.EqualFold(u.Host, pub.Host) {
			return true
		}
	}
	return strings.EqualFold(u.Host, r.Host)
}

// ---------------------------------------------------------------- public API

// deskInfo is the public description of the desk, used to render the form.
type deskInfo struct {
	Symbol          string          `json:"symbol"`
	ChainID         string          `json:"chain_id"`
	DepositAddress  string          `json:"deposit_address"`
	Rate            string          `json:"rate"`
	SpreadBPS       int             `json:"spread_bps"`
	QuoteTTLMinutes int             `json:"quote_ttl_minutes"`
	MinNTMPI        string          `json:"min_ntmpi"`
	MaxNTMPI        string          `json:"max_ntmpi"`
	MaxPayoutUSDC   string          `json:"max_payout_usdc"`
	Paused          bool            `json:"paused"`
	PausedMessage   string          `json:"paused_message"`
	Networks        []PayoutNetwork `json:"networks"`
	OperatorName    string          `json:"operator_name"`
	OperatorContact string          `json:"operator_contact"`
	PayoutHours     string          `json:"payout_hours"`
}

func (s *Server) handleDeskInfo(w http.ResponseWriter, r *http.Request) {
	c := s.config()
	writeJSON(w, http.StatusOK, deskInfo{
		Symbol:          Symbol,
		ChainID:         ChainID,
		DepositAddress:  c.DepositAddress,
		Rate:            c.Rate,
		SpreadBPS:       c.SpreadBPS,
		QuoteTTLMinutes: c.QuoteTTLMinutes,
		MinNTMPI:        c.MinNTMPI,
		MaxNTMPI:        c.MaxNTMPI,
		MaxPayoutUSDC:   c.MaxPayoutUSDC,
		Paused:          c.Paused,
		PausedMessage:   c.PausedMessage,
		Networks:        PayoutNetworks,
		OperatorName:    c.OperatorName,
		OperatorContact: c.OperatorContact,
		PayoutHours:     c.PayoutHours,
	})
}

// quoteResult is a non-binding price preview.
type quoteResult struct {
	NTMPI     string `json:"ntmpi"`
	USDC      string `json:"usdc"`
	Rate      string `json:"rate"`
	SpreadBPS int    `json:"spread_bps"`
}

func (s *Server) handleQuote(w http.ResponseWriter, r *http.Request) {
	c := s.config()
	micro, err := ParseMicro(r.URL.Query().Get("ntmpi"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "That is not a valid "+Symbol+" amount: "+err.Error())
		return
	}
	if err := checkAmount(micro, c.Limits()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rate, err := ParseDecimal(c.Rate)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "The desk rate is misconfigured.")
		return
	}
	out, err := Quote(micro, rate, c.SpreadBPS)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, quoteResult{
		NTMPI: FormatMicro(micro), USDC: FormatMicroFixed(out, 6), Rate: c.Rate, SpreadBPS: c.SpreadBPS,
	})
}

// createOrderRequest is the public order form.
type createOrderRequest struct {
	NTMPI         string `json:"ntmpi"`
	Network       string `json:"network"`
	PayoutAddress string `json:"payout_address"`
	RefundAddress string `json:"refund_address"`
	Contact       string `json:"contact"`
	// Acknowledged must be true: the customer confirms they have checked the
	// payout address, because a USDC transfer cannot be undone.
	Acknowledged bool `json:"acknowledged"`
}

func (s *Server) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	c := s.config()
	now := s.now()
	if !s.orderLimit.allow(clientKey(r, c.TrustProxyHeaders), now) {
		writeError(w, http.StatusTooManyRequests, "Too many orders from this address. Please wait a minute.")
		return
	}
	if c.Paused {
		writeError(w, http.StatusServiceUnavailable, c.PausedMessage)
		return
	}

	var req createOrderRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !req.Acknowledged {
		writeError(w, http.StatusBadRequest, "Please confirm that the payout address is correct — USDC transfers cannot be reversed.")
		return
	}

	micro, err := ParseMicro(req.NTMPI)
	if err != nil {
		writeError(w, http.StatusBadRequest, "That is not a valid "+Symbol+" amount: "+err.Error())
		return
	}
	lim := c.Limits()
	if err := checkAmount(micro, lim); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !KnownNetwork(req.Network) {
		writeError(w, http.StatusBadRequest, "Please choose a supported payout network.")
		return
	}
	payoutAddr := strings.TrimSpace(req.PayoutAddress)
	if err := ValidatePayoutAddress(req.Network, payoutAddr); err != nil {
		writeError(w, http.StatusBadRequest, "Payout address: "+err.Error())
		return
	}
	refund := strings.TrimSpace(req.RefundAddress)
	if refund != "" {
		if err := ValidateNeutaroAddress(refund); err != nil {
			writeError(w, http.StatusBadRequest, "Refund address: "+err.Error())
			return
		}
	}

	rate, err := ParseDecimal(c.Rate)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "The desk rate is misconfigured.")
		return
	}
	payout, err := Quote(micro, rate, c.SpreadBPS)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if payout <= 0 {
		writeError(w, http.StatusBadRequest, "That amount prices to zero USDC. Please send a larger amount.")
		return
	}
	if lim.MaxPayoutMicro > 0 && payout > lim.MaxPayoutMicro {
		writeError(w, http.StatusBadRequest, "That order exceeds the desk's per-order payout ceiling of "+FormatMicro(lim.MaxPayoutMicro)+" USDC.")
		return
	}

	order, err := s.store.Create(func(code string) *Order {
		return &Order{
			Code:             code,
			CreatedAt:        now,
			UpdatedAt:        now,
			QuoteExpiresAt:   now.Add(c.QuoteTTL()),
			State:            StateAwaitingDeposit,
			QuotedNTMPIMicro: micro,
			QuotedUSDCMicro:  payout,
			Rate:             c.Rate,
			SpreadBPS:        c.SpreadBPS,
			PayoutNetwork:    req.Network,
			PayoutAddress:    payoutAddr,
			RefundAddress:    refund,
			Contact:          strings.TrimSpace(truncate(req.Contact, 200)),
		}
	})
	if err != nil {
		s.log.Error("could not create order", "err", err)
		writeError(w, http.StatusInternalServerError, "The order could not be saved. Nothing was sent — please try again.")
		return
	}
	s.log.Info("order created", "code", order.Code, "ntmpi", FormatMicro(micro), "usdc", FormatMicro(payout), "network", req.Network)
	writeJSON(w, http.StatusCreated, s.publicView(order))
}

func (s *Server) handleGetOrder(w http.ResponseWriter, r *http.Request) {
	order, err := s.store.Get(r.PathValue("code"))
	if err != nil {
		writeError(w, http.StatusNotFound, "No order with that code.")
		return
	}
	// Expire lazily on read so a stale quote never looks live.
	if order.ExpireIfLapsed(s.now()) {
		if updated, err := s.store.Update(order.Code, func(o *Order) error {
			o.ExpireIfLapsed(s.now())
			return nil
		}); err == nil {
			order = updated
		}
	}
	writeJSON(w, http.StatusOK, s.publicView(order))
}

// submitDepositRequest carries the transaction hash the customer copied from
// their wallet.
type submitDepositRequest struct {
	TxHash string `json:"tx_hash"`
}

func (s *Server) handleSubmitDeposit(w http.ResponseWriter, r *http.Request) {
	c := s.config()
	now := s.now()
	if !s.checkLimit.allow(clientKey(r, c.TrustProxyHeaders), now) {
		writeError(w, http.StatusTooManyRequests, "Too many checks from this address. Please wait a moment.")
		return
	}

	order, err := s.store.Get(r.PathValue("code"))
	if err != nil {
		writeError(w, http.StatusNotFound, "No order with that code.")
		return
	}
	if order.Terminal() {
		writeError(w, http.StatusConflict, "This order is already "+order.State+".")
		return
	}
	if order.Deposit != nil {
		// Already settled once; re-submitting is a no-op rather than an error.
		writeJSON(w, http.StatusOK, s.publicView(order))
		return
	}

	var req submitDepositRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := s.verifyAndSettle(r.Context(), order.Code, req.TxHash, now)
	if err != nil {
		s.writeVerifyError(w, err)
		return
	}
	s.log.Info("deposit settled", "code", updated.Code, "state", updated.State, "received", FormatMicro(updated.ReceivedNTMPIMicro))
	writeJSON(w, http.StatusOK, s.publicView(updated))
}

// verifyAndSettle looks a transaction up on-chain and applies it to the order.
func (s *Server) verifyAndSettle(ctx context.Context, code, txHash string, now time.Time) (*Order, error) {
	c := s.config()
	hash := strings.ToUpper(strings.TrimSpace(txHash))
	if claimed := s.store.DepositClaimedBy(hash); claimed != "" && claimed != NormaliseCode(code) {
		return nil, fmt.Errorf("%w (order %s)", ErrDuplicateDeposit, claimed)
	}

	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	dep, err := s.chain.LookupDeposit(ctx, hash, c.DepositAddress)
	if err != nil {
		return nil, err
	}
	return s.store.Update(code, func(o *Order) error {
		if o.Terminal() {
			return fmt.Errorf("order %s is already %s", o.Code, o.State)
		}
		return o.Settle(dep, c.Limits(), now)
	})
}

// writeVerifyError turns a verification failure into a message a customer can
// act on, keeping internal detail in the log rather than the response.
func (s *Server) writeVerifyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrTxNotFound):
		writeError(w, http.StatusNotFound,
			"That transaction is not on the Neutaro chain yet. If you have just sent it, wait a few seconds and try again — otherwise check the hash.")
	case errors.Is(err, ErrDuplicateDeposit):
		writeError(w, http.StatusConflict, "That transaction has already been used for another order. Please contact the desk.")
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "No order with that code.")
	default:
		s.log.Warn("deposit verification failed", "err", err)
		writeError(w, http.StatusBadGateway, "The Neutaro chain could not be reached to verify that transaction. Your funds are unaffected — please try again shortly.")
	}
}

// publicOrder is what a customer is shown. It deliberately omits operator
// notes, which are internal.
type publicOrder struct {
	Code           string     `json:"code"`
	State          string     `json:"state"`
	StateLabel     string     `json:"state_label"`
	CreatedAt      time.Time  `json:"created_at"`
	QuoteExpiresAt time.Time  `json:"quote_expires_at"`
	DepositAddress string     `json:"deposit_address"`
	Memo           string     `json:"memo"`
	QuotedNTMPI    string     `json:"quoted_ntmpi"`
	QuotedUSDC     string     `json:"quoted_usdc"`
	Rate           string     `json:"rate"`
	Network        string     `json:"network"`
	PayoutAddress  string     `json:"payout_address"`
	ReceivedNTMPI  string     `json:"received_ntmpi,omitempty"`
	PayableUSDC    string     `json:"payable_usdc,omitempty"`
	DepositTx      string     `json:"deposit_tx,omitempty"`
	ReviewReason   string     `json:"review_reason,omitempty"`
	PayoutRef      string     `json:"payout_ref,omitempty"`
	PaidAt         *time.Time `json:"paid_at,omitempty"`
	PayoutHours    string     `json:"payout_hours,omitempty"`
	Contact        string     `json:"operator_contact,omitempty"`
}

// publicView renders the customer-facing projection of an order.
func (s *Server) publicView(o *Order) publicOrder {
	c := s.config()
	pv := publicOrder{
		Code:           o.Code,
		State:          o.State,
		StateLabel:     StateLabel(o.State),
		CreatedAt:      o.CreatedAt,
		QuoteExpiresAt: o.QuoteExpiresAt,
		DepositAddress: c.DepositAddress,
		Memo:           o.Code,
		QuotedNTMPI:    FormatMicro(o.QuotedNTMPIMicro),
		QuotedUSDC:     FormatMicroFixed(o.QuotedUSDCMicro, 6),
		Rate:           o.Rate,
		Network:        o.PayoutNetwork,
		PayoutAddress:  o.PayoutAddress,
		ReviewReason:   o.ReviewReason,
		PayoutRef:      o.PayoutRef,
		PaidAt:         o.PaidAt,
		PayoutHours:    c.PayoutHours,
		Contact:        c.OperatorContact,
	}
	if o.ReceivedNTMPIMicro > 0 {
		pv.ReceivedNTMPI = FormatMicro(o.ReceivedNTMPIMicro)
	}
	if o.PayableUSDCMicro > 0 {
		pv.PayableUSDC = FormatMicroFixed(o.PayableUSDCMicro, 6)
	}
	if o.Deposit != nil {
		pv.DepositTx = o.Deposit.Hash
	}
	return pv
}

// StateLabel is the human phrasing of a state.
func StateLabel(state string) string {
	switch state {
	case StateAwaitingDeposit:
		return "Waiting for your " + Symbol
	case StateConfirmed:
		return "Deposit confirmed — USDC payout queued"
	case StateReview:
		return "Needs a manual check"
	case StatePaid:
		return "USDC sent"
	case StateExpired:
		return "Quote expired"
	case StateCancelled:
		return "Cancelled"
	default:
		return state
	}
}

// checkAmount validates an amount against the desk's limits.
func checkAmount(micro int64, lim Limits) error {
	if micro <= 0 {
		return errors.New("the amount must be greater than zero")
	}
	if micro < lim.MinNTMPIMicro {
		return fmt.Errorf("the desk minimum is %s %s", FormatMicro(lim.MinNTMPIMicro), Symbol)
	}
	if lim.MaxNTMPIMicro > 0 && micro > lim.MaxNTMPIMicro {
		return fmt.Errorf("the desk maximum is %s %s per order", FormatMicro(lim.MaxNTMPIMicro), Symbol)
	}
	return nil
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "orders": s.store.Count()})
}

// --------------------------------------------------------------- operator API

// requireAdmin wraps a handler in the operator session check.
func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorised(r) {
			writeError(w, http.StatusUnauthorized, "Sign in to the operator console.")
			return
		}
		next(w, r)
	}
}

// authorised accepts either a live session cookie or the admin token presented
// directly, which keeps the console scriptable from the command line.
func (s *Server) authorised(r *http.Request) bool {
	token := s.config().AdminToken
	if token == "" {
		return false
	}
	if hdr := strings.TrimSpace(r.Header.Get("X-Admin-Token")); hdr != "" {
		return subtle.ConstantTimeCompare([]byte(hdr), []byte(token)) == 1
	}
	ck, err := r.Cookie(sessionCookie)
	if err != nil || ck.Value == "" {
		return false
	}
	exp, ok := s.sessions.Load(ck.Value)
	if !ok {
		return false
	}
	if until, _ := exp.(time.Time); s.now().After(until) {
		s.sessions.Delete(ck.Value)
		return false
	}
	return true
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	c := s.config()
	now := s.now()
	if !s.loginLimit.allow(clientKey(r, c.TrustProxyHeaders), now) {
		writeError(w, http.StatusTooManyRequests, "Too many sign-in attempts. Please wait.")
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.Token)), []byte(c.AdminToken)) != 1 {
		s.log.Warn("failed operator sign-in", "client", clientKey(r, c.TrustProxyHeaders))
		writeError(w, http.StatusUnauthorized, "That token is not correct.")
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not start a session.")
		return
	}
	sid := hex.EncodeToString(raw)
	s.sessions.Store(sid, now.Add(sessionTTL))
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		Secure:   strings.HasPrefix(c.PublicURL, "https://"),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if ck, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.Delete(ck.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// adminOrder is the operator projection: everything, including notes.
type adminOrder struct {
	*Order
	QuotedNTMPI   string `json:"quoted_ntmpi_display"`
	QuotedUSDC    string `json:"quoted_usdc_display"`
	ReceivedNTMPI string `json:"received_ntmpi_display"`
	PayableUSDC   string `json:"payable_usdc_display"`
	StateLabel    string `json:"state_label"`
	RefundTo      string `json:"refund_to,omitempty"`
}

func adminView(o *Order) adminOrder {
	return adminOrder{
		Order:         o,
		QuotedNTMPI:   FormatMicro(o.QuotedNTMPIMicro),
		QuotedUSDC:    FormatMicroFixed(o.QuotedUSDCMicro, 6),
		ReceivedNTMPI: FormatMicro(o.ReceivedNTMPIMicro),
		PayableUSDC:   FormatMicroFixed(o.PayableUSDCMicro, 6),
		StateLabel:    StateLabel(o.State),
		RefundTo:      o.RefundTarget(),
	}
}

func (s *Server) handleAdminOrders(w http.ResponseWriter, r *http.Request) {
	// Sweep lapsed quotes before listing so the console never shows a live
	// quote that is in fact dead.
	if n, err := s.store.ExpireLapsed(s.now()); err != nil {
		s.log.Warn("could not expire lapsed quotes", "err", err)
	} else if n > 0 {
		s.log.Info("expired lapsed quotes", "count", n)
	}

	q := r.URL.Query()
	f := Filter{Query: q.Get("q"), Limit: 200}
	if states := strings.TrimSpace(q.Get("state")); states != "" && states != "all" {
		f.States = strings.Split(states, ",")
	}
	orders := s.store.List(f)
	views := make([]adminOrder, 0, len(orders))
	for _, o := range orders {
		views = append(views, adminView(o))
	}
	t := s.store.Totals()
	c := s.config()
	writeJSON(w, http.StatusOK, map[string]any{
		"orders": views,
		"totals": map[string]any{
			"open":             t.Open,
			"awaiting_deposit": t.AwaitingDeposit,
			"awaiting_payout":  t.AwaitingPayout,
			"in_review":        t.InReview,
			"paid":             t.Paid,
			"owed_usdc":        FormatMicroFixed(t.OwedUSDCMicro, 2),
			"paid_usdc":        FormatMicroFixed(t.PaidUSDCMicro, 2),
			"bought_ntmpi":     FormatMicro(t.BoughtNTMPIMicro),
		},
		"settings": map[string]any{
			"rate":            c.Rate,
			"spread_bps":      c.SpreadBPS,
			"paused":          c.Paused,
			"min_ntmpi":       c.MinNTMPI,
			"max_ntmpi":       c.MaxNTMPI,
			"max_payout_usdc": c.MaxPayoutUSDC,
			"deposit_address": c.DepositAddress,
		},
	})
}

func (s *Server) handleAdminHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	out := map[string]any{"chain_id": ChainID, "endpoints": s.chain.Endpoints()}
	if h, err := s.chain.Height(ctx); err != nil {
		out["ok"] = false
		out["error"] = err.Error()
	} else {
		out["ok"] = true
		out["height"] = h
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAdminSettings updates the live rate, spread and pause switch, and
// persists them so a restart does not silently revert to an old price.
func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Rate      *string `json:"rate"`
		SpreadBPS *int    `json:"spread_bps"`
		Paused    *bool   `json:"paused"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	next := s.cfg
	if req.Rate != nil {
		next.Rate = strings.TrimSpace(*req.Rate)
	}
	if req.SpreadBPS != nil {
		next.SpreadBPS = *req.SpreadBPS
	}
	if req.Paused != nil {
		next.Paused = *req.Paused
	}
	if err := next.Validate(); err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.cfg = next
	s.mu.Unlock()

	if err := next.Save(s.cfgPath); err != nil {
		// The in-memory change stands; warn loudly that it will not survive a
		// restart rather than pretending the write succeeded.
		s.log.Error("could not persist settings", "err", err)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"warning": "The change is live but could not be written to " + s.cfgPath + ": " + err.Error(),
		})
		return
	}
	s.log.Info("settings updated", "rate", next.Rate, "spread_bps", next.SpreadBPS, "paused", next.Paused)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleAdminRecheck attaches (or re-checks) a deposit for an order. It is the
// operator's path for an order whose customer never pasted a hash.
func (s *Server) handleAdminRecheck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TxHash string `json:"tx_hash"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	code := r.PathValue("code")
	if strings.TrimSpace(req.TxHash) == "" {
		if existing, err := s.store.Get(code); err == nil && existing.Deposit != nil {
			req.TxHash = existing.Deposit.Hash
		}
	}
	updated, err := s.verifyAndSettle(r.Context(), code, req.TxHash, s.now())
	if err != nil {
		s.writeVerifyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, adminView(updated))
}

func (s *Server) handleAdminMarkPaid(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ref  string `json:"ref"`
		Note string `json:"note"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := s.now()
	updated, err := s.store.Update(r.PathValue("code"), func(o *Order) error {
		if err := o.MarkPaid(req.Ref, now); err != nil {
			return err
		}
		o.AddNote(req.Note, now)
		return nil
	})
	if err != nil {
		s.writeUpdateError(w, err)
		return
	}
	s.log.Info("payout recorded", "code", updated.Code, "usdc", FormatMicro(updated.PayableUSDCMicro), "ref", updated.PayoutRef)
	writeJSON(w, http.StatusOK, adminView(updated))
}

func (s *Server) handleAdminCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := s.now()
	updated, err := s.store.Update(r.PathValue("code"), func(o *Order) error {
		return o.Cancel(req.Reason, now)
	})
	if err != nil {
		s.writeUpdateError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, adminView(updated))
}

func (s *Server) handleAdminNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Note string `json:"note"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := s.now()
	updated, err := s.store.Update(r.PathValue("code"), func(o *Order) error {
		o.AddNote(truncate(req.Note, 2000), now)
		return nil
	})
	if err != nil {
		s.writeUpdateError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, adminView(updated))
}

// writeUpdateError maps a store/order error to a status code.
func (s *Server) writeUpdateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "No order with that code.")
	case errors.Is(err, ErrDuplicateDeposit):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

// ------------------------------------------------------------------- helpers

// decodeJSON reads a small JSON body, rejecting unknown fields so a typo in a
// client does not silently become a default value.
func decodeJSON(r *http.Request, into any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("the request body was empty")
		}
		return fmt.Errorf("could not read the request: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// truncate bounds free-text fields that end up in the ledger.
func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n]
}
