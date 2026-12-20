package gateway

// chatprecheck.go — background chat-health sweep. A per-account WAF chat
// flag (405/3012) is invisible to billing (billing stays 200), so
// pickExcept kept choosing flagged accounts and client requests burned
// their whole ACCOUNT_MAX_TRY budget walking them (live 2026-10-09: ten
// dead accounts in a row → client error). The sweep sends ONE minimal
// real request per account (the user's test_api.py shape, rebound by
// normalizeBody) through the production PostMessages path: 2×3012 on
// different lines (ErrPhaseBlocked) benches the account for
// cfg.PrecheckBench; any HTTP answer restores a benched one. Benched
// accounts re-check on a short cadence, so a lifted flag returns the
// account long before the bench expires. Newly added accounts are left
// alone (they are fresh); a 3012 probe against an account that just
// served a client answer is treated as intermittent, not a flag.

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"sort"
	"time"

	"zcode2api/internal/config"
	"zcode2api/internal/store"
	"zcode2api/internal/upstream"
)

const (
	precheckTick     = 10 * time.Minute // baseline sweep cadence
	precheckPerTick  = 5                // accounts per baseline sweep
	precheckBurstGap = 2 * time.Minute  // min spacing between event bursts
	precheckRecheck  = 30 * time.Minute // re-check cadence for benched accounts
	precheckFreshOk  = 2 * time.Hour    // re-check cadence for healthy accounts
	precheckSkipNew  = 48 * time.Hour   // freshly added accounts are presumed clean
	precheckOKGrace  = 15 * time.Minute // client-200 wins over a 3012 probe within this window
)

// precheckVerdict classifies a probe result. conclusive=false means
// transport noise (dead lines, mint outage, client-style hangup) — the
// sweep decides nothing on it. GLM-5.4 is used (not Flash): accounts without a
// Flash entitlement answered 200 code 1005 and were falsely restored as healthy.
func precheckVerdict(err error, resp *http.Response, head []byte) (healthy, conclusive bool) {
	switch {
	case errors.Is(err, upstream.ErrPhaseBlocked):
		return false, true // 2×3012 on different lines — the account's own flag
	case err != nil:
		return false, false // load/transport noise — inconclusive
	case resp == nil:
		return false, false // armored (nil,nil) — inconclusive
	case resp.StatusCode == http.StatusOK && originCode(head) == 1005:
		return false, true // no entitlement / quota family — do not call it chat-healthy
	default:
		return true, true // any other HTTP answer (200/429/…) — the account can chat
	}
}

// precheckTemplate returns the minimal client shape (test_api.py style) for
// the default model. We only need the HTTP status — the body is closed after
// the first bytes, so generation is aborted almost immediately.
func precheckTemplate(model string) []byte {
	return []byte(`{"model":"` + model + `","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"ping"}]}`)
}

func (s *Server) precheckBurstLimit() int {
	if s.cfg.PrecheckBurst > 0 {
		return s.cfg.PrecheckBurst
	}
	return 10
}

func (s *Server) chatPrecheckLoop() {
	// boot verification is deliberately small (PRECHECK_BURST, default 10)
	// so a fresh batch is not probed all at once; fresh rows (<48h) are skipped
	s.chatPrecheckSweep(s.precheckBurstLimit())
	for {
		time.Sleep(precheckTick)
		s.chatPrecheckSweep(precheckPerTick)
	}
}

// triggerPrecheckBurst re-verifies the pool right after a client request
// hit a 3012 flag — a flagging event usually touches several accounts, and
// the baseline 5-per-10-min pace would leave the client walking the rest
// for hours. Throttled: bursts are at most one per precheckBurstGap.
func (s *Server) triggerPrecheckBurst() {
	s.mu.Lock()
	if time.Since(s.precheckBurstAt) < precheckBurstGap {
		s.mu.Unlock()
		return
	}
	s.precheckBurstAt = time.Now()
	s.mu.Unlock()
	go s.chatPrecheckSweep(s.precheckBurstLimit())
}

// chatPrecheckSweep probes the most-due accounts (up to limit): never
// checked first, then benched ones past the re-check cadence, then the
// oldest checked.
func (s *Server) chatPrecheckSweep(limit int) {
	accs, err := s.store.Accounts()
	if err != nil {
		return
	}
	now := time.Now()
	type due struct {
		a    store.Account
		last time.Time
	}
	var list []due
	s.mu.Lock()
	for _, a := range accs {
		if a.Status != "" || a.JWT == "" {
			continue
		}
		if a.CreatedAt > 0 && now.Unix()-a.CreatedAt < int64(precheckSkipNew/time.Second) {
			continue // freshly added — presumed clean, left alone
		}
		last := s.chatChecked[a.ID]
		var wait time.Duration
		if last.IsZero() {
			wait = -1 // never checked — always due
		} else if a.CoolingUntil > now.Unix() {
			wait = precheckRecheck
		} else {
			wait = precheckFreshOk
		}
		if wait >= 0 && now.Sub(last) < wait {
			continue
		}
		list = append(list, due{a: a, last: last})
	}
	s.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].last.Before(list[j].last) })
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	benched, probed := 0, 0
	for _, d := range list {
		if s.chatPrecheckOne(d.a) {
			benched++
		}
		probed++
	}
	// every probe in a pass 3012'd: either the whole pool is flagged or the
	// origin is rejecting the template itself — say so loudly either way
	if probed >= 3 && benched == probed {
		log.Printf("[precheck] %d/%d probes chat-blocked in one pass — pool-wide flag or origin rejects the probe shape", benched, probed)
	}
}

// chatPrecheckOne returns true when the account was benched.
func (s *Server) chatPrecheckOne(a store.Account) bool {
	model := config.DefaultModelID
	payload := s.normalizeBody(precheckTemplate(model), model, a.JWT, a.DeviceMid)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	resp, err := s.up.PostMessages(ctx, a.JWT, a.DeviceMid, payload, nil)
	s.mu.Lock()
	s.chatChecked[a.ID] = time.Now()
	okAt := s.chatOK[a.ID]
	s.mu.Unlock()
	var head []byte
	if resp != nil {
		head, _ = io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
	}
	healthy, conclusive := precheckVerdict(err, resp, head)
	if !conclusive {
		return false
	}
	if healthy {
		if a.CoolingUntil > time.Now().Unix() || a.RiskStrikes > 0 {
			s.store.RiskReset(a.ID)
			log.Printf("[precheck] %s healthy — restored to pool", maskJWT(a.JWT))
		}
		return false
	}
	if time.Since(okAt) < precheckOKGrace {
		// the account served a real client answer minutes ago — the 3012 is
		// intermittent, not a flag; benching it would only shrink the pool
		log.Printf("[precheck] %s 3012 but served a client %ds ago — not benching", maskJWT(a.JWT), int(time.Since(okAt).Seconds()))
		return false
	}
	detail := "2×3012"
	if resp != nil && resp.StatusCode == http.StatusOK && originCode(head) == 1005 {
		detail = "code 1005 (no entitlement/quota)"
	}
	s.store.SetCooling(a.ID, time.Now().Add(s.cfg.PrecheckBench).Unix())
	log.Printf("[precheck] %s chat-blocked (%s) — benched %s", maskJWT(a.JWT), detail, s.cfg.PrecheckBench)
	return true
}
