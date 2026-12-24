package trae

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"freetier2api-plugin/internal/core"
)

// 本文件实现 Trae 家族的上游错误分类：解析 Trae 家族上游错误码与业务码。

// Classify 把 Trae 上游响应分类成共享的上游错误。
func Classify(status int, body string) *core.Failure {
	var payload struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
		Msg     string `json:"msg"`
	}
	_ = json.Unmarshal([]byte(body), &payload)
	code := anyCodeToInt(payload.Code)
	msg := core.FirstNonEmpty(payload.Message, payload.Msg)
	if msg == "" && !strings.HasPrefix(strings.TrimSpace(body), "{") {
		msg = body
	}
	return classifyFailure(status, code, msg)
}

// classifyStreamError 处理 HTTP 200 SSE 流里的 event: error 业务错误帧。
//
// 上游把限流（4011）、套餐/额度限制（1005）、模型不可用（4023）等业务错误包在
// 200 的 SSE 事件里下发。这里返回带分类的 *core.Failure（Status=0 由 Kind 推导
// 对外 HTTP 状态码），否则普通 fmt.Errorf 会被 ToPluginError 统一折成 502，
// 掩盖真实的 429 限流与 402 额度不足，并触发宿主盲目换号重试。
func classifyStreamError(payload map[string]any) *core.Failure {
	code := anyCodeToInt(payload["code"])
	msg := core.FirstNonEmpty(asString(payload["message"]), asString(payload["msg"]), asString(payload["error"]))
	return classifyFailure(0, code, msg)
}

func anyCodeToInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		s := strings.TrimSpace(n)
		iv, _ := strconv.Atoi(s)
		return iv
	case json.Number:
		iv, _ := n.Int64()
		return int(iv)
	default:
		return 0
	}
}

func classifyFailure(status, bizCode int, msg string) *core.Failure {
	codeStr := ""
	if bizCode != 0 {
		codeStr = intString(bizCode)
	}

	switch {
	case status == 401 || bizCode == 4001 || bizCode == 401:
		return &core.Failure{Kind: core.FailureKindCredential, Status: status, Code: codeStr, Msg: core.FirstNonEmpty(msg, "凭证无效或已过期")}
	case bizCode == 1005:
		// 1005 是套餐/硬额度限制，不是凭证失效。
		return &core.Failure{Kind: core.FailureKindHardCredit, Status: status, Code: "1005", Msg: core.FirstNonEmpty(msg, "套餐权益不足（1005）")}
	case bizCode == 4008:
		return &core.Failure{Kind: core.FailureKindQuota, Status: status, Code: "4008", Msg: core.FirstNonEmpty(msg, "额度不足")}
	case status == 429 || bizCode == 429 || bizCode == 4011 || strings.Contains(strings.ToLower(msg), "rate limit"):
		// 4011 是上游 llm_raw_chat 常见的限流业务码（SSE error 帧下发）。
		return &core.Failure{Kind: core.FailureKindRateLimit, Status: status, Code: codeStr, Msg: core.FirstNonEmpty(msg, "上游请求频率超限，请稍后重试")}
	case bizCode == 9074:
		// 9074 = 设备级签到人数过多：可稍后重试，但不是 HTTP 限流。
		return &core.Failure{Kind: core.FailureKindBusy, Status: status, Code: "9074", Msg: core.FirstNonEmpty(msg, "签到人数过多，请稍后再试")}
	case bizCode == 4023:
		// 4023 model is unknown：模型名/wire id 不在当前 function 命名空间或账号无此模型。
		return &core.Failure{Kind: core.FailureKindNotFound, Status: status, Code: codeStr, Msg: core.FirstNonEmpty(msg, "模型不存在或当前通道不可用")}
	case status >= 500:
		return &core.Failure{Kind: core.FailureKindTransient, Status: status, Code: codeStr, Msg: msg}
	default:
		return &core.Failure{Kind: core.FailureKindClient, Status: status, Code: codeStr, Msg: msg}
	}
}

func intString(value int) string {
	if value == 0 {
		return ""
	}
	return fmt.Sprintf("%d", value)
}
