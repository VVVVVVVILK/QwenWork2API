package banner

import (
	"regexp"
	"strings"
	"testing"
)

var reANSI = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string {
	return reANSI.ReplaceAllString(s, "")
}

func TestRenderAlignmentAndAttribution(t *testing.T) {
	out := Render(Info{
		ListenAddr: "0.0.0.0:8686",
		Port:       "8686",
		ReadyCount: 3,
		ReadyCN:    2,
		ReadyIntl:  1,
		TotalCount: 5,
		Version:    "1.0.0",
	})
	plain := stripANSI(out)

	for idx, logoLine := range strings.Split(asciiLogo, "\n") {
		if !strings.Contains(plain, logoLine) {
			t.Fatalf("missing QWENWORK logo line %d", idx+1)
		}
	}
	if !strings.Contains(plain, "[ 系统状态 ] 已成功启动 | 开发者：VILK | 版本：v1.0.0") {
		t.Fatalf("missing status line with 开发者：VILK in:\n%s", plain)
	}

	var boxWidths []int
	for _, line := range strings.Split(plain, "\n") {
		if strings.HasPrefix(line, "┌") || strings.HasPrefix(line, "│") || strings.HasPrefix(line, "└") {
			w := displayWidth(line)
			boxWidths = append(boxWidths, w)
			if w < 72 {
				t.Fatalf("box line too narrow (%d < 72): %q", w, line)
			}
		}
	}
	if len(boxWidths) != 9 {
		t.Fatalf("expected 9 box lines, got %d", len(boxWidths))
	}
	wantWidth := boxWidths[0]
	for i, w := range boxWidths {
		if w != wantWidth {
			t.Fatalf("box line %d width mismatch: got %d, want %d\n%s", i, w, wantWidth, plain)
		}
	}

	for _, field := range []string{
		"运行模式：",
		"双区多账号轮询池（CN + Global）",
		"管理控制台：",
		"http://localhost:8686",
		"OpenAI 接口：",
		"http://localhost:8686/v1/chat/completions",
		"Responses：",
		"http://localhost:8686/v1/responses",
		"Anthropic：",
		"http://localhost:8686/v1/messages",
		"就绪账号：",
		"3 个（国内 2 / 国际 1）",
		"监听地址：",
		"0.0.0.0:8686",
	} {
		if !strings.Contains(plain, field) {
			t.Fatalf("missing expected banner field %q", field)
		}
	}
}
