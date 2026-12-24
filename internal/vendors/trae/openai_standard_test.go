package trae

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"freetier2api-plugin/internal/core"
)

// 辅助：生成一帧 SSE 事件（通过 json.Marshal 避免手写转义出错）。
func testSSEFrame(event string, payload map[string]any) string {
	raw, _ := json.Marshal(payload)
	if event == "" {
		return "data: " + string(raw) + "\n\n"
	}
	return "event: " + event + "\ndata: " + string(raw) + "\n\n"
}

func runChatWithSSE(t *testing.T, reqBody, sse string) (map[string]any, error) {
	t.Helper()
	stubHost(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case EpModels:
			_, _ = w.Write([]byte(catalogFixture))
		case EpChat:
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(sse))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	body, err := chatRaw(context.Background(), "", ChatRequest{
		Credential: testCredential(),
		Profile:    testConfig(t, server.URL),
		Body:       []byte(reqBody),
	})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode chat response: %v", err)
	}
	return out, nil
}

func runChatStreamWithSSE(t *testing.T, reqBody, sse string) []map[string]any {
	t.Helper()
	stubHost(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case EpModels:
			_, _ = w.Write([]byte(catalogFixture))
		case EpChat:
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(sse))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	var chunks []map[string]any
	err := ChatStream(context.Background(), "", ChatRequest{
		Credential: testCredential(),
		Profile:    testConfig(t, server.URL),
		Body:       []byte(reqBody),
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
	return chunks
}

func firstChoiceMessage(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	choices, _ := resp["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("choices len = %d, want 1", len(choices))
	}
	choice := choices[0].(map[string]any)
	return choice["message"].(map[string]any)
}

func finishReasonOf(resp map[string]any) string {
	choices := resp["choices"].([]any)
	return asString(choices[0].(map[string]any)["finish_reason"])
}

func toolCallsOf(msg map[string]any) []map[string]any {
	raw, _ := msg["tool_calls"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		out = append(out, item.(map[string]any))
	}
	return out
}

const toolsReqPrefix = `{"model": "glm-5.2", "stream": false, "messages": [{"role": "user", "content": "查天气"}], "tools": [{"type": "function", "function": {"name": "get_weather", "description": "查天气", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}]}`

// 在请求体 JSON 中替换/注入额外字段的小工具。
func withExtraFields(baseJSON string, extra map[string]any) string {
	var m map[string]any
	_ = json.Unmarshal([]byte(baseJSON), &m)
	for k, v := range extra {
		m[k] = v
	}
	raw, _ := json.Marshal(m)
	return string(raw)
}

// ---- 请求侧规范化测试 ----

func TestPrepareBodyNormalizesToolHistoryAndChoice(t *testing.T) {
	cfg := ConfigFor(RegionCN)
	resolved := ResolvedModel{ConfigName: "glm-5.2", WireName: "glm-5.2__dev"}

	src := `{
		"model":"glm-5.2",
		"max_completion_tokens":1024,
		"parallel_tool_calls":true,
		"stream_options":{"include_usage":true},
		"tool_choice":{"type":"function","function":{"name":"get_weather"}},
		"messages":[
			{"role":"developer","content":"你是助手"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":{"city":"北京"}}}
			]},
			{"role":"function","tool_call_id":"call_abc","name":"get_weather","content":"晴 25 度"}
		],
		"tools":[{"type":"function","function":{"name":"get_weather","strict":true,"parameters":{"type":"object"}}}]
	}`

	body, _, err := PrepareBody([]byte(src), cfg, resolved)
	if err != nil {
		t.Fatalf("PrepareBody: %v", err)
	}
	var got map[string]any
	_ = json.Unmarshal(body, &got)

	if _, ok := got["parallel_tool_calls"]; ok {
		t.Error("parallel_tool_calls 应从上游请求中删除")
	}
	if _, ok := got["stream_options"]; ok {
		t.Error("stream_options 应从上游请求中删除")
	}
	if _, ok := got["max_completion_tokens"]; ok {
		t.Error("max_completion_tokens 应改名")
	}
	if got["max_tokens"] != float64(1024) {
		t.Errorf("max_tokens = %v, want 1024", got["max_tokens"])
	}
	if got["tool_choice"] != "get_weather" {
		t.Errorf("tool_choice 应归一为函数字符串: %v", got["tool_choice"])
	}

	tools := got["tools"].([]any)
	tool0 := tools[0].(map[string]any)
	if _, has := tool0["strict"]; has {
		t.Error("扁平 tools 不应保留 strict 字段")
	}

	msgs := got["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages len = %d, want 3", len(msgs))
	}
	m0 := msgs[0].(map[string]any)
	if m0["role"] != "system" {
		t.Errorf("developer 应转为 system, got %v", m0["role"])
	}
	m1 := msgs[1].(map[string]any)
	calls := m1["tool_calls"].([]any)
	c0 := calls[0].(map[string]any)
	if c0["id"] != "call_abc" || c0["type"] != "function" {
		t.Errorf("assistant tool_calls 结构不对: %v", c0)
	}
	fn0 := c0["function"].(map[string]any)
	argsStr, ok := fn0["arguments"].(string)
	if !ok {
		t.Fatalf("arguments 必须是 JSON 字符串, got %T", fn0["arguments"])
	}
	var argsMap map[string]any
	if err := json.Unmarshal([]byte(argsStr), &argsMap); err != nil || argsMap["city"] != "北京" {
		t.Errorf("arguments JSON 解析不符: %s err=%v", argsStr, err)
	}
	if _, hasContent := m1["content"]; hasContent {
		t.Errorf("null content 应省略而非传 null 字段: %v", m1)
	}

	m2 := msgs[2].(map[string]any)
	if m2["role"] != "tool" || m2["tool_call_id"] != "call_abc" || m2["name"] != "get_weather" {
		t.Errorf("tool 结果消息关联字段丢失: %v", m2)
	}
	if _, ok := m2["content"].([]any); !ok {
		t.Errorf("tool 消息 content 应为块数组: %v", m2["content"])
	}

	// tool_choice=none 时不发送 tools
	noneBody, _, err := PrepareBody([]byte(`{"model":"glm-5.2","tool_choice":"none","messages":[{"role":"user","content":"hi"}],"tools":[{"name":"get_weather"}]}`), cfg, resolved)
	if err != nil {
		t.Fatal(err)
	}
	var noneObj map[string]any
	_ = json.Unmarshal(noneBody, &noneObj)
	if _, has := noneObj["tools"]; has {
		t.Error("tool_choice=none 时不应向上游发送 tools")
	}
	if noneObj["tool_choice"] != "none" {
		t.Errorf("tool_choice = %v, want none", noneObj["tool_choice"])
	}
}

// ---- 原生 tool_calls 响应测试 ----

func TestChatConvertsNativeToolCallsDeltas(t *testing.T) {
	sse := testSSEFrame("output", map[string]any{
		"response": "", "reasoning_content": "需要查天气", "tool_calls": []any{
			map[string]any{"id": "upstream-1", "index": 0, "type": "function", "function": map[string]any{"name": "get_weather", "arguments": `{"city":`}},
		},
	}) + testSSEFrame("output", map[string]any{
		"response": "", "tool_calls": []any{
			map[string]any{"index": 0, "function": map[string]any{"arguments": `"北京"}`}},
		},
	}) + testSSEFrame("done", map[string]any{"finish_reason": "tool_calls"})

	resp, err := runChatWithSSE(t, toolsReqPrefix, sse)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	msg := firstChoiceMessage(t, resp)
	calls := toolCallsOf(msg)
	if len(calls) != 1 {
		t.Fatalf("tool_calls 数量 = %d, want 1 (%v)", len(calls), msg)
	}
	if !strings.HasPrefix(asString(calls[0]["id"]), "call_") {
		t.Errorf("对外 tool_call id 应符合 OpenAI 习惯: %v", calls[0]["id"])
	}
	fn := calls[0]["function"].(map[string]any)
	if fn["name"] != "get_weather" {
		t.Errorf("name = %v", fn["name"])
	}
	var parsedArgs map[string]any
	if err := json.Unmarshal([]byte(asString(fn["arguments"])), &parsedArgs); err != nil || parsedArgs["city"] != "北京" {
		t.Errorf("arguments = %v, err = %v", fn["arguments"], err)
	}
	if msg["content"] != nil {
		t.Errorf("纯工具调用响应 content 应为 null, got %v", msg["content"])
	}
	if msg["reasoning_content"] != "需要查天气" {
		t.Errorf("reasoning_content = %v", msg["reasoning_content"])
	}
	if finishReasonOf(resp) != "tool_calls" {
		t.Errorf("finish_reason = %v, want tool_calls", finishReasonOf(resp))
	}
}

func TestChatConvertsNativeToolCallSnapshotsAndInfo(t *testing.T) {
	// 快照形式 tool_calls（每帧给全量）+ tool_call_info 形式混用不应重复拼接
	sse := testSSEFrame("output", map[string]any{
		"tool_calls": []any{
			map[string]any{"id": "u1", "name": "get_weather", "arguments": map[string]any{"city": "上"}},
		},
	}) + testSSEFrame("output", map[string]any{
		"tool_calls": []any{
			map[string]any{"id": "u1", "name": "get_weather", "arguments": map[string]any{"city": "上海"}},
		},
	}) + testSSEFrame("tool_call", map[string]any{
		"tool_call_info": map[string]any{"tool_call_id": "u2", "tool_call_name": "get_weather", "input": map[string]any{"city": "深圳"}},
	}) + testSSEFrame("done", map[string]any{"finish_reason": "stop"})

	resp, err := runChatWithSSE(t, toolsReqPrefix, sse)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	calls := toolCallsOf(firstChoiceMessage(t, resp))
	if len(calls) != 2 {
		t.Fatalf("tool_calls len = %d, want 2 (%v)", len(calls), calls)
	}
	fn0 := calls[0]["function"].(map[string]any)
	if fn0["arguments"] != `{"city":"上海"}` {
		t.Errorf("快照合并结果不对: %s", fn0["arguments"])
	}
	fn1 := calls[1]["function"].(map[string]any)
	if fn1["name"] != "get_weather" || fn1["arguments"] != `{"city":"深圳"}` {
		t.Errorf("tool_call_info 解析不对: %v", fn1)
	}
}

// ---- 文本 XML 工具调用解析测试 ----

func TestChatParsesTextXMLToolCalls(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		wantCont string
		wantArgs []string // 每个工具调用的期望 arguments JSON（紧凑）
	}{
		{
			name:     "Trae tool_name+input",
			text:     `好的，我来查询。<tool_name>get_weather</tool_name><input>{"city":"北京"}</input>`,
			wantCont: "好的，我来查询。",
			wantArgs: []string{`{"city":"北京"}`},
		},
		{
			name:     "多个 tool_call JSON 块",
			text:     `<tool_call>{"name":"get_weather","arguments":{"city":"上海"}}</tool_call><tool_call>{"name":"get_weather","arguments":{"city":"苏州"}}</tool_call>`,
			wantCont: "",
			wantArgs: []string{`{"city":"上海"}`, `{"city":"苏州"}`},
		},
		{
			name:     "invoke+parameter 键值",
			text:     `<invoke name="get_weather"><parameter name="city">广州</parameter></invoke>`,
			wantCont: "",
			wantArgs: []string{`{"city":"广州"}`},
		},
		{
			name:     "tool+parameter JSON",
			text:     `<tool>get_weather</tool><parameter>{"city":"深圳"}</parameter>`,
			wantCont: "",
			wantArgs: []string{`{"city":"深圳"}`},
		},
		{
			name:     "围栏包裹的 tool_call 剥离不留残渣",
			text:     "```xml\n<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"杭州\"}}</tool_call>\n```\n",
			wantCont: "",
			wantArgs: []string{`{"city":"杭州"}`},
		},
		{
			name:     "tool_calls 容器包多个 invoke",
			text:     `<tool_calls><invoke name="get_weather"><parameter name="city">成都</parameter></invoke><invoke name="get_weather"><parameter name="city">武汉</parameter></invoke></tool_calls>`,
			wantCont: "",
			wantArgs: []string{`{"city":"成都"}`, `{"city":"武汉"}`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sse := testSSEFrame("output", map[string]any{"response": tc.text}) +
				testSSEFrame("done", map[string]any{"finish_reason": "stop"})
			resp, err := runChatWithSSE(t, toolsReqPrefix, sse)
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			msg := firstChoiceMessage(t, resp)
			calls := toolCallsOf(msg)
			if len(calls) != len(tc.wantArgs) {
				t.Fatalf("tool_calls len = %d, want %d; content=%q msg=%v", len(calls), len(tc.wantArgs), msg["content"], msg)
			}
			for i, wantArg := range tc.wantArgs {
				fn := calls[i]["function"].(map[string]any)
				if fn["name"] != "get_weather" || fn["arguments"] != wantArg {
					t.Errorf("call[%d] = %v, want args %s", i, fn, wantArg)
				}
			}
			if tc.wantCont == "" && msg["content"] != nil {
				t.Errorf("纯工具调用 content 应为 null, got %v", msg["content"])
			} else if tc.wantCont != "" && msg["content"] != tc.wantCont {
				t.Errorf("content = %q, want %q", msg["content"], tc.wantCont)
			}
			if finishReasonOf(resp) != "tool_calls" {
				t.Errorf("finish_reason = %v, want tool_calls", finishReasonOf(resp))
			}
		})
	}
}

func TestChatDoesNotMangleNormalXMLWithoutWhitelistHit(t *testing.T) {
	// 1) 未声明工具的白名单外标签原样保留
	sse := testSSEFrame("output", map[string]any{"response": `<tool_name>unknown_tool</tool_name><input>{"a":1}</input>`}) +
		testSSEFrame("done", map[string]any{"finish_reason": "stop"})
	resp, err := runChatWithSSE(t, toolsReqPrefix, sse)
	if err != nil {
		t.Fatal(err)
	}
	msg := firstChoiceMessage(t, resp)
	if len(toolCallsOf(msg)) != 0 || !strings.Contains(asString(msg["content"]), "unknown_tool") {
		t.Errorf("白名单外工具名不应转成 tool_calls: %v", msg)
	}
	if finishReasonOf(resp) != "stop" {
		t.Errorf("finish_reason = %v, want stop", finishReasonOf(resp))
	}

	// 2) 请求未传 tools 时原样透传 XML 文本
	noToolsReq := `{"model":"glm-5.2","messages":[{"role":"user","content":"解释这段XML"}]}`
	rawXML := `<tool_call>{"name":"get_weather","arguments":{}}</tool_call>`
	sse2 := testSSEFrame("output", map[string]any{"response": rawXML}) +
		testSSEFrame("done", map[string]any{"finish_reason": "stop"})
	resp2, err := runChatWithSSE(t, noToolsReq, sse2)
	if err != nil {
		t.Fatal(err)
	}
	msg2 := firstChoiceMessage(t, resp2)
	if msg2["content"] != rawXML || len(toolCallsOf(msg2)) != 0 {
		t.Errorf("未声明 tools 时不得拦截正文 XML: %v", msg2)
	}

	// 3) 普通 Markdown 代码围栏内讨论工具标签时不吞代码
	codeExample := "下面是示例代码：\n```xml\n说明文字\n<tool_name>get_weather</tool_name>\n```\n结束。"
	sse3 := testSSEFrame("output", map[string]any{"response": codeExample}) +
		testSSEFrame("done", map[string]any{"finish_reason": "stop"})
	resp3, err := runChatWithSSE(t, toolsReqPrefix, sse3)
	if err != nil {
		t.Fatal(err)
	}
	msg3 := firstChoiceMessage(t, resp3)
	if msg3["content"] != codeExample || len(toolCallsOf(msg3)) != 0 {
		t.Errorf("普通代码块示例不应被剥离: got %q", asString(msg3["content"]))
	}
}

func TestChatParallelToolCallsFalseKeepsOnlyOne(t *testing.T) {
	reqBody := withExtraFields(toolsReqPrefix, map[string]any{"parallel_tool_calls": false})
	sse := testSSEFrame("output", map[string]any{
		"response": `<tool_call>{"name":"get_weather","arguments":{"city":"北京"}}</tool_call><tool_call>{"name":"get_weather","arguments":{"city":"上海"}}</tool_call>`,
	}) + testSSEFrame("done", map[string]any{"finish_reason": "stop"})
	resp, err := runChatWithSSE(t, reqBody, sse)
	if err != nil {
		t.Fatal(err)
	}
	calls := toolCallsOf(firstChoiceMessage(t, resp))
	if len(calls) != 1 {
		t.Fatalf("parallel_tool_calls=false 时只应返回 1 个工具调用, got %d", len(calls))
	}
}

// ---- 流式切分与 think 标签测试 ----

func TestChatStreamSplitsXMLAcrossChunks(t *testing.T) {
	fullText := "先说明一下。<tool_name>get_weather</tool_name><input>{" + `"city":"北京"` + "}</input>最后总结。"
	// 用不规则小碎片切分 XML，模拟流式跨 chunk 边界
	pieces := []string{}
	step := 3
	runes := []rune(fullText)
	for i := 0; i < len(runes); i += step {
		end := i + step
		if end > len(runes) {
			end = len(runes)
		}
		pieces = append(pieces, string(runes[i:end]))
	}

	var sb strings.Builder
	for _, p := range pieces {
		sb.WriteString(testSSEFrame("output", map[string]any{"response": p}))
	}
	sb.WriteString(testSSEFrame("token_usage", map[string]any{"prompt_tokens": 10, "completion_tokens": 20}))
	sb.WriteString(testSSEFrame("done", map[string]any{"finish_reason": "stop"}))

	chunks := runChatStreamWithSSE(t, toolsReqPrefix, sb.String())
	if len(chunks) < 3 {
		t.Fatalf("chunks 太少: %d", len(chunks))
	}

	var contentSB, argsSB strings.Builder
	gotName := ""
	toolDeltaIdx := -1
	finishIdx := -1
	usageIdx := -1
	for i, ch := range chunks {
		choices, _ := ch["choices"].([]any)
		if len(choices) == 0 {
			if ch["usage"] != nil {
				usageIdx = i
			}
			continue
		}
		choice := choices[0].(map[string]any)
		if i == 0 && asString(choice["delta"].(map[string]any)["role"]) != "assistant" {
			t.Error("首 chunk 应携带 delta.role=assistant")
		}
		if fr := choice["finish_reason"]; fr != nil {
			finishIdx = i
			if fr != "tool_calls" {
				t.Errorf("finish_reason = %v, want tool_calls", fr)
			}
		}
		delta := choice["delta"].(map[string]any)
		contentSB.WriteString(asString(delta["content"]))
		if tcs, ok := delta["tool_calls"].([]any); ok {
			if toolDeltaIdx < 0 {
				toolDeltaIdx = i
			}
			for _, item := range tcs {
				m := item.(map[string]any)
				fn := m["function"].(map[string]any)
				if n := asString(fn["name"]); n != "" {
					if gotName != "" && gotName != n {
						t.Errorf("工具名被重复拼接: %s -> %s", gotName, n)
					}
					gotName = n
				}
				argsSB.WriteString(asString(fn["arguments"]))
			}
		}
	}

	if contentSB.String() != "先说明一下。最后总结。" {
		t.Errorf("拼接 content = %q, 不应残留 XML", contentSB.String())
	}
	if gotName != "get_weather" {
		t.Errorf("拼接工具名 = %q", gotName)
	}
	if argsSB.String() != `{"city":"北京"}` {
		t.Errorf("拼接 arguments = %q", argsSB.String())
	}
	if toolDeltaIdx < 0 || finishIdx < toolDeltaIdx {
		t.Errorf("工具 delta 应在 finish 之前: tool=%d finish=%d", toolDeltaIdx, finishIdx)
	}
	if usageIdx != len(chunks)-1 || finishIdx >= usageIdx {
		t.Errorf("usage chunk 应在终止 chunk 之后: finish=%d usage=%d total=%d", finishIdx, usageIdx, len(chunks))
	}
}

func TestChatSeparatesEmbeddedThinkTags(t *testing.T) {
	sse := testSSEFrame("output", map[string]any{"response": "<thi"}) +
		testSSEFrame("output", map[string]any{"response": "nk>先思考一下"}) +
		testSSEFrame("output", map[string]any{"response": "，继续</th"}) +
		testSSEFrame("output", map[string]any{"response": "ink>这是正文"}) +
		testSSEFrame("output", map[string]any{"response": "回复。"}) +
		testSSEFrame("done", map[string]any{"finish_reason": "stop"})

	resp, err := runChatWithSSE(t, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`, sse)
	if err != nil {
		t.Fatal(err)
	}
	msg := firstChoiceMessage(t, resp)
	if msg["content"] != "这是正文回复。" {
		t.Errorf("content = %q", msg["content"])
	}
	if msg["reasoning_content"] != "先思考一下，继续" {
		t.Errorf("reasoning_content = %q", msg["reasoning_content"])
	}
}

func TestChatStreamPreservesBrokenXMLAtEnd(t *testing.T) {
	broken := "前文<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"北"
	sse := testSSEFrame("output", map[string]any{"response": broken})
	chunks := runChatStreamWithSSE(t, toolsReqPrefix, sse)

	var contentSB strings.Builder
	hasFinish := false
	for _, ch := range chunks {
		choices := ch["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		c := choices[0].(map[string]any)
		if c["finish_reason"] != nil {
			hasFinish = true
		}
		contentSB.WriteString(asString(c["delta"].(map[string]any)["content"]))
	}
	if contentSB.String() != broken {
		t.Errorf("未闭合工具块应在流结束时原样退回正文: got %q want %q", contentSB.String(), broken)
	}
	if !hasFinish {
		t.Error("流结束必须发 finish_reason chunk")
	}
}

// ---- 事件兼容与结束原因测试 ----

func TestChatHandlesAlternativeEventsAndDoneTail(t *testing.T) {
	sse := testSSEFrame("reasoning_delta", map[string]any{"text": "思考A"}) +
		testSSEFrame("text_delta", map[string]any{"text": "你好"}) +
		testSSEFrame("text_delta", map[string]any{"delta": "，世界"}) +
		testSSEFrame("token_usage", map[string]any{"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 8}}) +
		testSSEFrame("done", map[string]any{"response": "！", "finish_reason": "length"})

	resp, err := runChatWithSSE(t, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`, sse)
	if err != nil {
		t.Fatal(err)
	}
	msg := firstChoiceMessage(t, resp)
	if msg["content"] != "你好，世界！" {
		t.Errorf("content = %q, want 你好，世界！（含 done 尾帧正文）", msg["content"])
	}
	if msg["reasoning_content"] != "思考A" {
		t.Errorf("reasoning_content = %q", msg["reasoning_content"])
	}
	if finishReasonOf(resp) != "length" {
		t.Errorf("finish_reason = %v, want length", finishReasonOf(resp))
	}
	usage := resp["usage"].(map[string]any)
	if usage["total_tokens"] != float64(20) {
		t.Errorf("嵌套 usage total_tokens = %v, want 20", usage["total_tokens"])
	}
}

func TestChatStreamHandlesDoneSentinelWithoutDoneEvent(t *testing.T) {
	sse := testSSEFrame("output", map[string]any{"response": "完整回答"}) + "data: [DONE]\n\n"
	chunks := runChatStreamWithSSE(t, `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`, sse)
	lastChoice := chunks[len(chunks)-1]["choices"].([]any)[0].(map[string]any)
	if lastChoice["finish_reason"] != "stop" {
		t.Fatalf("[DONE] 结束前也必须发 finish_reason chunk: %v", chunks[len(chunks)-1])
	}
}

func TestChatStreamErrorEventStillSurfaces(t *testing.T) {
	_, err := runChatWithSSE(t, toolsReqPrefix, testSSEFrame("error", map[string]any{"code": 4023, "message": "denied"}))
	if err == nil || !strings.Contains(fmt.Sprint(err), "4023") {
		t.Fatalf("上游 error 事件应报错并带错误码: %v", err)
	}
}

func TestChatNativeParallelSameNameStrictByIndex(t *testing.T) {
	// index=0 与 index=1 是同名工具但无 id，且后续 index=1 的分片出现在数组下标 pos=0 的位置
	sse := testSSEFrame("output", map[string]any{"tool_calls": []any{
		map[string]any{"index": 0, "function": map[string]any{"name": "get_weather", "arguments": "{\"city\":"}},
		map[string]any{"index": 1, "function": map[string]any{"name": "get_weather", "arguments": "{\"city\":"}},
	}}) + testSSEFrame("output", map[string]any{"tool_calls": []any{
		map[string]any{"index": 1, "function": map[string]any{"arguments": "\"苏州\"}"}},
		map[string]any{"index": 0, "function": map[string]any{"arguments": "\"北京\"}"}},
	}}) + testSSEFrame("done", map[string]any{"finish_reason": "tool_calls"})

	resp, err := runChatWithSSE(t, toolsReqPrefix, sse)
	if err != nil {
		t.Fatal(err)
	}
	calls := toolCallsOf(firstChoiceMessage(t, resp))
	if len(calls) != 2 {
		t.Fatalf("并行同名工具应返回 2 个独立 tool_calls, got %d: %v", len(calls), calls)
	}
	args0 := calls[0]["function"].(map[string]any)["arguments"]
	args1 := calls[1]["function"].(map[string]any)["arguments"]
	if args0 != "{\"city\":\"北京\"}" || args1 != "{\"city\":\"苏州\"}" {
		t.Errorf("index 关联串线: args0=%v args1=%v", args0, args1)
	}
}

func TestChatNativeShellFrameDoesNotConsumeIndexOrBlockSingle(t *testing.T) {
	sse := testSSEFrame("output", map[string]any{"tool_calls": []any{
		map[string]any{"index": 0, "function": map[string]any{}},
	}}) + testSSEFrame("output", map[string]any{"tool_calls": []any{
		map[string]any{"index": 1, "function": map[string]any{"name": "get_weather", "arguments": "{}"}},
	}}) + testSSEFrame("done", map[string]any{"finish_reason": "stop"})

	chunks := runChatStreamWithSSE(t, toolsReqPrefix, sse)
	sawIndexZeroTool := false
	for _, ch := range chunks {
		choices := ch["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta := choices[0].(map[string]any)["delta"].(map[string]any)
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, item := range tcs {
				if idx := item.(map[string]any)["index"]; idx != float64(0) {
					t.Errorf("空壳帧占用了 index 编号: got index=%v", idx)
				}
				sawIndexZeroTool = true
			}
		}
	}
	if !sawIndexZeroTool {
		t.Fatal("应产出真实的 index=0 工具调用")
	}

	// parallel_tool_calls=false 时原生多工具也只返回 1 个
	reqSingle := withExtraFields(toolsReqPrefix, map[string]any{"parallel_tool_calls": false})
	sseTwo := testSSEFrame("output", map[string]any{"tool_calls": []any{
		map[string]any{"index": 0, "function": map[string]any{"name": "get_weather", "arguments": "{}"}},
		map[string]any{"index": 1, "function": map[string]any{"name": "get_weather", "arguments": "{}"}},
	}}) + testSSEFrame("done", map[string]any{"finish_reason": "stop"})
	resp, err := runChatWithSSE(t, reqSingle, sseTwo)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(toolCallsOf(firstChoiceMessage(t, resp))); got != 1 {
		t.Fatalf("原生 parallel=false 应只返回 1 个工具, got %d", got)
	}
}

// ---- 上游 SSE 错误分类与真实 UID 测试 ----

func TestSSEErrorEventsMapToClassifiedStatusNot502(t *testing.T) {
	cases := []struct {
		code      int
		msg       string
		wantHTTP  int
		wantRetry bool
	}{
		{4011, "rate limit exceeded", 429, true},
		{1005, "", 402, true},
		{4023, "the model is unknown", 404, true},
		{4001, "token expired", 401, false},
	}
	for _, tc := range cases {
		payload := map[string]any{"code": tc.code, "message": tc.msg}
		f := classifyStreamError(payload)
		if f.HTTPStatus() != tc.wantHTTP {
			t.Errorf("code=%d HTTPStatus=%d, want %d", tc.code, f.HTTPStatus(), tc.wantHTTP)
		}
		if f.Retryable() != tc.wantRetry {
			t.Errorf("code=%d Retryable=%v, want %v", tc.code, f.Retryable(), tc.wantRetry)
		}
		pe := core.ToPluginError(f).(*core.PluginError)
		if pe.HTTPStatus != tc.wantHTTP {
			t.Errorf("code=%d ToPluginError HTTPStatus=%d, want %d", tc.code, pe.HTTPStatus, tc.wantHTTP)
		}
	}

	// 端到端：Chat 遇到 4011 SSE error 帧时应返回带分类的 429 错误，而不是 502
	sse := testSSEFrame("error", map[string]any{"code": 4011, "message": "exceeded the rate limit"})
	_, err := runChatWithSSE(t, toolsReqPrefix, sse)
	if err == nil {
		t.Fatal("4011 应返回错误")
	}
	pe := core.ToPluginError(err).(*core.PluginError)
	if pe.HTTPStatus != 429 {
		t.Errorf("4011 SSE 经 ToPluginError 应为 429, 实际 %d (err=%v)", pe.HTTPStatus, err)
	}

	// 模型不在目录时应映射为 404 而非 502
	_, errM := runChatWithSSE(t, "{\"model\":\"not-exist-model-xyz\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}", testSSEFrame("done", map[string]any{}))
	if errM == nil {
		t.Fatal("不存在模型应报错")
	}
	peM := core.ToPluginError(errM).(*core.PluginError)
	if peM.HTTPStatus != 404 {
		t.Errorf("模型不在目录应映射为 404, 实际 %d", peM.HTTPStatus)
	}
}

func TestHeadersAndRefreshUseRealJWTUID(t *testing.T) {
	jwtTok := "eyJhbGciOiJSUzI1NiJ9.eyJkYXRhIjp7ImlkIjoiMjQ4NzU3MzY4NzMxNzg2OCJ9LCJleHAiOjE3OTM2MTM1Mjd9.sig"
	cred := &Credential{AccessToken: jwtTok, RefreshToken: "rt-1", UID: "traecn-2487573687317868"}
	req, _ := http.NewRequest(http.MethodPost, "https://example.com", nil)
	cfg := ConfigFor(RegionCN)
	ApplyTraeHeaders(req, cred, cfg, true)
	if got := req.Header.Get("X-Uid"); got != "2487573687317868" {
		t.Errorf("X-Uid 应来自 JWT 真实 ID, got %q", got)
	}

	stubHost(t)
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"Result\":{\"Token\":\"new-tok\",\"RefreshToken\":\"new-rt\",\"TokenExpireAt\":1893456000}}"))
	}))
	defer srv.Close()
	cfg.RefreshHost = srv.URL
	_, _, err := RefreshCredential(context.Background(), cred, cfg)
	if err != nil {
		t.Fatalf("RefreshCredential: %v", err)
	}
	if gotBody["UserID"] != "2487573687317868" {
		t.Errorf("刷新请求 UserID 应为真实数字 ID, got %v", gotBody["UserID"])
	}
}
