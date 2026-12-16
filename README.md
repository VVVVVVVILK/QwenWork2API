# QwenWork2API

<p align="center">
  <strong>简体中文</strong> | <a href="README.en.md">English</a>
</p>

`QwenWork2API` 是一款面向千问办公（QwenWork）国内版（CN）与国际版（Global）的多协议 AI 网关，内置双区多账号负载均衡池、会话令牌管理、思考档位控制、多模态识图覆盖、Token 消耗统计可视化看板、独立代理池与嵌入式单页 Web 控制台，支持 Windows / Linux / macOS 与 Android ARM64 全平台部署。

> **⚠️ 重要合规提示**：本项目仅限个人学习与技术研究使用，严禁用于任何商业售卖、API 转售、有偿代搭、公开或收费共享池，或任何违反上游平台服务条款与法律法规的用途。下载、编译或使用本项目即表示您已阅读并同意文末[免责声明](#免责声明)。

- **作者**：`VILK`
- **版本**：`v1.0.0`
- **许可证**：[MIT License](LICENSE)
- **技术栈**：Go 1.24+ 纯标准库（零第三方运行时依赖，`CGO_ENABLED=0`，单页 Web 控制台通过 `go:embed` 单文件内嵌）

---

## 核心特性

- **双区（国内 CN + 国际 Global）多账号池**
  - 内置国内版（`gateway.qwenwork.cn`）与国际版（`gateway.qwenwork.ai`）官方站点预设及网关来源白名单校验（仅允许官方域与 `*.vpc.qwenwork.cn/.ai`）。
  - 支持三种账号入池方式：**PKCE（`S256`）设备码授权登录**、**PAT 个人访问令牌换取**（`/api/v1/jobToken/exchange`）、**直接导入 Access / Refresh Token**（自动续期并补全身份）。
  - `auths/` 目录热扫描与无损 JSON 写回、15 分钟会话粘性、轮询负载均衡、积分耗尽/失效状态识别与请求级自动切号，以及实时套餐/每日·每月·长期积分余额监控与异动流水。
- **登录有效期管理与自动续期开关**
  - 账号级 `auto_renew` 开关（默认开启，100% 兼容已有凭证），控制台「登录有效期」列直观展示剩余时长并可一键切换 **自动续期 / 手动续期**；同时提供 **立即续期** 按钮。
  - 账号级互斥锁防止并发请求重复消耗一次性 `refresh_token`；后台调度器按开关仅对开启自动续期的账号提前续期。
- **多协议无缝互转与直通（`OpenAI Chat` / `OpenAI Responses` / `Anthropic Messages`）**
  - 统一对外暴露 `GET /v1/models`、`POST /v1/chat/completions`、`POST /v1/responses` 与 `POST /v1/messages`。
  - 根据目标模型的原生协议自动走高保真直通或双向转换，完整支持流式 SSE、非流式内部转流式聚合与 15 秒保活心跳、多模态图片输入、Tool Calling 与 Thinking 思考增量。
  - 内置会话令牌管理器（`SessionTokenManager`）：将非 UUID 会话键确定性映射为稳定 v5 UUID 以复用上游 Prompt Cache，到期前自动续签，遇 `401` 按凭据指纹精确失效并单次重试。
- **思考档位全链路控制与 `model@档位` 后缀选档**
  - 控制台模型页直接提供紧凑的「思考档位」下拉框（`routing.model_efforts`），支持按模型设置默认档位或选择 `none（关闭思考）`。
  - 严格遵循四层优先级：`模型名@<effort>` 后缀（如 `qwen3.8-max@xhigh`、`intl/claude-sonnet-4.5@none`） > 客户端请求体显式参数 > 控制台模型默认配置 > 上游目录默认档位，并按三协议格式精准注入上游。
- **动态模型目录与多模态识图覆盖**
  - 按区域实时同步模型目录（无活跃账号的区域不暴露假模型），自动识别上下文窗口、多模态识图、思考档位、促销标签与真实扣费倍率。
  - 支持 `routing.model_vision` 在控制台一键手动覆盖模型的识图标记，并同步反映到 `/v1/models` 的 `multimodal` 字段；网关对图片内容块始终原样透传/转换，绝不拦截。
- **Token 消耗统计可视化看板**
  - 三协议流式直通、跨协议转换与非流式全链路实时采集真实输入、输出与缓存命中 Token，原子持久化至 `data/token_usage.json`（本地保留近 90 天按日/按模型汇总与最近 200 条调用流水）。
  - 控制台内置零外部 CDN 的纯原生 SVG 交互看板：今日/昨日涨跌对比卡片、近 7/14/30 天堆叠趋势图与平滑总消耗折线、各模型占比环形图与表格三向联动高亮，以及明细查询与一键清空。
- **独立代理池与「一号一代理」**
  - 纯 Go 标准库支持 `http://`、`https://`、`socks5://`、`socks5h://` 代理协议，支持多行 URI、Base64 与 Clash YAML 批量导入、节点密码掩码展示与批量测速。
  - 默认双区直连，支持分别为 CN 与 Global 配置默认出口策略，也支持单账号独立绑定固定节点或登录时指定代理。
- **账号批量导入导出与独立安全鉴权**
  - 支持勾选或全量导出无损 JSON 备份包（带风险确认），批量导入兼容备份包、JSON 数组与 NDJSON（支持跳过/覆盖策略与缺省站点覆盖）。
  - 面板登录密码（加盐 SHA-256 哈希）与网关 API Key（`qw-` 前缀）彻底分离；上游错误自动裁剪并对令牌形态字段脱敏。
- **Android ARM64 原生支持**
  - 提供独立 Android ARM64 Release APK（内置纯 Go 编译核心、前台保活服务与系统/VPN Fake-IP DNS 兼容，默认监听 `127.0.0.1:8686`，数据隔离于 App 私有目录）。

---

## 快速启动

需要 **Go 1.24+** 环境（使用预编译发行包则无需安装 Go）。

### 方式一：Windows 一键启动脚本

双击或在终端运行根目录的 `start.bat`：

```bat
start.bat
```

### 方式二：命令行直接运行

```bash
# 运行全部单元测试
go test ./...

# 启动网关服务（首次启动自动创建默认 config.json，默认监听 0.0.0.0:8686）
go run ./cmd/qwenwork2api -config config.json
```

### 全平台单文件交叉编译（零外部依赖）

```bash
# Windows amd64
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o qwenwork2api.exe ./cmd/qwenwork2api

# Linux amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o qwenwork2api ./cmd/qwenwork2api

# Linux arm64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o qwenwork2api ./cmd/qwenwork2api

# macOS arm64
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o qwenwork2api ./cmd/qwenwork2api
```

启动后在浏览器打开 `http://127.0.0.1:8686`，按首次向导设置面板登录密码即可进入 Web 控制台，选择「国内版 CN」或「国际版 Global」添加账号。

---

## 配置与环境变量

配置模板见 [config.example.json](config.example.json)：

```json
{
  "listen": "0.0.0.0:8686",
  "panel_auth": {
    "password_hash": ""
  },
  "api_keys": [],
  "auth_dir": "./auths",
  "data_dir": "./data",
  "log_level": "info",
  "upstream": {
    "cn_gateway": "",
    "intl_gateway": ""
  },
  "retry": {
    "max_retries": 3,
    "base_backoff_ms": 500,
    "max_backoff_ms": 8000,
    "renew_lead_sec": 600,
    "refresh_lead_sec": 300,
    "balance_interval_min": 30,
    "model_sync_interval_min": 15
  },
  "routing": {
    "prefix_mode": "both",
    "disabled_models": [],
    "aliases": {},
    "model_efforts": {},
    "model_vision": {}
  }
}
```

- `listen`：监听地址，默认 `0.0.0.0:8686`。
- `panel_auth.password_hash`：控制台管理员密码哈希（由首次初始化向导自动生成，请勿手填明文）。
- `api_keys`：网关访问密钥列表（建议在控制台一键生成 `qw-` 密钥）；留空时免鉴权，创建后仅放行已启用的匹配密钥。
- `auth_dir` / `data_dir`：分别存储账号凭证与运行态数据（代理池、积分变动流水、90 天 Token 统计 `token_usage.json`）。
- `routing`：`prefix_mode` 支持 `both` / `bare` / `prefixed`；`aliases` 支持多目标轮询别名；`model_efforts` 配置各模型默认思考档位；`model_vision` 手动覆盖模型识图标记。

支持的环境变量：
- `QWENWORK_CN_GATEWAY`：覆盖国内版默认网关（仅允许官方域与 `*.vpc.qwenwork.cn/.ai` 白名单）
- `QWENWORK_INTL_GATEWAY`：覆盖国际版默认网关（同上白名单校验）
- `QWENWORK_DNS_SERVERS`：Android 端自定义 DNS 服务器列表（逗号分隔）

命令行参数：
- `-config <path>`：指定配置文件路径（默认 `config.json`）
- `-listen <addr>`：临时覆盖监听地址（例如 `127.0.0.1:8686`）

---

## API 调用示例

在控制台添加启用账号（如需鉴权则创建 `qw-` 密钥）后即可调用，模型 ID 以 `/v1/models` 实时返回为准：

### 1. 获取双区模型列表

```bash
curl http://127.0.0.1:8686/v1/models \
  -H "Authorization: Bearer qw-YOUR_API_KEY"
```

### 2. OpenAI Chat Completions（支持 `cn/`、`intl/` 前缀与 `model@xhigh` 思考档位后缀）

```bash
curl http://127.0.0.1:8686/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer qw-YOUR_API_KEY" \
  -d '{
    "model": "intl/qwen3.8-max@xhigh",
    "stream": true,
    "messages": [
      {"role": "user", "content": "请用 Go 写一个并发安全的环形缓冲区"}
    ]
  }'
```

### 3. OpenAI Responses API

```bash
curl http://127.0.0.1:8686/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer qw-YOUR_API_KEY" \
  -d '{
    "model": "intl/<模型ID>@high",
    "input": "用一句话介绍 Go 语言的并发模型"
  }'
```

### 4. Anthropic Messages API（兼容 Claude Code 等客户端）

```bash
export ANTHROPIC_BASE_URL="http://127.0.0.1:8686"
export ANTHROPIC_API_KEY="qw-YOUR_API_KEY"

curl http://127.0.0.1:8686/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: qw-YOUR_API_KEY" \
  -d '{
    "model": "intl/<模型ID>@xhigh",
    "max_tokens": 2048,
    "messages": [
      {"role": "user", "content": "你好"}
    ]
  }'
```

---

## 免责声明

1. **仅限个人学习与技术研究**：本项目（`QwenWork2API`）仅限个人学习、技术交流与协议互操作性研究使用，严禁将本项目（或其源码、编译产物、衍生服务）用于任何形式的商业售卖、API 转售、有偿代搭、公开或收费共享池，以及任何违反法律法规的用途。
2. **无官方关联与授权**：本项目为独立开发的开源技术工具，与千问办公（QwenWork）或任何其他上游平台、组织均无任何隶属、合作、授权或背书关系；涉及的产品名称、商标与服务权益均归其各自权利人所有。
3. **合规与风险自负**：通过第三方网关或非官方客户端接入上游接口可能违反上游平台的用户服务协议（ToS），并可能引发账号受限、额度清零、封禁及其他合规风险。使用者应在遵守当地法律法规及个人自用范围内谨慎评估并承担全部责任，项目作者不对任何直接或间接损失承担责任。
4. **使用即视为同意**：任何个人或组织在下载、克隆、编译、部署或使用本项目的任意部分时，即视为已充分阅读、理解并完全同意上述全部免责条款；如不同意，请立即停止使用并删除本项目全部文件。
