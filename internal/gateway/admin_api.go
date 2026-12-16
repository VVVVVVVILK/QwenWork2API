package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"qwenwork2api/internal/accounts"
	"qwenwork2api/internal/config"
	"qwenwork2api/internal/protocol"
	"qwenwork2api/internal/proxypool"
)

type deviceLoginJob struct {
	Session   *protocol.DeviceAuthSession
	Status    string // pending | success | failed | timeout | cancelled
	AccountID string
	Label     string
	Error     string
	Cancel    context.CancelFunc
	UpdatedAt time.Time
}

// ---- 概览与全池积分流水 ----

func (s *Server) handleAdminOverview(w http.ResponseWriter, _ *http.Request) {
	stats := s.pool.Stats()
	history := s.pool.BalanceHistorySplit("", 40)
	cfg := s.cfgMgr.Get()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":         config.Version,
		"stats":           stats,
		"balance_history": history,
		"api_key_count":   len(cfg.APIKeys),
		"proxy_settings":  s.proxies.GetSettings(),
		"proxy_count":     len(s.proxies.ListNodes()),
	})
}

func (s *Server) handleAdminBalanceHistory(w http.ResponseWriter, r *http.Request) {
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	writeJSON(w, http.StatusOK, s.pool.BalanceHistorySplit(accountID, limit))
}

// ---- Token 用量统计 ----

func (s *Server) handleAdminGetTokenUsage(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("days")))
	if days <= 0 {
		days = 14
	}
	writeJSON(w, http.StatusOK, s.usage.Query(days))
}

func (s *Server) handleAdminClearTokenUsage(w http.ResponseWriter, _ *http.Request) {
	if err := s.usage.Clear(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "清空 Token 统计失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "已清空全部 Token 用量统计"})
}

// ---- 登录方式 1：双区 PKCE 设备码登录 ----

func (s *Server) handleAdminDeviceStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SiteID  string `json:"site_id"`
		ProxyID string `json:"proxy_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	siteID := protocol.NormalizeSiteID(body.SiteID)
	proxyRes, err := s.proxies.ResolveByID(body.ProxyID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	gw := s.pool.GatewayOriginFor(siteID, "", "")
	sess, err := protocol.StartDeviceAuth(siteID, gw)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "发起设备码登录失败: " + err.Error()})
		return
	}
	sess.ProxyID = proxyRes.ProxyID
	sess.ProxyName = proxyRes.ProxyName

	jobCtx, cancel := context.WithTimeout(context.Background(), protocol.DeviceSignInTimeout)
	job := &deviceLoginJob{
		Session:   sess,
		Status:    "pending",
		Cancel:    cancel,
		UpdatedAt: time.Now(),
	}

	s.loginMu.Lock()
	for k, v := range s.loginJobs {
		if time.Since(v.UpdatedAt) > 30*time.Minute && v.Status != "pending" {
			delete(s.loginJobs, k)
		}
	}
	s.loginJobs[sess.SessionID] = job
	s.loginMu.Unlock()

	if s.logger != nil {
		s.logger.Info("Auth", "[%s] 已生成 PKCE 设备登录链接（会话 %s，出口：%s）", strings.ToUpper(string(siteID)), sess.SessionID, proxyRes.ProxyName)
	}

	go s.runDeviceLoginPoll(jobCtx, job, proxyRes.ProxyURL)

	writeJSON(w, http.StatusOK, map[string]any{
		"session_id":     sess.SessionID,
		"site_id":        string(sess.SiteID),
		"auth_url":       sess.AuthURL,
		"machine_id":     sess.MachineID,
		"proxy_name":     sess.ProxyName,
		"expires_in_sec": int(time.Until(sess.ExpiresAt).Seconds()),
	})
}

func (s *Server) runDeviceLoginPoll(ctx context.Context, job *deviceLoginJob, proxyURL string) {
	defer job.Cancel()
	client := s.proxies.HTTPClientForProxyURL(proxyURL, 20*time.Second)

	ticker := time.NewTicker(protocol.DevicePollInterval)
	defer ticker.Stop()

	for {
		res, ready, err := protocol.PollDeviceToken(ctx, client, job.Session)
		if ready && res != nil {
			s.completeAuthResultLogin(ctx, job, client, res)
			return
		}
		if err != nil && ctx.Err() != nil {
			s.finishLoginJob(job, "cancelled", "", "", "登录已取消或超时")
			return
		}

		select {
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded {
				s.finishLoginJob(job, "timeout", "", "", "设备码授权超时（10 分钟），请重新发起")
			} else {
				s.finishLoginJob(job, "cancelled", "", "", "已取消登录")
			}
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) completeAuthResultLogin(ctx context.Context, job *deviceLoginJob, client *http.Client, res *protocol.AuthTokenResult) {
	ov, err := protocol.FetchAccountOverview(ctx, client, res.SiteID, res.GatewayOrigin, res.AccessToken)
	uid := res.UserID
	name := res.Name
	username := res.Username
	email := res.Email
	orgID := res.OrganizationID
	teamID := res.TeamID
	target := res.AccountTarget
	planName := ""
	nextDue := ""
	if err == nil && ov != nil {
		if ov.UID != "" {
			uid = ov.UID
		}
		if ov.Name != "" {
			name = ov.Name
		}
		if ov.Username != "" {
			username = ov.Username
		}
		if ov.Email != "" {
			email = ov.Email
		}
		if ov.OrganizationID != "" {
			orgID = ov.OrganizationID
		}
		if ov.TeamID != "" {
			teamID = ov.TeamID
		}
		if ov.IsBiz || orgID != "" || teamID != "" {
			target = "biz"
		}
		planName = ov.PlanName
		nextDue = ov.NextDueDate
	}

	cred := &accounts.Credential{
		SiteID:                res.SiteID,
		UID:                   uid,
		Name:                  name,
		Username:              username,
		Email:                 email,
		AccessToken:           res.AccessToken,
		RefreshToken:          res.RefreshToken,
		MachineID:             res.MachineID,
		ExpiresAt:             res.ExpiresAt,
		RefreshTokenExpiresAt: res.RefreshTokenExpiresAt,
		AccountTarget:         target,
		OrganizationID:        orgID,
		TeamID:                teamID,
		LoginMethod:           res.LoginMethod,
		PlanName:              planName,
		NextDueDate:           nextDue,
		Enabled:               true,
	}
	acc, errSave := s.pool.SaveNewCredential(cred)
	if errSave != nil {
		s.finishLoginJob(job, "failed", "", "", "保存账号凭据失败: "+errSave.Error())
		return
	}

	go func(accountID string, site protocol.SiteID) {
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = s.pool.RefreshAccountContext(bgCtx, accountID, "login")
		_, _ = s.pool.SyncModelsForSite(bgCtx, site)
	}(acc.ID, acc.SiteID)

	if s.logger != nil {
		s.logger.Info("Auth", "[%s] 账号「%s」PKCE 登录成功并入池", strings.ToUpper(string(acc.SiteID)), acc.Label)
	}
	s.finishLoginJob(job, "success", acc.ID, acc.Label, "")
}

func (s *Server) finishLoginJob(job *deviceLoginJob, status, accountID, label, errMsg string) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if job.Status != "pending" {
		return
	}
	job.Status = status
	job.AccountID = accountID
	job.Label = label
	job.Error = errMsg
	job.UpdatedAt = time.Now()
}

func (s *Server) handleAdminDeviceStatus(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	s.loginMu.RLock()
	job, ok := s.loginJobs[id]
	if !ok {
		s.loginMu.RUnlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "登录会话不存在或已过期"})
		return
	}
	rem := int(time.Until(job.Session.ExpiresAt).Seconds())
	if rem < 0 {
		rem = 0
	}
	resp := map[string]any{
		"session_id":     job.Session.SessionID,
		"site_id":        string(job.Session.SiteID),
		"status":         job.Status,
		"auth_url":       job.Session.AuthURL,
		"proxy_name":     job.Session.ProxyName,
		"account_id":     job.AccountID,
		"label":          job.Label,
		"error":          job.Error,
		"expires_in_sec": rem,
	}
	s.loginMu.RUnlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminDeviceCancel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	s.loginMu.Lock()
	job, ok := s.loginJobs[id]
	if ok && job.Status == "pending" {
		job.Status = "cancelled"
		job.Error = "已手动取消"
		job.UpdatedAt = time.Now()
		job.Cancel()
	}
	s.loginMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"message": "已取消登录会话"})
}

// ---- 登录方式 2：PAT 个人访问令牌登录 ----

func (s *Server) handleAdminPATLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SiteID        string `json:"site_id"`
		PersonalToken string `json:"personal_token"`
		ProxyID       string `json:"proxy_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求参数解析失败"})
		return
	}
	siteID := protocol.NormalizeSiteID(body.SiteID)
	proxyRes, err := s.proxies.ResolveByID(body.ProxyID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	client := s.proxies.HTTPClientForProxyURL(proxyRes.ProxyURL, 20*time.Second)
	gw := s.pool.GatewayOriginFor(siteID, "", "")

	res, err := protocol.ExchangePersonalAccessToken(r.Context(), client, siteID, gw, body.PersonalToken)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": protocol.RedactError(err.Error())})
		return
	}
	ov, _ := protocol.FetchAccountOverview(r.Context(), client, res.SiteID, gw, res.AccessToken)
	cred := &accounts.Credential{
		SiteID:                res.SiteID,
		UID:                   res.UserID,
		Name:                  res.Name,
		Username:              res.Username,
		Email:                 res.Email,
		AccessToken:           res.AccessToken,
		RefreshToken:          res.RefreshToken,
		MachineID:             res.MachineID,
		ExpiresAt:             res.ExpiresAt,
		RefreshTokenExpiresAt: res.RefreshTokenExpiresAt,
		AccountTarget:         res.AccountTarget,
		OrganizationID:        res.OrganizationID,
		TeamID:                res.TeamID,
		LoginMethod:           "pat",
		Enabled:               true,
	}
	if ov != nil {
		if ov.UID != "" {
			cred.UID = ov.UID
		}
		if ov.Name != "" {
			cred.Name = ov.Name
		}
		if ov.Username != "" {
			cred.Username = ov.Username
		}
		if ov.Email != "" {
			cred.Email = ov.Email
		}
		if ov.PlanName != "" {
			cred.PlanName = ov.PlanName
		}
		if ov.NextDueDate != "" {
			cred.NextDueDate = ov.NextDueDate
		}
		if ov.IsBiz {
			cred.AccountTarget = "biz"
		}
	}

	acc, err := s.pool.SaveNewCredential(cred)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存 PAT 账号失败: " + err.Error()})
		return
	}
	go func(accountID string, site protocol.SiteID) {
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = s.pool.RefreshAccountContext(bgCtx, accountID, "login")
		_, _ = s.pool.SyncModelsForSite(bgCtx, site)
	}(acc.ID, acc.SiteID)

	if s.logger != nil {
		s.logger.Info("Auth", "[%s] 账号「%s」PAT 登录成功并入池", strings.ToUpper(string(acc.SiteID)), acc.Label)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"message":    fmt.Sprintf("PAT 登录成功，账号「%s」已入池", acc.Label),
		"account_id": acc.ID,
		"label":      acc.Label,
		"site_id":    string(acc.SiteID),
	})
}

// ---- 登录方式 3：直接导入 Access / Refresh Token ----

func (s *Server) handleAdminDirectTokenImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SiteID       string `json:"site_id"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ProxyID      string `json:"proxy_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求参数解析失败"})
		return
	}
	siteID := protocol.NormalizeSiteID(body.SiteID)
	proxyRes, err := s.proxies.ResolveByID(body.ProxyID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	acc, err := s.pool.ImportDirectToken(r.Context(), siteID, body.AccessToken, body.RefreshToken, proxyRes.ProxyURL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": protocol.RedactError(err.Error())})
		return
	}
	go func(site protocol.SiteID) {
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = s.pool.SyncModelsForSite(bgCtx, site)
	}(acc.SiteID)

	if s.logger != nil {
		s.logger.Info("Auth", "[%s] 账号「%s」直接导入 Token 校验通过并入池", strings.ToUpper(string(acc.SiteID)), acc.Label)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"message":    fmt.Sprintf("Token 校验通过，账号「%s」已入池", acc.Label),
		"account_id": acc.ID,
		"label":      acc.Label,
		"site_id":    string(acc.SiteID),
	})
}

// ---- 账号管理 ----

func (s *Server) handleAdminListAccounts(w http.ResponseWriter, _ *http.Request) {
	list := s.pool.AllAccounts()
	type accountView struct {
		accounts.Account
		ProxyMode    string `json:"proxy_mode"`
		ProxyID      string `json:"proxy_id,omitempty"`
		ResolvedExit string `json:"resolved_exit"`
		ExpiresInSec int64  `json:"expires_in_sec"`
	}
	views := make([]accountView, 0, len(list))
	for _, a := range list {
		binding := s.proxies.GetAccountBinding(a.ID)
		res := s.proxies.ResolveForAccountSite(a.ID, a.SiteID)
		expSec := int64(time.Until(a.ExpiresAt).Seconds())
		views = append(views, accountView{
			Account:      a,
			ProxyMode:    binding.Mode,
			ProxyID:      binding.ProxyID,
			ResolvedExit: res.ProxyName,
			ExpiresInSec: expSec,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": views,
		"total":    len(views),
	})
}

func (s *Server) handleAdminToggleAccount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "参数解析失败"})
		return
	}
	if err := s.pool.SetEnabled(id, body.Enabled); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = s.pool.SyncModels(bgCtx)
	}()
	writeJSON(w, http.StatusOK, map[string]any{"message": "账号状态已更新"})
}

func (s *Server) handleAdminSetAccountAutoRenew(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		AutoRenew bool `json:"auto_renew"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "参数解析失败"})
		return
	}
	if err := s.pool.SetAutoRenew(id, body.AutoRenew); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	msg := "已关闭后台自动续期，改为手动续期"
	if body.AutoRenew {
		msg = "已开启后台自动续期"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"message":    msg,
		"auto_renew": body.AutoRenew,
	})
}

func (s *Server) handleAdminDeleteAccount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.pool.DeleteAccount(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = s.pool.SyncModels(bgCtx)
	}()
	writeJSON(w, http.StatusOK, map[string]any{"message": "账号已删除"})
}

func (s *Server) handleAdminRefreshToken(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	acc, _, err := s.pool.EnsureFreshToken(r.Context(), id, true, 0)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": protocol.RedactError(err.Error())})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"message":    "登录凭证续期成功",
		"expires_at": acc.ExpiresAt,
	})
}

func (s *Server) handleAdminRefreshBalance(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	ov, err := s.pool.RefreshAccountContext(r.Context(), id, "manual")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": protocol.RedactError(err.Error())})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"message":  "套餐与积分余额已刷新",
		"overview": ov,
	})
}

func (s *Server) handleAdminRefreshAllBalances(w http.ResponseWriter, r *http.Request) {
	n := s.pool.RefreshAllBalances(r.Context(), "manual")
	writeJSON(w, http.StatusOK, map[string]any{
		"message": fmt.Sprintf("已完成巡检，成功刷新 %d 个账号的积分余额", n),
		"updated": n,
	})
}

func (s *Server) handleAdminTestAccount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	start := time.Now()
	ov, err := s.pool.RefreshAccountContext(r.Context(), id, "manual")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":         false,
			"latency_ms": time.Since(start).Milliseconds(),
			"error":      protocol.RedactError(err.Error()),
		})
		return
	}
	acc, _ := s.pool.GetByID(id)
	gw := s.pool.GatewayOriginFor(acc.SiteID, acc.Cred.GatewayOrigin, acc.Cred.AccessToken)
	client := s.pool.ControlClientFor(id, acc.SiteID, 15*time.Second)
	models, errM := protocol.FetchChatModesV2(r.Context(), client, acc.SiteID, gw, acc.Cred.AccessToken)
	if errM != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":         false,
			"latency_ms": time.Since(start).Milliseconds(),
			"error":      "账号状态正常，但模型目录探测失败: " + protocol.RedactError(errM.Error()),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"latency_ms":  time.Since(start).Milliseconds(),
		"site_id":     string(acc.SiteID),
		"plan_name":   ov.PlanName,
		"remaining":   ov.QuotaRemaining,
		"model_count": len(models),
		"message":     fmt.Sprintf("测活通过（%dms，%s 可用模型 %d 个）", time.Since(start).Milliseconds(), strings.ToUpper(string(acc.SiteID)), len(models)),
	})
}

func (s *Server) handleAdminAccountBalanceHistory(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	writeJSON(w, http.StatusOK, s.pool.BalanceHistorySplit(id, limit))
}

func (s *Server) handleAdminClearAccountBalanceHistory(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	cleared := s.pool.ClearBalanceHistory(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"message": fmt.Sprintf("已清空 %d 条积分变动记录", cleared),
		"cleared": cleared,
	})
}

func (s *Server) handleAdminSetAccountProxy(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Mode    string `json:"mode"`
		ProxyID string `json:"proxy_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "参数解析失败"})
		return
	}
	if err := s.proxies.SetAccountBinding(id, body.Mode, body.ProxyID); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "账号出口代理绑定已保存"})
}

func (s *Server) handleAdminExportAccounts(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	bundle, err := s.pool.ExportAccounts(body.IDs)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, bundle)
}

func (s *Server) handleAdminImportAccounts(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "读取导入内容失败"})
		return
	}
	conflict := r.URL.Query().Get("on_conflict")
	siteOverride := r.URL.Query().Get("site_id")
	payload := raw

	var wrapper struct {
		Payload    json.RawMessage `json:"payload"`
		Content    string          `json:"content"`
		OnConflict string          `json:"on_conflict"`
		SiteID     string          `json:"site_id"`
	}
	if json.Unmarshal(raw, &wrapper) == nil {
		if wrapper.OnConflict != "" {
			conflict = wrapper.OnConflict
		}
		if wrapper.SiteID != "" {
			siteOverride = wrapper.SiteID
		}
		if len(wrapper.Payload) > 0 && string(wrapper.Payload) != "null" {
			var asStr string
			if json.Unmarshal(wrapper.Payload, &asStr) == nil {
				payload = []byte(asStr)
			} else {
				payload = wrapper.Payload
			}
		} else if strings.TrimSpace(wrapper.Content) != "" {
			payload = []byte(wrapper.Content)
		}
	}

	var sid protocol.SiteID
	if parsed, ok := protocol.ParseSiteID(siteOverride); ok {
		sid = parsed
	}
	summary, err := s.pool.ImportAccounts(payload, accounts.ImportOptions{SiteID: sid, OnConflict: conflict})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if len(summary.ImportedIDs) > 0 {
		imported := append([]string(nil), summary.ImportedIDs...)
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			for _, id := range imported {
				_, _ = s.pool.RefreshAccountContext(bgCtx, id, "import")
			}
			_, _ = s.pool.SyncModels(bgCtx)
		}()
	}
	writeJSON(w, http.StatusOK, summary)
}

// ---- 模型与双区路由 ----

func (s *Server) handleAdminListModels(w http.ResponseWriter, _ *http.Request) {
	cfg := s.cfgMgr.Get()
	stats := s.pool.Stats()
	writeJSON(w, http.StatusOK, map[string]any{
		"models":          s.pool.Models(),
		"synced_at":       stats.ModelsSyncedAt,
		"prefix_mode":     cfg.Routing.PrefixMode,
		"disabled_models": cfg.Routing.DisabledModels,
		"aliases":         cfg.Routing.Aliases,
		"model_efforts":   cfg.Routing.ModelEfforts,
		"model_vision":    cfg.Routing.ModelVision,
	})
}

func (s *Server) handleAdminSyncModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.pool.SyncModels(r.Context())
	if err != nil && len(models) == 0 {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":  protocol.RedactError(err.Error()),
			"models": models,
		})
		return
	}
	stats := s.pool.Stats()
	writeJSON(w, http.StatusOK, map[string]any{
		"message": fmt.Sprintf("双区同步完成：国内 %d 个，国际 %d 个", stats.ModelsCN, stats.ModelsIntl),
		"models":  models,
	})
}

func (s *Server) handleAdminUpdateRouting(w http.ResponseWriter, r *http.Request) {
	var body config.RoutingConfig
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "路由配置解析失败"})
		return
	}
	cleanedAliases := make(map[string][]string)
	for k, targets := range body.Aliases {
		ak := strings.TrimSpace(k)
		if ak == "" {
			continue
		}
		var cleanTargets []string
		for _, t := range targets {
			if tt := strings.TrimSpace(t); tt != "" {
				cleanTargets = append(cleanTargets, tt)
			}
		}
		if len(cleanTargets) > 0 {
			cleanedAliases[ak] = cleanTargets
		}
	}
	var cleanedDisabled []string
	seenDis := map[string]bool{}
	for _, d := range body.DisabledModels {
		dd := strings.TrimSpace(d)
		if dd != "" && !seenDis[dd] {
			seenDis[dd] = true
			cleanedDisabled = append(cleanedDisabled, dd)
		}
	}
	var cleanedEfforts map[string]string
	if body.ModelEfforts != nil {
		cleanedEfforts = make(map[string]string)
		for k, v := range body.ModelEfforts {
			mk := strings.TrimSpace(k)
			if mk == "" {
				continue
			}
			mv := strings.TrimSpace(v)
			if mv == "" {
				continue // 留空表示恢复跟随上游默认
			}
			eff := protocol.NormalizeReasoningEffort(mv)
			if eff == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("不支持的思考档位 %q（允许值：none/minimal/low/medium/high/xhigh/max）", mv)})
				return
			}
			cleanedEfforts[mk] = eff
		}
	}
	var cleanedVision map[string]bool
	if body.ModelVision != nil {
		cleanedVision = make(map[string]bool)
		for k, v := range body.ModelVision {
			mk := strings.TrimSpace(k)
			if mk != "" {
				cleanedVision[mk] = v
			}
		}
	}
	if _, err := s.cfgMgr.Update(func(c *config.Config) error {
		if body.PrefixMode != "" {
			c.Routing.PrefixMode = body.PrefixMode
		}
		if body.DisabledModels != nil {
			c.Routing.DisabledModels = cleanedDisabled
		}
		if body.Aliases != nil {
			c.Routing.Aliases = cleanedAliases
		}
		if cleanedEfforts != nil {
			c.Routing.ModelEfforts = cleanedEfforts
		}
		if cleanedVision != nil {
			c.Routing.ModelVision = cleanedVision
		}
		return nil
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "模型路由配置已保存"})
}

// ---- 代理池管理 ----

func (s *Server) handleAdminListProxies(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"nodes":    s.proxies.ListNodes(),
		"settings": s.proxies.GetSettings(),
	})
}

func (s *Server) handleAdminAddProxy(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "参数解析失败"})
		return
	}
	node, err := s.proxies.AddNode(body.Name, body.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "代理节点已添加", "node": node})
}

func (s *Server) handleAdminBulkImportProxies(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "参数解析失败"})
		return
	}
	res := s.proxies.BulkImport(body.Text)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAdminUpdateProxy(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Name    *string `json:"name"`
		Enabled *bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "参数解析失败"})
		return
	}
	if err := s.proxies.UpdateNode(id, body.Name, body.Enabled); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "代理节点已更新"})
}

func (s *Server) handleAdminDeleteProxy(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.proxies.DeleteNode(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "代理节点已删除"})
}

func (s *Server) handleAdminCheckProxy(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	res, err := s.proxies.CheckNode(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAdminCheckAllProxies(w http.ResponseWriter, r *http.Request) {
	results := s.proxies.CheckAll(r.Context())
	healthy := 0
	for _, item := range results {
		if item.Healthy {
			healthy++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"message": fmt.Sprintf("批量测速完成：%d / %d 个节点可用", healthy, len(results)),
		"results": results,
	})
}

func (s *Server) handleAdminUpdateProxySettings(w http.ResponseWriter, r *http.Request) {
	var body proxypool.PoolSettings
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "参数解析失败"})
		return
	}
	if err := s.proxies.UpdateSettings(body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "双区默认出口策略已保存"})
}

// ---- 系统设置与日志 ----

func (s *Server) handleAdminGetSettings(w http.ResponseWriter, _ *http.Request) {
	cfg := s.cfgMgr.Get()
	writeJSON(w, http.StatusOK, map[string]any{
		"listen":    cfg.Listen,
		"log_level": cfg.LogLevel,
		"retry":     cfg.Retry,
		"upstream":  cfg.Upstream,
	})
}

func (s *Server) handleAdminUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		LogLevel *string                `json:"log_level"`
		Retry    *config.RetryConfig    `json:"retry"`
		Upstream *config.UpstreamConfig `json:"upstream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "设置参数解析失败"})
		return
	}
	updated, err := s.cfgMgr.Update(func(c *config.Config) error {
		if body.LogLevel != nil && strings.TrimSpace(*body.LogLevel) != "" {
			c.LogLevel = strings.ToLower(strings.TrimSpace(*body.LogLevel))
		}
		if body.Retry != nil {
			c.Retry = *body.Retry
		}
		if body.Upstream != nil {
			testCfg := *c
			testCfg.Upstream = *body.Upstream
			if errVal := testCfg.ValidateUpstreams(); errVal != nil {
				return errVal
			}
			c.Upstream = *body.Upstream
		}
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if s.logger != nil {
		s.logger.SetLevel(updated.LogLevel)
		s.logger.Info("Settings", "系统参数已更新并热生效")
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "系统设置已保存并热生效"})
}

func (s *Server) handleAdminGetLogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 200
	}
	level := r.URL.Query().Get("level")
	module := r.URL.Query().Get("module")
	var entries any = []any{}
	if s.logger != nil {
		entries = s.logger.Recent(limit, level, module)
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": entries})
}

func (s *Server) handleAdminClearLogs(w http.ResponseWriter, _ *http.Request) {
	if s.logger != nil {
		s.logger.Clear()
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "内存日志已清空"})
}

func (s *Server) handleAdminGetUpdate(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"current_version": "v" + config.Version,
			"latest_version":  "v" + config.Version,
			"has_update":      false,
			"enabled":         false,
		})
		return
	}
	st := s.updater.Check(r.Context(), false)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleAdminCheckUpdate(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"current_version": "v" + config.Version,
			"latest_version":  "v" + config.Version,
			"has_update":      false,
			"enabled":         false,
		})
		return
	}
	st := s.updater.Check(r.Context(), true)
	writeJSON(w, http.StatusOK, st)
}
