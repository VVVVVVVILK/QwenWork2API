package proxypool

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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

func TestHTTPClientDoubleCheckedLockingAndProbeUserAgent(t *testing.T) {
	mgr := NewManager(t.TempDir(), nil)

	// 1. 并发首次获取同一 proxyURL+timeout 应返回完全相同的 *http.Client 实例
	const workers = 16
	clients := make([]*http.Client, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			clients[idx] = mgr.HTTPClientForProxyURL("", 15*time.Second)
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 1; i < workers; i++ {
		if clients[i] != clients[0] {
			t.Fatalf("double-checked locking failed: worker %d got distinct *http.Client", i)
		}
	}

	// 2. probeProxy 不得裸发 Go-http-client/1.1，应携带桌面端 UA
	var gotUA string
	var gotVersion string
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotVersion = r.Header.Get("X-QwenWork-Version")
		w.WriteHeader(http.StatusOK)
	}))
	defer proxySrv.Close()

	res := probeProxy(context.Background(), ProxyNode{
		ID:   "px_test",
		Name: "LocalHTTPProxy",
		URL:  proxySrv.URL,
	}, "http://gateway.qwenwork.cn/health", 5*time.Second)
	if !res.Healthy {
		t.Fatalf("expected probeProxy healthy, got %+v", res)
	}
	if gotUA == "" || strings.Contains(gotUA, "Go-http-client") || !strings.HasPrefix(gotUA, "qwenwork/") {
		t.Fatalf("probeProxy sent invalid User-Agent: %q", gotUA)
	}
	if gotVersion == "" {
		t.Fatalf("probeProxy missing X-QwenWork-Version header")
	}
}
