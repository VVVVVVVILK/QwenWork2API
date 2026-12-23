package accounts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qwenwork2api/internal/config"
	"qwenwork2api/internal/logging"
	"qwenwork2api/internal/protocol"
	"qwenwork2api/internal/proxypool"
)

func newTestPool(t *testing.T) *Pool {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfgMgr, _, err := config.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	_, _ = cfgMgr.Update(func(c *config.Config) error {
		c.AuthDir = filepath.Join(dir, "auths")
		c.DataDir = filepath.Join(dir, "data")
		return nil
	})
	px := proxypool.NewManager(filepath.Join(dir, "data"), nil)
	return NewPool(cfgMgr, px, logging.New("debug", 100))
}

func TestConcurrentT1RefreshMutexAndSingleRotation(t *testing.T) {
	pool := newTestPool(t)
	var refreshCalls atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/deviceToken/refresh" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		refreshCalls.Add(1)
		time.Sleep(50 * time.Millisecond)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["refresh_token"] != "rt_initial" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"refresh_token already consumed"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":         "at_rotated_new",
			"refresh_token": "rt_rotated_new",
			"expires_in":    7200,
		})
	}))
	defer ts.Close()

	pool.SetTestOverrides(map[protocol.SiteID]string{protocol.SiteCN: ts.URL}, func(string, protocol.SiteID, time.Duration) *http.Client {
		return ts.Client()
	})

	acc, err := pool.SaveNewCredential(&Credential{
		SiteID:       protocol.SiteCN,
		UID:          "uid_concurrent",
		Name:         "ConcurrentUser",
		AccessToken:  "at_old",
		RefreshToken: "rt_initial",
		ExpiresAt:    time.Now().Add(30 * time.Second),
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("SaveNewCredential: %v", err)
	}

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, _, err := pool.EnsureFreshToken(context.Background(), acc.ID, false, 5*time.Minute)
			if err != nil {
				errs <- err
				return
			}
			if got.Cred.AccessToken != "at_rotated_new" {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent EnsureFreshToken failed: %v", e)
		}
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream refresh call under mutex, got %d", refreshCalls.Load())
	}
}

func TestRefresh401MarksExpired(t *testing.T) {
	pool := newTestPool(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"invalid refresh token"}`))
	}))
	defer ts.Close()
	pool.SetTestOverrides(map[protocol.SiteID]string{protocol.SiteIntl: ts.URL}, func(string, protocol.SiteID, time.Duration) *http.Client {
		return ts.Client()
	})

	acc, err := pool.SaveNewCredential(&Credential{
		SiteID:       protocol.SiteIntl,
		UID:          "uid_expired",
		Name:         "ExpGlobal",
		AccessToken:  "at_old",
		RefreshToken: "rt_bad",
		ExpiresAt:    time.Now().Add(-time.Minute),
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("SaveNewCredential: %v", err)
	}

	_, _, err = pool.EnsureFreshToken(context.Background(), acc.ID, true, 0)
	if err == nil {
		t.Fatalf("expected refresh failure on 401")
	}
	updated, ok := pool.GetByID(acc.ID)
	if !ok || updated.Status != StatusExpired {
		t.Fatalf("expected account status=expired, got %+v", updated)
	}
}

func TestDualRegionRoutingStickyAndFailover(t *testing.T) {
	pool := newTestPool(t)
	a1, _ := pool.SaveNewCredential(&Credential{SiteID: protocol.SiteCN, UID: "u1", Name: "CN1", AccessToken: "t1", ExpiresAt: time.Now().Add(time.Hour), Enabled: true})
	a2, _ := pool.SaveNewCredential(&Credential{SiteID: protocol.SiteCN, UID: "u2", Name: "CN2", AccessToken: "t2", ExpiresAt: time.Now().Add(time.Hour), Enabled: true})
	g1, _ := pool.SaveNewCredential(&Credential{SiteID: protocol.SiteIntl, UID: "u3", Name: "GL1", AccessToken: "t3", ExpiresAt: time.Now().Add(time.Hour), Enabled: true})

	// Site isolation
	gotIntl, err := pool.SelectAccount(protocol.SiteIntl, "", nil)
	if err != nil || gotIntl.ID != g1.ID {
		t.Fatalf("expected Global account %s, got %+v err=%v", g1.ID, gotIntl, err)
	}

	// Sticky session on CN
	first, err := pool.SelectAccount(protocol.SiteCN, "sess_a", nil)
	if err != nil {
		t.Fatalf("SelectAccount: %v", err)
	}
	for i := 0; i < 4; i++ {
		again, err := pool.SelectAccount(protocol.SiteCN, "sess_a", nil)
		if err != nil || again.ID != first.ID {
			t.Fatalf("sticky session broken: want %s got %+v", first.ID, again)
		}
	}

	// Transient errors (429/5xx/network) must NOT lock the account; failover uses per-request excluded set.
	pool.ReportFailure(first.ID, &protocol.UpstreamError{Kind: protocol.ErrorKindRateLimit, RetryAfter: 60 * time.Second, Message: "rate limited"})
	pool.ReportFailure(first.ID, &protocol.UpstreamError{Kind: protocol.ErrorKindUpstream, Message: "502 bad gateway"})
	pool.ReportFailure(first.ID, &protocol.UpstreamError{Kind: protocol.ErrorKindNetwork, Message: "connection reset"})
	afterTransient, ok := pool.GetByID(first.ID)
	if !ok || afterTransient.Status != StatusActive || afterTransient.LastError != "connection reset" {
		t.Fatalf("transient failures must keep status=active and record LastError, got %+v", afterTransient)
	}
	second, err := pool.SelectAccount(protocol.SiteCN, "sess_a", map[string]bool{first.ID: true})
	if err != nil || second.ID == first.ID || (second.ID != a1.ID && second.ID != a2.ID) {
		t.Fatalf("expected per-request failover to other CN account, got %+v err=%v", second, err)
	}

	// Quota error marks account exhausted -> skipped by SelectAccount and counted in ExhaustedCount
	pool.ReportFailure(first.ID, &protocol.UpstreamError{Kind: protocol.ErrorKindQuota, Message: "quota exceeded"})
	afterQuota, _ := pool.GetByID(first.ID)
	if afterQuota.Status != StatusExhausted || !afterQuota.QuotaExceeded {
		t.Fatalf("expected status=exhausted after quota error, got %+v", afterQuota)
	}
	pickedAfterQuota, err := pool.SelectAccount(protocol.SiteCN, "sess_a", nil)
	if err != nil || pickedAfterQuota.ID == first.ID {
		t.Fatalf("exhausted account must be skipped by SelectAccount, got %+v err=%v", pickedAfterQuota, err)
	}

	// Auth expired error marks Global account expired
	pool.ReportFailure(g1.ID, &protocol.UpstreamError{Kind: protocol.ErrorKindAuth, Expired: true, Message: "token revoked"})
	afterExpired, _ := pool.GetByID(g1.ID)
	if afterExpired.Status != StatusExpired {
		t.Fatalf("expected status=expired after expired auth error, got %+v", afterExpired)
	}

	stats := pool.Stats()
	if stats.ReadyCN != 1 || stats.ReadyIntl != 0 || stats.ExhaustedCount != 1 || stats.ExpiredAccounts != 1 || stats.TotalCN != 2 || stats.TotalIntl != 1 {
		t.Fatalf("unexpected dual-region stats: %+v", stats)
	}
}

func TestExhaustedAccountAutoRecoveryOnBalanceRefresh(t *testing.T) {
	pool := newTestPool(t)
	var remVal atomic.Int64
	remVal.Store(0)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rem := remVal.Load()
		switch r.URL.Path {
		case "/api/v1/adapter/user/account-context":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user":  map[string]any{"id": "u_quota", "name": "QuotaUser"},
				"plan":  map[string]any{"name": "Free"},
				"quota": map[string]any{"total": 200, "used": 200 - rem, "remaining": rem, "exceeded": rem <= 0},
			})
		case "/api/v1/adapter/user/wallets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"daily_credits":    map[string]any{"total_balance": rem},
				"monthly_credits":  map[string]any{"total_balance": 0},
				"longterm_credits": map[string]any{"total_balance": 0},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	pool.SetTestOverrides(map[protocol.SiteID]string{protocol.SiteCN: ts.URL}, func(string, protocol.SiteID, time.Duration) *http.Client {
		return ts.Client()
	})

	acc, err := pool.SaveNewCredential(&Credential{
		SiteID:      protocol.SiteCN,
		UID:         "u_quota",
		Name:        "QuotaUser",
		AccessToken: "at_quota",
		ExpiresAt:   time.Now().Add(time.Hour),
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("SaveNewCredential: %v", err)
	}

	// Balance refresh sees 0 remaining -> marks exhausted and unschedulable
	if _, err := pool.RefreshAccountContext(context.Background(), acc.ID, "manual"); err != nil {
		t.Fatalf("RefreshAccountContext (0): %v", err)
	}
	got0, _ := pool.GetByID(acc.ID)
	if got0.Status != StatusExhausted || !got0.QuotaExceeded {
		t.Fatalf("expected exhausted when remaining=0, got %+v", got0)
	}
	if _, err := pool.SelectAccount(protocol.SiteCN, "", nil); err == nil {
		t.Fatalf("expected no schedulable account while exhausted")
	}

	// Balance refresh sees new credits (200) -> auto-recovers to active
	remVal.Store(200)
	if _, err := pool.RefreshAccountContext(context.Background(), acc.ID, "scheduled"); err != nil {
		t.Fatalf("RefreshAccountContext (200): %v", err)
	}
	got200, _ := pool.GetByID(acc.ID)
	if got200.Status != StatusActive || got200.QuotaExceeded || got200.LastError != "" {
		t.Fatalf("expected auto-recovery to active when remaining=200, got %+v", got200)
	}
	if sel, err := pool.SelectAccount(protocol.SiteCN, "", nil); err != nil || sel.ID != acc.ID {
		t.Fatalf("expected account schedulable again after recovery, got %+v err=%v", sel, err)
	}
}

func TestDirectTokenImportAndBatchExportImport(t *testing.T) {
	pool := newTestPool(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/adapter/user/account-context":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user":  map[string]any{"id": "u_direct", "name": "DirectUser"},
				"plan":  map[string]any{"name": "Team"},
				"quota": map[string]any{"total": 500, "used": 100, "remaining": 400},
			})
		case "/api/v1/adapter/user/wallets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"daily_credits":    map[string]any{"total_balance": 50},
				"monthly_credits":  map[string]any{"total_balance": 300},
				"longterm_credits": map[string]any{"total_balance": 50},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	pool.SetTestOverrides(map[protocol.SiteID]string{protocol.SiteIntl: ts.URL}, func(string, protocol.SiteID, time.Duration) *http.Client {
		return ts.Client()
	})

	acc, err := pool.ImportDirectToken(context.Background(), protocol.SiteIntl, "valid_access_tok", "valid_refresh_tok", "")
	if err != nil {
		t.Fatalf("ImportDirectToken: %v", err)
	}
	if acc.SiteID != protocol.SiteIntl || acc.UID != "u_direct" || acc.QuotaRemaining != 400 {
		t.Fatalf("unexpected imported account: %+v", acc)
	}
	if acc.Wallets.MonthlyBalance == nil || *acc.Wallets.MonthlyBalance != 300 {
		t.Fatalf("expected 3-bucket wallet populated, got %+v", acc.Wallets)
	}

	// Export and re-import into a fresh pool
	bundle, err := pool.ExportAccounts(nil)
	if err != nil || bundle.Count != 1 {
		t.Fatalf("ExportAccounts: count=%d err=%v", bundle.Count, err)
	}
	raw, _ := json.Marshal(bundle)

	pool2 := newTestPool(t)
	summary, err := pool2.ImportAccounts(raw, ImportOptions{OnConflict: "skip"})
	if err != nil || summary.Added != 1 {
		t.Fatalf("ImportAccounts into fresh pool: summary=%+v err=%v", summary, err)
	}
	all := pool2.AllAccounts()
	if len(all) != 1 || all[0].SiteID != protocol.SiteIntl {
		t.Fatalf("site_id lost across export/import: %+v", all)
	}
}

func TestAutoRenewDefaultAndToggle(t *testing.T) {
	pool := newTestPool(t)
	// Legacy credential without auto_renew -> defaults to true
	acc, err := pool.SaveNewCredential(&Credential{
		SiteID:       protocol.SiteCN,
		UID:          "u_autorenew",
		Name:         "RenewUser",
		AccessToken:  "at_1",
		RefreshToken: "rt_1",
		ExpiresAt:    time.Now().Add(2 * time.Minute),
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("SaveNewCredential: %v", err)
	}
	if !acc.IsAutoRenew() || !acc.AutoRenew {
		t.Fatalf("expected default AutoRenew=true, got %+v", acc)
	}
	need := pool.AccountsNeedingRenew(10 * time.Minute)
	if len(need) != 1 || need[0] != acc.ID {
		t.Fatalf("expected account in AccountsNeedingRenew when AutoRenew=true, got %v", need)
	}

	// Toggle AutoRenew off -> atomically written and skipped by scheduler
	if err := pool.SetAutoRenew(acc.ID, false); err != nil {
		t.Fatalf("SetAutoRenew(false): %v", err)
	}
	got, ok := pool.GetByID(acc.ID)
	if !ok || got.IsAutoRenew() || got.AutoRenew {
		t.Fatalf("expected AutoRenew=false after toggle, got %+v", got)
	}
	if need2 := pool.AccountsNeedingRenew(10 * time.Minute); len(need2) != 0 {
		t.Fatalf("expected account skipped when AutoRenew=false, got %v", need2)
	}

	// Reload from disk in a fresh pool -> persistence intact
	poolReload := NewPool(pool.cfgMgr, pool.proxies, nil)
	reloaded, ok := poolReload.GetByID(acc.ID)
	if !ok || reloaded.IsAutoRenew() || reloaded.AutoRenew {
		t.Fatalf("expected persisted AutoRenew=false after reload, got %+v", reloaded)
	}

	// Toggle AutoRenew back on
	if err := poolReload.SetAutoRenew(acc.ID, true); err != nil {
		t.Fatalf("SetAutoRenew(true): %v", err)
	}
	if need3 := poolReload.AccountsNeedingRenew(10 * time.Minute); len(need3) != 1 || need3[0] != acc.ID {
		t.Fatalf("expected account back in AccountsNeedingRenew after re-enable, got %v", need3)
	}
}

func TestCorruptBalanceHistorySelfHealing(t *testing.T) {
	pool := newTestPool(t)
	dataDir := pool.cfgMgr.Get().DataDir
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	badPath := filepath.Join(dataDir, "balance_history.json")
	if err := os.WriteFile(badPath, []byte("not-valid-json{{{"), 0o600); err != nil {
		t.Fatalf("write corrupt balance_history.json: %v", err)
	}

	// Re-initializing pool must self-heal by backing up the corrupt file and rebuilding an empty cache
	reloaded := NewPool(pool.cfgMgr, pool.proxies, nil)
	hist := reloaded.BalanceHistorySplit("", 50)
	if hist.UsageCount != 0 || hist.EventCount != 0 {
		t.Fatalf("expected clean rebuilt balance history, got %+v", hist)
	}
	matches, _ := filepath.Glob(filepath.Join(dataDir, "balance_history.json.corrupt-*.bak"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 backup file for corrupt balance_history.json, got %v", matches)
	}
}

func TestDeleteAccountCleansRefreshLocks(t *testing.T) {
	pool := newTestPool(t)
	acc, err := pool.SaveNewCredential(&Credential{
		SiteID:       protocol.SiteCN,
		UID:          "u_del_lock",
		Name:         "DelLockUser",
		AccessToken:  "at_del",
		RefreshToken: "rt_del",
		ExpiresAt:    time.Now().Add(time.Hour),
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("SaveNewCredential: %v", err)
	}

	// 触发创建账号级 refreshLock 与 session manager
	_ = pool.lockForAccount(acc.ID)
	_ = pool.SessionManagerForAccount(acc.ID, acc.SiteID)

	pool.refreshLockMu.Lock()
	_, hasLockBefore := pool.refreshLocks[acc.ID]
	pool.refreshLockMu.Unlock()
	if !hasLockBefore {
		t.Fatalf("expected refreshLock entry to exist before DeleteAccount")
	}

	if err := pool.DeleteAccount(acc.ID); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}

	pool.refreshLockMu.Lock()
	_, hasLockAfter := pool.refreshLocks[acc.ID]
	pool.refreshLockMu.Unlock()
	if hasLockAfter {
		t.Fatalf("DeleteAccount leaked refreshLocks entry for %s", acc.ID)
	}
	pool.sessionMu.Lock()
	_, hasSessAfter := pool.sessions[acc.ID]
	pool.sessionMu.Unlock()
	if hasSessAfter {
		t.Fatalf("DeleteAccount leaked sessions entry for %s", acc.ID)
	}
}
