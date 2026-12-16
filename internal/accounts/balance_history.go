package accounts

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	maxBalanceRecordsPerQueue = 300
	abnormalDropMinAmount     = 500.0
	abnormalDropAvgPerCall    = 200.0
)

// 积分变动归因类型。
const (
	BalanceChangePlanRefresh    = "plan_refresh"    // 套餐周期刷新 / 官方发放
	BalanceChangeGatewayUsage   = "gateway_usage"   // 网关对话调用消耗
	BalanceChangeExternalDeduct = "external_deduct" // 无调用扣减 / 外部端消费 / 过期
)

// BalanceChangeRecord 记录单次账号积分变动的审计明细。
type BalanceChangeRecord struct {
	Seq           int64   `json:"seq,omitempty"`
	Time          string  `json:"time"`
	AccountID     string  `json:"account_id"`
	AccountLabel  string  `json:"account_label"`
	SiteID        string  `json:"site_id,omitempty"`
	Before        float64 `json:"before"`
	After         float64 `json:"after"`
	Delta         float64 `json:"delta"`
	ChangeType    string  `json:"change_type"`
	ChangeLabel   string  `json:"change_label"`
	Trigger       string  `json:"trigger"`
	IntervalCalls int64   `json:"interval_calls"`
	Note          string  `json:"note"`
}

// BalanceHistorySplit 表示拆分后的双队列积分变动明细（调用消耗 vs 套餐发放/异常变动）。
type BalanceHistorySplit struct {
	Usage         []BalanceChangeRecord `json:"usage_history"`
	Events        []BalanceChangeRecord `json:"event_history"`
	UsageCount    int                   `json:"usage_count"`
	EventCount    int                   `json:"event_count"`
	AbnormalCount int                   `json:"abnormal_count"`
}

// BalanceSnapshot 持久化账号最近一次观测到的剩余积分基准。
type BalanceSnapshot struct {
	Remaining float64 `json:"remaining"`
	Total     float64 `json:"total"`
	Used      float64 `json:"used"`
	UpdatedAt string  `json:"updated_at,omitempty"`
}

type balanceHistoryDisk struct {
	Snapshots    map[string]BalanceSnapshot       `json:"snapshots"`
	UsageRecords map[string][]BalanceChangeRecord `json:"usage_records"`
	EventRecords map[string][]BalanceChangeRecord `json:"event_records"`
}

func (p *Pool) balanceHistoryPath() string {
	dataDir := "./data"
	if p.cfgMgr != nil {
		if d := strings.TrimSpace(p.cfgMgr.Get().DataDir); d != "" {
			dataDir = d
		}
	}
	return filepath.Join(dataDir, "balance_history.json")
}

func roundBalance2(v float64) float64 {
	return math.Round(v*100) / 100
}

func formatBalanceNum(v float64) string {
	r := roundBalance2(v)
	if math.Abs(r-math.Round(r)) < 0.005 {
		return fmt.Sprintf("%.0f", r)
	}
	return fmt.Sprintf("%.2f", r)
}

func classifyBalanceChange(delta float64, intervalCalls int64) (changeType, changeLabel, note string) {
	if delta > 0 {
		return BalanceChangePlanRefresh, "套餐周期重置 / 额度发放",
			fmt.Sprintf("剩余积分增加 +%s（套餐周期刷新或平台赠送发放）", formatBalanceNum(delta))
	}
	drop := -delta
	if intervalCalls <= 0 {
		return BalanceChangeExternalDeduct, "无调用扣减（其他端消费 / 额度回收）",
			"距上次刷新期间本网关零调用，积分减少可能来自其他端消费或平台额度调整"
	}
	avgPerCall := drop / float64(intervalCalls)
	if drop >= abnormalDropMinAmount && avgPerCall >= abnormalDropAvgPerCall {
		return BalanceChangeExternalDeduct, "异常大额扣减（疑似过期 / 其他端消费）",
			fmt.Sprintf("期间本网关仅调用 %d 次却扣减 %s 积分，疑似额度过期或其他端消费", intervalCalls, formatBalanceNum(drop))
	}
	label := fmt.Sprintf("对话调用消耗（期间 %d 次请求）", intervalCalls)
	return BalanceChangeGatewayUsage, label,
		fmt.Sprintf("对话调用消耗（期间共 %d 次请求，扣减 %s 积分）", intervalCalls, formatBalanceNum(drop))
}

func (p *Pool) ensureBalanceMapsLocked() {
	if p.balanceSnapshots == nil {
		p.balanceSnapshots = make(map[string]BalanceSnapshot)
	}
	if p.balanceUsage == nil {
		p.balanceUsage = make(map[string][]BalanceChangeRecord)
	}
	if p.balanceEvents == nil {
		p.balanceEvents = make(map[string][]BalanceChangeRecord)
	}
}

func (p *Pool) loadBalanceHistoryLocked() {
	p.ensureBalanceMapsLocked()
	path := p.balanceHistoryPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var disk balanceHistoryDisk
	if err := json.Unmarshal(raw, &disk); err != nil {
		bakPath := fmt.Sprintf("%s.corrupt-%s.bak", path, time.Now().Format("20060102-150405"))
		_ = os.Rename(path, bakPath)
		if p.logger != nil {
			p.logger.Warn("Accounts", "积分流水缓存损坏或格式不兼容，已备份至 %s 并自动重建: %v", filepath.Base(bakPath), err)
		}
		_ = p.saveBalanceHistoryLocked()
		return
	}
	if disk.Snapshots != nil {
		p.balanceSnapshots = disk.Snapshots
	}
	for id, list := range disk.UsageRecords {
		p.balanceUsage[id] = trimBalanceQueue(append([]BalanceChangeRecord(nil), list...))
		for _, r := range list {
			if r.Seq > p.balanceSeq {
				p.balanceSeq = r.Seq
			}
		}
	}
	for id, list := range disk.EventRecords {
		p.balanceEvents[id] = trimBalanceQueue(append([]BalanceChangeRecord(nil), list...))
		for _, r := range list {
			if r.Seq > p.balanceSeq {
				p.balanceSeq = r.Seq
			}
		}
	}
	for id, snap := range p.balanceSnapshots {
		if acc, ok := p.items[id]; ok {
			acc.QuotaRemaining = snap.Remaining
			acc.QuotaTotal = snap.Total
			acc.QuotaUsed = snap.Used
			acc.QuotaKnown = true
			if snap.UpdatedAt != "" {
				if t, errT := time.Parse("2006-01-02 15:04:05", snap.UpdatedAt); errT == nil {
					acc.QuotaAt = t
				}
			}
			acc.LastBalanceReqs = acc.TotalRequests
		}
	}
}

func (p *Pool) saveBalanceHistoryLocked() error {
	p.ensureBalanceMapsLocked()
	disk := balanceHistoryDisk{
		Snapshots:    p.balanceSnapshots,
		UsageRecords: p.balanceUsage,
		EventRecords: p.balanceEvents,
	}
	b, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p.balanceHistoryPath(), append(b, '\n'))
}

func (p *Pool) applyBalanceUpdateLocked(acc *Account, total, used, remaining float64, exceeded bool, trigger string) {
	if acc == nil {
		return
	}
	p.ensureBalanceMapsLocked()

	now := time.Now()
	nowStr := now.Format("2006-01-02 15:04:05")
	if strings.TrimSpace(trigger) == "" {
		trigger = "manual"
	}

	hadPrev := acc.QuotaKnown
	prevRem := acc.QuotaRemaining
	if !hadPrev {
		if snap, ok := p.balanceSnapshots[acc.ID]; ok {
			hadPrev = true
			prevRem = snap.Remaining
		}
	}

	intervalCalls := acc.TotalRequests - acc.LastBalanceReqs
	if intervalCalls < 0 {
		intervalCalls = 0
	}

	acc.QuotaTotal = roundBalance2(total)
	acc.QuotaUsed = roundBalance2(used)
	acc.QuotaRemaining = roundBalance2(remaining)
	acc.QuotaExceeded = exceeded
	acc.QuotaKnown = true
	acc.QuotaAt = now
	acc.LastBalanceReqs = acc.TotalRequests

	p.balanceSnapshots[acc.ID] = BalanceSnapshot{
		Remaining: acc.QuotaRemaining,
		Total:     acc.QuotaTotal,
		Used:      acc.QuotaUsed,
		UpdatedAt: nowStr,
	}

	if hadPrev {
		delta := roundBalance2(remaining - prevRem)
		if math.Abs(delta) >= 0.005 {
			cType, cLabel, note := classifyBalanceChange(delta, intervalCalls)
			p.balanceSeq++
			rec := BalanceChangeRecord{
				Seq:           p.balanceSeq,
				Time:          nowStr,
				AccountID:     acc.ID,
				AccountLabel:  acc.Cred.DisplayLabel(),
				SiteID:        string(acc.SiteID),
				Before:        roundBalance2(prevRem),
				After:         roundBalance2(remaining),
				Delta:         delta,
				ChangeType:    cType,
				ChangeLabel:   cLabel,
				Trigger:       strings.ToLower(strings.TrimSpace(trigger)),
				IntervalCalls: intervalCalls,
				Note:          note,
			}
			if cType == BalanceChangeGatewayUsage {
				p.balanceUsage[acc.ID] = trimBalanceQueue(append([]BalanceChangeRecord{rec}, p.balanceUsage[acc.ID]...))
			} else {
				p.balanceEvents[acc.ID] = trimBalanceQueue(append([]BalanceChangeRecord{rec}, p.balanceEvents[acc.ID]...))
			}
		}
	}

	_ = p.saveBalanceHistoryLocked()
}

func (p *Pool) deleteBalanceHistoryLocked(accountID string) {
	changed := false
	if _, ok := p.balanceSnapshots[accountID]; ok {
		delete(p.balanceSnapshots, accountID)
		changed = true
	}
	if _, ok := p.balanceUsage[accountID]; ok {
		delete(p.balanceUsage, accountID)
		changed = true
	}
	if _, ok := p.balanceEvents[accountID]; ok {
		delete(p.balanceEvents, accountID)
		changed = true
	}
	if changed {
		_ = p.saveBalanceHistoryLocked()
	}
}

// BalanceHistorySplit 返回拆分后的双队列积分变动流水。
func (p *Pool) BalanceHistorySplit(accountID string, limit int) BalanceHistorySplit {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if limit <= 0 || limit > maxBalanceRecordsPerQueue {
		limit = maxBalanceRecordsPerQueue
	}
	id := strings.TrimSpace(accountID)
	var usage, events []BalanceChangeRecord
	if id != "" {
		usage = copyRecordsWithLimit(p.balanceUsage[id], limit)
		events = copyRecordsWithLimit(p.balanceEvents[id], limit)
	} else {
		usage = mergeQueuesSorted(p.balanceUsage, limit)
		events = mergeQueuesSorted(p.balanceEvents, limit)
	}
	abnormal := 0
	for _, r := range events {
		if r.ChangeType == BalanceChangeExternalDeduct {
			abnormal++
		}
	}
	return BalanceHistorySplit{
		Usage:         usage,
		Events:        events,
		UsageCount:    len(usage),
		EventCount:    len(events),
		AbnormalCount: abnormal,
	}
}

// ClearBalanceHistory 清空指定账号的积分变动流水（保留最新剩余积分基准）。
func (p *Pool) ClearBalanceHistory(accountID string) int {
	id := strings.TrimSpace(accountID)
	if id == "" {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ensureBalanceMapsLocked()
	cleared := len(p.balanceUsage[id]) + len(p.balanceEvents[id])
	delete(p.balanceUsage, id)
	delete(p.balanceEvents, id)
	if cleared > 0 {
		_ = p.saveBalanceHistoryLocked()
	}
	return cleared
}

func trimBalanceQueue(list []BalanceChangeRecord) []BalanceChangeRecord {
	if len(list) > maxBalanceRecordsPerQueue {
		return list[:maxBalanceRecordsPerQueue]
	}
	return list
}

func copyRecordsWithLimit(src []BalanceChangeRecord, limit int) []BalanceChangeRecord {
	if len(src) == 0 {
		return []BalanceChangeRecord{}
	}
	if limit > 0 && len(src) > limit {
		src = src[:limit]
	}
	out := make([]BalanceChangeRecord, len(src))
	copy(out, src)
	return out
}

func sortBalanceRecordsDesc(list []BalanceChangeRecord) {
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Time != list[j].Time {
			return list[i].Time > list[j].Time
		}
		return list[i].Seq > list[j].Seq
	})
}

func mergeQueuesSorted(m map[string][]BalanceChangeRecord, limit int) []BalanceChangeRecord {
	merged := make([]BalanceChangeRecord, 0, 64)
	for _, list := range m {
		merged = append(merged, list...)
	}
	sortBalanceRecordsDesc(merged)
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}
