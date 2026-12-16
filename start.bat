@echo off
chcp 65001 >nul
setlocal
title QwenWork2API (by VILK)
cd /d "%~dp0"

if exist "qwenwork2api.exe" (
    echo [QwenWork2API] 正在启动本地网关服务...
    echo [QwenWork2API] 按 Ctrl+C 可优雅停止服务
    echo.
    qwenwork2api.exe -config config.json
    goto done
)

where go >nul 2>&1
if errorlevel 1 (
    echo [错误] 未找到 qwenwork2api.exe 且未检测到 Go 运行环境。
    goto done
)

echo [QwenWork2API] 正在通过 Go 源码启动本地调试服务...
go run ./cmd/qwenwork2api -config config.json

:done
echo.
echo [QwenWork2API] 服务已退出，按任意键关闭窗口...
pause >nul
