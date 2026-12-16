package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestStartBatCRLFNoBOM(t *testing.T) {
	path := filepath.Join("..", "..", "start.bat")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read start.bat: %v", err)
	}
	if len(data) == 0 {
		t.Fatalf("start.bat is empty")
	}
	// 严禁包含 UTF-8 BOM（cmd.exe 会把 BOM 解析为首行乱码命令）
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("start.bat must not start with UTF-8 BOM")
	}
	// 必须包含 Windows CRLF (\r\n)
	if !bytes.Contains(data, []byte("\r\n")) {
		t.Fatalf("start.bat must use Windows CRLF (\\r\\n) line endings")
	}
	// 严禁存在任何孤立的 LF (\n)
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' && (i == 0 || data[i-1] != '\r') {
			t.Fatalf("found bare LF (\\n) without preceding CR (\\r) at byte offset %d", i)
		}
	}
}

func TestDetectAndRecordRuntimeVersion(t *testing.T) {
	dir := t.TempDir()
	// First run: no prior version -> upgraded=false, writes 1.0.0
	up1, prev1 := detectAndRecordRuntimeVersion(dir, "1.0.0")
	if up1 || prev1 != "" {
		t.Fatalf("first run should not flag upgrade: up=%v prev=%q", up1, prev1)
	}
	// Same version: upgraded=false
	up2, prev2 := detectAndRecordRuntimeVersion(dir, "1.0.0")
	if up2 || prev2 != "" {
		t.Fatalf("same version should not flag upgrade: up=%v prev=%q", up2, prev2)
	}
	// Upgraded version: upgraded=true, prev="v1.0.0"
	up3, prev3 := detectAndRecordRuntimeVersion(dir, "1.1.0")
	if !up3 || prev3 != "v1.0.0" {
		t.Fatalf("expected upgrade from v1.0.0 -> 1.1.0, got up=%v prev=%q", up3, prev3)
	}
}
