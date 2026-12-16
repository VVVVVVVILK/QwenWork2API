package accounts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"qwenwork2api/internal/protocol"
)

const (
	ExportBundleFormat  = "qwenwork2api-accounts"
	ExportBundleVersion = 2
	ConflictSkip        = "skip"
	ConflictOverwrite   = "overwrite"
)

// ExportedAccount 表示导出包中的单个账号条目（含双区 site_id 并无损保留原始凭证 JSON）。
type ExportedAccount struct {
	FileName   string          `json:"file_name,omitempty"`
	SiteID     string          `json:"site_id,omitempty"`
	Label      string          `json:"label,omitempty"`
	Credential json.RawMessage `json:"credential"`
}

// AccountBundle 是批量导出的标准备份包格式。
type AccountBundle struct {
	Format     string            `json:"format"`
	Version    int               `json:"version"`
	ExportedAt string            `json:"exported_at"`
	Count      int               `json:"count"`
	Accounts   []ExportedAccount `json:"accounts"`
}

// ImportOptions 控制批量导入站点覆盖与冲突策略。
type ImportOptions struct {
	SiteID     protocol.SiteID // 非空时强制覆盖站点归属
	OnConflict string          // skip | overwrite
}

// ImportResultItem 记录单条导入明细。
type ImportResultItem struct {
	Index  int    `json:"index"`
	SiteID string `json:"site_id,omitempty"`
	Label  string `json:"label,omitempty"`
	Status string `json:"status"` // added | updated | skipped | failed
	ID     string `json:"id,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ImportSummary 汇总批量导入结果。
type ImportSummary struct {
	Total       int                `json:"total"`
	Added       int                `json:"added"`
	Updated     int                `json:"updated"`
	Skipped     int                `json:"skipped"`
	Failed      int                `json:"failed"`
	Items       []ImportResultItem `json:"items"`
	ImportedIDs []string           `json:"-"`
}

// NormalizeImportConflict 校验并归一化冲突策略。
func NormalizeImportConflict(v string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", ConflictSkip:
		return ConflictSkip, nil
	case ConflictOverwrite:
		return ConflictOverwrite, nil
	default:
		return "", fmt.Errorf("不支持的冲突策略: %s（可选 skip / overwrite）", v)
	}
}

// ExportAccounts 导出指定或全部账号的原始凭证备份包。
func (p *Pool) ExportAccounts(ids []string) (*AccountBundle, error) {
	selected := p.selectAccountsByID(ids)
	if len(selected) == 0 {
		return nil, errors.New("没有可导出的账号：账号池为空或指定 ID 不存在")
	}
	bundle := &AccountBundle{
		Format:     ExportBundleFormat,
		Version:    ExportBundleVersion,
		ExportedAt: time.Now().Format(time.RFC3339),
		Accounts:   make([]ExportedAccount, 0, len(selected)),
	}
	for _, acc := range selected {
		raw, err := os.ReadFile(acc.FilePath)
		if err != nil || !json.Valid(raw) {
			raw, err = acc.Cred.ToStorageJSON()
			if err != nil {
				continue
			}
		}
		bundle.Accounts = append(bundle.Accounts, ExportedAccount{
			FileName:   filepath.Base(acc.FilePath),
			SiteID:     string(acc.SiteID),
			Label:      acc.Cred.DisplayLabel(),
			Credential: json.RawMessage(bytes.TrimSpace(raw)),
		})
	}
	if len(bundle.Accounts) == 0 {
		return nil, errors.New("导出失败：未能读取任何有效凭证")
	}
	bundle.Count = len(bundle.Accounts)
	return bundle, nil
}

func (p *Pool) selectAccountsByID(ids []string) []Account {
	if len(ids) == 0 {
		return p.AllAccounts()
	}
	seen := make(map[string]bool, len(ids))
	out := make([]Account, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if acc, ok := p.GetByID(id); ok {
			out = append(out, *acc)
		}
	}
	return out
}

type importEntry struct {
	raw      []byte
	fileName string
	hintSite string
	errMsg   string
}

// ImportAccounts 批量导入账号凭证，兼容备份包、JSON 数组、单对象与 NDJSON 四种格式。
func (p *Pool) ImportAccounts(raw []byte, opts ImportOptions) (*ImportSummary, error) {
	entries, err := parseImportPayload(raw)
	if err != nil {
		return nil, err
	}
	conflict, err := NormalizeImportConflict(opts.OnConflict)
	if err != nil {
		return nil, err
	}

	summary := &ImportSummary{
		Total: len(entries),
		Items: make([]ImportResultItem, 0, len(entries)),
	}
	dir := p.AuthDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建凭证目录失败: %w", err)
	}

	seen := make(map[string]bool, len(entries))
	changed := false
	for i, ent := range entries {
		item := ImportResultItem{Index: i + 1}
		if ent.errMsg != "" {
			item.Status = "failed"
			item.Error = ent.errMsg
			summary.Failed++
			summary.Items = append(summary.Items, item)
			continue
		}
		cred, errParse := ParseCredentialJSON(ent.raw, ent.fileName)
		if errParse != nil {
			item.Status = "failed"
			item.Error = errParse.Error()
			summary.Failed++
			summary.Items = append(summary.Items, item)
			continue
		}
		if opts.SiteID != "" {
			cred.SiteID = protocol.NormalizeSiteID(string(opts.SiteID))
		} else if ent.hintSite != "" {
			if sid, ok := protocol.ParseSiteID(ent.hintSite); ok {
				cred.SiteID = sid
			}
		}

		fileName := resolveImportFileName(cred, ent.fileName)
		item.SiteID = string(cred.SiteID)
		item.Label = cred.DisplayLabel()
		item.ID = strings.TrimSuffix(fileName, filepath.Ext(fileName))

		if seen[fileName] {
			item.Status = "skipped"
			item.Error = "导入内容中存在重复条目"
			summary.Skipped++
			summary.Items = append(summary.Items, item)
			continue
		}

		fullPath := filepath.Join(dir, fileName)
		_, statErr := os.Stat(fullPath)
		if statErr == nil && conflict != ConflictOverwrite {
			item.Status = "skipped"
			item.Error = "已存在同名账号（选择覆盖更新可替换）"
			summary.Skipped++
			summary.Items = append(summary.Items, item)
			continue
		}

		merged, errM := MergeTokensLossless(ent.raw, cred)
		if errM != nil {
			merged, errM = cred.ToStorageJSON()
		}
		if errM != nil || writeFileAtomic(fullPath, merged) != nil {
			item.Status = "failed"
			if errM != nil {
				item.Error = errM.Error()
			} else {
				item.Error = "写入凭证文件失败"
			}
			summary.Failed++
			summary.Items = append(summary.Items, item)
			continue
		}
		seen[fileName] = true
		changed = true
		if statErr == nil {
			item.Status = "updated"
			summary.Updated++
		} else {
			item.Status = "added"
			summary.Added++
		}
		summary.ImportedIDs = append(summary.ImportedIDs, item.ID)
		summary.Items = append(summary.Items, item)
	}

	if changed {
		if err := p.SyncFromDisk(); err != nil {
			return summary, err
		}
	}
	return summary, nil
}

func resolveImportFileName(cred *Credential, fileName string) string {
	if fileName != "" {
		base := filepath.Base(strings.TrimSpace(fileName))
		if IsSupportedAuthFileName(base) {
			return base
		}
	}
	return BuildCredentialFileName(cred.SiteID, cred.UID, cred.AccessToken)
}

func parseImportPayload(raw []byte) ([]importEntry, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("导入内容为空")
	}
	if entries, ok := parseJSONEntries(trimmed); ok {
		if len(entries) == 0 {
			return nil, errors.New("导入内容不包含任何账号条目")
		}
		return entries, nil
	}
	entries, errND := parseNDJSON(trimmed)
	if errND != nil {
		return nil, errND
	}
	if len(entries) == 0 {
		return nil, errors.New("导入内容不是合法的 JSON 或 NDJSON")
	}
	return entries, nil
}

func parseJSONEntries(raw []byte) ([]importEntry, bool) {
	var asObj map[string]any
	if err := json.Unmarshal(raw, &asObj); err == nil {
		if arr, ok := asObj["accounts"].([]any); ok {
			entries := make([]importEntry, 0, len(arr))
			for _, item := range arr {
				entries = append(entries, entryFromAny(item))
			}
			return entries, true
		}
		return []importEntry{entryFromAny(asObj)}, true
	}
	var asArr []any
	if err := json.Unmarshal(raw, &asArr); err == nil {
		entries := make([]importEntry, 0, len(asArr))
		for _, item := range asArr {
			entries = append(entries, entryFromAny(item))
		}
		return entries, true
	}
	return nil, false
}

func entryFromAny(item any) importEntry {
	m, ok := item.(map[string]any)
	if !ok {
		return importEntry{errMsg: "条目不是 JSON 对象"}
	}
	return entryFromMap(m)
}

func entryFromMap(m map[string]any) importEntry {
	fileName := firstStringVal(m, "file_name", "fileName")
	hintSite := firstStringVal(m, "site_id", "siteId", "region")
	if !hasOuterToken(m) {
		for _, key := range []string{"credential", "raw", "content"} {
			v, ok := m[key]
			if !ok || v == nil {
				continue
			}
			switch val := v.(type) {
			case map[string]any:
				if b, err := json.Marshal(val); err == nil {
					return importEntry{raw: b, fileName: fileName, hintSite: hintSite}
				}
			case string:
				if s := strings.TrimSpace(val); s != "" {
					return importEntry{raw: []byte(s), fileName: fileName, hintSite: hintSite}
				}
			}
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return importEntry{errMsg: "条目序列化失败: " + err.Error()}
	}
	return importEntry{raw: b, fileName: fileName, hintSite: hintSite}
}

func hasOuterToken(m map[string]any) bool {
	for _, k := range []string{"access_token", "accessToken", "access", "token"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func parseNDJSON(raw []byte) ([]importEntry, error) {
	lines := bytes.Split(raw, []byte("\n"))
	entries := make([]importEntry, 0, len(lines))
	invalid := 0
	for i, line := range lines {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			invalid++
			entries = append(entries, importEntry{
				errMsg: fmt.Sprintf("第 %d 行不是合法 JSON: %v", i+1, err),
			})
			continue
		}
		entries = append(entries, entryFromMap(m))
	}
	if len(entries) == invalid && invalid > 0 {
		return nil, errors.New("导入内容不是合法的 JSON 或 NDJSON")
	}
	return entries, nil
}
