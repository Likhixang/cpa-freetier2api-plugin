package trae

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"freetier2api-plugin/internal/core"
)

func remoteSSE(events [][2]any) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString(testSSEFrame(ev[0].(string), ev[1].(map[string]any)))
	}
	return b.String()
}

func decodeMap(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode json: %v (%s)", err, string(b))
	}
	return m
}

func remoteModelCatalogJSON() string {
	return `{"code":0,"message":"success","data":{"groups":[{"raw_chat_function":"solo_agent_remote","models":[{"name":"glm-5.2","display_name":"GLM-5.2","config_source":1,"is_preset":true,"context_window_tokens":{"dev":200000}}]}]}}`
}

type remoteMockOpts struct {
	events         string
	createStatus   int
	rawCalls       *int32
	remoteCalls    *int32
	capturedCreate *[]map[string]any
}

func setupRemoteServer(t *testing.T, opts remoteMockOpts) string {
	t.Helper()
	stubHost(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == EpModels:
			_, _ = w.Write([]byte(catalogFixture))
		case r.URL.Path == EpChat:
			if opts.rawCalls != nil {
				atomic.AddInt32(opts.rawCalls, 1)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(testSSEFrame("error", map[string]any{"code": 4011, "message": "exceeded the rate limit"})))
		case strings.HasSuffix(r.URL.Path, "/api/remote/v1/models"):
			_, _ = w.Write([]byte(remoteModelCatalogJSON()))
		case strings.HasSuffix(r.URL.Path, "/api/remote/v1/chat_sessions"):
			if opts.remoteCalls != nil {
				atomic.AddInt32(opts.remoteCalls, 1)
			}
			if opts.capturedCreate != nil {
				b, _ := io.ReadAll(r.Body)
				var m map[string]any
				_ = json.Unmarshal(b, &m)
				*opts.capturedCreate = append(*opts.capturedCreate, m)
			}
			if opts.createStatus != 0 && opts.createStatus >= 400 {
				w.WriteHeader(opts.createStatus)
				_, _ = w.Write([]byte(`{"code":1005,"message":"no credit"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"chat_session_id":"sess-1","message_id":"msg-1"}}`))
		case strings.Contains(r.URL.Path, "/events"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(opts.events))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestRemoteSummaryOnlyAndThoughtClearing(t *testing.T) {
	events1 := remoteSSE([][2]any{
		{"plan_item", map[string]any{"id": "p0", "thought": "", "reasoning_content": "思考中", "tool_call_info": map[string]any{"name": "EnvironmentSetup"}}},
		{"plan_item", map[string]any{"id": "p0", "thought": "", "reasoning_content": "思考中思考完毕"}},
		{"plan_item", map[string]any{"id": "p1", "thought": "你好，", "reasoning_content": ""}},
		{"plan_item", map[string]any{"id": "p1", "thought": "你好，世界", "reasoning_content": ""}},
		{"plan_item", map[string]any{"id": "p1", "thought": "", "tool_call_info": map[string]any{"name": "finish", "params": map[string]any{"summary": "你好，世界"}}}},
		{"token_usage", map[string]any{"prompt_tokens": 100, "completion_tokens": 10, "total_tokens": 110}},
		{"done", map[string]any{"status": "completed"}},
	})
	srv1 := setupRemoteServer(t, remoteMockOpts{events: events1})
	res1, err := Chat(context.Background(), "", ChatRequest{
		Credential: testCredential(), Profile: testConfig(t, srv1), Channel: "remote",
		Body: []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("Chat 1: %v", err)
	}
	out1 := decodeMap(t, res1)
	msg := firstChoiceMessage(t, out1)
	if msg["content"] != "你好，世界" {
		t.Errorf("thought 清空后正文应为 '你好，世界' 且不重复, got %v", msg["content"])
	}
	if len(toolCallsOf(msg)) != 0 {
		t.Error("内部沙箱工具 EnvironmentSetup/finish 不得作为外部 tool_calls 返回")
	}
	if msg["reasoning_content"] != "思考中思考完毕" {
		t.Errorf("reasoning_content 差分合并异常: %v", msg["reasoning_content"])
	}
	if finishReasonOf(out1) != "stop" {
		t.Errorf("finish_reason = %v, want stop", finishReasonOf(out1))
	}
	usage := out1["usage"].(map[string]any)
	if usage["total_tokens"] != float64(110) {
		t.Errorf("usage.total_tokens = %v", usage["total_tokens"])
	}

	events2 := remoteSSE([][2]any{
		{"plan_item", map[string]any{"id": "p1", "thought": "", "reasoning_content": "想一下", "tool_call_info": map[string]any{"name": "finish", "params": map[string]any{"summary": "我是 GLM 模型"}}}},
		{"done", map[string]any{"status": "completed"}},
	})
	srv2 := setupRemoteServer(t, remoteMockOpts{events: events2})
	res2, err2 := Chat(context.Background(), "", ChatRequest{
		Credential: testCredential(), Profile: testConfig(t, srv2), Channel: "remote",
		Body: []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err2 != nil {
		t.Fatal(err2)
	}
	msg2 := firstChoiceMessage(t, decodeMap(t, res2))
	if msg2["content"] != "我是 GLM 模型" {
		t.Errorf("finish.summary 兜底正文失败: %v", msg2["content"])
	}
}

func TestRemoteToolCallBridgingNoDuplicate(t *testing.T) {
	tcXML := `<opencode_tool_call>{"name":"get_weather","input":{"city":"北京"}}</opencode_tool_call>`
	events := remoteSSE([][2]any{
		{"plan_item", map[string]any{"id": "p1", "thought": tcXML[:25], "reasoning_content": ""}},
		{"plan_item", map[string]any{"id": "p1", "thought": tcXML, "reasoning_content": "", "tool_call_info": map[string]any{"name": "finish", "params": map[string]any{"summary": tcXML}}}},
		{"done", map[string]any{"status": "completed"}},
	})
	srv := setupRemoteServer(t, remoteMockOpts{events: events})
	res, err := Chat(context.Background(), "", ChatRequest{
		Credential: testCredential(), Profile: testConfig(t, srv), Channel: "remote",
		Body: []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"查天气"}],"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}]}`),
	})
	if err != nil {
		t.Fatalf("Chat tool: %v", err)
	}
	out := decodeMap(t, res)
	msg := firstChoiceMessage(t, out)
	calls := toolCallsOf(msg)
	if len(calls) != 1 {
		t.Fatalf("summary 与 thought 重复的工具块不应重复下发，期望 1 个，实际 %d: %v", len(calls), msg)
	}
	fn := calls[0]["function"].(map[string]any)
	if fn["name"] != "get_weather" || fn["arguments"] != `{"city":"北京"}` {
		t.Errorf("tool_call 内容错误: %v", fn)
	}
	if msg["content"] != nil {
		t.Errorf("含工具调用且无正文时 content 应为 null, got %v", msg["content"])
	}
	if finishReasonOf(out) != "tool_calls" {
		t.Errorf("finish_reason = %v, want tool_calls", finishReasonOf(out))
	}
}

func TestChatAutoFallbackOn4011AndForcedRemote(t *testing.T) {
	events := remoteSSE([][2]any{
		{"plan_item", map[string]any{"id": "p1", "thought": "远程回复", "reasoning_content": ""}},
		{"done", map[string]any{"status": "completed"}},
	})
	var rawCalls, remoteCalls int32
	var creates []map[string]any
	srv := setupRemoteServer(t, remoteMockOpts{events: events, rawCalls: &rawCalls, remoteCalls: &remoteCalls, capturedCreate: &creates})

	reqBody := `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`
	res, err := Chat(context.Background(), "", ChatRequest{
		Credential: testCredential(), Profile: testConfig(t, srv), Body: []byte(reqBody),
	})
	if err != nil {
		t.Fatalf("auto 回退 Chat 失败: %v", err)
	}
	if rawCalls != 1 || remoteCalls != 1 {
		t.Errorf("调用次数 raw=%d remote=%d, 期望各 1", rawCalls, remoteCalls)
	}
	out := decodeMap(t, res)
	if firstChoiceMessage(t, out)["content"] != "远程回复" {
		t.Errorf("回退后正文不正确: %v", out)
	}
	if len(creates) == 1 {
		initial := creates[0]["initial_message"].(map[string]any)
		if initial["model_selection_strategy"] != "manual" {
			t.Errorf("目录命中 glm-5.2 应使用 manual 策略, got %v", initial["model_selection_strategy"])
		}
		if _, ok := initial["custom_model"]; !ok {
			t.Error("manual 策略应携带 custom_model")
		}
	}

	atomic.StoreInt32(&rawCalls, 0)
	_, errR := Chat(context.Background(), "", ChatRequest{
		Credential: testCredential(), Profile: testConfig(t, srv), Channel: "remote", Body: []byte(reqBody),
	})
	if errR != nil {
		t.Fatal(errR)
	}
	if atomic.LoadInt32(&rawCalls) != 0 {
		t.Errorf("Channel=remote 时不应请求 llm_raw_chat, 实际调用 %d 次", rawCalls)
	}

	srvStream := setupRemoteServer(t, remoteMockOpts{events: events})
	var chunks []string
	errS := ChatStream(context.Background(), "", ChatRequest{
		Credential: testCredential(), Profile: testConfig(t, srvStream), Body: []byte(reqBody),
	}, func(raw []byte) error {
		chunks = append(chunks, string(raw))
		return nil
	})
	if errS != nil {
		t.Fatalf("auto 流式回退失败: %v", errS)
	}
	joined := strings.Join(chunks, " ")
	if !strings.Contains(joined, "远程回复") || !strings.Contains(joined, `"finish_reason":"stop"`) {
		t.Errorf("流式回退输出不完整: %s", joined)
	}
}

func TestRemoteStreamToolCallAndUsageOrder(t *testing.T) {
	tcXML := `<opencode_tool_call>{"name":"get_weather","input":{"city":"上海"}}</opencode_tool_call>`
	events := remoteSSE([][2]any{
		{"plan_item", map[string]any{"id": "p1", "thought": tcXML[:10], "reasoning_content": ""}},
		{"plan_item", map[string]any{"id": "p1", "thought": tcXML, "reasoning_content": ""}},
		{"token_usage", map[string]any{"prompt_tokens": 50, "completion_tokens": 20, "total_tokens": 70}},
		{"done", map[string]any{"status": "completed"}},
	})
	srv := setupRemoteServer(t, remoteMockOpts{events: events})
	var chunks []map[string]any
	err := ChatStream(context.Background(), "", ChatRequest{
		Credential: testCredential(), Profile: testConfig(t, srv), Channel: "remote",
		Body: []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"get_weather"}}]}`),
	}, func(raw []byte) error {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		chunks = append(chunks, m)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	var argsSB strings.Builder
	lastToolFinish := false
	toolIdx := -1
	finishIdx := -1
	usageIdx := -1
	for i, ch := range chunks {
		cs := ch["choices"].([]any)
		if len(cs) == 0 {
			if ch["usage"] != nil {
				usageIdx = i
			}
			continue
		}
		c := cs[0].(map[string]any)
		if c["finish_reason"] != nil {
			finishIdx = i
			if c["finish_reason"] != "tool_calls" {
				t.Errorf("finish_reason = %v, want tool_calls", c["finish_reason"])
			}
		}
		d := c["delta"].(map[string]any)
		if tcs, ok := d["tool_calls"].([]any); ok {
			lastToolFinish = true
			if toolIdx < 0 {
				toolIdx = i
			}
			for _, tc := range tcs {
				fn := tc.(map[string]any)["function"].(map[string]any)
				if a, ok := fn["arguments"].(string); ok {
					argsSB.WriteString(a)
				}
			}
		}
	}
	_ = lastToolFinish
	if argsSB.String() != `{"city":"上海"}` {
		t.Errorf("流式 arguments 拼接错误: %q", argsSB.String())
	}
	if !(toolIdx >= 0 && toolIdx < finishIdx && finishIdx < usageIdx) {
		t.Errorf("流式顺序异常 tool=%d finish=%d usage=%d", toolIdx, finishIdx, usageIdx)
	}
	if finishIdx != usageIdx-1 {
		t.Errorf("usage 应紧跟在终止 chunk 之后")
	}
}

func TestRemoteErrorEventClassifiedNot502(t *testing.T) {
	events := remoteSSE([][2]any{
		{"error", map[string]any{"code": 1005, "message": ""}},
	})
	srv := setupRemoteServer(t, remoteMockOpts{events: events})
	_, err := Chat(context.Background(), "", ChatRequest{
		Credential: testCredential(), Profile: testConfig(t, srv), Channel: "remote",
		Body: []byte(`{"model":"glm-5.4","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err == nil {
		t.Fatal("Remote error 事件应返回错误")
	}
	pe := core.ToPluginError(err).(*core.PluginError)
	if pe.HTTPStatus != 402 {
		t.Errorf("Remote 1005 应映射为 402，实际 %d (err=%v)", pe.HTTPStatus, err)
	}
}
