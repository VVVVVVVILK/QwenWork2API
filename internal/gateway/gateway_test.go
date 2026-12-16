package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qwenwork2api/internal/accounts"
	"qwenwork2api/internal/config"
	"qwenwork2api/internal/logging"
	"qwenwork2api/internal/protocol"
	"qwenwork2api/internal/proxypool"
)

func TestDualRegionGatewayEndToEnd(t *testing.T) {
	var maasBase string
	var sessionMintCalls atomic.Int32
	var anthropicCalls atomic.Int32
	var openaiCalls atomic.Int32
	var responsesCalls atomic.Int32
	var failFirstT2 atomic.Bool
	failFirstT2.Store(true)

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case protocol.ChatModesV2Path:
			auth := r.Header.Get("Authorization")
			if strings.Contains(auth, "intl_") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"schema_version": 2,
					"catalog": []any{
						map[string]any{
							"key":              "claude-sonnet-4.5",
							"display_name":     "Claude Sonnet 4.5",
							"format":           "anthropic/messages",
							"price_factor":     1.5,
							"max_input_tokens": 200000,
						},
						map[string]any{
							"key":              "gpt-5.3",
							"display_name":     "GPT 5.3",
							"format":           "openai/responses",
							"price_factor":     2.0,
							"max_input_tokens": 400000,
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": 2,
				"catalog": []any{
					map[string]any{
						"key":              "qwen3.5-plus",
						"display_name":     "Qwen 3.5 Plus",
						"format":           "openai/chat-completions",
						"price_factor":     0.5,
						"max_input_tokens": 1000000,
					},
				},
			})

		case protocol.DesktopSessionsPath:
			n := sessionMintCalls.Add(1)
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			sid, _ := req["session_id"].(string)
			ttlMs := int64(30 * 60 * 1000)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "t2_tok_" + string(rune('0'+n)),
				"base_url":      maasBase + "/v1",
				"session_id":    sid,
				"expires_at_ms": time.Now().UnixMilli() + ttlMs,
				"ttl_ms":        ttlMs,
			})

		case "/v1/messages":
			// Simulate one T2 401 to verify automatic single-retry with fresh T2
			if failFirstT2.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"t2 expired"}`))
				return
			}
			anthropicCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-sonnet-4.5\",\"usage\":{\"input_tokens\":10}}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello from Anthropic MaaS!\"}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":6}}\n\n")
			_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

		case "/v1/chat/completions":
			openaiCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_1\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen3.5-plus\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello from CN MaaS!\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_1\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen3.5-plus\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":5,\"total_tokens\":13}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

		case "/v1/responses":
			responsesCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello from Responses MaaS!\"}\n\n")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":7,\"output_tokens\":4,\"total_tokens\":11}}}\n\n")

		case "/api/v1/jobToken/exchange":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":         "cn_pat_access",
				"refresh_token": "cn_pat_refresh",
				"user_id":       "uid_pat_1",
				"expires_in":    3600,
			})

		case "/api/v1/adapter/user/account-context":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user":  map[string]any{"id": "uid_pat_1", "name": "PATUser"},
				"plan":  map[string]any{"name": "Pro"},
				"quota": map[string]any{"total": 1000, "used": 100, "remaining": 900},
			})

		case "/api/v1/adapter/user/wallets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"daily_credits":    map[string]any{"total_balance": 100},
				"monthly_credits":  map[string]any{"total_balance": 800},
				"longterm_credits": map[string]any{"total_balance": 0},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockUpstream.Close()
	maasBase = mockUpstream.URL

	dir := t.TempDir()
	cfgMgr, _, err := config.LoadOrCreate(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	_, _ = cfgMgr.Update(func(c *config.Config) error {
		c.AuthDir = filepath.Join(dir, "auths")
		c.DataDir = filepath.Join(dir, "data")
		c.Routing.PrefixMode = "both"
		return nil
	})
	px := proxypool.NewManager(filepath.Join(dir, "data"), nil)
	pool := accounts.NewPool(cfgMgr, px, logging.New("debug", 100))
	pool.SetTestOverrides(map[protocol.SiteID]string{
		protocol.SiteCN:   mockUpstream.URL,
		protocol.SiteIntl: mockUpstream.URL,
	}, func(string, protocol.SiteID, time.Duration) *http.Client {
		return mockUpstream.Client()
	})

	// Only CN account initially -> Global must NOT expose fake models
	_, err = pool.SaveNewCredential(&accounts.Credential{
		SiteID: protocol.SiteCN, UID: "u_cn", Name: "CNUser", AccessToken: "cn_t1", ExpiresAt: time.Now().Add(time.Hour), Enabled: true,
	})
	if err != nil {
		t.Fatalf("save CN cred: %v", err)
	}
	if _, err := pool.SyncModels(context.Background()); err != nil {
		t.Fatalf("SyncModels CN only: %v", err)
	}
	srv := NewServer(cfgMgr, pool, px, logging.New("debug", 100))
	gwTS := httptest.NewServer(srv)
	defer gwTS.Close()

	// Check /v1/models has cn/qwen3.5-plus and NO intl/ models yet
	resp, err := http.Get(gwTS.URL + "/v1/models")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("/v1/models failed: resp=%v err=%v", resp, err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(bodyBytes), `"cn/qwen3.5-plus"`) || strings.Contains(string(bodyBytes), `"intl/`) {
		t.Fatalf("unexpected /v1/models with CN only: %s", string(bodyBytes))
	}

	// Add Global account and re-sync
	_, err = pool.SaveNewCredential(&accounts.Credential{
		SiteID: protocol.SiteIntl, UID: "u_intl", Name: "GlobalUser", AccessToken: "intl_t1", ExpiresAt: time.Now().Add(time.Hour), Enabled: true,
	})
	if err != nil {
		t.Fatalf("save Global cred: %v", err)
	}
	if _, err := pool.SyncModels(context.Background()); err != nil {
		t.Fatalf("SyncModels dual: %v", err)
	}

	// 1. Cross-protocol: OpenAI /v1/chat/completions -> Global Anthropic native model (also verifies T2 401 retry!)
	res1, err := http.Post(gwTS.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"intl/claude-sonnet-4.5","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || res1.StatusCode != 200 {
		b, _ := io.ReadAll(res1.Body)
		t.Fatalf("cross-protocol OpenAI->Anthropic failed (%d): %s err=%v", res1.StatusCode, string(b), err)
	}
	b1, _ := io.ReadAll(res1.Body)
	res1.Body.Close()
	if !strings.Contains(string(b1), "Hello from Anthropic MaaS!") {
		t.Fatalf("unexpected OpenAI->Anthropic response: %s", string(b1))
	}
	if anthropicCalls.Load() != 1 || sessionMintCalls.Load() < 2 {
		t.Fatalf("expected T2 401 single retry (mint>=2, anthropic=1), got mint=%d anthropic=%d", sessionMintCalls.Load(), anthropicCalls.Load())
	}

	// 2. Native pass-through: OpenAI /v1/chat/completions -> CN OpenAI Chat native model
	res2, err := http.Post(gwTS.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"cn/qwen3.5-plus","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || res2.StatusCode != 200 {
		t.Fatalf("native CN OpenAI stream failed: %v", err)
	}
	b2, _ := io.ReadAll(res2.Body)
	res2.Body.Close()
	if !strings.Contains(string(b2), "Hello from CN MaaS!") || openaiCalls.Load() != 1 {
		t.Fatalf("unexpected CN stream response: %s", string(b2))
	}

	// 3. Cross-protocol: Anthropic /v1/messages -> Global Responses native model
	res3, err := http.Post(gwTS.URL+"/v1/messages", "application/json", bytes.NewBufferString(`{"model":"intl/gpt-5.3","max_tokens":256,"stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || res3.StatusCode != 200 {
		b, _ := io.ReadAll(res3.Body)
		t.Fatalf("Anthropic->Responses failed (%d): %s err=%v", res3.StatusCode, string(b), err)
	}
	b3, _ := io.ReadAll(res3.Body)
	res3.Body.Close()
	if !strings.Contains(string(b3), "Hello from Responses MaaS!") || responsesCalls.Load() != 1 {
		t.Fatalf("unexpected Anthropic->Responses output: %s", string(b3))
	}

	// 4. Native pass-through: OpenAI /v1/responses -> Global Responses native model
	res4, err := http.Post(gwTS.URL+"/v1/responses", "application/json", bytes.NewBufferString(`{"model":"intl/gpt-5.3","stream":true,"input":"hi"}`))
	if err != nil || res4.StatusCode != 200 {
		t.Fatalf("native /v1/responses stream failed: %v", err)
	}
	b4, _ := io.ReadAll(res4.Body)
	res4.Body.Close()
	if !strings.Contains(string(b4), "Hello from Responses MaaS!") {
		t.Fatalf("unexpected /v1/responses stream output: %s", string(b4))
	}

	// 5. Verify Token Usage tracker captured ALL 4 requests (including raw SSE pass-through & non-streaming)
	// Expected tokens:
	//   req1 (Anthropic): in=10, out=6, total=16
	//   req2 (OpenAI Chat raw SSE): in=8, out=5, total=13
	//   req3 (Responses non-stream): in=7, out=4, total=11
	//   req4 (Responses raw SSE): in=7, out=4, total=11
	//   Grand total: requests=4, input=32, output=19, total=51
	rep := srv.usage.Query(14)
	if rep.Today.Requests != 4 || rep.Today.InputTokens != 32 || rep.Today.OutputTokens != 19 || rep.Today.TotalTokens != 51 {
		t.Fatalf("expected 4 requests / 32 in / 19 out / 51 total tokens captured across all 3 protocols, got: %+v", rep.Today)
	}
	if len(rep.ByModel) != 3 {
		t.Fatalf("expected 3 models in token usage breakdown, got: %+v", rep.ByModel)
	}
}

func TestConfigGatewayAllowlistAndEnvOverride(t *testing.T) {
	t.Setenv("QWENWORK_CN_GATEWAY", "https://corp.vpc.qwenwork.cn")
	t.Setenv("QWENWORK_INTL_GATEWAY", "https://evil.example.com")

	cfg := config.Default()
	gwCN, err := cfg.EffectiveGateway(protocol.SiteCN)
	if err != nil || gwCN != "https://corp.vpc.qwenwork.cn" {
		t.Fatalf("expected CN VPC override, got gw=%s err=%v", gwCN, err)
	}
	if _, err := cfg.EffectiveGateway(protocol.SiteIntl); err == nil {
		t.Fatalf("expected unsafe Global gateway override to fail validation")
	}
	if err := cfg.ValidateUpstreams(); err == nil {
		t.Fatalf("expected ValidateUpstreams to reject unsafe Global gateway")
	}
}

func TestReasoningEffortFourLevelPriorityAndSuffixRouting(t *testing.T) {
	// Unit checks on suffix parsing
	if base, eff := splitModelEffortSuffix("intl/qwen3.8-max@xhigh"); base != "intl/qwen3.8-max" || eff != "xhigh" {
		t.Fatalf("unexpected suffix split: base=%q eff=%q", base, eff)
	}
	if base, eff := splitModelEffortSuffix("qwen3.8-max@none"); base != "qwen3.8-max" || eff != "none" {
		t.Fatalf("unexpected none suffix split: base=%q eff=%q", base, eff)
	}
	if base, eff := splitModelEffortSuffix("custom@notaneffort"); base != "custom@notaneffort" || eff != "" {
		t.Fatalf("invalid suffix should not be stripped: base=%q eff=%q", base, eff)
	}

	var maasBase string
	var lastUpstreamBody map[string]any

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case protocol.ChatModesV2Path:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": 2,
				"catalog": []any{
					map[string]any{
						"key":          "qwen3.8-max",
						"display_name": "Qwen 3.8 Max",
						"format":       "openai/chat-completions",
						"is_reasoning": true,
						"is_vl":        false, // intentionally false to verify images are NEVER blocked
						"thinking_policy": map[string]any{
							"efforts":        []any{"low", "medium", "high", "xhigh"},
							"default_effort": "medium",
						},
					},
					map[string]any{
						"key":          "claude-sonnet-4.5",
						"display_name": "Claude Sonnet 4.5",
						"format":       "anthropic/messages",
						"is_reasoning": true,
						"thinking_policy": map[string]any{
							"efforts":        []any{"low", "medium", "high", "xhigh"},
							"default_effort": "medium",
						},
					},
				},
			})
		case protocol.DesktopSessionsPath:
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			sid, _ := req["session_id"].(string)
			ttlMs := int64(30 * 60 * 1000)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "t2_effort_tok",
				"base_url":      maasBase + "/v1",
				"session_id":    sid,
				"expires_at_ms": time.Now().UnixMilli() + ttlMs,
				"ttl_ms":        ttlMs,
			})
		case "/v1/chat/completions":
			lastUpstreamBody = nil
			_ = json.NewDecoder(r.Body).Decode(&lastUpstreamBody)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen3.8-max\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "/v1/messages":
			lastUpstreamBody = nil
			_ = json.NewDecoder(r.Body).Decode(&lastUpstreamBody)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":1}}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n")
			_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockUpstream.Close()
	maasBase = mockUpstream.URL

	dir := t.TempDir()
	cfgMgr, _, err := config.LoadOrCreate(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	_, _ = cfgMgr.Update(func(c *config.Config) error {
		c.AuthDir = filepath.Join(dir, "auths")
		c.DataDir = filepath.Join(dir, "data")
		return nil
	})
	px := proxypool.NewManager(filepath.Join(dir, "data"), nil)
	pool := accounts.NewPool(cfgMgr, px, logging.New("debug", 100))
	pool.SetTestOverrides(map[protocol.SiteID]string{protocol.SiteIntl: mockUpstream.URL}, func(string, protocol.SiteID, time.Duration) *http.Client {
		return mockUpstream.Client()
	})
	_, _ = pool.SaveNewCredential(&accounts.Credential{
		SiteID: protocol.SiteIntl, UID: "u_eff", Name: "EffortUser", AccessToken: "intl_t1", ExpiresAt: time.Now().Add(time.Hour), Enabled: true,
	})
	if _, err := pool.SyncModels(context.Background()); err != nil {
		t.Fatalf("SyncModels: %v", err)
	}
	srv := NewServer(cfgMgr, pool, px, logging.New("debug", 100))
	gwTS := httptest.NewServer(srv)
	defer gwTS.Close()

	postChat := func(payload string) {
		t.Helper()
		resp, err := http.Post(gwTS.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(payload))
		if err != nil || resp.StatusCode != 200 {
			var b []byte
			if resp != nil {
				b, _ = io.ReadAll(resp.Body)
			}
			t.Fatalf("POST /v1/chat/completions failed: err=%v status=%v body=%s", err, resp, string(b))
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}

	// Level 4: upstream default (medium) + image block passes through even when Images=false
	postChat(`{"model":"intl/qwen3.8-max","stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"pic"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	if lastUpstreamBody["reasoning_effort"] != "medium" {
		t.Fatalf("expected Level 4 upstream default medium, got %+v", lastUpstreamBody)
	}
	rawUp, _ := json.Marshal(lastUpstreamBody)
	if !strings.Contains(string(rawUp), "data:image/png;base64,AAAA") {
		t.Fatalf("image_url block must never be stripped when Images=false: %s", string(rawUp))
	}

	// Level 3: console routing.model_efforts & model_vision override (and /v1/models reflects both)
	_, _ = cfgMgr.Update(func(c *config.Config) error {
		c.Routing.ModelEfforts = map[string]string{
			"intl/qwen3.8-max":       "high",
			"intl/claude-sonnet-4.5": "high",
		}
		c.Routing.ModelVision = map[string]bool{
			"intl/qwen3.8-max": true,
		}
		return nil
	})
	mResp, _ := http.Get(gwTS.URL + "/v1/models")
	mBody, _ := io.ReadAll(mResp.Body)
	mResp.Body.Close()
	if !strings.Contains(string(mBody), `"default_reasoning_effort":"high"`) || !strings.Contains(string(mBody), `"upstream_default_reasoning_effort":"medium"`) || !strings.Contains(string(mBody), `"multimodal":true`) {
		t.Fatalf("/v1/models missing effort/vision metadata: %s", string(mBody))
	}

	postChat(`{"model":"intl/qwen3.8-max","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if lastUpstreamBody["reasoning_effort"] != "high" {
		t.Fatalf("expected Level 3 console override high, got %+v", lastUpstreamBody)
	}

	// Level 2: client explicit parameter overrides console override
	postChat(`{"model":"intl/qwen3.8-max","reasoning_effort":"low","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if lastUpstreamBody["reasoning_effort"] != "low" {
		t.Fatalf("expected Level 2 client explicit low, got %+v", lastUpstreamBody)
	}

	// Level 1: @<effort> suffix overrides client explicit parameter
	postChat(`{"model":"intl/qwen3.8-max@xhigh","reasoning_effort":"low","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if lastUpstreamBody["reasoning_effort"] != "xhigh" || lastUpstreamBody["model"] != "qwen3.8-max" {
		t.Fatalf("expected Level 1 suffix xhigh & stripped model key, got %+v", lastUpstreamBody)
	}

	// Level 1 (@none) on Anthropic model disables thinking and omits output_config.effort
	postChat(`{"model":"intl/claude-sonnet-4.5@none","reasoning_effort":"high","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	thinkingObj, _ := lastUpstreamBody["thinking"].(map[string]any)
	if thinkingObj == nil || thinkingObj["type"] != "disabled" || lastUpstreamBody["output_config"] != nil {
		t.Fatalf("expected @none to disable Anthropic thinking & omit output_config, got %+v", lastUpstreamBody)
	}
}

func TestGatewayTransient429FailoverWithoutLockAndQuotaExhausted(t *testing.T) {
	var maasBase string
	var mode atomic.Int32 // 1 = cn_1 returns transient 429; 2 = cn_1 returns quota exhausted

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case protocol.ChatModesV2Path:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": 2,
				"catalog": []any{
					map[string]any{
						"key":          "qwen3.5-plus",
						"display_name": "Qwen 3.5 Plus",
						"format":       "openai/chat-completions",
					},
				},
			})
		case protocol.DesktopSessionsPath:
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			sid, _ := req["session_id"].(string)
			auth := r.Header.Get("Authorization")
			tok := "t2_cn2"
			if strings.Contains(auth, "cn_t1_a") {
				tok = "t2_cn1"
			}
			ttlMs := int64(30 * 60 * 1000)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  tok,
				"base_url":      maasBase + "/v1",
				"session_id":    sid,
				"expires_at_ms": time.Now().UnixMilli() + ttlMs,
				"ttl_ms":        ttlMs,
			})
		case "/v1/chat/completions":
			if strings.Contains(r.Header.Get("Authorization"), "t2_cn1") {
				if mode.Load() == 1 {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded, try again soon"}}`))
					return
				}
				if mode.Load() == 2 {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":{"message":"insufficient quota balance exceeded"}}`))
					return
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_ok\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen3.5-plus\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok-from-cn2\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_ok\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen3.5-plus\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockUpstream.Close()
	maasBase = mockUpstream.URL

	dir := t.TempDir()
	cfgMgr, _, err := config.LoadOrCreate(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	_, _ = cfgMgr.Update(func(c *config.Config) error {
		c.AuthDir = filepath.Join(dir, "auths")
		c.DataDir = filepath.Join(dir, "data")
		c.Retry.BaseBackoffMs = 5
		c.Retry.MaxBackoffMs = 10
		return nil
	})
	px := proxypool.NewManager(filepath.Join(dir, "data"), nil)
	pool := accounts.NewPool(cfgMgr, px, logging.New("debug", 100))
	pool.SetTestOverrides(map[protocol.SiteID]string{protocol.SiteCN: mockUpstream.URL}, func(string, protocol.SiteID, time.Duration) *http.Client {
		return mockUpstream.Client()
	})

	acc1, err := pool.SaveNewCredential(&accounts.Credential{
		SiteID: protocol.SiteCN, UID: "u_cn_1", Name: "CN1", AccessToken: "cn_t1_a", ExpiresAt: time.Now().Add(time.Hour), Enabled: true,
	})
	if err != nil {
		t.Fatalf("save acc1: %v", err)
	}
	_, err = pool.SaveNewCredential(&accounts.Credential{
		SiteID: protocol.SiteCN, UID: "u_cn_2", Name: "CN2", AccessToken: "cn_t1_b", ExpiresAt: time.Now().Add(time.Hour), Enabled: true,
	})
	if err != nil {
		t.Fatalf("save acc2: %v", err)
	}
	if _, err := pool.SyncModels(context.Background()); err != nil {
		t.Fatalf("SyncModels: %v", err)
	}

	srv := NewServer(cfgMgr, pool, px, logging.New("debug", 100))
	gwTS := httptest.NewServer(srv)
	defer gwTS.Close()

	// 1) Transient 429 on acc1 -> fails over to acc2 in the same request, acc1 stays active (not locked)
	body1 := []byte(`{"model":"cn/qwen3.5-plus","stream":false,"messages":[{"role":"user","content":"hi-429"}]}`)
	pool.BindSticky(protocol.SiteCN, DeriveStickySessionKey("cn/qwen3.5-plus", body1, body1), acc1.ID)
	mode.Store(1)
	req1, _ := http.NewRequest(http.MethodPost, gwTS.URL+"/v1/chat/completions", bytes.NewReader(body1))
	req1.Header.Set("Content-Type", "application/json")
	res1, err := http.DefaultClient.Do(req1)
	if err != nil || res1.StatusCode != 200 {
		t.Fatalf("expected 200 after 429 failover, res=%v err=%v", res1, err)
	}
	b1, _ := io.ReadAll(res1.Body)
	res1.Body.Close()
	if !strings.Contains(string(b1), "ok-from-cn2") {
		t.Fatalf("expected response from acc2, got %s", string(b1))
	}
	a1After429, _ := pool.GetByID(acc1.ID)
	if a1After429.Status != accounts.StatusActive {
		t.Fatalf("transient 429 must NOT lock acc1, got status=%s", a1After429.Status)
	}

	// 2) Quota exceeded on acc1 -> fails over to acc2 AND marks acc1 exhausted
	body2 := []byte(`{"model":"cn/qwen3.5-plus","stream":false,"messages":[{"role":"user","content":"hi-quota"}]}`)
	pool.BindSticky(protocol.SiteCN, DeriveStickySessionKey("cn/qwen3.5-plus", body2, body2), acc1.ID)
	mode.Store(2)
	req2, _ := http.NewRequest(http.MethodPost, gwTS.URL+"/v1/chat/completions", bytes.NewReader(body2))
	req2.Header.Set("Content-Type", "application/json")
	res2, err := http.DefaultClient.Do(req2)
	if err != nil || res2.StatusCode != 200 {
		t.Fatalf("expected 200 after quota failover, res=%v err=%v", res2, err)
	}
	res2.Body.Close()
	a1AfterQuota, _ := pool.GetByID(acc1.ID)
	if a1AfterQuota.Status != accounts.StatusExhausted {
		t.Fatalf("quota error must mark acc1 exhausted, got status=%s", a1AfterQuota.Status)
	}
	if st := pool.Stats(); st.ExhaustedCount != 1 || st.ReadyCN != 1 {
		t.Fatalf("unexpected stats after quota error: %+v", st)
	}
}
