package banner

import (
	"fmt"
	"io"
	"strings"
	"unicode"
)

const (
	ansiGreen       = "\033[32m"
	ansiBrightGreen = "\033[92m"
	ansiBrightGold  = "\033[93m"
	ansiReset       = "\033[0m"
)

// 六行块状 Unicode ASCII Art LOGO：QWENWORK 2API。
const asciiLogo = `  ██████╗ ██╗    ██╗███████╗███╗   ██╗██╗    ██╗ ██████╗ ██████╗ ██╗  ██╗    ██████╗  █████╗ ██████╗ ██╗
 ██╔═══██╗██║    ██║██╔════╝████╗  ██║██║    ██║██╔═══██╗██╔══██╗██║ ██╔╝    ╚════██╗██╔══██╗██╔══██╗██║
 ██║   ██║██║ █╗ ██║█████╗  ██╔██╗ ██║██║ █╗ ██║██║   ██║██████╔╝█████╔╝      █████╔╝███████║██████╔╝██║
 ██║██╗██║██║███╗██║██╔══╝  ██║╚██╗██║██║███╗██║██║   ██║██╔══██╗██╔═██╗     ██╔═══╝ ██╔══██║██╔═══╝ ██║
 ╚██████╔╝╚███╔███╔╝███████╗██║ ╚████║╚███╔███╔╝╚██████╔╝██║  ██║██║  ██╗    ███████╗██║  ██║██║     ██║
  ╚═══╚═╝  ╚══╝╚══╝ ╚══════╝╚═╝  ╚═══╝ ╚══╝╚══╝  ╚═════╝ ╚═╝  ╚═╝╚═╝  ╚═╝    ╚══════╝╚═╝  ╚═╝╚═╝     ╚═╝`

// Info 描述启动横幅中展示的双区动态运行状态。
type Info struct {
	ListenAddr string
	Port       string
	ReadyCount int
	ReadyCN    int
	ReadyIntl  int
	TotalCount int
	Version    string
}

// Render 渲染完整的翠绿鎏金 ANSI 启动横幅文本。
func Render(info Info) string {
	port := strings.TrimSpace(info.Port)
	if port == "" {
		port = "8686"
	}
	ver := strings.TrimSpace(info.Version)
	if ver == "" {
		ver = "v1.0.0"
	} else if !strings.HasPrefix(strings.ToLower(ver), "v") {
		ver = "v" + ver
	}
	listen := strings.TrimSpace(info.ListenAddr)
	if listen == "" {
		listen = "0.0.0.0:" + port
	}

	readyTotal := info.ReadyCount
	if readyTotal == 0 && (info.ReadyCN > 0 || info.ReadyIntl > 0) {
		readyTotal = info.ReadyCN + info.ReadyIntl
	}

	rows := [][2]string{
		{"运行模式：", "双区多账号轮询池（CN + Global）"},
		{"管理控制台：", fmt.Sprintf("http://localhost:%s", port)},
		{"OpenAI 接口：", fmt.Sprintf("http://localhost:%s/v1/chat/completions", port)},
		{"Responses：", fmt.Sprintf("http://localhost:%s/v1/responses", port)},
		{"Anthropic：", fmt.Sprintf("http://localhost:%s/v1/messages", port)},
		{"就绪账号：", fmt.Sprintf("%d 个（国内 %d / 国际 %d）", readyTotal, info.ReadyCN, info.ReadyIntl)},
		{"监听地址：", listen},
	}

	const labelColWidth = 14
	innerWidth := 70
	formatted := make([]string, 0, len(rows))
	for _, r := range rows {
		line := "  " + padRightDisplay(r[0], labelColWidth) + r[1]
		if w := displayWidth(line) + 2; w > innerWidth {
			innerWidth = w
		}
		formatted = append(formatted, line)
	}

	var b strings.Builder
	b.WriteString("\n")
	for i, line := range strings.Split(asciiLogo, "\n") {
		if i > 0 {
			b.WriteString("\n")
		}
		runes := []rune(line)
		const splitAt = 74
		if len(runes) > splitAt {
			b.WriteString(ansiBrightGreen)
			b.WriteString(string(runes[:splitAt]))
			b.WriteString(ansiBrightGold)
			b.WriteString(string(runes[splitAt:]))
		} else {
			b.WriteString(ansiBrightGreen)
			b.WriteString(line)
		}
	}
	b.WriteString("\n\n")

	b.WriteString(ansiGreen)
	b.WriteString("┌")
	b.WriteString(strings.Repeat("─", innerWidth))
	b.WriteString("┐\n")
	for _, line := range formatted {
		b.WriteString("│")
		b.WriteString(padRightDisplay(line, innerWidth))
		b.WriteString("│\n")
	}
	b.WriteString("└")
	b.WriteString(strings.Repeat("─", innerWidth))
	b.WriteString("┘\n\n")

	b.WriteString(ansiBrightGreen)
	b.WriteString("[ 系统状态 ] ")
	b.WriteString(ansiBrightGold)
	b.WriteString(fmt.Sprintf("已成功启动 | 开发者：VILK | 版本：%s", ver))
	b.WriteString(ansiReset)
	b.WriteString("\n")
	return b.String()
}

// Print 开启终端 ANSI 支持并将启动横幅打印至目标输出流。
func Print(w io.Writer, info Info) {
	EnableANSI()
	_, _ = io.WriteString(w, Render(info))
}

// displayWidth 估算字符串在等宽终端中的显示列数（中日韩全角字符与全角标点按 2 列计算）。
func displayWidth(s string) int {
	width := 0
	for _, r := range s {
		if isWideRune(r) {
			width += 2
		} else {
			width++
		}
	}
	return width
}

func padRightDisplay(s string, targetWidth int) string {
	w := displayWidth(s)
	if w >= targetWidth {
		return s
	}
	return s + strings.Repeat(" ", targetWidth-w)
}

func isWideRune(r rune) bool {
	if r < 0x1100 {
		return false
	}
	if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
		return true
	}
	switch {
	case r >= 0x3000 && r <= 0x303F:
		return true
	case r >= 0xFF00 && r <= 0xFF60:
		return true
	case r >= 0xFFE0 && r <= 0xFFE6:
		return true
	}
	return false
}
