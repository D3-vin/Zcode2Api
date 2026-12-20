package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"zcode2api/internal/captcha"
	"zcode2api/internal/config"
	"zcode2api/internal/proxy"
	"zcode2api/internal/store"
	"zcode2api/internal/upstream"
)

type Server struct {
	cfg        config.Config
	store      *store.Store
	captcha    captcha.Solver
	sticky     *proxy.StickyProxy
	catalog    *Catalog
	proxies    *proxy.ProxyPool
	up         *upstream.Client
	mu         sync.Mutex
	loginFlows map[string]*loginFlow
	warmOnce   sync.Once
	quotaOnce  sync.Once
	// session affinity: model → the account serving it until that account
	// dies (quota/flag/cooling) — per-request rotation presented the origin
	// a farm (dozens of identities alternating through one line)
	stickyAcc map[string]int64
	// busy: accounts with a chat still in flight. A second concurrent
	// request spills to another free account and comes back when this
	// one is idle. Sequential requests stay on the sticky account.
	busy map[int64]int
	// per-account egress binding: device-mid → its own pool line (random on
	// first use, rebound only when the line stops answering) — one account
	// walks from one IP, like N independent IDE installs
	accLine map[string]*url.URL
	// MIX sticky sessions that just 502/3012'd — skip them when binding.
	hotLine map[string]time.Time
	// chat precheck: last health-probe time per account id (drives the
	// sweep's due ordering; benched accounts re-check on a short cadence);
	// chatOK = last time the account served a client answer — a 3012
	// probe against a just-serving account is intermittent, not a flag
	chatChecked     map[int64]time.Time
	chatOK          map[int64]time.Time
	precheckOnce    sync.Once
	precheckBurstAt time.Time
	// runtime knobs (Settings page): quota monitor interval + captcha pool
	quotaRefreshMin int
	poolMin         int
	poolMax         int
	poolTTL         time.Duration
	chatDump        bool // Settings: dump client+origin bodies to cfg.ChatDump
	autoClaim       bool // Settings: daily warm + Claim all/one may claim plans
}

func NewServer(cfg config.Config) (*Server, error) {
	st, err := store.OpenStore(config.AccountsDBPath)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:         cfg,
		store:       st,
		stickyAcc:   map[string]int64{},
		busy:        map[int64]int{},
		accLine:     map[string]*url.URL{},
		hotLine:     map[string]time.Time{},
		chatChecked: map[int64]time.Time{},
		chatOK:      map[int64]time.Time{},
		// actual models come from the origin billing (ModelReport/refresh);
		// only the default model bootstraps the list before the first scan
		catalog: NewCatalog([]string{config.DefaultModelID}),
	}
	// THE proxy source: profiles in the store (the dashboard edits them).
	// PROXY_FILE only seeds them once on a fresh database; chat and billing
	// egress always read the live profile set.
	s.proxies = &proxy.ProxyPool{}
	s.sticky = &proxy.StickyProxy{Pool: s.proxies}
	s.seedProfilesFromFile()
	s.rebuildEgress()
	s.restoreAccountLines()
	if n := s.proxies.Len(); n > 0 {
		log.Printf("[proxies] egress pool: %d lines (from proxy profiles)", n)
	} else {
		log.Printf("[proxies] egress pool empty — origin goes direct")
	}
	// mint output goes to the log only — params are single-use and never
	// replayed, so there is no persisted store
	node := captcha.NewNodeSolver(cfg)
	inner := captcha.Solver(node)
	if d3 := captcha.NewD3Solver(cfg); d3.Enabled() {
		d3.PickProxy = func() *url.URL {
			if !cfg.CaptchaD3Proxy {
				return nil
			}
			return s.proxies.Next()
		}
		inner = captcha.NewFallbackSolver(cfg.CaptchaSolver, d3, node)
		fb := "node"
		if cfg.CaptchaSolver == "node" {
			fb = "d3"
		}
		log.Printf("[captcha] solver=%s fallback=%s (D3 %s)", cfg.CaptchaSolver, fb, cfg.CaptchaD3URL)
	} else {
		log.Printf("[captcha] solver=node (happy-dom; CAPTCHA_D3_KEY empty)")
	}
	// pre-solved stock: refill only while a servable account exists AND the
	// origin still requires chat captcha (skip_model_request = chat never
	// consumes params; on-demand sync mint covers rare non-chat needs)
	s.captcha = captcha.NewMintPool(inner, func() bool {
		return !cfg.CaptchaOff && s.store.Active() != nil && !captcha.SkipModelRequest(context.Background())
	},
		s.quotaMin(), s.quotaMax(), s.quotaTTL())
	// keys set from the Settings page are user settings: persisted in the
	// store, they win over env values after restart
	if v := s.store.Setting("admin_password", ""); v != "" {
		s.cfg.AuthToken = v
	}
	if v := s.store.Setting("gateway_key", ""); v != "" {
		s.cfg.GatewayKey = v
	}
	// runtime knobs from stored settings (Settings page overrides live)
	s.quotaRefreshMin = atoiSetting(s.store, "quota_refresh_min", 0)
	s.poolMin = atoiSetting(s.store, "captcha_pool_min", 3)
	s.poolMax = atoiSetting(s.store, "captcha_pool_max", 10)
	if d, err := time.ParseDuration(s.store.Setting("captcha_pool_ttl", "95s")); err == nil && d > 0 {
		s.poolTTL = d
	} else {
		s.poolTTL = 95 * time.Second
	}
	s.chatDump = s.store.Setting("chat_dump", "0") == "1"
	// default on — matches historical warm+claim; turn off while chatting
	s.autoClaim = s.store.Setting("auto_claim", "1") != "0"

	s.up = &upstream.Client{
		Cfg:                cfg,
		Captcha:            s.captcha,
		Sticky:             s.sticky,  // chat failover: shared rotation when a bound line dies
		Pool:               s.proxies, // billing family: round-robin spread
		ProfileForAccount:  s.profileForAccountMid,
		TimezoneForAccount: s.timezoneForAccountMid,
		OnEgressFail:       s.rebindAccountLine,
	}
	return s, nil
}

func (s *Server) importKeysFile() {
	n := 0
	for _, k := range config.LoadKeyFile(config.KeysFilePath) {
		if _, err := s.store.Add(k, ""); err == nil {
			n++
		}
	}
	if n > 0 {
		log.Printf("[pool] +%d from %s", n, config.KeysFilePath)
	}
}

func (s *Server) Close() {
	if s.captcha != nil {
		s.captcha.Close()
	}
	if s.store != nil {
		s.store.Close()
	}
}

func (s *Server) activeAccount() *store.Account {
	return s.store.Active()
}

func reverseAccounts(accs []store.Account) {
	for i, j := 0, len(accs)-1; i < j; i, j = i+1, j-1 {
		accs[i], accs[j] = accs[j], accs[i]
	}
}

func (s *Server) forEachAccount(accs []store.Account, workers int, fn func(store.Account)) {
	if workers < 1 {
		workers = 1
	}
	ch := make(chan store.Account)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range ch {
				fn(a)
			}
		}()
	}
	for _, a := range accs {
		ch <- a
	}
	close(ch)
	wg.Wait()
}

func (s *Server) refreshAllBilling() (checked, dropped int) {
	return s.refreshAllBillingOrder(false, "", nil)
}

func (s *Server) refreshAllBillingOrder(newest bool, tab string, tick func(done, total int, id int64, ok bool, detail string)) (checked, dropped int) {
	accs, err := s.store.Accounts()
	if err != nil {
		return 0, 0
	}
	accs = filterTab(accs, tab)
	if newest {
		reverseAccounts(accs)
	}
	n := s.cfg.BillingWorkers
	if n < 1 {
		n = 1
	}
	if n > 32 {
		n = 32
	}
	var nChk atomic.Int32
	var markMu sync.Mutex
	expiredIDs := []int64{}
	revokedIDs := []int64{}
	order := "oldest-first"
	if newest {
		order = "newest-first"
	}
	log.Printf("[billing] refresh start accounts=%d workers=%d %s tab=%s", len(accs), n, order, tabLabel(tab))
	total := len(accs)
	if tick != nil {
		tick(0, total, 0, true, "")
	}
	var nDone atomic.Int32
	s.forEachAccount(accs, n, func(a store.Account) {
		// billing rides the account's own device mid: warming and quota
		// scans must present ONE device per account, otherwise the origin
		// serves the scan a device it never saw
		ok := false
		detail := ""
		q, err := s.up.Billing(a.JWT, a.DeviceMid)
		if err != nil {
			log.Printf("[billing] %s: %v", maskJWT(a.JWT), err)
			detail = err.Error()
			// 401 = the token is rejected by the origin: mark, keep the row
			if strings.Contains(fmt.Sprint(err), "HTTP 401") {
				markMu.Lock()
				revokedIDs = append(revokedIDs, a.ID)
				markMu.Unlock()
			}
		} else {
			nChk.Add(1)
			ok = true
			if upstream.IsEmptyGrant(q) {
				markMu.Lock()
				expiredIDs = append(expiredIDs, a.ID)
				markMu.Unlock()
				detail = "empty grant"
			} else {
				s.mu.Lock()
				_ = s.store.UpdateQuota(a.ID, q)
				s.catalog.MergeFromQuota(q)
				s.mu.Unlock()
				detail = fmt.Sprintf("%s rem=%d", q.PlanName, q.Remaining)
				log.Printf("[billing] %s plan=%s rem=%d", maskJWT(a.JWT), q.PlanName, q.Remaining)
			}
		}
		d := int(nDone.Add(1))
		if tick != nil {
			tick(d, total, a.ID, ok, detail)
		}
	})
	dropped = s.store.MarkStatus(expiredIDs, "expired")
	if n := s.store.MarkStatus(revokedIDs, "revoked"); n > 0 {
		log.Printf("[billing] marked %d revoked (401) — hidden, kept in db", n)
	}
	if dropped > 0 {
		log.Printf("[billing] marked %d empty grants expired — hidden, kept in db", dropped)
	}
	return int(nChk.Load()), dropped
}

func (s *Server) pickExcept(model string, skip map[int64]bool, need int) (*store.Account, error) {
	accs, err := s.store.Accounts()
	if err != nil {
		return nil, err
	}
	if len(accs) == 0 {
		return nil, fmt.Errorf("no accounts")
	}
	dead := s.store.DeadSet()
	mkey := upstream.Norm(model)
	servable := func(a store.Account) bool {
		if skip[a.ID] {
			return false
		}
		if a.Status != "" {
			return false // expired or revoked (hidden, kept in db)
		}
		if a.CoolingUntil > time.Now().Unix() {
			return false // risk-control cooldown (strikes)
		}
		if a.DisabledModels != "" {
			for _, dm := range strings.Split(a.DisabledModels, ",") {
				if strings.TrimSpace(dm) == mkey {
					return false // model manually excluded for this account
				}
			}
		}
		if dead[fmt.Sprintf("%d:%s", a.ID, mkey)] {
			return false
		}
		ents := entitlementsOf(a)
		if len(ents) > 0 {
			// the plan was scanned: serve the account only for models it
			// offers, and only while quota remains (a planless/exhausted
			// account is dead weight for this request)
			frac, ok := upstream.FracFromEntitlements(ents, model)
			if !ok {
				return false // plan scanned, this model is not in it
			}
			if frac <= 0 {
				// quota exhausted — dead until the period reset
				s.store.MarkDead(a.ID, mkey, upstream.DeadUntilUnix(ents, model))
				return false
			}
			if need > 0 {
				if rem, known := upstream.SpendableRemaining(ents, model); known && rem < need {
					log.Printf("[pool] #%d %s remaining %d < ~%d — skip", a.ID, model, rem, need)
					return false
				}
			}
		}
		return true
	}
	// session affinity: keep serving the SAME account per model until it
	// dies (quota exhausted, chat flag, cooldown) — the real-user pattern.
	// Per-request round-robin made the origin see a farm: dozens of
	// identities alternating through one line, every request a new account
	// (live 2026-10-09: each request → next account via one proxy).
	// A sticky account that is already answering spills this request onto
	// another free account without moving the home. The caller releases
	// the reservation when the attempt ends.
	s.mu.Lock()
	stickyID := s.stickyAcc[mkey]
	s.mu.Unlock()
	if stickyID == 0 {
		if act := s.store.Active(); act != nil {
			stickyID = act.ID
		}
	}
	var sticky *store.Account
	if stickyID != 0 {
		for _, a := range accs {
			if a.ID != stickyID {
				continue
			}
			if servable(a) {
				a := a
				sticky = &a
			}
			break // the sticky account died — fall through and pick a new one
		}
	}
	if sticky != nil && s.reserve(sticky.ID, false) {
		return sticky, nil
	}
	// per-model rotation cursor. A busy home spills without moving.
	// A dead home is replaced by the account we land on.
	start := s.store.Rotate("m:"+mkey, len(accs))
	order := append(accs[start:], accs[:start]...)
	for _, a := range order {
		a := a
		if sticky != nil && a.ID == sticky.ID {
			continue
		}
		if !servable(a) || !s.reserve(a.ID, false) {
			continue
		}
		if sticky == nil {
			s.mu.Lock()
			s.stickyAcc[mkey] = a.ID
			s.mu.Unlock()
		} else {
			log.Printf("[pool] #%d busy — %s on #%d", sticky.ID, model, a.ID)
		}
		return &a, nil
	}
	if sticky != nil && s.reserve(sticky.ID, true) {
		return sticky, nil
	}
	for _, a := range order {
		a := a
		if !servable(a) || !s.reserve(a.ID, true) {
			continue
		}
		s.mu.Lock()
		s.stickyAcc[mkey] = a.ID
		s.mu.Unlock()
		return &a, nil
	}
	return nil, fmt.Errorf("pool empty for model %s", model)
}

// reserve marks an account in flight. share is false while a free account
// is still wanted; true piles a request onto an account that is already busy.
func (s *Server) reserve(id int64, share bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !share && s.busy[id] > 0 {
		return false
	}
	if s.busy == nil {
		s.busy = map[int64]int{}
	}
	s.busy[id]++
	return true
}

func (s *Server) releaseAccount(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[id] <= 1 {
		delete(s.busy, id)
		return
	}
	s.busy[id]--
}

func (s *Server) markQuotaDead(cur *store.Account, model string) {
	if cur == nil {
		return
	}
	// the stored snapshot is stale (the monitor is often off, warm does not
	// refresh live accounts). A 1005 for this model is the fresh signal —
	// bench it now, then one billing pull confirms or lifts the mark.
	mkey := upstream.Norm(model)
	until := upstream.DeadUntilUnix(entitlementsOf(*cur), model)
	s.store.MarkDead(cur.ID, mkey, until)
	log.Printf("[pool] 1005 %s model=%s dead until %d, refreshing", maskJWT(cur.JWT), model, until)
	go s.refreshAndRecheck(*cur, model)
}

// refreshAndRecheck pulls a fresh billing snapshot after a 1005.
// Remaining units lift the mark (a per-minute 1005 must not last the
// period). Zero, or the model missing from the plan, keeps it dead until
// period_end, or 24h when the snapshot has no end.
func (s *Server) refreshAndRecheck(acc store.Account, model string) {
	q, err := s.up.Billing(acc.JWT, acc.DeviceMid)
	if err != nil {
		log.Printf("[pool] 1005 recheck %s: billing unavailable: %v", maskJWT(acc.JWT), err)
		return
	}
	s.mu.Lock()
	_ = s.store.UpdateQuota(acc.ID, q)
	s.catalog.MergeFromQuota(q)
	s.mu.Unlock()
	mkey := upstream.Norm(model)
	if has, ok := upstream.ModelHasRemaining(q.Entitlements, model); ok && has {
		s.store.MarkDead(acc.ID, mkey, time.Now().Unix())
		log.Printf("[pool] 1005 recheck %s model=%s: quota remains — mark cleared", maskJWT(acc.JWT), model)
		return
	}
	until := upstream.DeadUntilUnix(q.Entitlements, model)
	s.store.MarkDead(acc.ID, mkey, until)
	log.Printf("[pool] 1005 recheck %s model=%s: quota gone — dead until %d", maskJWT(acc.JWT), model, until)
}

// rebuildCatalogFromStore re-merges the model catalog from the stored
// quota snapshots — zero origin traffic at boot (refreshAllBilling lives
// on in the monitor loop and the Refresh button).
func (s *Server) rebuildCatalogFromStore() {
	accs, err := s.store.Accounts()
	if err != nil {
		return
	}
	n := 0
	s.mu.Lock()
	for _, a := range accs {
		if ents := entitlementsOf(a); len(ents) > 0 {
			s.catalog.MergeFromQuota(store.Quota{Entitlements: ents})
			n++
		}
	}
	s.mu.Unlock()
	if n > 0 {
		log.Printf("[pool] catalog rebuilt from %d stored snapshots", n)
	}
}

// accountTab matches the dashboard chips: a stored status wins, then an
// open cooldown, then a fully spent plan, then the single home account.
func accountTab(a store.Account, now int64) string {
	if a.Status != "" {
		return a.Status
	}
	if a.CoolingUntil > now {
		return "cooling"
	}
	ents := entitlementsOf(a)
	if len(ents) > 0 {
		spent := true
		for _, e := range ents {
			if upstream.AsInt(e["remaining"]) > 0 {
				spent = false
				break
			}
		}
		if spent {
			return "exhausted"
		}
	}
	if a.Active {
		return "active"
	}
	return "standby"
}

func filterTab(accs []store.Account, tab string) []store.Account {
	if tab == "" || tab == "all" {
		return accs
	}
	now := time.Now().Unix()
	out := make([]store.Account, 0, len(accs))
	for _, a := range accs {
		if accountTab(a, now) == tab {
			out = append(out, a)
		}
	}
	return out
}

func tabLabel(tab string) string {
	if tab == "" {
		return "all"
	}
	return tab
}

func entitlementsOf(a store.Account) []map[string]any {
	if a.QuotaJSON == "" {
		return nil
	}
	var ents []map[string]any
	_ = json.Unmarshal([]byte(a.QuotaJSON), &ents)
	return ents
}

func maskJWT(j string) string {
	if len(j) < 12 {
		return "***"
	}
	return j[:6] + "…" + j[len(j)-4:]
}

// withGatewayAuth guards /v1/* client endpoints: GATEWAY_KEY when set,
// otherwise the shared AUTH_TOKEN (gateway-key semantics).
func (s *Server) withGatewayAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := s.cfg.GatewayKey
		if key == "" {
			key = s.cfg.AuthToken
		}
		got := r.Header.Get("Authorization")
		const p = "Bearer "
		if len(got) > len(p) && got[:len(p)] == p {
			got = got[len(p):]
		}
		if got == "" {
			got = r.Header.Get("x-api-key")
		}
		if got != key {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"message":"invalid gateway key","type":"authentication_error"}}`))
			return
		}
		next(w, r)
	}
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AuthToken == "" {
			next(w, r)
			return
		}
		got := r.Header.Get("Authorization")
		const p = "Bearer "
		if len(got) > len(p) && got[:len(p)] == p {
			got = got[len(p):]
		}
		if got == "" {
			got = r.Header.Get("x-api-key")
		}
		if got != s.cfg.AuthToken {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"message":"invalid auth token","type":"authentication_error"}}`))
			return
		}
		next(w, r)
	}
}

func oauthBaseEnv() string      { return os.Getenv("ZCODE_OAUTH_API_BASE") }
func exchangeOriginEnv() string { return os.Getenv("ZCODE_EXCHANGE_ORIGIN") }

func atoiSetting(st *store.Store, key string, def int) int {
	if n, err := strconv.Atoi(st.Setting(key, "")); err == nil && n > 0 {
		return n
	}
	return def
}

func (s *Server) quotaMin() int           { return s.poolMin }
func (s *Server) quotaMax() int           { return s.poolMax }
func (s *Server) quotaTTL() time.Duration { return s.poolTTL }
