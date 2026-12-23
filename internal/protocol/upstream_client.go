package protocol

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
)

const (
	MaasAnthropicPath       = "/v1/messages"
	MaasOpenAIChatPath      = "/v1/chat/completions"
	MaasOpenAIResponsesPath = "/v1/responses"
)

// EndpointPathForProtocol 返回模型原生协议对应的 MaaS 上游路径。
func EndpointPathForProtocol(p APIProtocol) string {
	switch p {
	case ProtocolAnthropic:
		return MaasAnthropicPath
	case ProtocolOpenAIResponses:
		return MaasOpenAIResponsesPath
	default:
		return MaasOpenAIChatPath
	}
}

// SendUpstreamRequest 使用会话令牌管理器向上游原生协议端点发起请求：
// - 自动签发或续签会话级短效令牌与上游端点地址
// - 注入 ai-sdk User-Agent、可选 x-session-id 与协议特定头（如 anthropic-version）；严禁向 MaaS 添加 x-mm-* 归因头
// - 遇到 HTTP 401 时按凭据指纹精确失效旧会话令牌并自动重试一次
func SendUpstreamRequest(
	ctx context.Context,
	controlClient *http.Client,
	streamClient *http.Client,
	sessionMgr *SessionTokenManager,
	host HostTokenInfo,
	sessionID string,
	targetProto APIProtocol,
	body []byte,
	accept string,
) (*http.Response, error) {
	if streamClient == nil {
		streamClient = &http.Client{}
	}
	if controlClient == nil {
		controlClient = streamClient
	}
	path := EndpointPathForProtocol(targetProto)
	extraHeaders := map[string]string{}
	if targetProto == ProtocolAnthropic {
		extraHeaders["anthropic-version"] = AnthropicVersionHeader
	}

	var rejectedCredID string
	for attempt := 0; attempt < 2; attempt++ {
		cred, err := sessionMgr.Acquire(ctx, controlClient, host, sessionID, rejectedCredID)
		if err != nil {
			return nil, err
		}
		targetURL := strings.TrimRight(cred.BaseURL, "/") + path
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header = BuildMaasRequestHeaders(cred.AccessToken, cred.SessionID, accept, extraHeaders)

		resp, err := streamClient.Do(req)
		if err != nil {
			return nil, &UpstreamError{
				StatusCode: http.StatusBadGateway,
				Kind:       ErrorKindNetwork,
				Message:    RedactError("MaaS 上游连接失败: " + err.Error()),
			}
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			rejectedCredID = cred.CredentialID
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			return nil, ClassifyFailure(resp.StatusCode, string(rawErr), resp.Header.Get("Retry-After"))
		}
		return resp, nil
	}
	return nil, &UpstreamError{
		StatusCode: http.StatusUnauthorized,
		Kind:       ErrorKindAuth,
		Message:    "MaaS 令牌校验失败",
	}
}
