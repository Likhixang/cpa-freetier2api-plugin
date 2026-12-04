package raccoon

// 本文件定义小浣熊的上游端点与请求头，并实现 chat-completions 转发。
//
// 协议依据：aimod-cc/Agent2API（v1.1.0 桌面客户端抓包与实测），Issue #24 指定为实现参考。
//
// 上游就是 OpenAI 形状：请求体原样转发（model 由适配器保证是目录内规范
// id），返回 OpenAI JSON / SSE，插件原样透传。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

// 上游基址（可被配置覆盖）。
const (
	DefaultLLMBase    = "https://xiaohuanxiong.com/api/web/llm/v2"
	DefaultAuthBase   = "https://xiaohuanxiong.com/api/web/auth/v1"
	DefaultPointsBase = "https://xiaohuanxiong.com/api/web/points/v1"
	DefaultOrigin     = "https://xiaohuanxiong.com"
)

// 业务路径（分别挂在对应域下）。
const (
	ChatPath        = "/chat/completions"
	CatalogPath     = "/model_catalog"
	RefreshPath     = "/refresh"
	LoginCodePath   = "/login_with_authorization_code"
	BalancePath     = "/balance"
	UserInfoPath    = "/user_info"
	EntitlementPath = "/entitlement_info"
	PointsGrantPath = "/login/points/grant"
	PointsBillsPath = "/bills"
	DesktopBasePath = "/api/web/desktop/v1"
	AuthorizePath   = "/code/authorize"
	// DefaultConfigName 是上游默认对话模型（v1.1.0 时期抓包的目录
	// default_model；模型 id 与客户端版本无关，之后未变）。
	DefaultConfigName = "raccoon-8c4485"
	// DefaultClientVersion 是出站 x-client-version 头的内置值。
	//
	// 版本来自 https://xiaohuanxiong.com/download/catalog 的 Windows 桌面发布。
	// 保留现有请求头的 v 前缀；下载元数据不证明请求头格式，仍需以真实流量校准。
	//
	// 登录奖励域另有 grantClientVersion，不复用此值，原因见那里的说明。
	DefaultClientVersion = "v1.2.7"
)

// chatHTTPTimeout 是非流式对话的上限。
const chatHTTPTimeout = 10 * time.Minute

// BaseURL 归一化基址：override 优先（末尾无斜杠），否则默认值。
func BaseURL(override, fallback string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(override), "/")
	if trimmed != "" {
		return trimmed
	}
	return fallback
}

// ApplyClientHeaders 写入小浣熊桌面客户端识别头（抓包实测：上游按客户端
// 渠道做风控，带上最贴近真实流量）。
//
// 名称 / 平台 / 渠道三个头是抓包值；版本见 DefaultClientVersion 的说明
// ——那个值没有抓包支撑，只是与登录奖励域对齐。
func ApplyClientHeaders(req *http.Request) {
	req.Header.Set("x-client-name", "@raccoon/office-desktop")
	req.Header.Set("x-client-platform", "desktop-windows-x64")
	req.Header.Set("x-client-version", DefaultClientVersion)
	req.Header.Set("x-client-channel", "official")
}

// grantClientPlatform 是登录奖励接口要求的平台枚举值。
//
// 参考实现依据桌面主进程 desktopDeviceIdentity.js：win32 → desktop-windows。
// 该端点**要求**这个头，猜成 desktop-windows-x64 会被拒。
const grantClientPlatform = "desktop-windows"

// grantClientVersion 是登录奖励接口使用的客户端版本（带 v 前缀）。
//
// 刻意独立声明，不复用 DefaultClientVersion：两个域的版本值都**没有抓包
// 支撑**，复用会把「它们本来就该一致」变成循环论证——拿一个没依据的值去
// 证明另一个没依据的值。分开写之后，哪个域日后抓到真实流量就改哪个，另一
// 个不受影响。
//
// 当前跟进官方下载目录的 1.2.7，保留既有 v 前缀；不是新版本抓包结论。
const grantClientVersion = "v1.2.7"

// ApplyGrantHeaders 写入登录奖励接口的客户端识别头。
//
// 与 ApplyClientHeaders 刻意分开：两个端点要的平台枚举不同（对话域
// desktop-windows-x64 来自抓包，登录域必须是 desktop-windows，猜成 -x64
// 会被拒），版本也各读各的常量（grantClientVersion，理由见上）。个人账号的
// X-Org-Code 为空串，但该头必须存在（上游总是发送）。
func ApplyGrantHeaders(req *http.Request, token, orgCode, deviceID string) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Org-Code", strings.TrimSpace(orgCode))
	req.Header.Set("X-Raccoon-Language", "zh")
	req.Header.Set("X-Client-Platform", grantClientPlatform)
	req.Header.Set("X-Client-Version", grantClientVersion)
	if trimmed := strings.TrimSpace(deviceID); trimmed != "" {
		req.Header.Set("X-Client-Device-ID", trimmed)
	}
	if trimmed := strings.TrimSpace(token); trimmed != "" {
		req.Header.Set("Authorization", "Bearer "+trimmed)
	}
}

// ApplyChatHeaders 写入 chat 请求所需的全部头。
func ApplyChatHeaders(req *http.Request, token string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Accept-Encoding", "identity")
	ApplyClientHeaders(req)
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
}

// ApplyAPIHeaders 写入鉴权 / 积分域 JSON 请求的头（Accept + 客户端识别 + Bearer）。
func ApplyAPIHeaders(req *http.Request, token string) {
	req.Header.Set("Accept", "application/json")
	ApplyClientHeaders(req)
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
}

// ChatRequest 是一次对话转发的输入。
type ChatRequest struct {
	// Token 是出站凭证（JWT access token）。
	Token string
	// Body 是宿主翻译好的 chat-completions 请求体。
	Body []byte
}

// Chat 执行一次非流式对话，返回上游的完整响应体。
func Chat(ctx context.Context, llmBase string, req ChatRequest) ([]byte, error) {
	resp, errDo := doChat(ctx, llmBase, req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() { _ = resp.Body.Close() }()

	body, errRead := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if errRead != nil {
		return nil, &core.Failure{Status: resp.StatusCode, Msg: "read chat response: " + errRead.Error(), Kind: core.FailureKindTransient}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, Classify(resp.StatusCode, string(body))
	}
	// 业务信封（{"code","message"}）：code != 0 按业务错误处理。
	if code, message, ok := envelopeError(body); ok {
		return nil, ClassifyBusiness(resp.StatusCode, code, message)
	}
	return body, nil
}

// ChatStream 执行一次流式对话，返回上游响应体（调用方负责关闭）。
func ChatStream(ctx context.Context, llmBase string, req ChatRequest) (*http.Response, error) {
	endpoint := llmBase + ChatPath
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(req.Body))
	if errReq != nil {
		return nil, fmt.Errorf("build chat stream request: %w", errReq)
	}
	ApplyChatHeaders(httpReq, req.Token)

	resp, errDo := hostbridge.StreamClient(ctx, 0).Do(httpReq)
	if errDo != nil {
		return nil, &core.Failure{Msg: "chat stream: " + errDo.Error(), Kind: core.FailureKindTransient}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, Classify(resp.StatusCode, string(payload))
	}
	return resp, nil
}

// doChat 发起一次非流式对话请求。
func doChat(ctx context.Context, llmBase string, req ChatRequest) (*http.Response, error) {
	endpoint := llmBase + ChatPath
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(req.Body))
	if errReq != nil {
		return nil, fmt.Errorf("build chat request: %w", errReq)
	}
	ApplyChatHeaders(httpReq, req.Token)

	resp, errDo := hostbridge.Client(ctx, chatHTTPTimeout).Do(httpReq)
	if errDo != nil {
		return nil, &core.Failure{Msg: "chat: " + errDo.Error(), Kind: core.FailureKindTransient}
	}
	return resp, nil
}

// envelopeError 检查业务信封 {"code","message"}：code 存在且非 0 时返回 (code, message, true)。
func envelopeError(body []byte) (int64, string, bool) {
	var probe struct {
		Code    *int64 `json:"code"`
		Message string `json:"message"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return 0, "", false
	}
	if probe.Code == nil || *probe.Code == 0 {
		return 0, "", false
	}
	message := probe.Message
	if message == "" {
		message = probe.Msg
	}
	return *probe.Code, message, true
}
