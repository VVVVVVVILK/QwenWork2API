package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSitePresetsAndGatewayAllowlist(t *testing.T) {
	cn := SiteOf(SiteCN)
	intl := SiteOf(SiteIntl)
	if cn.Gateway != "https://gateway.qwenwork.cn" || cn.RedirectURI != "qwenwork-cn://" {
		t.Fatalf("unexpected CN site preset: %+v", cn)
	}
	if intl.Gateway != "https://gateway.qwenwork.ai" || intl.RedirectURI != "qwenwork://" {
		t.Fatalf("unexpected Global site preset: %+v", intl)
	}
	if cn.AppVersion != "2.5.1" || intl.AppVersion != "2.5.1" {
		t.Fatalf("unexpected app version: cn=%s intl=%s", cn.AppVersion, intl.AppVersion)
	}

	if !IsAllowedGatewayOrigin("https://gateway.qwenwork.cn", SiteCN) {
		t.Fatalf("official CN origin must be allowed")
	}
	if !IsAllowedGatewayOrigin("https://gateway.qwenwork.ai", SiteIntl) {
		t.Fatalf("official Global origin must be allowed")
	}
	if !IsAllowedGatewayOrigin("https://corp1.vpc.qwenwork.cn", SiteCN) {
		t.Fatalf("CN vpc origin must be allowed")
	}
	if !IsAllowedGatewayOrigin("https://corp2.vpc.qwenwork.ai", SiteIntl) {
		t.Fatalf("Global vpc origin must be allowed")
	}
	for _, bad := range []string{
		"http://gateway.qwenwork.cn",
		"https://evil.example.com",
		"https://gateway.qwenwork.cn.evil.com",
		"https://vpc.qwenwork.cn",
		"https://gateway.qwenwork.cn/path",
	} {
		if IsAllowedGatewayOrigin(bad, SiteCN) {
			t.Fatalf("unsafe origin %q should be rejected", bad)
		}
	}

	if got := SafeGatewayOrigin("https://evil.example.com", "", SiteIntl); got != "https://gateway.qwenwork.ai" {
		t.Fatalf("expected fallback to official intl gateway, got %s", got)
	}
	if got := SafeGatewayOrigin("https://demo.vpc.qwenwork.cn/", "", SiteCN); got != "https://demo.vpc.qwenwork.cn" {
		t.Fatalf("expected trimmed vpc gateway, got %s", got)
	}
}

func TestDesktopAndMaasHeaders(t *testing.T) {
	hdr := BuildGatewayClientHeaders(SiteOf(SiteCN), "tok_abc")
	if hdr.Get("X-QwenWork-Version") != "2.5.1" || hdr.Get("X-QwenWork-Build") != "26120807" {
		t.Fatalf("missing official desktop headers: %+v", hdr)
	}
	if hdr.Get("X-QwenWork-Channel") != "stable" || hdr.Get("X-QwenWork-App-Mode") != "general" {
		t.Fatalf("unexpected channel/mode headers: %+v", hdr)
	}
	if hdr.Get("Authorization") != "Bearer tok_abc" {
		t.Fatalf("unexpected Authorization header: %s", hdr.Get("Authorization"))
	}

	maas := BuildMaasRequestHeaders("t2_secret", "sess-uuid-1", "text/event-stream", map[string]string{
		"anthropic-version": AnthropicVersionHeader,
		"x-api-key":         "t2_secret",
	})
	if maas.Get("x-mm-client-request-source") != "qwenwork_desktop" {
		t.Fatalf("missing x-mm-client-request-source")
	}
	if maas.Get("x-mm-client-request-id") == "" || maas.Get("x-mm-client-trace-id") == "" {
		t.Fatalf("missing x-mm trace/request id")
	}
	if maas.Get("x-session-id") != "sess-uuid-1" {
		t.Fatalf("missing x-session-id")
	}
	if maas.Get("anthropic-version") != "2023-06-01" {
		t.Fatalf("missing anthropic-version for anthropic protocol")
	}
	if maas.Get("x-api-key") != "t2_secret" || maas.Get("Authorization") != "Bearer t2_secret" {
		t.Fatalf("missing dual auth headers for anthropic maas")
	}
}

func TestPKCEPATAndT1Refresh(t *testing.T) {
	var refreshPayload map[string]any
	var patPayload map[string]any

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/deviceToken/poll":
			if r.URL.Query().Get("challenge_method") != "S256" || r.URL.Query().Get("nonce") == "" || r.URL.Query().Get("verifier") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":         "t1_dev_access",
				"refresh_token": "t1_dev_refresh",
				"user_id":       "uid_1001",
				"expires_in":    3600,
			})
		case "/api/v1/jobToken/exchange":
			_ = json.NewDecoder(r.Body).Decode(&patPayload)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":         "t1_pat_access",
				"refresh_token": "t1_pat_refresh",
				"user_id":       "uid_pat",
				"expires_in":    7200,
			})
		case "/api/v1/deviceToken/refresh":
			_ = json.NewDecoder(r.Body).Decode(&refreshPayload)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":         "t1_refreshed_access",
				"refresh_token": "t1_refreshed_refresh",
				"expires_in":    3600,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	// 1. PKCE Device Auth (Global)
	sess, err := StartDeviceAuth(SiteIntl, ts.URL)
	if err != nil {
		t.Fatalf("StartDeviceAuth: %v", err)
	}
	u, err := url.Parse(sess.AuthURL)
	if err != nil {
		t.Fatalf("parse auth url: %v", err)
	}
	if u.Query().Get("client_id") != SiteOf(SiteIntl).ClientID || u.Query().Get("redirect_uri") != "qwenwork://" {
		t.Fatalf("unexpected Global PKCE query: %s", sess.AuthURL)
	}
	sum := sha256.Sum256([]byte(sess.Verifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if u.Query().Get("challenge") != wantChallenge {
		t.Fatalf("PKCE S256 challenge mismatch")
	}

	res, ready, err := PollDeviceToken(context.Background(), ts.Client(), sess)
	if err != nil || !ready || res.AccessToken != "t1_dev_access" || res.SiteID != SiteIntl {
		t.Fatalf("PollDeviceToken failed: ready=%v res=%+v err=%v", ready, res, err)
	}

	// 2. PAT Exchange (CN)
	patRes, err := ExchangePersonalAccessToken(context.Background(), ts.Client(), SiteCN, ts.URL, "pat_secret_123")
	if err != nil {
		t.Fatalf("ExchangePersonalAccessToken: %v", err)
	}
	if patPayload["personal_token"] != "pat_secret_123" || patRes.AccessToken != "t1_pat_access" || patRes.LoginMethod != "pat" {
		t.Fatalf("unexpected PAT result: payload=%+v res=%+v", patPayload, patRes)
	}

	// 3. T1 Refresh with biz + team_id
	refRes, err := RefreshDeviceToken(context.Background(), ts.Client(), RefreshRequestParams{
		SiteID:        SiteCN,
		GatewayOrigin: ts.URL,
		RefreshToken:  "old_rt",
		AccountTarget: "biz",
		TeamID:        "team_42",
	})
	if err != nil {
		t.Fatalf("RefreshT1Token: %v", err)
	}
	if refRes.AccessToken != "t1_refreshed_access" || refRes.RefreshToken != "t1_refreshed_refresh" {
		t.Fatalf("unexpected refresh result: %+v", refRes)
	}
	if refreshPayload["target"] != "biz" || refreshPayload["team_id"] != "team_42" || refreshPayload["client_id"] != SiteOf(SiteCN).ClientID {
		t.Fatalf("unexpected refresh request payload: %+v", refreshPayload)
	}
}

func TestSessionTokenManagerLifecycleAndRetry(t *testing.T) {
	// Deterministic v5 UUID mapping
	u1 := NormalizeDesktopSessionUUID("conv-key-alpha")
	u2 := NormalizeDesktopSessionUUID("conv-key-alpha")
	u3 := NormalizeDesktopSessionUUID("conv-key-beta")
	if u1 == "" || u1 != u2 || u1 == u3 {
		t.Fatalf("non-deterministic session UUID: %s %s %s", u1, u2, u3)
	}
	if got := NormalizeDesktopSessionUUID("11111111-2222-3333-4444-555555555555"); got != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("existing UUID should be preserved: %s", got)
	}

	var mintCalls atomic.Int32
	var exchangeCalls atomic.Int32
	var maasURL string
	curTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case DesktopSessionsPath:
			n := mintCalls.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			sid, _ := body["session_id"].(string)
			ttlMs := int64(20 * 60 * 1000) // 20 min -> ttl/2 = 10 min
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "t2_minted_" + string(rune('0'+n)),
				"base_url":      maasURL + "/v1",
				"session_id":    sid,
				"expires_at_ms": curTime.UnixMilli() + ttlMs,
				"ttl_ms":        ttlMs,
			})
		case AccessTokenExchangePath:
			n := exchangeCalls.Add(1)
			ttlMs := int64(20 * 60 * 1000)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "t2_exchanged_" + string(rune('0'+n)),
				"expires_at_ms": curTime.UnixMilli() + ttlMs,
				"ttl_ms":        ttlMs,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	maasURL = ts.URL

	mgr := NewSessionTokenManager(SiteCN)
	mgr.SetNowFunc(func() time.Time { return curTime })

	host := HostTokenInfo{
		Token:            "t1_host_token",
		GatewayOrigin:    ts.URL,
		IdentityScopeKey: DeriveIdentityScopeKey(ts.URL, "c", "u1", ""),
	}

	// 1. Initial mint & engineering defaults verification
	if defaultRefreshLeadMs != 480_000 || rotationRetryDelayDur != 45*time.Second {
		t.Fatalf("unexpected internal defaults: lead=%d retryDelay=%v", defaultRefreshLeadMs, rotationRetryDelayDur)
	}
	c1, err := mgr.Acquire(context.Background(), ts.Client(), host, "my-conv", "")
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if len(c1.CredentialID) != 24 {
		t.Fatalf("expected 12-byte (24 hex chars) credential fingerprint, got len=%d (%s)", len(c1.CredentialID), c1.CredentialID)
	}
	if c1.AccessToken != "t2_minted_1" || c1.BaseURL != ts.URL || c1.SessionID != NormalizeDesktopSessionUUID("my-conv") {
		t.Fatalf("unexpected minted cred: %+v", c1)
	}

	// 2. Cache hit before ttl/2
	curTime = curTime.Add(3 * time.Minute)
	c2, err := mgr.Acquire(context.Background(), ts.Client(), host, "my-conv", "")
	if err != nil || c2.AccessToken != c1.AccessToken || mintCalls.Load() != 1 || exchangeCalls.Load() != 0 {
		t.Fatalf("expected cache hit: c2=%+v mint=%d exch=%d", c2, mintCalls.Load(), exchangeCalls.Load())
	}

	// 3. Past ttl/2 (11 min elapsed, 9 min left < 10 min) -> exchange T2
	curTime = curTime.Add(8 * time.Minute)
	c3, err := mgr.Acquire(context.Background(), ts.Client(), host, "my-conv", "")
	if err != nil || c3.AccessToken != "t2_exchanged_1" || exchangeCalls.Load() != 1 {
		t.Fatalf("expected T2 exchange at ttl/2: c3=%+v exch=%d err=%v", c3, exchangeCalls.Load(), err)
	}

	// 4. 401 targeted invalidation by CredentialID -> re-mint
	c4, err := mgr.Acquire(context.Background(), ts.Client(), host, "my-conv", c3.CredentialID)
	if err != nil || c4.AccessToken != "t2_minted_2" || mintCalls.Load() != 2 {
		t.Fatalf("expected re-mint after 401 fingerprint invalidation: c4=%+v mint=%d err=%v", c4, mintCalls.Load(), err)
	}

	// 5. Identity scope switch clears cache
	hostOther := host
	hostOther.IdentityScopeKey = DeriveIdentityScopeKey(ts.URL, "biz", "u1", "org_9")
	c5, err := mgr.Acquire(context.Background(), ts.Client(), hostOther, "my-conv", "")
	if err != nil || c5.AccessToken != "t2_minted_3" || mintCalls.Load() != 3 {
		t.Fatalf("expected re-mint on identity scope change: c5=%+v mint=%d err=%v", c5, mintCalls.Load(), err)
	}
}

func TestParseChatModesV2AndWallets(t *testing.T) {
	rawModes := map[string]any{
		"schema_version": 2,
		"catalog": []any{
			map[string]any{
				"key":                   "qwen3.5-plus",
				"display_name":          "Qwen 3.5 Plus",
				"format":                "openai/chat-completions",
				"price_factor":          0.5,
				"original_price_factor": 1.0,
				"promotion": map[string]any{
					"active": true,
					"badge":  "限时5折",
				},
				"max_input_tokens":  1000000,
				"max_output_tokens": 65536,
				"is_vl":             true,
				"is_reasoning":      true,
				"thinking_policy": map[string]any{
					"efforts":        []any{"low", "medium", "high"},
					"default_effort": "medium",
				},
			},
			map[string]any{
				"key":              "claude-sonnet-4.5",
				"display_name":     "Claude Sonnet 4.5",
				"format":           "anthropic/messages",
				"price_factor":     1.5,
				"max_input_tokens": 200000,
			},
			map[string]any{
				"key":          "gpt-5.3",
				"display_name": "GPT 5.3",
				"format":       "openai/responses",
				"price_factor": 2.0,
			},
			map[string]any{
				"key":          "gemini-unsupported",
				"display_name": "Gemini",
				"format":       "gemini",
			},
		},
	}
	rawBytes, _ := json.Marshal(rawModes)
	models, err := ParseChatModesV2Payload(rawBytes, SiteIntl)
	if err != nil {
		t.Fatalf("ParseChatModesV2Payload: %v", err)
	}
	if len(models) != 3 {
		t.Fatalf("expected 3 supported models (skipping gemini), got %d: %+v", len(models), models)
	}
	byKey := map[string]ModelInfo{}
	for _, m := range models {
		byKey[m.Key] = m
	}
	q := byKey["qwen3.5-plus"]
	if q.SiteID != SiteIntl || q.Format != ProtocolOpenAIChat || !q.Images || !q.Thinks || q.Rate != 0.5 || q.RateWas != 1.0 || !q.PromoActive || q.PromoBadge != "限时5折" {
		t.Fatalf("unexpected qwen3.5-plus model: %+v", q)
	}
	if byKey["claude-sonnet-4.5"].Format != ProtocolAnthropic || byKey["gpt-5.3"].Format != ProtocolOpenAIResponses {
		t.Fatalf("unexpected protocol formats: %+v", byKey)
	}

	wallets := ParseWalletsPayload(map[string]any{
		"daily_credits":    map[string]any{"total_balance": 120.5},
		"monthly_credits":  map[string]any{"total_balance": 500},
		"longterm_credits": map[string]any{"total_balance": 88.25},
	})
	if wallets.DailyBalance == nil || *wallets.DailyBalance != 120.5 {
		t.Fatalf("unexpected daily wallet: %+v", wallets)
	}
	if wallets.MonthlyBalance == nil || *wallets.MonthlyBalance != 500 {
		t.Fatalf("unexpected monthly wallet: %+v", wallets)
	}
	if wallets.LongtermBalance == nil || *wallets.LongtermBalance != 88.25 {
		t.Fatalf("unexpected longterm wallet: %+v", wallets)
	}

	ov, _ := ParseAccountContextPayload(map[string]any{
		"user": map[string]any{"id": "u_77", "name": "Tester", "email": "t@example.com"},
		"plan": map[string]any{"name": "Pro", "next_due_date": "2026-07-01"},
		"quota": map[string]any{"total": 1000, "used": 250, "remaining": 750, "exceeded": false},
	}, wallets)
	if ov.UID != "u_77" || ov.PlanName != "Pro" || ov.QuotaRemaining != 750 || !ov.QuotaKnown {
		t.Fatalf("unexpected AccountOverview: %+v", ov)
	}
}

func TestRedactError(t *testing.T) {
	raw := "upstream failed bearer=eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTYifQ.abcdefghijklmnop123456 refresh_token=rt_super_secret_token_999999999999"
	red := RedactError(raw)
	if strings.Contains(red, "eyJhbGci") || strings.Contains(red, "rt_super_secret") {
		t.Fatalf("sensitive tokens leaked in redacted error: %s", red)
	}
}

func TestMultimodalVisionFieldCompatibility(t *testing.T) {
	rawModes := map[string]any{
		"schema_version": 2,
		"catalog": []any{
			map[string]any{"key": "m-isvl", "format": "openai/chat-completions", "is_vl": true},
			map[string]any{"key": "m-multimodal", "format": "openai/chat-completions", "is_multimodal": true},
			map[string]any{"key": "m-support-img", "format": "openai/chat-completions", "supportImage": true},
			map[string]any{"key": "m-caps-vision", "format": "anthropic/messages", "capabilities": map[string]any{"vision": true}},
			map[string]any{"key": "m-ability-img", "format": "anthropic/messages", "ability": map[string]any{"images": true}},
			map[string]any{"key": "m-modalities", "format": "openai/responses", "modalities": []any{"text", "image"}},
			map[string]any{"key": "m-input-mod", "format": "openai/responses", "input_modalities": []any{"text", "vision"}},
			map[string]any{"key": "deepseek-flash", "format": "openai/chat-completions", "is_vl": false},
			map[string]any{"key": "minimax-m4", "format": "anthropic/messages", "is_vl": false},
			map[string]any{"key": "glm-5.3", "format": "openai/chat-completions", "is_vl": false},
			map[string]any{"key": "m-text-only", "format": "openai/chat-completions", "modalities": []any{"text"}},
		},
	}
	b, _ := json.Marshal(rawModes)
	models, err := ParseChatModesV2Payload(b, SiteCN)
	if err != nil {
		t.Fatalf("ParseChatModesV2Payload: %v", err)
	}
	byKey := map[string]ModelInfo{}
	for _, m := range models {
		byKey[m.Key] = m
	}
	for _, k := range []string{"m-isvl", "m-multimodal", "m-support-img", "m-caps-vision", "m-ability-img", "m-modalities", "m-input-mod", "deepseek-flash", "minimax-m4"} {
		if !byKey[k].Images {
			t.Fatalf("expected model %s to detect Images=true, got %+v", k, byKey[k])
		}
		if byKey[k].DebugSummary == "" {
			t.Fatalf("expected DebugSummary populated for %s", k)
		}
	}
	if byKey["glm-5.3"].Images {
		t.Fatalf("expected glm-5.3 Images=false (upstream rejects images with HTTP 400), got true")
	}
	if byKey["m-text-only"].Images {
		t.Fatalf("expected m-text-only Images=false, got true")
	}
}

func TestDisableThinkingGuardAndSanitizeEffort(t *testing.T) {
	rawModes := map[string]any{
		"schema_version": 2,
		"catalog": []any{
			map[string]any{"key": "minimax-m4", "format": "anthropic/messages", "is_reasoning": true, "thinking_policy": map[string]any{"levels": map[string]any{"low": map[string]any{"effort": "low"}, "high": map[string]any{"effort": "high"}}}},
			map[string]any{"key": "minimax-m3.1-flash", "format": "anthropic/messages", "is_reasoning": true},
			map[string]any{"key": "gpt-6.1-sol", "format": "openai/chat-completions", "is_reasoning": true},
			map[string]any{"key": "qwen4-max", "format": "anthropic/messages", "is_reasoning": true},
			map[string]any{"key": "qwen3.8-max", "format": "openai/chat-completions", "is_reasoning": true},
		},
	}
	b, _ := json.Marshal(rawModes)
	models, err := ParseChatModesV2Payload(b, SiteIntl)
	if err != nil {
		t.Fatalf("ParseChatModesV2Payload: %v", err)
	}
	byKey := map[string]ModelInfo{}
	for _, m := range models {
		byKey[m.Key] = m
	}

	for _, blocked := range []string{"minimax-m4", "minimax-m3.1-flash", "gpt-6.1-sol"} {
		m := byKey[blocked]
		if m.CanDisableThinking || m.AllowsDisableThinking() {
			t.Fatalf("expected %s to disallow disabling thinking, got %+v", blocked, m)
		}
		if got := m.SanitizeEffort("none"); got != "low" {
			t.Fatalf("expected %s SanitizeEffort(none)=low, got %q", blocked, got)
		}
		if got := m.SanitizeEffort("minimal"); got != "low" {
			t.Fatalf("expected %s SanitizeEffort(minimal)=low, got %q", blocked, got)
		}
		if got := m.SanitizeEffort("high"); got != "high" {
			t.Fatalf("expected %s SanitizeEffort(high)=high, got %q", blocked, got)
		}
	}

	for _, allowed := range []string{"qwen4-max", "qwen3.8-max"} {
		m := byKey[allowed]
		if !m.CanDisableThinking || !m.AllowsDisableThinking() {
			t.Fatalf("expected %s to allow disabling thinking, got %+v", allowed, m)
		}
		if got := m.SanitizeEffort("none"); got != "none" {
			t.Fatalf("expected %s SanitizeEffort(none)=none, got %q", allowed, got)
		}
	}
}
