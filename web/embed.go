package web

import _ "embed"

// IndexHTML 内嵌单页响应式 Web 控制台。
//
//go:embed index.html
var IndexHTML []byte
