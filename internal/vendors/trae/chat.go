package trae

// 本文件实现 Trae 家族（Trae 国内版 / Trae 国际版）的对话转发：
// 请求体改写、IDE 请求头装配与 SSE 事件转换。
//
// 协议基线：TraeCode CN 桌面端 llm_raw_chat（与 Trae2api-cn 参考实现对齐），
// 两个实例共享同一套协议实现，差异由 Config/profile 描述：
//   - 国内版（traecn）：raw_chat_function=chat_v3，IDE 版本 3.3.104
//   - 国际版（traeglobal）：与国内版同协议，仅域名与 client_id 不同；
//     国际版无签到活动，额度走独立的 v1 端点（见 tasks.go 的 Config.QuotaPath）。

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

// ---- 端点与实例 profile ----

type Region string

const (
	RegionCN     Region = "cn"
	RegionGlobal Region = "global"

	VendorIDCN       = "traecn"
	VendorNameCN     = "Trae 国内版"
	VendorIDGlobal   = "traeglobal"
	VendorNameGlobal = "Trae 国际版"

	HostChatCN    = "https://trae-api-cn.mchost.guru"
	HostAuthCN    = "https://api.trae.cn"
	HostConsoleCN = "https://www.trae.cn"
	ClientIDCN    = "en1oxy7wnw8j9n"
	// 国内版 IDE 版本号。上游按构建号（X-Ide-Version-Code）下发不同模型目录：
	// 20260806 起才有 deepseek-v4.1-flash，更早的构建号会被降级成旧清单。
	// 这两个值可用 <实例ID>_ide_version / <实例ID>_ide_version_code 覆盖（见 adapter.Configure），
	// 例如 traecn_ide_version_code；两条产品线版本体系不同，必须按实例配置。
	IDEVersionCN = "3.3.104"
	// IDEVersionCodeCN 是国内版 IDE 的构建号，与 X-Ide-Version-Code 一起下发。
	IDEVersionCodeCN = "20260922"

	// 国际版（新加坡）
	HostChatGlobal       = "https://coresg-normal.trae.ai"
	HostAuthGlobal       = "https://growsg-normal.trae.ai"
	HostConsoleGlobal    = "https://www.trae.ai"
	ClientIDGlobal       = "ono9krqynydwx5"
	IDEVersionGlobal     = "3.3.67"
	IDEVersionCodeGlobal = "20260401"

	// DeviceBrandCN 是国内版上报的设备型号。
	DeviceBrandCN = "83DG"

	// 公共端点路径（两个实例共用）
	EpChat          = "/api/ide/v2/llm_raw_chat"
	EpModels        = "/api/ide/v1/get_detail_param"
	EpExchange      = "/cloudide/api/v3/trae/oauth/ExchangeToken"
	EpUserInfo      = "/cloudide/api/v3/trae/GetUserInfo"
	EpCheckinStatus = "/trae/api/v2/ug/checkin_credits/status"
	EpCheckinClaim  = "/trae/api/v2/ug/checkin_credits/claim"
	EpEntUsage      = "/trae/api/v2/pay/ide_user_ent_usage"
	// EpEntUsageGlobal 是国际版额度端点：路径版本与国内版不同（v1），
	// 打在鉴权域（growsg-normal）而不是对话域。
	EpEntUsageGlobal = "/trae/api/v1/pay/ide_user_ent_usage"

	AppID = "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8"
)

// Config 是一个 Trae 实例的完整 profile。
type Config struct {
	VendorID   string
	VendorName string
	Region     Region

	ChatHost    string
	AuthHost    string
	RefreshHost string
	CheckinHost string
	QuotaHost   string
	// QuotaPath 是额度端点路径：两个区域版本不同（国内 v2 / 国际 v1）。
	QuotaPath   string
	ConsoleHost string

	ClientID       string
	IDEVersion     string
	IDEVersionCode string
	Function       string
	DefaultModel   string
	AppID          string
	// DeviceBrand 只用于模型目录请求（get_detail_param 要求带设备型号）。
	DeviceBrand string
}

// ConfigFor 返回国内/国际版默认配置（保留给协议层测试使用）。
func ConfigFor(r Region) Config {
	if r == RegionGlobal {
		return Config{
			VendorID:       VendorIDGlobal,
			VendorName:     VendorNameGlobal,
			Region:         RegionGlobal,
			ChatHost:       HostChatGlobal,
			AuthHost:       HostAuthGlobal,
			RefreshHost:    HostAuthGlobal,
			CheckinHost:    "", // 国际版无签到活动（上游无此端点）
			QuotaHost:      HostAuthGlobal,
			QuotaPath:      EpEntUsageGlobal,
			ConsoleHost:    HostConsoleGlobal,
			ClientID:       ClientIDGlobal,
			IDEVersion:     IDEVersionGlobal,
			IDEVersionCode: IDEVersionCodeGlobal,
			Function:       "chat_v3",
			DefaultModel:   "glm-5.2",
			AppID:          AppID,
			DeviceBrand:    "PC",
		}
	}
	return Config{
		VendorID:       VendorIDCN,
		VendorName:     VendorNameCN,
		Region:         RegionCN,
		ChatHost:       HostChatCN,
		AuthHost:       HostAuthCN,
		RefreshHost:    HostAuthCN,
		CheckinHost:    HostAuthCN,
		QuotaHost:      HostAuthCN,
		QuotaPath:      EpEntUsage,
		ConsoleHost:    HostConsoleCN,
		ClientID:       ClientIDCN,
		IDEVersion:     IDEVersionCN,
		IDEVersionCode: IDEVersionCodeCN,
		Function:       "chat_v3",
		DefaultModel:   "glm-5.2",
		AppID:          AppID,
		DeviceBrand:    DeviceBrandCN,
	}
}

// ConfigForVendor 返回某个供应商实例的 profile。
func ConfigForVendor(vendorID string) (Config, bool) {
	switch vendorID {
	case VendorIDCN:
		return ConfigFor(RegionCN), true
	case VendorIDGlobal:
		return ConfigFor(RegionGlobal), true
	default:
		return Config{}, false
	}
}

// AllConfigs 返回两个实例的 profile，顺序与历史注册顺序一致。
func AllConfigs() []Config {
	return []Config{ConfigFor(RegionCN), ConfigFor(RegionGlobal)}
}

func (c Config) clientUA() string { return "Trae/" + c.IDEVersion }

func (c Config) supportsCheckin() bool { return c.Region == RegionCN }

func configForCredential(cred *Credential) Config {
	if cred == nil {
		return ConfigFor(RegionCN)
	}
	if cfg, okConfig := ConfigForVendor(cred.Vendor); okConfig {
		return cfg
	}
	return ConfigFor(cred.Region)
}

// ---- 对话转发 ----

type ChatRequest struct {
	Credential *Credential
	Profile    Config
	Body       []byte
	Stream     bool
	// Channel 指定上游通道：auto（默认，llm_raw_chat 遇 4011 自动回退 Remote）/
	// remote（强制 Remote）/ raw（仅 llm_raw_chat）。
	Channel string
	// catalog 是实例级模型目录缓存；nil 表示不缓存（测试与一次性调用）。
	catalog       *catalogCache
	remoteCatalog *remoteCatalogCache
}

type StreamChunkHandler func(chunk []byte) error

// ApplyTraeHeaders 装配 TraeCode IDE 请求头。
//
// 头集合与 Trae2api-cn 的 build_traecode_headers 一致：模型/函数绑定除请求体
// 外还要在 X-App-Function / X-Ide-Function 上双写，缺一个都可能被网关拒绝。
func ApplyTraeHeaders(req *http.Request, cred *Credential, cfg Config, stream bool) {
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("Connection", "keep-alive")

	at := cred.AccessToken
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+at)
	req.Header.Set("X-Cloudide-Token", at)
	req.Header.Set("X-Ide-Token", at)
	if uid := traeUserID(cred); uid != "" {
		req.Header.Set("X-Uid", uid)
	}
	req.Header.Set("X-App-Id", cfg.AppID)
	req.Header.Set("X-App-Version", "default")
	req.Header.Set("X-App-Version-Code", cfg.IDEVersionCode)
	req.Header.Set("X-Ide-Version", cfg.IDEVersion)
	req.Header.Set("X-Ide-Version-Code", cfg.IDEVersionCode)
	req.Header.Set("X-Ide-Version-Type", "stable")
	req.Header.Set("X-App-Function", cfg.Function)
	req.Header.Set("X-Ide-Function", cfg.Function)
	req.Header.Set("X-Request-Id", newUUID())
	req.Header.Set("X-Custom-Trace-Id", core.RandomHex(16))
	req.Header.Set("X-Device-Type", "windows")
	req.Header.Set("Request-Traffic-Type", "prod")
	req.Header.Set("User-Agent", cfg.clientUA())
	if cred.MachineID != "" {
		req.Header.Set("X-Machine-Id", cred.MachineID)
	}
	if cred.DeviceID != "" {
		req.Header.Set("X-Device-Id", cred.DeviceID)
	}
}

// requestModelName 从 OpenAI 请求体里取出模型名（缺省用 profile 默认值）。
func requestModelName(src []byte, cfg Config) string {
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return cfg.DefaultModel
	}
	if model, ok := obj["model"].(string); ok && strings.TrimSpace(model) != "" {
		return strings.TrimSpace(model)
	}
	return cfg.DefaultModel
}

// PrepareBody 把 OpenAI 风格请求体改写为 TraeCode llm_raw_chat 请求体。
//
// 关键差异（相对旧版 llm_utils_chat 路径）：
//   - model_name 必须是上游 wire id（目录 model_detail_list 里的精确值），
//     config_name 是目录里的配置名，两者都由 catalogCache.resolve 解析；
//   - raw_chat_function 同时进请求体与请求头；
//   - conversation_id / session_id 每次请求新生成。
func PrepareBody(src []byte, cfg Config, resolved ResolvedModel) ([]byte, string, error) {
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return src, resolved.ConfigName, err
	}

	sessionID := newUUID()
	obj["config_name"] = resolved.ConfigName
	obj["model_name"] = resolved.WireName
	obj["conversation_id"] = sessionID
	obj["session_id"] = sessionID
	obj["stream"] = true
	obj["raw_chat_function"] = cfg.Function
	obj["config_source"] = 1
	delete(obj, "model")
	delete(obj, "function")
	// raw-v2 网关不识别 OpenAI 的这些顶层传输参数；剔除避免 4001/400。
	delete(obj, "parallel_tool_calls")
	delete(obj, "stream_options")
	if v, ok := obj["max_completion_tokens"]; ok {
		if _, has := obj["max_tokens"]; !has {
			obj["max_tokens"] = v
		}
		delete(obj, "max_completion_tokens")
	}
	if rawChoice, exists := obj["tool_choice"]; exists {
		choice := normalizeTraeToolChoice(rawChoice)
		if choice == "" {
			delete(obj, "tool_choice")
		} else {
			obj["tool_choice"] = choice
			if choice == "none" {
				delete(obj, "tools")
			}
		}
	}

	// 归一化 tools 数组：OpenAI 风格的 [{type: "function", function: {...}}] 转为 Trae 扁平格式 [{name: "...", parameters: {...}}]
	if rawTools, ok := obj["tools"].([]any); ok && len(rawTools) > 0 {
		normalized := make([]any, 0, len(rawTools))
		for _, item := range rawTools {
			toolMap, isMap := item.(map[string]any)
			if !isMap {
				continue
			}
			var flatTool map[string]any
			// 如果包含嵌套的 function 对象，将其属性提升到顶层并丢弃 type 包装
			if fnObj, hasFn := toolMap["function"].(map[string]any); hasFn && fnObj != nil {
				flatTool = make(map[string]any, len(fnObj)+len(toolMap))
				for k, v := range toolMap {
					if k != "type" && k != "function" && k != "strict" {
						flatTool[k] = v
					}
				}
				// 覆盖 function 内部的核心字段（name, description, parameters）
				for k, v := range fnObj {
					if k != "strict" {
						flatTool[k] = v
					}
				}
			} else {
				// 已经为扁平格式，直接保留（剔除上游 FunctionDefinition 不声明的 strict）
				flatTool = make(map[string]any, len(toolMap))
				for k, v := range toolMap {
					if k != "strict" {
						flatTool[k] = v
					}
				}
			}
			if strings.TrimSpace(asString(flatTool["name"])) == "" {
				continue
			}
			normalized = append(normalized, flatTool)
		}
		obj["tools"] = normalized
	}

	if msgs, ok := obj["messages"].([]any); ok {
		obj["messages"] = normalizeTraeMessages(msgs)
	}

	data, err := json.Marshal(obj)
	return data, resolved.ConfigName, err
}

// Chat 执行一次非流式对话（内部仍走上游 SSE，聚合后返回标准 OpenAI chat.completion）。
func chatRaw(ctx context.Context, baseURL string, req ChatRequest) ([]byte, error) {
	respBody, model, errDo := doTraeRequest(ctx, baseURL, req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() { _ = respBody.Close() }()

	var contentSB, reasoningSB strings.Builder
	proc := newChatProcessor(req.Body, func(content, reasoning string, _ []map[string]any) error {
		contentSB.WriteString(content)
		reasoningSB.WriteString(reasoning)
		return nil
	})

	if err := scanTraeSSE(respBody, proc); err != nil {
		return nil, err
	}
	if err := proc.flush(); err != nil {
		return nil, err
	}

	toolCalls := proc.finalToolCalls()

	message := map[string]any{"role": "assistant"}
	if contentSB.Len() > 0 || len(toolCalls) == 0 {
		message["content"] = contentSB.String()
	} else {
		message["content"] = nil
	}
	if reasoningSB.Len() > 0 {
		message["reasoning_content"] = reasoningSB.String()
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}

	out := map[string]any{
		"id":      "chatcmpl-" + core.RandomHex(6),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": proc.finishReasonString(),
			},
		},
	}
	if proc.usage != nil {
		out["usage"] = proc.usage
	}

	return json.Marshal(out)
}

// ChatStream 执行一次流式对话，把上游 SSE 增量转换成标准 OpenAI chunk。
func chatRawStream(ctx context.Context, baseURL string, req ChatRequest, onChunk StreamChunkHandler) error {
	respBody, model, errDo := doTraeRequest(ctx, baseURL, req)
	if errDo != nil {
		return errDo
	}
	defer func() { _ = respBody.Close() }()

	chunkID := "chatcmpl-" + core.RandomHex(6)
	created := time.Now().Unix()

	emit := func(delta map[string]any, finishReason any) error {
		chunk := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{
				map[string]any{
					"index":         0,
					"delta":         delta,
					"finish_reason": finishReason,
				},
			},
		}
		rawChunk, errMarshal := json.Marshal(chunk)
		if errMarshal != nil {
			return errMarshal
		}
		return onChunk(rawChunk)
	}

	sentRole := false
	proc := newChatProcessor(req.Body, func(content, reasoning string, toolDeltas []map[string]any) error {
		if content != "" || reasoning != "" {
			delta := map[string]any{}
			if !sentRole {
				delta["role"] = "assistant"
				sentRole = true
			}
			if content != "" {
				delta["content"] = content
			}
			if reasoning != "" {
				delta["reasoning_content"] = reasoning
			}
			if err := emit(delta, nil); err != nil {
				return err
			}
		}
		if len(toolDeltas) > 0 {
			delta := map[string]any{"tool_calls": toolDeltas}
			if !sentRole {
				delta["role"] = "assistant"
				sentRole = true
			}
			if err := emit(delta, nil); err != nil {
				return err
			}
		}
		return nil
	})

	if err := scanTraeSSE(respBody, proc); err != nil {
		return err
	}
	if err := proc.flush(); err != nil {
		return err
	}

	finalDelta := map[string]any{}
	if !sentRole {
		finalDelta["role"] = "assistant"
		sentRole = true
	}
	if err := emit(finalDelta, proc.finishReasonString()); err != nil {
		return err
	}

	// OpenAI 惯例：usage 放在带 finish_reason 的结束 chunk 之后单独投递。
	if proc.usage != nil {
		chunk := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{},
			"usage":   proc.usage,
		}
		rawChunk, errMarshal := json.Marshal(chunk)
		if errMarshal != nil {
			return errMarshal
		}
		return onChunk(rawChunk)
	}
	return nil
}

// scanTraeSSE 逐帧扫描上游 SSE 并交给统一 chatProcessor。
// 兼容 output 之外的 text_delta/reasoning_delta 等事件名，以及 [DONE] 或 done 事件终止。
func scanTraeSSE(body io.Reader, proc *chatProcessor) error {
	scanner := hostbridge.NewSSEScanner(body)
	currentEvent := ""
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			currentEvent = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			return nil
		}

		var payload map[string]any
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			continue
		}
		ev := currentEvent
		if ev == "" {
			ev = firstNonEmptyString(payload["type"], payload["event"])
		}
		done, err := proc.processPayload(ev, payload)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
	return scanner.Err()
}

// doTraeRequest 发起 llm_raw_chat 请求；v2 端点不可用时回退 v1。
func doTraeRequest(ctx context.Context, baseURL string, req ChatRequest) (io.ReadCloser, string, error) {
	if req.Credential == nil {
		return nil, "", fmt.Errorf("trae credential is nil")
	}

	cfg := req.Profile
	if cfg.VendorID == "" {
		cfg = configForCredential(req.Credential)
	}

	resolved, errResolve := req.catalog.resolve(ctx, requestModelName(req.Body, cfg), cfg, req.Credential)
	if errResolve != nil {
		return nil, "", errResolve
	}

	body, model, errPrep := PrepareBody(req.Body, cfg, resolved)
	if errPrep != nil {
		return nil, "", errPrep
	}

	targetHost := strings.TrimRight(baseURL, "/")
	if targetHost == "" {
		targetHost = cfg.ChatHost
	}

	resp, errDo := doRawChat(ctx, targetHost+EpChat, body, req.Credential, cfg)
	if errDo != nil {
		return nil, "", fmt.Errorf("trae chat request failed: %w", errDo)
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		return nil, "", Classify(resp.StatusCode, string(raw))
	}
	return resp.Body, model, nil
}

// doRawChat 发起 llm_raw_chat 请求。
//
// 上游该端点只讲 SSE（请求体 stream 恒为 true），因此统一走宿主流式桥逐事件
// 投递；非流式 Chat 由调用方聚合同一份 SSE。
func doRawChat(ctx context.Context, url string, body []byte, cred *Credential, cfg Config) (*http.Response, error) {
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errReq != nil {
		return nil, errReq
	}
	ApplyTraeHeaders(httpReq, cred, cfg, true)

	return hostbridge.StreamClient(ctx, 0).Do(httpReq)
}

// newUUID 生成随机 UUID v4 字符串（conversation_id / session_id 用）。
func newUUID() string {
	b := make([]byte, 16)
	if _, errHex := hex.Decode(b, []byte(core.RandomHex(16))); errHex != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---- OpenAI 请求侧消息与工具参数规范化 ----

// normalizeTraeMessages 把 OpenAI messages 规范化为 TraeCode ChatMessageData 形态。
//
// 保留 assistant.tool_calls（id/type/function.name/function.arguments JSON 字符串）
// 与 role=tool 的 tool_call_id / name 关联；content 统一为块数组。
func normalizeTraeMessages(msgs []any) []any {
	out := make([]any, 0, len(msgs))
	for _, mi := range msgs {
		m, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(asString(m["role"])))
		switch role {
		case "developer":
			role = "system"
		case "function":
			role = "tool"
		case "system", "user", "assistant", "tool":
		default:
			role = "user"
		}

		blocks := traeContentBlocks(m["content"])
		item := map[string]any{"role": role}
		if len(blocks) > 0 {
			item["content"] = blocks
		}

		if role == "assistant" {
			if calls := normalizeAssistantToolCalls(m); len(calls) > 0 {
				item["tool_calls"] = calls
			}
		} else if role == "tool" {
			if id := scalarString(m["tool_call_id"]); id != "" {
				item["tool_call_id"] = id
			}
			if name := asString(m["name"]); name != "" {
				item["name"] = name
			}
		}

		// 空 system/user 消息容易被上游判为参数错误；带 tool_calls 的空正文 assistant 必须保留。
		if len(blocks) == 0 && (role == "system" || role == "user") {
			continue
		}
		out = append(out, item)
	}
	return out
}

// traeContentBlocks 把字符串/null/数组 content 归一为 [{type:"text",text:...}, ...] 块数组。
func traeContentBlocks(content any) []any {
	switch v := content.(type) {
	case nil:
		return nil
	case string:
		return []any{map[string]any{"type": "text", "text": v}}
	case []any:
		blocks := make([]any, 0, len(v))
		for _, part := range v {
			switch p := part.(type) {
			case string:
				blocks = append(blocks, map[string]any{"type": "text", "text": p})
			case map[string]any:
				cp := make(map[string]any, len(p))
				for k, val := range p {
					cp[k] = val
				}
				btype := strings.ToLower(strings.TrimSpace(asString(cp["type"])))
				if btype == "input_text" {
					btype = "text"
				}
				if btype == "text" {
					cp["type"] = "text"
					if _, ok := cp["text"].(string); !ok {
						cp["text"] = asString(cp["content"])
					}
				}
				blocks = append(blocks, cp)
			default:
				blocks = append(blocks, map[string]any{"type": "text", "text": fmt.Sprint(part)})
			}
		}
		return blocks
	default:
		return []any{map[string]any{"type": "text", "text": fmt.Sprint(v)}}
	}
}

// normalizeAssistantToolCalls 保留 OpenAI 历史工具调用关联（arguments 恒为 JSON 字符串）。
func normalizeAssistantToolCalls(m map[string]any) []any {
	raw := make([]any, 0)
	if list, ok := m["tool_calls"].([]any); ok {
		raw = append(raw, list...)
	}
	if legacy, ok := m["function_call"].(map[string]any); ok {
		raw = append(raw, legacy)
	}

	result := make([]any, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, item := range raw {
		call, ok := item.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := call["function"].(map[string]any)
		if fn == nil {
			fn, _ = call["function_call"].(map[string]any)
		}
		if fn == nil {
			fn = call
		}
		name := strings.TrimSpace(asString(fn["name"]))
		if name == "" {
			name = strings.TrimSpace(asString(call["name"]))
		}
		if name == "" {
			continue
		}

		id := scalarString(call["id"])
		if id == "" {
			id = scalarString(call["tool_call_id"])
		}
		if id == "" {
			id = scalarString(call["toolCallId"])
		}
		if id == "" {
			id = "call_" + core.RandomHex(12)
		}
		if seen[id] {
			continue
		}
		seen[id] = true

		args := fn["arguments"]
		if args == nil {
			if v, ok := fn["input"]; ok {
				args = v
			} else if v, ok := fn["parameters"]; ok {
				args = v
			}
		}
		argsStr := compactArgsString(args)
		result = append(result, map[string]any{
			"id":   id,
			"type": "function",
			"function": map[string]any{
				"name":      name,
				"arguments": argsStr,
			},
		})
	}
	return result
}

// normalizeTraeToolChoice 把 OpenAI tool_choice 归一为 raw-v2 接受的字符串。
// 返回空串表示不应发送 tool_choice 字段。
func normalizeTraeToolChoice(v any) string {
	switch choice := v.(type) {
	case string:
		trimmed := strings.TrimSpace(choice)
		if trimmed == "" {
			return ""
		}
		lower := strings.ToLower(trimmed)
		if lower == "none" || lower == "auto" || lower == "required" {
			return lower
		}
		return trimmed
	case bool:
		if choice {
			return "auto"
		}
		return "none"
	case map[string]any:
		ctype := strings.ToLower(strings.TrimSpace(asString(choice["type"])))
		if ctype == "none" || ctype == "auto" || ctype == "required" {
			return ctype
		}
		name := ""
		if fn, ok := choice["function"].(map[string]any); ok {
			name = strings.TrimSpace(asString(fn["name"]))
		}
		if name == "" {
			name = strings.TrimSpace(asString(choice["name"]))
		}
		if name != "" {
			return name
		}
		if ctype == "function" || ctype == "tool" {
			return "auto"
		}
	}
	return ""
}

func compactArgsString(v any) string {
	if s, ok := v.(string); ok {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return "{}"
		}
		return trimmed
	}
	if v == nil {
		return "{}"
	}
	raw, err := json.Marshal(v)
	if err != nil || len(raw) == 0 {
		return "{}"
	}
	return string(raw)
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func scalarString(v any) string {
	switch s := v.(type) {
	case string:
		return strings.TrimSpace(s)
	case float64:
		return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%f", s), "0"), ".")
	case int:
		return fmt.Sprint(s)
	default:
		return ""
	}
}

// ---- 流式思考标签分离与文本工具调用解析 ----

// 以下解析器负责把上游 response 文本流里的内嵌思考标签与文本工具调用块
// 解析为标准 OpenAI 的 reasoning_content 与 tool_calls。
//
// 防误伤原则：
//   - 请求未声明 tools（allowed 为空）时不做任何文本工具提取，XML 原样作为正文；
//   - 只有解析出的工具名命中请求 tools 白名单时才剥离并转成 tool_calls；
//   - 未闭合/解析失败的块原样退回正文，绝不吞掉内容；
//   - 普通 Markdown 代码围栏内部不做工具提取（仅兼容围栏首行即工具块的变体）。

const (
	maxToolBlockBytes = 256 * 1024
	maxPendingBytes   = 512
	fenceTicks        = "\u0060\u0060\u0060"
	fenceTildes       = "~~~"
)

type parsedToolCall struct {
	name      string
	arguments string
}

// ---- <think> 标签分离器 ----

type thinkSplitter struct {
	inThink bool
	buf     string
}

func (s *thinkSplitter) feed(text string) (visible, reasoning string) {
	data := s.buf + text
	s.buf = ""
	for len(data) > 0 {
		if !s.inThink {
			idx := indexFold(data, "<think>")
			if idx >= 0 {
				visible += data[:idx]
				data = data[idx+len("<think>"):]
				s.inThink = true
				continue
			}
			keep := partialTagSuffixLen(data, []string{"<think>"})
			visible += data[:len(data)-keep]
			s.buf = data[len(data)-keep:]
			break
		}
		idx := indexFold(data, "</think>")
		if idx >= 0 {
			reasoning += data[:idx]
			data = data[idx+len("</think>"):]
			s.inThink = false
			continue
		}
		keep := partialTagSuffixLen(data, []string{"</think>"})
		reasoning += data[:len(data)-keep]
		s.buf = data[len(data)-keep:]
		break
	}
	return visible, reasoning
}

func (s *thinkSplitter) flush() (visible, reasoning string) {
	if s.inThink {
		return "", s.buf
	}
	return s.buf, ""
}

func partialTagSuffixLen(s string, tags []string) int {
	maxKeep := 0
	limit := 16
	if len(s) < limit {
		limit = len(s)
	}
	for n := 1; n <= limit; n++ {
		suffix := strings.ToLower(s[len(s)-n:])
		for _, tag := range tags {
			if len(suffix) < len(tag) && strings.HasPrefix(tag, suffix) && n > maxKeep {
				maxKeep = n
			}
		}
	}
	return maxKeep
}

func indexFold(s, substr string) int {
	return strings.Index(strings.ToLower(s), strings.ToLower(substr))
}

// ---- 文本工具调用流式解析器 ----

type toolTextParser struct {
	allowed  map[string]bool
	parallel bool

	emittedTools int
	buf          string

	inFence bool

	pendingFenceOpen bool
	fenceBackup      string

	capturing     string
	captureFenced bool
	checkClose    bool
	closeBuf      string
}

var candidateTagNames = []string{"tool_calls", "tool_call", "opencode_tool_call", "tool_name", "server_name", "invoke", "tool"}

func newToolTextParser(allowed map[string]bool, parallel bool) *toolTextParser {
	return &toolTextParser{allowed: allowed, parallel: parallel}
}

func (p *toolTextParser) feed(text string) (content string, calls []parsedToolCall) {
	if len(p.allowed) == 0 {
		return text, nil
	}
	if text != "" {
		p.buf += text
	}
	for {
		c, cs, advance := p.step()
		content += c
		calls = append(calls, cs...)
		if !advance {
			break
		}
	}
	return content, calls
}

func (p *toolTextParser) flush() (content string, calls []parsedToolCall) {
	if len(p.allowed) == 0 {
		return "", nil
	}
	tail := p.fenceBackup + p.buf + p.closeBuf
	p.fenceBackup = ""
	p.buf = ""
	p.closeBuf = ""
	p.capturing = ""
	p.captureFenced = false
	p.pendingFenceOpen = false
	p.checkClose = false
	p.inFence = false
	return tail, nil
}

// step 推进一次状态机；advance=true 仅在 p.buf 仍有未处理字节且状态可继续前进时返回。
func (p *toolTextParser) step() (content string, calls []parsedToolCall, advance bool) {
	if p.checkClose {
		p.closeBuf += p.buf
		p.buf = ""
		out, done := p.consumeCloseFence()
		if !done {
			return out, nil, false
		}
		p.checkClose = false
		p.buf = p.closeBuf + p.buf
		p.closeBuf = ""
		return out, nil, len(p.buf) > 0
	}

	if p.pendingFenceOpen {
		if p.buf == "" {
			return "", nil, false
		}
		trimmedLeft := strings.TrimLeft(p.buf, " \t\r\n")
		ws := p.buf[:len(p.buf)-len(trimmedLeft)]
		p.buf = trimmedLeft
		p.fenceBackup += ws
		if p.buf == "" {
			if len(p.fenceBackup) > maxPendingBytes {
				out := p.fenceBackup
				p.fenceBackup = ""
				p.pendingFenceOpen = false
				p.inFence = true
				return out, nil, false
			}
			return "", nil, false
		}

		kind, matched, needMore := matchCandidateAt(p.buf)
		if matched && !needMore {
			p.capturing = kind
			p.captureFenced = true
			p.pendingFenceOpen = false
			return "", nil, true
		}
		if needMore && len(p.buf) < 24 {
			return "", nil, false
		}
		out := p.fenceBackup
		p.fenceBackup = ""
		p.pendingFenceOpen = false
		p.inFence = true
		return out, nil, len(p.buf) > 0
	}

	if p.capturing != "" {
		end, complete := findBlockEnd(p.buf, p.capturing)
		if !complete {
			if len(p.buf) > maxToolBlockBytes {
				out := p.fenceBackup + p.buf
				p.buf = ""
				p.fenceBackup = ""
				p.capturing = ""
				p.captureFenced = false
				return out, nil, true
			}
			return "", nil, false
		}
		blockRaw := p.buf[:end]
		p.buf = p.buf[end:]
		kind := p.capturing
		fenced := p.captureFenced
		p.capturing = ""
		p.captureFenced = false

		parsed := parseCandidateCalls(blockRaw, kind, p.allowed)
		if len(parsed) == 0 {
			return p.fenceBackup + blockRaw, nil, len(p.buf) > 0
		}
		p.fenceBackup = ""
		if !p.parallel {
			if p.emittedTools > 0 {
				return "", nil, len(p.buf) > 0
			}
			parsed = parsed[:1]
		}
		p.emittedTools += len(parsed)
		if fenced {
			p.checkClose = true
			p.closeBuf = ""
		}
		return "", parsed, true
	}

	if p.inFence {
		pos, fenceLen := findFenceClose(p.buf)
		if pos >= 0 {
			if len(p.buf)-pos < fenceLen {
				out := p.buf[:pos]
				p.buf = p.buf[pos:]
				return out, nil, false
			}
			out := p.buf[:pos+fenceLen]
			p.buf = p.buf[pos+fenceLen:]
			p.inFence = false
			return out, nil, true
		}
		keep := trailingFencePrefixLen(p.buf)
		out := p.buf[:len(p.buf)-keep]
		p.buf = p.buf[len(p.buf)-keep:]
		return out, nil, false
	}

	candPos, candKind, candNeedMore := findNextCandidate(p.buf)
	fencePos := findOpenFence(p.buf)

	if fencePos >= 0 && (candPos < 0 || fencePos < candPos) {
		out := p.buf[:fencePos]
		p.buf = p.buf[fencePos:]
		nl := strings.IndexByte(p.buf, '\n')
		if nl < 0 {
			if len(p.buf) >= 64 {
				p.inFence = true
				return out + p.buf, nil, true
			}
			return out, nil, false
		}
		if nl > 60 {
			line := p.buf[:nl+1]
			p.buf = p.buf[nl+1:]
			p.inFence = true
			return out + line, nil, true
		}
		line := p.buf[:nl+1]
		p.buf = p.buf[nl+1:]
		p.pendingFenceOpen = true
		p.fenceBackup = line
		return out, nil, true
	}

	if candPos >= 0 {
		out := p.buf[:candPos]
		p.buf = p.buf[candPos:]
		if candNeedMore {
			return out, nil, false
		}
		p.capturing = candKind
		p.captureFenced = false
		return out, nil, true
	}

	keep := p.trailingHoldLen()
	out := p.buf[:len(p.buf)-keep]
	p.buf = p.buf[len(p.buf)-keep:]
	return out, nil, false
}

func (p *toolTextParser) consumeCloseFence() (content string, done bool) {
	rest := strings.TrimLeft(p.closeBuf, " \t\r\n")
	trimmed := rest
	isTicks := strings.HasPrefix(trimmed, fenceTicks)
	isTildes := strings.HasPrefix(trimmed, fenceTildes)
	if isTicks || isTildes {
		nl := strings.IndexByte(trimmed, '\n')
		if nl < 0 {
			if len(trimmed) < 64 {
				return "", false
			}
			p.closeBuf = trimmed[3:]
			return "", true
		}
		p.closeBuf = trimmed[nl+1:]
		return "", true
	}
	if len(trimmed) < 3 && trimmed != "" {
		if strings.Trim(trimmed, "\u0060~") == "" {
			return "", false
		}
	}
	if rest == "" && len(p.closeBuf) < maxPendingBytes {
		return "", false
	}
	out := p.closeBuf
	p.closeBuf = ""
	return out, true
}

func (p *toolTextParser) trailingHoldLen() int {
	keep := trailingFencePrefixLen(p.buf)
	maxScan := 24
	if len(p.buf) < maxScan {
		maxScan = len(p.buf)
	}
	for off := len(p.buf) - 1; off >= len(p.buf)-maxScan && off >= 0; off-- {
		if p.buf[off] != '<' {
			continue
		}
		_, matched, needMore := matchCandidateAt(p.buf[off:])
		if matched || needMore {
			if n := len(p.buf) - off; n > keep {
				keep = n
			}
			break
		}
	}
	return keep
}

func trailingFencePrefixLen(s string) int {
	n := 0
	for i := len(s) - 1; i >= 0 && i >= len(s)-2; i-- {
		if s[i] == '\u0060' || s[i] == '~' {
			n++
		} else {
			break
		}
	}
	return n
}

func findOpenFence(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '\u0060' || s[i] == '~' {
			ch := s[i]
			j := i
			for j < len(s) && s[j] == ch {
				j++
			}
			if j-i >= 3 {
				return i
			}
		}
	}
	return -1
}

func findFenceClose(s string) (int, int) {
	for i := 0; i < len(s); i++ {
		if s[i] == '\u0060' || s[i] == '~' {
			ch := s[i]
			j := i
			for j < len(s) && s[j] == ch {
				j++
			}
			if j-i >= 3 {
				return i, j - i
			}
			i = j - 1
		}
	}
	return -1, 3
}

func matchCandidateAt(s string) (kind string, matched bool, needMore bool) {
	n := len(s)
	if n > 32 {
		n = 32
	}
	lower := strings.ToLower(s[:n])
	for _, name := range candidateTagNames {
		full := "<" + name
		if len(lower) < len(full) {
			if strings.HasPrefix(full, lower) {
				needMore = true
			}
			continue
		}
		if !strings.HasPrefix(lower, full) {
			continue
		}
		if name == "tool" {
			if len(s) == len(full) {
				needMore = true
				continue
			}
			if s[len(full)] == '>' {
				return name, true, false
			}
			continue
		}
		if len(s) == len(full) {
			needMore = true
			continue
		}
		nextCh := s[len(full)]
		if nextCh == '>' || nextCh == ' ' || nextCh == '\t' || nextCh == '\r' || nextCh == '\n' {
			return name, true, false
		}
	}
	return "", false, needMore
}

func findNextCandidate(s string) (pos int, kind string, needMore bool) {
	bestPos := -1
	bestKind := ""
	bestNeedMore := false
	for i := 0; i < len(s); i++ {
		if s[i] != '<' {
			continue
		}
		k, matched, nm := matchCandidateAt(s[i:])
		if matched && !nm {
			return i, k, false
		}
		if (matched || nm) && bestPos < 0 {
			bestPos = i
			bestKind = k
			bestNeedMore = nm
		}
	}
	return bestPos, bestKind, bestNeedMore
}

// ---- 候选块闭合检测 ----

func findBlockEnd(buf, kind string) (int, bool) {
	gt := strings.IndexByte(buf, '>')
	if gt < 0 {
		return 0, false
	}

	switch kind {
	case "tool_call", "opencode_tool_call":
		closeTag := "</" + kind + ">"
		idx := indexFold(buf[gt+1:], closeTag)
		if idx < 0 {
			return 0, false
		}
		return gt + 1 + idx + len(closeTag), true
	case "tool_calls":
		idx := indexFold(buf[gt+1:], "</tool_calls>")
		if idx < 0 {
			return 0, false
		}
		return gt + 1 + idx + len("</tool_calls>"), true
	case "invoke":
		depth := 1
		pos := gt + 1
		for depth > 0 {
			rest := buf[pos:]
			openIdx := indexFold(rest, "<invoke")
			closeIdx := indexFold(rest, "</invoke>")
			if closeIdx < 0 {
				return 0, false
			}
			if openIdx >= 0 && openIdx < closeIdx {
				relGt := strings.IndexByte(rest[openIdx:], '>')
				if relGt < 0 {
					return 0, false
				}
				depth++
				pos = pos + openIdx + relGt + 1
				continue
			}
			depth--
			pos = pos + closeIdx + len("</invoke>")
		}
		return pos, true
	case "tool_name", "server_name":
		closeTag := "</" + kind + ">"
		idx := indexFold(buf[gt+1:], closeTag)
		if idx < 0 {
			return 0, false
		}
		nameEnd := gt + 1 + idx + len(closeTag)
		return findFollowParamEnd(buf, nameEnd, false)
	case "tool":
		idx := indexFold(buf[gt+1:], "</tool>")
		if idx < 0 {
			return 0, false
		}
		nameEnd := gt + 1 + idx + len("</tool>")
		return findFollowParamEnd(buf, nameEnd, true)
	}
	return 0, false
}

func findFollowParamEnd(buf string, nameEnd int, followOnly bool) (int, bool) {
	rest := buf[nameEnd:]
	trimmedLeft := strings.TrimLeft(rest, " \t\r\n")
	wsSkipped := len(rest) - len(trimmedLeft)
	base := nameEnd + wsSkipped
	lower := strings.ToLower(trimmedLeft)
	if lower == "" {
		return 0, false
	}

	var expectedOpen, closeTag string
	switch {
	case strings.HasPrefix(lower, "<input"):
		expectedOpen, closeTag = "<input", "</input>"
	case !followOnly && strings.HasPrefix(lower, "<arguments"):
		expectedOpen, closeTag = "<arguments", "</arguments>"
	case strings.HasPrefix(lower, "<parameter"):
		expectedOpen, closeTag = "<parameter", "</parameter>"
	default:
		if strings.HasPrefix("<input", lower) || strings.HasPrefix("<parameter", lower) ||
			(!followOnly && strings.HasPrefix("<arguments", lower)) {
			return 0, false
		}
		return nameEnd, true
	}

	cur := base
	for {
		seg := strings.TrimLeft(buf[cur:], " \t\r\n")
		cur += len(buf[cur:]) - len(seg)
		segLower := strings.ToLower(seg)
		if !strings.HasPrefix(segLower, expectedOpen) {
			return cur, true
		}
		segGt := strings.IndexByte(seg, '>')
		if segGt < 0 {
			return 0, false
		}
		cIdx := indexFold(seg[segGt+1:], closeTag)
		if cIdx < 0 {
			return 0, false
		}
		cur = cur + segGt + 1 + cIdx + len(closeTag)
		if expectedOpen != "<parameter" {
			return cur, true
		}
		nextLeft := strings.TrimLeft(buf[cur:], " \t\r\n")
		if nextLeft == "" {
			return cur, true
		}
		if !strings.HasPrefix(strings.ToLower(nextLeft), "<parameter") {
			return cur, true
		}
	}
}

// ---- 候选块内容解析（纯函数） ----

func parseCandidateCalls(blockRaw, kind string, allowed map[string]bool) []parsedToolCall {
	var calls []parsedToolCall
	switch kind {
	case "tool_calls":
		calls = parseMultiContainer(blockRaw)
	case "tool_call", "opencode_tool_call":
		inner := innerOfTag(blockRaw, "</"+kind+">")
		calls = parseSingleBlockBody(inner)
	default:
		calls = parseXMLSegment(blockRaw, kind == "invoke")
	}

	filtered := make([]parsedToolCall, 0, len(calls))
	for _, c := range calls {
		name := strings.TrimSpace(c.name)
		if name == "" || !allowed[name] {
			continue
		}
		filtered = append(filtered, parsedToolCall{name: name, arguments: normalizeArgsJSON(c.arguments)})
	}
	return filtered
}

func parseMultiContainer(raw string) []parsedToolCall {
	var out []parsedToolCall
	inner := raw
	if lt := strings.IndexByte(raw, '>'); lt >= 0 {
		inner = raw[lt+1:]
		if end := strings.LastIndex(inner, "<"); end > 0 {
			inner = inner[:end]
		}
	}

	pos := 0
	for pos < len(inner) {
		nextKind, nextIdx, endIdx := nextInnerBlock(inner, pos)
		if nextIdx < 0 {
			break
		}
		sub := inner[nextIdx:endIdx]
		switch nextKind {
		case "tool_call", "opencode_tool_call":
			out = append(out, parseSingleBlockBody(innerOfTag(sub, "</"+nextKind+">"))...)
		default:
			out = append(out, parseXMLSegment(sub, nextKind == "invoke")...)
		}
		pos = endIdx
	}
	if len(out) > 0 {
		return out
	}
	return parseSingleBlockBody(inner)
}

func nextInnerBlock(inner string, start int) (kind string, begin, end int) {
	lower := strings.ToLower(inner[start:])
	found := false
	bestRel, bestKind := 0, ""
	for _, cand := range candidateTagNames {
		needle := "<" + cand
		searchFrom := 0
		for searchFrom < len(lower) {
			idx := strings.Index(lower[searchFrom:], needle)
			if idx < 0 {
				break
			}
			abs := searchFrom + idx
			after := abs + len(needle)
			okTag := false
			if after < len(lower) {
				ch := lower[after]
				if cand == "tool" {
					okTag = ch == '>'
				} else {
					okTag = ch == '>' || ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
				}
			}
			if okTag {
				if !found || abs < bestRel {
					bestRel, bestKind, found = abs, cand, true
				}
				break
			}
			searchFrom = abs + 1
		}
	}
	if !found {
		return "", -1, -1
	}
	gtRel := strings.IndexByte(lower[bestRel:], '>')
	if gtRel < 0 {
		return "", -1, -1
	}
	contentStart := bestRel + gtRel + 1
	closeTag := "</" + bestKind + ">"
	closeRel := strings.Index(lower[contentStart:], closeTag)
	if closeRel < 0 {
		return "", -1, -1
	}
	endAbs := start + contentStart + closeRel + len(closeTag)
	return bestKind, start + bestRel, endAbs
}

func innerOfTag(raw, closeTag string) string {
	start := strings.IndexByte(raw, '>')
	if start < 0 {
		return raw
	}
	end := strings.LastIndex(strings.ToLower(raw), closeTag)
	if end < 0 || end <= start {
		return raw[start+1:]
	}
	return raw[start+1 : end]
}

func parseSingleBlockBody(body string) []parsedToolCall {
	trimmed := strings.TrimSpace(body)
	trimmed = stripCodeFence(trimmed)
	if trimmed == "" {
		return nil
	}
	if calls := parseJSONToolCalls(trimmed); len(calls) > 0 {
		return calls
	}
	return parseMultiContainer("<x>" + trimmed + "</x>")
}

func stripCodeFence(s string) string {
	if !strings.HasPrefix(s, fenceTicks) {
		return s
	}
	s = s[3:]
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		s = s[nl+1:]
	}
	s = strings.TrimSpace(s)
	if idx := strings.LastIndex(s, fenceTicks); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func parseJSONToolCalls(s string) []parsedToolCall {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil
	}
	switch v := val.(type) {
	case map[string]any:
		if c, ok := callFromMap(v); ok {
			return []parsedToolCall{c}
		}
	case []any:
		out := make([]parsedToolCall, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if c, ok := callFromMap(m); ok {
					out = append(out, c)
				}
			}
		}
		return out
	}
	return nil
}

func callFromMap(m map[string]any) (parsedToolCall, bool) {
	fn, _ := m["function"].(map[string]any)
	if fn == nil {
		fn = m
	}
	name := strings.TrimSpace(asString(fn["name"]))
	if name == "" {
		name = strings.TrimSpace(asString(m["name"]))
	}
	if name == "" {
		name = strings.TrimSpace(asString(m["tool"]))
	}
	if name == "" {
		return parsedToolCall{}, false
	}
	args, exists := fn["arguments"]
	if !exists {
		args = fn["parameters"]
	}
	if args == nil {
		for _, k := range []string{"parameters", "input", "args"} {
			if v, ok := m[k]; ok {
				args = v
				break
			}
		}
	}
	return parsedToolCall{name: name, arguments: compactArgsString(args)}, true
}

func parseXMLSegment(raw string, isInvoke bool) []parsedToolCall {
	var name string
	if isInvoke {
		gt := strings.IndexByte(raw, '>')
		if gt < 0 {
			return nil
		}
		name = tagAttr(raw[:gt+1], "name")
	} else {
		for _, tag := range []string{"tool_name", "server_name", "tool"} {
			lower := strings.ToLower(raw)
			open := "<" + tag + ">"
			closeTag := "</" + tag + ">"
			i := strings.Index(lower, open)
			j := strings.Index(lower, closeTag)
			if i >= 0 && j > i {
				name = strings.TrimSpace(raw[i+len(open) : j])
				if name != "" {
					break
				}
			}
		}
	}
	if strings.TrimSpace(name) == "" {
		return nil
	}
	return parseXMLArgsForName(strings.TrimSpace(name), raw)
}

func parseXMLArgsForName(name, raw string) []parsedToolCall {
	for _, tag := range []string{"input", "arguments"} {
		if body, ok := extractTagInner(raw, tag); ok {
			return []parsedToolCall{{name: name, arguments: strings.TrimSpace(body)}}
		}
	}

	params := collectParameterTags(raw)
	if len(params) > 0 {
		if len(params) == 1 && params[0].key == "" {
			trimmed := strings.TrimSpace(params[0].val)
			if strings.HasPrefix(trimmed, "{") {
				if m := tryUnmarshalMap(trimmed); m != nil {
					rawArgs, _ := json.Marshal(m)
					return []parsedToolCall{{name: name, arguments: string(rawArgs)}}
				}
			}
			return []parsedToolCall{{name: name, arguments: trimmed}}
		}
		obj := map[string]any{}
		for _, kv := range params {
			if kv.key != "" {
				obj[kv.key] = parseParamValue(kv.val)
			}
		}
		if len(obj) > 0 {
			rawArgs, _ := json.Marshal(obj)
			return []parsedToolCall{{name: name, arguments: string(rawArgs)}}
		}
	}

	if inner := strings.TrimSpace(innerOfTag(raw, "</invoke>")); strings.HasPrefix(inner, "{") {
		if m := tryUnmarshalMap(inner); m != nil {
			rawArgs, _ := json.Marshal(m)
			return []parsedToolCall{{name: name, arguments: string(rawArgs)}}
		}
	}
	return []parsedToolCall{{name: name, arguments: "{}"}}
}

type kvPair struct {
	key string
	val string
}

func collectParameterTags(raw string) []kvPair {
	lower := strings.ToLower(raw)
	var out []kvPair
	pos := 0
	for pos < len(lower) {
		rel := strings.Index(lower[pos:], "<parameter")
		if rel < 0 {
			break
		}
		start := pos + rel
		gtRel := strings.IndexByte(lower[start:], '>')
		if gtRel < 0 {
			break
		}
		openEnd := start + gtRel + 1
		openTag := raw[start:openEnd]
		if strings.HasSuffix(openTag, "/>") {
			out = append(out, kvPair{key: tagAttr(openTag, "name"), val: ""})
			pos = openEnd
			continue
		}
		closeRel := strings.Index(lower[openEnd:], "</parameter>")
		if closeRel < 0 {
			break
		}
		closeStart := openEnd + closeRel
		out = append(out, kvPair{
			key: tagAttr(openTag, "name"),
			val: raw[openEnd:closeStart],
		})
		pos = closeStart + len("</parameter>")
	}
	return out
}

func extractTagInner(raw, tag string) (string, bool) {
	lower := strings.ToLower(raw)
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	i := strings.Index(lower, open)
	if i < 0 {
		return "", false
	}
	j := strings.Index(lower[i+len(open):], closeTag)
	if j < 0 {
		return "", false
	}
	return raw[i+len(open) : i+len(open)+j], true
}

func tagAttr(openTag, attr string) string {
	lower := strings.ToLower(openTag)
	key := strings.ToLower(attr) + "="
	idx := strings.Index(lower, key)
	if idx < 0 {
		return ""
	}
	if idx > 0 {
		prev := openTag[idx-1]
		if prev != ' ' && prev != '\t' && prev != '\n' && prev != '\r' && prev != '<' {
			return ""
		}
	}
	val := strings.TrimLeft(openTag[idx+len(key):], " \t\r\n")
	if val == "" {
		return ""
	}
	if val[0] == '"' || val[0] == '\'' {
		q := val[0]
		end := strings.IndexByte(val[1:], q)
		if end < 0 {
			return ""
		}
		return strings.TrimSpace(val[1 : 1+end])
	}
	end := 0
	for end < len(val) && val[end] != ' ' && val[end] != '>' && val[end] != '\t' && val[end] != '\n' {
		end++
	}
	return strings.TrimSpace(val[:end])
}

func parseParamValue(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var v any
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&v); err == nil {
			return v
		}
	}
	return raw
}

func tryUnmarshalMap(s string) map[string]any {
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil
	}
	return m
}

// normalizeArgsJSON 保证返回给客户端的 arguments 一定是合法 JSON 字符串。
func normalizeArgsJSON(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "{}"
	}
	if json.Valid([]byte(trimmed)) {
		var buf bytes.Buffer
		if err := json.Compact(&buf, []byte(trimmed)); err == nil {
			return buf.String()
		}
		return trimmed
	}
	wrapped, err := json.Marshal(map[string]any{"input": trimmed})
	if err != nil {
		return "{}"
	}
	return string(wrapped)
}

func newCallID() string {
	return "call_" + core.RandomHex(12)
}

// ---- 上游 SSE 到标准 OpenAI 的统一响应转换 ----

// 以下实现上游 llm_raw_chat SSE 到标准 OpenAI Chat Completions 的统一转换。
// Chat（非流式聚合）与 ChatStream（流式增量）共用 chatProcessor，避免两份逻辑分叉。

// extractRequestToolConfig 从 OpenAI 原始请求提取工具名白名单与并行调用开关。
// 未声明 tools 或 tool_choice=none 时白名单为空（响应侧不会产出 tool_calls）。
func extractRequestToolConfig(src []byte) (map[string]bool, bool) {
	allowed := map[string]bool{}
	parallel := true
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return allowed, parallel
	}
	if list, ok := obj["tools"].([]any); ok {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name := ""
			if fn, ok := m["function"].(map[string]any); ok {
				name = strings.TrimSpace(asString(fn["name"]))
			}
			if name == "" {
				name = strings.TrimSpace(asString(m["name"]))
			}
			if name != "" {
				allowed[name] = true
			}
		}
	}
	if v, ok := obj["parallel_tool_calls"].(bool); ok && !v {
		parallel = false
	}
	if normalizeTraeToolChoice(obj["tool_choice"]) == "none" {
		allowed = map[string]bool{}
	}
	return allowed, parallel
}

// ---- 上游原生 tool_calls 跟踪器 ----

type nativeToolState struct {
	outIndex   int
	upID       string
	id         string
	name       string
	args       string
	headerSent bool
}

type nativeToolTracker struct {
	byIndex  map[int]*nativeToolState
	byPos    map[int]*nativeToolState
	states   []*nativeToolState
	emitted  int
	parallel bool
}

func newNativeToolTracker(parallel bool) *nativeToolTracker {
	return &nativeToolTracker{
		byIndex:  map[int]*nativeToolState{},
		byPos:    map[int]*nativeToolState{},
		parallel: parallel,
	}
}

// add 解析任意 SSE 帧 payload 里的结构化 tool_calls / tool_call_info，
// 兼容 OpenAI 增量分片与 Trae 累计快照两种下发方式，输出标准 delta.tool_calls。
func (t *nativeToolTracker) add(payload map[string]any, nextIndex *int) []map[string]any {
	var raw []any
	if arr, ok := payload["tool_calls"].([]any); ok {
		raw = append(raw, arr...)
	}
	if info, ok := payload["tool_call_info"].(map[string]any); ok {
		raw = append(raw, info)
	} else if info, ok := payload["toolCallInfo"].(map[string]any); ok {
		raw = append(raw, info)
	}
	if len(raw) == 0 {
		return nil
	}

	var deltas []map[string]any
	for pos, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		idxNum, hasIdx := numericIndex(m["index"])
		upID := firstNonEmptyScalar(m["id"], m["tool_call_id"], m["toolCallId"])
		fn, _ := m["function"].(map[string]any)
		if fn == nil {
			fn, _ = m["function_call"].(map[string]any)
		}
		if fn == nil {
			fn = m
		}
		name := firstNonEmptyString(fn["name"], m["name"], m["tool_name"], m["toolCallName"], m["tool_call_name"])
		argsVal := firstPresentValue(fn, "arguments", "parameters")
		if argsVal == nil {
			argsVal = firstPresentValue(m, "arguments", "input", "parameters")
		}
		argStr := argsValueString(argsVal)
		_, argsIsString := argsVal.(string)
		structuredSnapshot := argsVal != nil && !argsIsString

		st := t.findState(pos, idxNum, hasIdx, upID, name)
		if st == nil {
			if !t.parallel && t.emitted >= 1 {
				continue
			}
			st = &nativeToolState{outIndex: -1, id: newCallID(), upID: upID}
			t.states = append(t.states, st)
			t.byPos[pos] = st
			if hasIdx {
				t.byIndex[idxNum] = st
			}
		}

		argDelta := ""
		if structuredSnapshot {
			// 结构化对象形式下发的是完整参数快照，直接覆盖而非字符串拼接。
			isFirst := st.args == ""
			st.args = argStr
			if isFirst {
				argDelta = argStr
			}
		} else if argStr != "" && argStr != st.args {
			if len(argStr) > len(st.args) && strings.HasPrefix(argStr, st.args) {
				// 累计快照：只发增量差值
				argDelta = argStr[len(st.args):]
				st.args = argStr
			} else {
				// 增量分片：直接拼接
				argDelta = argStr
				st.args += argStr
			}
		}

		fnDelta := map[string]any{}
		if !st.headerSent {
			if name != "" {
				fnDelta["name"] = name
				st.name = name
			}
			if argDelta != "" {
				fnDelta["arguments"] = argDelta
			}
			if len(fnDelta) == 0 {
				continue // 空壳首帧不发，等拿到 name 或参数再发完整 header
			}
			st.headerSent = true
			// 首次真正产出内容时才分配 index，空壳帧不占号；流式 index 连续且不与文本工具冲突
			st.outIndex = *nextIndex
			*nextIndex++
			t.emitted++
			deltas = append(deltas, map[string]any{
				"index":    st.outIndex,
				"id":       st.id,
				"type":     "function",
				"function": fnDelta,
			})
			continue
		}
		if argDelta != "" {
			deltas = append(deltas, map[string]any{
				"index":    st.outIndex,
				"function": map[string]any{"arguments": argDelta},
			})
		}
	}
	return deltas
}

func (t *nativeToolTracker) findState(pos, idxNum int, hasIdx bool, upID, name string) *nativeToolState {
	if hasIdx {
		// 显式携带 index 时必须严格按 index 关联，不能回退到数组下标导致并行同名工具串线
		return t.byIndex[idxNum]
	}
	st := t.byPos[pos]
	if st == nil {
		return nil
	}
	if upID != "" && st.upID != "" && upID != st.upID {
		return nil // 同位置出现新的上游调用 ID
	}
	if name != "" && st.name != "" && name != st.name && !strings.HasPrefix(name, st.name) {
		return nil // 同位置出现不同工具名且非快照前缀
	}
	return st
}

func numericIndex(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	default:
		return 0, false
	}
}

func argsValueString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

func firstPresentValue(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func firstNonEmptyString(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func firstNonEmptyScalar(vals ...any) string {
	for _, v := range vals {
		if s := scalarString(v); s != "" {
			return s
		}
	}
	return ""
}

// ---- 统一 SSE 转换处理器 ----

type deltaEmitter func(content, reasoning string, toolDeltas []map[string]any) error

type finalToolEntry struct {
	index     int
	id        string
	name      string
	arguments string
}

type chatProcessor struct {
	think       thinkSplitter
	textTool    *toolTextParser
	native      *nativeToolTracker
	textFinal   map[int]finalToolEntry
	nextIndex   int
	hasToolCall bool
	usage       map[string]any
	finishRaw   string
	lastAccum   string
	onDelta     deltaEmitter
}

var textContentEvents = map[string]bool{
	"output":            true,
	"text_delta":        true,
	"translated_text":   true,
	"accumulated":       true,
	"assistant_message": true,
	"content_delta":     true,
	"":                  true,
	"done":              true,
}

func newChatProcessor(src []byte, onDelta deltaEmitter) *chatProcessor {
	allowed, parallel := extractRequestToolConfig(src)
	return &chatProcessor{
		textTool:  newToolTextParser(allowed, parallel),
		native:    newNativeToolTracker(parallel),
		textFinal: map[int]finalToolEntry{},
		onDelta:   onDelta,
	}
}

// processPayload 处理一帧 SSE data；done=true 表示遇到上游终止帧（done 事件）。
func (p *chatProcessor) processPayload(event string, payload map[string]any) (bool, error) {
	if event == "error" {
		return false, classifyStreamError(payload)
	}
	if event == "token_usage" {
		if u := mapUsage(payload); u != nil {
			p.usage = u
		}
		return false, nil
	}

	if fr := firstNonEmptyString(payload["finish_reason"], payload["stop_reason"]); fr != "" {
		p.finishRaw = fr
	}

	var outReasoning string
	if r := firstNonEmptyString(payload["reasoning_content"], payload["reasoning"]); r != "" {
		outReasoning += r
	} else if event == "reasoning_delta" {
		outReasoning += firstNonEmptyString(payload["text"], payload["delta"])
	}

	var rawText string
	if textContentEvents[event] {
		rawText = asString(payload["response"])
		if rawText == "" {
			rawText = firstNonEmptyString(payload["text"], payload["delta"])
		}
	}
	if rawText != "" && (event == "accumulated" || event == "assistant_message") {
		// 累计快照差分，避免整段重复拼接
		if strings.HasPrefix(rawText, p.lastAccum) {
			rawText = rawText[len(p.lastAccum):]
			p.lastAccum += rawText
		} else if p.lastAccum != "" && strings.HasPrefix(p.lastAccum, rawText) {
			rawText = "" // 过期的短快照，忽略
		} else {
			p.lastAccum = rawText
		}
	}

	var outContent string
	var toolDeltas []map[string]any
	if rawText != "" {
		vis, embeddedThink := p.think.feed(rawText)
		outReasoning += embeddedThink
		content, calls := p.textTool.feed(vis)
		outContent += content
		for _, c := range calls {
			toolDeltas = append(toolDeltas, p.openAIToolDelta(c))
		}
	}

	if nativeDeltas := p.native.add(payload, &p.nextIndex); len(nativeDeltas) > 0 {
		toolDeltas = append(toolDeltas, nativeDeltas...)
	}

	if len(toolDeltas) > 0 {
		p.hasToolCall = true
	}
	if outContent != "" || outReasoning != "" || len(toolDeltas) > 0 {
		if err := p.onDelta(outContent, outReasoning, toolDeltas); err != nil {
			return false, err
		}
	}
	return event == "done", nil
}

// flush 在扫描结束后清空解析器缓冲，把残余正文与已完成工具调用全部发出。
func (p *chatProcessor) flush() error {
	vis, reasoning := p.think.flush()
	content, calls := p.textTool.feed(vis)
	tailContent, tailCalls := p.textTool.flush()
	content += tailContent
	calls = append(calls, tailCalls...)

	var toolDeltas []map[string]any
	for _, c := range calls {
		toolDeltas = append(toolDeltas, p.openAIToolDelta(c))
	}
	if len(toolDeltas) > 0 {
		p.hasToolCall = true
	}
	if content != "" || reasoning != "" || len(toolDeltas) > 0 {
		return p.onDelta(content, reasoning, toolDeltas)
	}
	return nil
}

func (p *chatProcessor) openAIToolDelta(c parsedToolCall) map[string]any {
	idx := p.nextIndex
	p.nextIndex++
	id := newCallID()
	p.textFinal[idx] = finalToolEntry{index: idx, id: id, name: c.name, arguments: c.arguments}
	return map[string]any{
		"index": idx,
		"id":    id,
		"type":  "function",
		"function": map[string]any{
			"name":      c.name,
			"arguments": c.arguments,
		},
	}
}

// finalToolCalls 返回非流式聚合后的完整工具调用列表（按 index 排序，arguments 为合法 JSON 字符串）。
func (p *chatProcessor) finalToolCalls() []any {
	entries := make([]finalToolEntry, 0, len(p.native.states)+len(p.textFinal))
	for _, st := range p.native.states {
		if st.headerSent && st.name != "" {
			entries = append(entries, finalToolEntry{index: st.outIndex, id: st.id, name: st.name, arguments: st.args})
		}
	}
	for _, entry := range p.textFinal {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].index < entries[j].index })

	out := make([]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{
			"id":   e.id,
			"type": "function",
			"function": map[string]any{
				"name":      e.name,
				"arguments": normalizeArgsJSON(e.arguments),
			},
		})
	}
	return out
}

func (p *chatProcessor) finishReasonString() string {
	if p.hasToolCall {
		return "tool_calls"
	}
	switch strings.ToLower(strings.TrimSpace(p.finishRaw)) {
	case "length", "max_tokens":
		return "length"
	case "content_filter":
		return "content_filter"
	default:
		return "stop"
	}
}

// mapUsage 把上游 token_usage 事件映射成 OpenAI usage 结构。
// 兼容顶层平铺字段与 {"usage": {...}} 嵌套，以及 input_tokens/output_tokens 命名。
func mapUsage(payload map[string]any) map[string]any {
	src := payload
	if nested, ok := payload["usage"].(map[string]any); ok {
		src = nested
	}
	usage := map[string]any{}
	if v, ok := src["prompt_tokens"]; ok {
		usage["prompt_tokens"] = v
	} else if v, ok := src["input_tokens"]; ok {
		usage["prompt_tokens"] = v
	}
	if v, ok := src["completion_tokens"]; ok {
		usage["completion_tokens"] = v
	} else if v, ok := src["output_tokens"]; ok {
		usage["completion_tokens"] = v
	}
	if v, ok := src["total_tokens"]; ok {
		usage["total_tokens"] = v
	} else if pt, okPT := usage["prompt_tokens"].(float64); okPT {
		if ct, okCT := usage["completion_tokens"].(float64); okCT {
			usage["total_tokens"] = pt + ct
		}
	}
	if v, ok := src["reasoning_tokens"]; ok {
		usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": v}
	}
	if len(usage) == 0 {
		return nil
	}
	return usage
}

// ---- 对话通道路由（raw / auto 回退 / remote） ----

// Chat 执行一次非流式对话。默认 auto 模式下先走 llm_raw_chat；
// 若上游返回 4011（部分免费套餐直连裸聊天通道被上游关闭）则自动回退 Remote SOLO Agent 通道。
func Chat(ctx context.Context, baseURL string, req ChatRequest) ([]byte, error) {
	switch req.Channel {
	case "remote":
		return remoteChat(ctx, baseURL, req)
	case "raw":
		return chatRaw(ctx, baseURL, req)
	}
	out, err := chatRaw(ctx, baseURL, req)
	if err != nil && isRemoteFallbackError(err) {
		return remoteChat(ctx, baseURL, req)
	}
	return out, err
}

// ChatStream 执行一次流式对话；auto 模式下仅在尚未向客户端发出任何 chunk 时允许回退 Remote。
func ChatStream(ctx context.Context, baseURL string, req ChatRequest, onChunk StreamChunkHandler) error {
	switch req.Channel {
	case "remote":
		return remoteChatStream(ctx, baseURL, req, onChunk)
	case "raw":
		return chatRawStream(ctx, baseURL, req, onChunk)
	}
	emitted := false
	err := chatRawStream(ctx, baseURL, req, func(chunk []byte) error {
		emitted = true
		return onChunk(chunk)
	})
	if err != nil && !emitted && isRemoteFallbackError(err) {
		return remoteChatStream(ctx, baseURL, req, onChunk)
	}
	return err
}

func isRemoteFallbackError(err error) bool {
	var f *core.Failure
	if errors.As(err, &f) && f != nil {
		return f.Code == "4011"
	}
	return false
}

// ---- Remote（/api/remote/v1/chat_sessions + /events）通道 ----

const remoteChatSessionsPath = "/api/remote/v1/chat_sessions"

func applyRemoteHeaders(req *http.Request, cred *Credential, cfg Config, sse bool) {
	token := cred.AccessToken
	req.Header.Set("Content-Type", "application/json")
	if sse {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+token)
	req.Header.Set("X-Cloudide-Token", token)
	req.Header.Set("X-Ide-Token", token)
	req.Header.Set("X-Trae-Client-Type", "web")
	if cfg.Region == RegionGlobal {
		req.Header.Set("X-Preferenced-Language", "en")
		req.Header.Set("x-user-region", "US")
		req.Header.Set("Origin", "https://solo.trae.ai")
	} else {
		req.Header.Set("X-Preferenced-Language", "zh-CN")
		req.Header.Set("x-user-region", "CN")
		req.Header.Set("Origin", "https://solo.trae.cn")
	}
	req.Header.Set("Referer", req.Header.Get("Origin")+"/")
	req.Header.Set("User-Agent", "Mozilla/5.0")
}

// runRemote 创建 Remote 会话并流式消费 /events，将解析后的事件交给 proc。
func runRemote(ctx context.Context, baseURL string, req ChatRequest, proc *remoteProcessor) error {
	cfg := req.Profile
	if cfg.VendorID == "" {
		cfg = configForCredential(req.Credential)
	}
	host := strings.TrimRight(baseURL, "/")
	if host == "" {
		host = strings.TrimRight(cfg.ChatHost, "/")
	}
	if host == "" {
		host = HostChatCN
	}

	modelName := requestModelName(req.Body, cfg)
	var entry *remoteModelEntry
	rc := req.remoteCatalog
	if rc == nil {
		rc = &remoteCatalogCache{}
	}
	byName, _, okCat := rc.load(ctx, req.Credential, cfg, false)
	if okCat {
		if e, ok := byName[strings.ToLower(modelName)]; ok {
			eCopy := e
			entry = &eCopy
		}
	}

	body := buildRemoteBody(req.Body, cfg, modelName, entry)
	bodyRaw, errMarshal := json.Marshal(body)
	if errMarshal != nil {
		return errMarshal
	}

	createURL := host + remoteChatSessionsPath
	cReq, errNew := http.NewRequestWithContext(ctx, http.MethodPost, createURL, bytes.NewReader(bodyRaw))
	if errNew != nil {
		return errNew
	}
	applyRemoteHeaders(cReq, req.Credential, cfg, false)

	cResp, errDo := hostbridge.Client(ctx, perRequestTimeout).Do(cReq)
	if errDo != nil {
		return errDo
	}
	defer func() { _ = cResp.Body.Close() }()
	cRaw, errRead := io.ReadAll(io.LimitReader(cResp.Body, 4<<20))
	if errRead != nil {
		return errRead
	}
	if cResp.StatusCode >= 400 {
		return Classify(cResp.StatusCode, string(cRaw))
	}

	var created struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			SessionID string `json:"chat_session_id"`
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if errJSON := json.Unmarshal(cRaw, &created); errJSON != nil {
		return &core.Failure{Kind: core.FailureKindTransient, Msg: "Remote 会话响应解析失败"}
	}
	if (created.Code != 0 && created.Data.SessionID == "") || created.Data.SessionID == "" || created.Data.MessageID == "" {
		msg := firstNonEmptyString(created.Message, string(cRaw))
		codeStr := ""
		if created.Code != 0 {
			codeStr = fmt.Sprint(created.Code)
		}
		return &core.Failure{Kind: core.FailureKindBadParams, Code: codeStr, Msg: msg}
	}

	evURL := host + remoteChatSessionsPath + "/" + url.PathEscape(created.Data.SessionID) +
		"/events?reply_to_message_id=" + url.QueryEscape(created.Data.MessageID)
	eReq, errEv := http.NewRequestWithContext(ctx, http.MethodGet, evURL, nil)
	if errEv != nil {
		return errEv
	}
	applyRemoteHeaders(eReq, req.Credential, cfg, true)

	eResp, errDoEv := hostbridge.StreamClient(ctx, 0).Do(eReq)
	if errDoEv != nil {
		return errDoEv
	}
	defer func() { _ = eResp.Body.Close() }()
	if eResp.StatusCode >= 400 {
		rawErr, _ := io.ReadAll(io.LimitReader(eResp.Body, 1<<20))
		return Classify(eResp.StatusCode, string(rawErr))
	}

	scanner := hostbridge.NewSSEScanner(eResp.Body)
	currentEvent := ""
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			currentEvent = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			return proc.flush()
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			continue
		}
		done, err := proc.handleEvent(currentEvent, payload)
		if err != nil {
			return err
		}
		if done {
			return proc.flush()
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return proc.flush()
}

func buildRemoteBody(src []byte, cfg Config, modelName string, entry *remoteModelEntry) map[string]any {
	var obj map[string]any
	_ = json.Unmarshal(src, &obj)

	allowed, parallel := extractRequestToolConfig(src)
	toolChoice := normalizeTraeToolChoice(obj["tool_choice"])

	// 收集精简后的工具 schema 供文本桥接 prompt 使用（不发给上游 tools 字段）。
	var toolDefs []map[string]any
	if rawTools, ok := obj["tools"].([]any); ok && len(allowed) > 0 {
		for _, item := range rawTools {
			tm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			fn, _ := tm["function"].(map[string]any)
			if fn == nil {
				fn = tm
			}
			name := strings.TrimSpace(asString(fn["name"]))
			if name == "" || !allowed[name] {
				continue
			}
			def := map[string]any{"name": name}
			if desc, ok := fn["description"].(string); ok && desc != "" {
				def["description"] = desc
			}
			if params, ok := fn["parameters"]; ok {
				def["parameters"] = params
			}
			toolDefs = append(toolDefs, def)
		}
	}

	msgs, _ := obj["messages"].([]any)
	sysPrompt := buildRemoteToolPrompt(toolDefs, toolChoice, parallel, hasRemoteToolHistory(msgs))

	var items []any
	var flatParts []string
	addItem := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		items = append(items, map[string]any{"type": "text", "data": map[string]any{"content": text}})
		flatParts = append(flatParts, text)
	}

	if sysPrompt != "" {
		addItem("[System]\n" + sysPrompt)
	}

	for _, mi := range msgs {
		m, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(asString(m["role"])))
		if role == "developer" {
			role = "system"
		} else if role == "function" {
			role = "tool"
		}
		text := remoteContentText(m["content"])

		switch role {
		case "system":
			addItem("[System]\n" + text)
		case "assistant":
			calls := normalizeAssistantToolCalls(m)
			if len(calls) > 0 {
				if strings.TrimSpace(text) != "" {
					addItem(text)
				}
				for _, c := range calls {
					cm := c.(map[string]any)
					fn := cm["function"].(map[string]any)
					tcText := fmt.Sprintf("[Client Tool Call: %v %v]\nArguments: %v", cm["id"], fn["name"], fn["arguments"])
					addItem(tcText)
				}
			} else if strings.TrimSpace(text) != "" {
				addItem(text)
			}
		case "tool":
			id := scalarString(m["tool_call_id"])
			name := asString(m["name"])
			if name == "" {
				name = "tool"
			}
			addItem(fmt.Sprintf("[Client Tool Result: %s %s status=succeeded]\n%s", id, name, text))
		default:
			addItem(text)
		}
	}

	if len(items) == 0 {
		// 保底一个非空文本块，避免上游报 invalid_message_json
		addItem("你好")
	}

	queryRaw, _ := json.Marshal([]any{
		map[string]any{"type": "text", "data": map[string]any{"content": strings.Join(flatParts, "\n\n")}},
	})

	lang, scope := "zh-cn", "marscode-cn"
	if cfg.Region == RegionGlobal {
		lang, scope = "en-us", "marscode-us"
	}
	commonRaw, _ := json.Marshal(map[string]any{
		"language": lang, "app_language": lang, "quality": "stable",
		"app_version": "1.0.0.1229", "tenant": "marscode", "scope": scope,
		"region": "cn", "aiRegion": "cn", "solo_chat_mode": "code",
	})
	if cfg.Region == RegionGlobal {
		commonRaw, _ = json.Marshal(map[string]any{
			"language": "en-us", "app_language": "en", "quality": "stable",
			"app_version": "1.0.0.1229", "tenant": "marscode", "scope": "marscode-us",
			"region": "US-East", "aiRegion": "US-East", "solo_chat_mode": "code",
		})
	}

	initial := map[string]any{
		"chat_session_id": "",
		"content":         items,
		"query":           string(queryRaw),
		"agent_type":      "solo_agent_remote",
		"agent_id":        "solo_agent_remote",
		"common_params":   string(commonRaw),
	}

	if entry != nil {
		initial["model_name"] = entry.Name
		initial["model_selection_strategy"] = "manual"
		initial["model_config_source"] = entry.ConfigSrc
		isPreset := true
		if v, ok := entry.Custom["is_preset"].(bool); ok {
			isPreset = v
		}
		initial["model_is_preset"] = isPreset
		if prov, ok := entry.Custom["provider"].(string); ok && prov != "" {
			initial["model_provider"] = prov
		}
		initial["custom_model"] = entry.Custom
	} else {
		initial["model_name"] = ""
		initial["model_selection_strategy"] = "auto"
	}

	return map[string]any{
		"mode":                "code",
		"environment_id":      "default",
		"initial_message":     initial,
		"env":                 "remote",
		"auto_create_project": false,
		"origin":              "web",
	}
}

func remoteContentText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if list, ok := v.([]any); ok {
		parts := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				parts = append(parts, s)
			} else if m, ok := item.(map[string]any); ok {
				if s, ok := m["text"].(string); ok && s != "" {
					parts = append(parts, s)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func hasRemoteToolHistory(msgs []any) bool {
	for _, mi := range msgs {
		m, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(asString(m["role"])))
		if role == "tool" || role == "function" {
			return true
		}
		if tc, ok := m["tool_calls"].([]any); ok && len(tc) > 0 {
			return true
		}
	}
	return false
}

// buildRemoteToolPrompt 使用经过上游实测验证的 Remote 文本工具桥接措辞：
// 给模型“连接在用户本地应用上的 Trae Code”身份设定，要求用 <opencode_tool_call> 输出客户端工具调用，
// 明确禁止改用沙箱内置工具（ls/grep/WebSearch 等）。
func buildRemoteToolPrompt(toolDefs []map[string]any, toolChoice string, parallel bool, hasHistory bool) string {
	if len(toolDefs) == 0 {
		if hasHistory {
			return "Continue from the previous client tool results and answer the user directly in natural language. Do not use built-in sandbox tools."
		}
		return ""
	}
	rawSchemas, _ := json.Marshal(toolDefs)
	lines := []string{
		"You are Trae Code connected to the user's local application.",
		"The external Trae-compatible terminal client application that started this conversation provides the client tools below.",
		"Environment facts and execution results may only come from a client tool result in this conversation. If no tool result provided a fact, do not state it.",
		"If a tool can answer the question, call it proactively and wait for the external client result.",
		"Never repeat a completed tool call; do not describe that server's Linux filesystem as the caller workspace.",
		"Client tools are NOT native/server functions: never invoke them through function calling or any built-in tool, and never fall back to server tools (LS, Glob, Read, terminal, WebSearch, Task, Grep).",
		"Available client tool definitions and input schemas (JSON):",
		string(rawSchemas),
		"To call a tool, emit one block per call in this format and no prose or final answer in the same turn: <opencode_tool_call>{\"name\":\"tool_name\",\"input\":{}}</opencode_tool_call>}</opencode_tool_call>. Omit the id field (the client assigns it), use an exact declared tool name, and fill input according to the schema.",
		"After the client returns a tool result, continue from that result until the user's request is complete.",
		"Response format: your visible reply must contain only the final answer. Start with the result itself.",
	}
	switch toolChoice {
	case "none":
		lines = append(lines, "Tool choice is none: do not request a tool.")
	case "required":
		lines = append(lines, "Tool choice is required: request an available client tool before answering.")
	default:
		if toolChoice != "" && toolChoice != "auto" {
			lines = append(lines, fmt.Sprintf("Tool choice requires the client tool named %s.", toolChoice))
		}
	}
	if !parallel {
		lines = append(lines, "Request at most one tool per turn.")
	}
	return strings.Join(lines, "\n")
}

// ---- Remote 流事件解析与 OpenAI 转换 ----

type remoteProcessor struct {
	think       thinkSplitter
	textTool    *toolTextParser
	allowed     map[string]bool
	nextIndex   int
	hasToolCall bool
	streamed    strings.Builder
	summary     string
	usage       map[string]any
	lastVis     map[string]string
	lastRsn     map[string]string
	lastRsnPid  string
	textFinal   map[int]finalToolEntry
	onDelta     deltaEmitter
}

func newRemoteProcessor(src []byte, onDelta deltaEmitter) *remoteProcessor {
	allowed, parallel := extractRequestToolConfig(src)
	return &remoteProcessor{
		textTool:  newToolTextParser(allowed, parallel),
		allowed:   allowed,
		lastVis:   map[string]string{},
		lastRsn:   map[string]string{},
		textFinal: map[int]finalToolEntry{},
		onDelta:   onDelta,
	}
}

// diffSnapshot 对上游累计快照做差分；若上游清空或回退字段（如 finish 时 thought 清空）不撤回也不重复发。
func diffSnapshot(last, next string) (string, string) {
	if next == "" || next == last {
		return "", last
	}
	if strings.HasPrefix(next, last) {
		return next[len(last):], next
	}
	if strings.Contains(last, next) {
		return "", last
	}
	return "", next
}

func (p *remoteProcessor) pushVisible(text string) (string, string, []parsedToolCall) {
	vis, embedded := p.think.feed(text)
	outContent, calls := p.textTool.feed(vis)
	if outContent != "" {
		p.streamed.WriteString(outContent)
	}
	return outContent, embedded, calls
}

func (p *remoteProcessor) makeToolDelta(c parsedToolCall) map[string]any {
	idx := p.nextIndex
	p.nextIndex++
	id := newCallID()
	p.textFinal[idx] = finalToolEntry{index: idx, id: id, name: c.name, arguments: c.arguments}
	return map[string]any{
		"index": idx,
		"id":    id,
		"type":  "function",
		"function": map[string]any{
			"name":      c.name,
			"arguments": c.arguments,
		},
	}
}

func (p *remoteProcessor) emitDelta(content, reasoning string, calls []parsedToolCall) error {
	var toolDeltas []map[string]any
	for _, c := range calls {
		toolDeltas = append(toolDeltas, p.makeToolDelta(c))
	}
	if len(toolDeltas) > 0 {
		p.hasToolCall = true
	}
	if content == "" && reasoning == "" && len(toolDeltas) == 0 {
		return nil
	}
	return p.onDelta(content, reasoning, toolDeltas)
}

func (p *remoteProcessor) handleEvent(event string, payload map[string]any) (bool, error) {
	switch event {
	case "error":
		return false, classifyStreamError(payload)
	case "token_usage":
		if u := mapUsage(payload); u != nil {
			p.usage = u
		}
		return false, nil
	case "plan_item", "planItem":
		pid := asString(payload["id"])
		if pid == "" {
			pid = "default"
		}
		rc := firstNonEmptyString(payload["reasoning_content"], payload["reasoningContent"])
		rsnDelta, newR := diffSnapshot(p.lastRsn[pid], rc)
		p.lastRsn[pid] = newR
		if rsnDelta != "" && p.lastRsnPid != "" && p.lastRsnPid != pid {
			rsnDelta = "\n" + rsnDelta
		}
		if rsnDelta != "" {
			p.lastRsnPid = pid
		}

		visSnap := remoteContentText(payload["content"])
		if visSnap == "" {
			if _, hasRC := payload["reasoning_content"]; hasRC {
				visSnap = asString(payload["thought"])
			} else if _, hasRC2 := payload["reasoningContent"]; hasRC2 {
				visSnap = asString(payload["thought"])
			}
		}
		visDelta, newVis := diffSnapshot(p.lastVis[pid], visSnap)
		p.lastVis[pid] = newVis

		if tci, ok := payload["tool_call_info"].(map[string]any); ok {
			if asString(tci["name"]) == "finish" {
				if params, ok := tci["params"].(map[string]any); ok {
					if s := asString(params["summary"]); strings.TrimSpace(s) != "" {
						p.summary = s
					}
				}
			}
		}

		content, embRsn, calls := p.pushVisible(visDelta)
		return false, p.emitDelta(content, rsnDelta+embRsn, calls)
	case "message", "assistant_message", "response", "text", "output":
		text := remoteContentText(payload["content"])
		if text == "" {
			text = firstNonEmptyString(payload["response"], payload["text"], payload["delta"])
		}
		rsn := firstNonEmptyString(payload["reasoning_content"], payload["reasoning"])
		vis, embedded := p.think.feed(text)
		outContent, calls := p.textTool.feed(vis)
		if outContent != "" {
			p.streamed.WriteString(outContent)
		}
		return false, p.emitDelta(outContent, rsn+embedded, calls)
	case "done":
		return true, nil
	}
	return false, nil
}

func (p *remoteProcessor) flush() error {
	vis, rsn := p.think.flush()
	content, calls := p.textTool.feed(vis)
	tailC, tailCalls := p.textTool.flush()
	content += tailC
	calls = append(calls, tailCalls...)
	if content != "" {
		p.streamed.WriteString(content)
	}
	if err := p.emitDelta(content, rsn, calls); err != nil {
		return err
	}

	if !p.hasToolCall && strings.TrimSpace(p.summary) != "" {
		checker := newToolTextParser(p.allowed, true)
		_, tc1 := checker.feed(p.summary)
		_, tc2 := checker.flush()
		sumCalls := append(tc1, tc2...)
		if len(sumCalls) > 0 {
			return p.emitDelta("", "", sumCalls)
		}
		streamed := p.streamed.String()
		addition := ""
		if streamed == "" {
			addition = p.summary
		} else if strings.HasPrefix(p.summary, streamed) {
			addition = p.summary[len(streamed):]
		}
		if addition != "" {
			p.streamed.WriteString(addition)
			return p.onDelta(addition, "", nil)
		}
	}
	return nil
}

func (p *remoteProcessor) finishReasonString() string {
	if p.hasToolCall {
		return "tool_calls"
	}
	return "stop"
}

func (p *remoteProcessor) finalToolCalls() []any {
	indices := make([]int, 0, len(p.textFinal))
	for idx := range p.textFinal {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	out := make([]any, 0, len(indices))
	for _, idx := range indices {
		e := p.textFinal[idx]
		out = append(out, map[string]any{
			"id":   e.id,
			"type": "function",
			"function": map[string]any{
				"name":      e.name,
				"arguments": normalizeArgsJSON(e.arguments),
			},
		})
	}
	return out
}

func remoteChat(ctx context.Context, baseURL string, req ChatRequest) ([]byte, error) {
	var contentSB, reasoningSB strings.Builder
	proc := newRemoteProcessor(req.Body, func(content, reasoning string, _ []map[string]any) error {
		contentSB.WriteString(content)
		reasoningSB.WriteString(reasoning)
		return nil
	})
	if err := runRemote(ctx, baseURL, req, proc); err != nil {
		return nil, err
	}

	cfg := req.Profile
	if cfg.VendorID == "" {
		cfg = configForCredential(req.Credential)
	}
	toolCalls := proc.finalToolCalls()

	message := map[string]any{"role": "assistant"}
	if contentSB.Len() > 0 || len(toolCalls) == 0 {
		message["content"] = contentSB.String()
	} else {
		message["content"] = nil
	}
	if reasoningSB.Len() > 0 {
		message["reasoning_content"] = reasoningSB.String()
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}

	out := map[string]any{
		"id":      "chatcmpl-" + core.RandomHex(6),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   requestModelName(req.Body, cfg),
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": proc.finishReasonString(),
			},
		},
	}
	if proc.usage != nil {
		out["usage"] = proc.usage
	}
	return json.Marshal(out)
}

func remoteChatStream(ctx context.Context, baseURL string, req ChatRequest, onChunk StreamChunkHandler) error {
	chunkID := "chatcmpl-" + core.RandomHex(6)
	created := time.Now().Unix()

	modelLabel := func() string {
		cfg := req.Profile
		if cfg.VendorID == "" {
			cfg = configForCredential(req.Credential)
		}
		return requestModelName(req.Body, cfg)
	}()

	emit := func(delta map[string]any, finishReason any) error {
		chunk := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   modelLabel,
			"choices": []any{
				map[string]any{
					"index":         0,
					"delta":         delta,
					"finish_reason": finishReason,
				},
			},
		}
		rawChunk, errMarshal := json.Marshal(chunk)
		if errMarshal != nil {
			return errMarshal
		}
		return onChunk(rawChunk)
	}

	sentRole := false
	proc := newRemoteProcessor(req.Body, func(content, reasoning string, toolDeltas []map[string]any) error {
		if content != "" || reasoning != "" {
			delta := map[string]any{}
			if !sentRole {
				delta["role"] = "assistant"
				sentRole = true
			}
			if content != "" {
				delta["content"] = content
			}
			if reasoning != "" {
				delta["reasoning_content"] = reasoning
			}
			if err := emit(delta, nil); err != nil {
				return err
			}
		}
		if len(toolDeltas) > 0 {
			delta := map[string]any{"tool_calls": toolDeltas}
			if !sentRole {
				delta["role"] = "assistant"
				sentRole = true
			}
			if err := emit(delta, nil); err != nil {
				return err
			}
		}
		return nil
	})

	if err := runRemote(ctx, baseURL, req, proc); err != nil {
		return err
	}

	finalDelta := map[string]any{}
	if !sentRole {
		finalDelta["role"] = "assistant"
	}
	if err := emit(finalDelta, proc.finishReasonString()); err != nil {
		return err
	}
	if proc.usage != nil {
		chunk := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   modelLabel,
			"choices": []any{},
			"usage":   proc.usage,
		}
		rawChunk, errMarshal := json.Marshal(chunk)
		if errMarshal != nil {
			return errMarshal
		}
		return onChunk(rawChunk)
	}
	return nil
}
