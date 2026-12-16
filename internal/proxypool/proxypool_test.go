package proxypool

import (
	"encoding/base64"
	"testing"
)

func TestBulkImportMaskingAndAccountBinding(t *testing.T) {
	mgr := NewManager(t.TempDir(), nil)

	// 1. 多行 URI + 密码掩码 + 不支持协议反馈
	raw := "http://alice:secret123@127.0.0.1:7890#节点A\nsocks5://127.0.0.1:1080#节点B\nvmess://unsupported\n"
	res := mgr.BulkImport(raw)
	if res.Added != 2 || res.Failed != 1 {
		t.Fatalf("unexpected bulk import result: %+v", res)
	}
	nodes := mgr.ListNodes()
	if len(nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %d", len(nodes))
	}
	if nodes[0].MaskedURL != "http://alice:***@127.0.0.1:7890" || !nodes[0].HasPassword {
		t.Fatalf("password masking failed: %+v", nodes[0])
	}

	// 2. 默认策略为直连
	if got := mgr.ResolveForAccount("acc-1"); got.Mode != StrategyDirect {
		t.Fatalf("default mode must be direct, got %+v", got)
	}

	// 3. 一号一代理固定绑定与删除节点自动解绑
	if err := mgr.SetAccountBinding("acc-1", BindFixed, nodes[0].ID); err != nil {
		t.Fatalf("SetAccountBinding failed: %v", err)
	}
	if got := mgr.ResolveForAccount("acc-1"); got.ProxyID != nodes[0].ID {
		t.Fatalf("expected fixed node %s, got %+v", nodes[0].ID, got)
	}
	if err := mgr.DeleteNode(nodes[0].ID); err != nil {
		t.Fatalf("DeleteNode failed: %v", err)
	}
	if got := mgr.ResolveForAccount("acc-1"); got.Mode != StrategyDirect {
		t.Fatalf("deleting bound node should fallback to direct, got %+v", got)
	}

	// 4. Base64 + Clash YAML 解析
	yamlDoc := "proxies:\n  - name: ClashSocks\n    type: socks5\n    server: 127.0.0.1\n    port: 1081\n"
	b64 := base64.StdEncoding.EncodeToString([]byte(yamlDoc))
	resB64 := mgr.BulkImport(b64)
	if resB64.Added != 1 {
		t.Fatalf("expected 1 node from base64 clash yaml, got %+v", resB64)
	}
}
