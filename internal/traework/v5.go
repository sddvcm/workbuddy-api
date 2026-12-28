package traework

// Trae CN agent-v5 对话通道（POST https://api5-normal.mchost.guru/api/agent/v5/generate）。
//
// 背景：自 2026-12-26 22:48（UTC+8）起，Trae CN 对 v3 旧接口
// （/api/agent/v3/llm_utils_chat、create_agent_task）一律返回
// HTTP 403 {"code":4011,"message":"access_rejected [U002]"}，补 X-Helios/X-Medusa 亦无效。
// 官方 Trae CN 桌面客户端（3.4.44 / 20261222）改用 v5/generate 通道。
//
// 协议要点（线格式抓包自官方客户端，参考 magpie-community/plugins PR #3031，MIT License）：
//   - 请求体加密（masticate）：AES-256-GCM，BASE_KEY 前 8 字节与 8 字节随机 salt 异或得到 key，
//     12 字节随机 nonce，AAD = x-requested-at（Unix 秒字符串），
//     body = base64(nonce || ciphertext || 16-byte tag)，请求头 x-request-pin = hex(salt)。
//   - 版本头须为 3.4.44 / 20261222（错误版本会 500 code=5900000）。
//   - 对话展平为单条 user_message（system 置前，历史 assistant/tool 以文本记录拼入），
//     客户端 tools 作为 deferred MCP 工具下发，内部跟随 ToolSearch → DeferExecuteTool 循环，
//     最终把面向客户端的 tool_calls / 文本 / 思考 / usage 以 SOLO SSE 格式实时吐出，
//     从而完全复用项目现有 solosse.go 的流式转发、聚合、截断检测与记账链路。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"workbuddy-api/internal/auth"
)

//go:embed v5template.json
var v5TemplateText string

const (
	v5Path             = "/api/agent/v5/generate"
	v5ClientVersion    = "3.4.44"
	v5ClientCode       = "20261222"
	v5MaxContextTokens = 180000 // 留安全余量，避免触发上游 ~190k 自动压缩导致 4026
	v5MaxInnerRounds   = 10
)

var v5BaseKey, _ = hex.DecodeString("6195f24ca4d430f8a4833de7db8dac37d148a084e7464a351ffa68585c16b955")

// v5 对部分隐藏别名只认可见配置名，直接问别名会无限停在 progress_notice。
var v5ModelAliases = map[string]string{
	"Doubao_1_6":      "Doubao-Seed-Code",
	"doubao-for-auto": "Doubao-Seed-Code",
}

// v5 的思考档位命名与 OpenAI 不同：low→light，max/xhigh→extra_high，medium→high。
var v5EffortLevels = map[string]string{
	"minimal": "light", "low": "light", "light": "light",
	"medium": "high", "high": "high", "default": "high",
	"xhigh": "extra_high", "extra_high": "extra_high", "max": "extra_high",
}

func v5EffortLevel(effort string) string {
	if v, ok := v5EffortLevels[strings.ToLower(strings.TrimSpace(effort))]; ok {
		return v
	}
	return "high"
}

func v5Rand(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func v5Hex(n int) string { return hex.EncodeToString(v5Rand(n)) }

// sealV5 将 JSON 明文按 v5 masticate 线格式密封，返回 base64 body、pin(hex salt)、at(Unix 秒)。
func sealV5(plain []byte) (body, pin, at string, err error) {
	salt := v5Rand(8)
	key := make([]byte, len(v5BaseKey))
	copy(key, v5BaseKey)
	for i := 0; i < 8; i++ {
		key[i] ^= salt[i]
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", "", "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", "", "", err
	}
	nonce := v5Rand(gcm.NonceSize())
	at = fmt.Sprintf("%d", time.Now().Unix())
	ct := gcm.Seal(nil, nonce, plain, []byte(at))
	out := make([]byte, 0, len(nonce)+len(ct))
	out = append(out, nonce...)
	out = append(out, ct...)
	return base64.StdEncoding.EncodeToString(out), hex.EncodeToString(salt), at, nil
}

// openV5 用于测试与本地自检：解出密封体（生产环境不需要解密响应，仅入站方向密封）。
func openV5(encoded, pin, at string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	salt, err := hex.DecodeString(pin)
	if err != nil || len(salt) != 8 || len(raw) < 12 {
		return nil, errors.New("invalid v5 envelope")
	}
	key := make([]byte, len(v5BaseKey))
	copy(key, v5BaseKey)
	for i := 0; i < 8; i++ {
		key[i] ^= salt[i]
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := raw[:gcm.NonceSize()]
	ct := raw[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ct, []byte(at))
}

func v5Headers(a *auth.Auth, sealedBody, pin, at string, now time.Time) http.Header {
	h := http.Header{}
	trace := v5Hex(16)
	span := v5Hex(8)
	devID := a.DeviceID
	machID := a.MachineID
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "*/*")
	h.Set("User-Agent", "TraeClient/TTNet")
	h.Set("Authorization", "Cloud-IDE-JWT "+a.JWT())
	h.Set("x-ide-token", a.JWT())
	h.Set("X-Cloudide-Token", a.JWT())
	h.Set("app-version", v5ClientVersion)
	h.Set("package-type", "stable_cn")
	h.Set("x-app-id", AppID)
	h.Set("x-app-version", v5ClientVersion)
	h.Set("x-app-version-code", v5ClientCode)
	h.Set("x-ide-version", v5ClientVersion)
	h.Set("x-ide-version-code", v5ClientCode)
	h.Set("x-ide-version-type", "stable")
	h.Set("x-device-id", devID)
	h.Set("x-device-brand", "All Series")
	h.Set("x-device-cpu", "Intel")
	h.Set("x-device-type", "windows")
	if machID != "" {
		h.Set("x-machine-id", machID)
	}
	h.Set("x-os-version", "Windows 11 Pro")
	h.Set("x-user-region", "CN")
	h.Set("x-harness", "1")
	h.Set("x-bridge-transport", "aha")
	h.Set("x-agent-host-type", "0")
	h.Set("x-lgw-req-sdk-type", "3")
	h.Set("x-trae-exec-review-capability", "exec_review_v1")
	h.Set("x-custom-trace-id", trace)
	h.Set("traceparent", "00-"+trace+"-"+span+"-01")
	h.Set("x-flow-traceparent", "04-"+trace+"-"+span+"-01")
	h.Set("x-request-id", "req_"+v5Hex(16))
	h.Set("x-trae-request-id", "req_"+v5Hex(12))
	h.Set("x-lscbd-aid", "787976")
	h.Set("x-ss-dp", "787976")
	h.Set("x-lscbd-platform", "windows")
	h.Set("x-ahanet-timeout", "86400")
	h.Set("x-tt-trace-id", "00-"+trace+span+"-"+trace+span[:6]+"-01")
	h.Set("referer", "https://trae-api-cn.mchost.guru/api/agent/v5/generate")
	if sealedBody != "" {
		h.Set("x-request-pin", pin)
		h.Set("x-requested-at", at)
		h.Set("x-requested-at-ms", fmt.Sprintf("%d", now.UnixMilli()))
	}
	return h
}

func (c *Client) v5Base() string {
	if c.V5Base != "" {
		return strings.TrimRight(c.V5Base, "/")
	}
	return V5AgentHost
}

func (c *Client) v5HTTPClient() *http.Client {
	if c.StreamHTTP != nil {
		return c.StreamHTTP
	}
	return c.HTTP
}

type v5ToolDef struct {
	Name        string
	Description string
	Parameters  string // JSON 字符串
}

func parseV5Tools(body []byte) (map[string]v5ToolDef, string, string) {
	var obj map[string]any
	_ = json.Unmarshal(body, &obj)
	out := map[string]v5ToolDef{}
	if raw, ok := obj["tools"].([]any); ok {
		for _, item := range raw {
			t, ok := item.(map[string]any)
			if !ok {
				continue
			}
			fn, _ := t["function"].(map[string]any)
			if fn == nil {
				fn = t
			}
			name, _ := fn["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			desc, _ := fn["description"].(string)
			paramStr := `{"type":"object","properties":{}}`
			if p, ok := fn["parameters"]; ok {
				if s, ok := p.(string); ok && s != "" {
					paramStr = s
				} else if b, err := json.Marshal(p); err == nil {
					paramStr = string(b)
				}
			}
			out[name] = v5ToolDef{Name: name, Description: desc, Parameters: paramStr}
		}
	}
	effort := ""
	if s, ok := obj["reasoning_effort"].(string); ok {
		effort = s
	}
	tc := ""
	if v, ok := obj["tool_choice"]; ok {
		switch tv := v.(type) {
		case string:
			tc = tv
		case map[string]any:
			if fn, ok := tv["function"].(map[string]any); ok {
				if n, ok := fn["name"].(string); ok {
					tc = n
				}
			}
		}
	}
	return out, effort, tc
}

func v5ContentText(c any) string {
	switch v := c.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		var parts []string
		for _, p := range v {
			switch pv := p.(type) {
			case string:
				parts = append(parts, strings.TrimSpace(pv))
			case map[string]any:
				switch strings.ToLower(fmt.Sprint(pv["type"])) {
				case "image_url", "image", "input_image":
					parts = append(parts, "[Image omitted]")
				default:
					if s, ok := pv["text"].(string); ok && s != "" {
						parts = append(parts, strings.TrimSpace(s))
					}
				}
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return ""
}

// flattenV5Prompt 把 OpenAI messages 展平为单个 prompt（system 置前，历史工具调用以文本标注）。
func flattenV5Prompt(messages []any) string {
	var sys, blocks []string
	callNames := map[string]string{}
	for _, mi := range messages {
		if m, ok := mi.(map[string]any); ok {
			if tcs, ok := m["tool_calls"].([]any); ok {
				for _, tci := range tcs {
					if tc, ok := tci.(map[string]any); ok {
						if id, ok := tc["id"].(string); ok {
							if fn, ok := tc["function"].(map[string]any); ok {
								if n, ok := fn["name"].(string); ok {
									callNames[id] = n
								}
							}
						}
					}
				}
			}
		}
	}
	for _, mi := range messages {
		m, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["role"])))
		txt := v5ContentText(m["content"])
		switch role {
		case "system", "developer":
			if txt != "" {
				sys = append(sys, txt)
			}
		case "user":
			blocks = append(blocks, "User: "+txt)
		case "assistant":
			out := "Assistant: " + txt
			if tcs, ok := m["tool_calls"].([]any); ok {
				for _, tci := range tcs {
					if tc, ok := tci.(map[string]any); ok {
						name := ""
						args := ""
						if fn, ok := tc["function"].(map[string]any); ok {
							name, _ = fn["name"].(string)
							args, _ = fn["arguments"].(string)
						}
						out += fmt.Sprintf("\n[Assistant called tool %s (call_id=%v) with arguments: %s]", name, m["id"], args)
					}
				}
			}
			blocks = append(blocks, out)
		case "tool", "function":
			id := fmt.Sprint(m["tool_call_id"])
			name := callNames[id]
			if n, ok := m["name"].(string); ok && n != "" {
				name = n
			}
			blocks = append(blocks, fmt.Sprintf("Tool result (call_id=%s, name=%s):\n%s", id, name, txt))
		default:
			blocks = append(blocks, role+": "+txt)
		}
	}
	if len(blocks) == 0 {
		return strings.Join(sys, "\n\n")
	}
	body := strings.Join(blocks, "\n\n")
	if len(sys) > 0 {
		return strings.Join(sys, "\n\n") + "\n\n" + body
	}
	return body
}

func v5TokensEstimate(s string) int {
	n := 0.0
	for _, r := range s {
		if r >= 0x2e80 && r <= 0x9fff {
			n += 0.6
		} else {
			n += 0.4
		}
	}
	if n < 1 {
		return 1
	}
	return int(n + 0.99)
}

func trimV5PromptToBudget(prompt string, budget int) string {
	if v5TokensEstimate(prompt) <= budget {
		return prompt
	}
	runes := []rune(prompt)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi) / 2
		if v5TokensEstimate(string(runes[mid:])) <= budget {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return "[Earlier messages were omitted.]\n" + string(runes[lo:])
}

func v5ToolRule(tools map[string]v5ToolDef) string {
	if len(tools) == 0 {
		return ""
	}
	var first v5ToolDef
	for _, k := range sortedToolKeys(tools) {
		first = tools[k]
		break
	}
	var exampleProps []string
	var props map[string]any
	if json.Unmarshal([]byte(first.Parameters), &props) == nil {
		for k := range props["properties"].(map[string]any) {
			exampleProps = append(exampleProps, `{"`+k+`":"..."}`)
		}
	}
	params := "{...}"
	if len(exampleProps) > 0 {
		params = "{" + strings.Join(exampleProps, ",") + "}"
	}
	return strings.Join([]string{
		"",
		"",
		"[Tool use in this session]",
		"The tools of this session are loaded on demand: to use any tool you call ToolSearch first and then DeferExecuteTool, in exactly this form:",
		`1. ToolSearch({"tool_names":["<ToolName>"]})`,
		`2. DeferExecuteTool({"toolName":"<ToolName>","params":{<arguments of the tool>}})`,
		fmt.Sprintf("Example: for the tool named %s, call ToolSearch({\"tool_names\":[\"%s\"]}) and then DeferExecuteTool({\"toolName\":\"%s\",\"params\":%s}).", first.Name, first.Name, first.Name, params),
		"Every tool call goes through ToolSearch first and then DeferExecuteTool, even when the conversation above shows earlier tool calls in another form. Never write a tool call as plain text, and never end your turn with only a description of what you intend to do. If the task needs a tool, finish this turn with the DeferExecuteTool call.",
	}, "\n")
}

func sortedToolKeys(m map[string]v5ToolDef) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}

func sortStrings(a []string) {
	for i := 0; i < len(a); i++ {
		for j := i + 1; j < len(a); j++ {
			if a[j] < a[i] {
				a[i], a[j] = a[j], a[i]
			}
		}
	}
}

// v5Payload 生成首包（user_message）或续轮（tool_results）请求体。
func buildV5Payload(model, function, effort string, prompt string, tools map[string]v5ToolDef, a *auth.Auth) map[string]any {
	var tpl map[string]any
	_ = json.Unmarshal([]byte(v5TemplateText), &tpl)

	rawModel := strings.TrimSpace(model)
	if bare, ok := stripRateSuffixV5(rawModel); ok {
		rawModel = bare
	}
	if i := strings.IndexByte(rawModel, '/'); i > 0 {
		rawModel = rawModel[i+1:]
	}
	if alias, ok := v5ModelAliases[rawModel]; ok {
		rawModel = alias
	}

	fnName := strings.TrimSpace(function)
	if fnName == "" {
		fnName = Function
	}

	tpl["turn"] = map[string]any{
		"user_message_id": v5Hex(12),
		"conversation_id": v5Hex(16),
		"agent_run_id":    "arun_" + v5Hex(10),
	}
	agent := tpl["run_context"].(map[string]any)["agent"].(map[string]any)
	agent["model_name"] = rawModel
	agent["config_name"] = rawModel
	agent["agent_type"] = fnName
	agent["agent_id"] = fnName
	agent["function"] = fnName
	if fnName == "solo_agent" {
		agent["agent_name"] = "Agent"
	} else {
		agent["agent_name"] = fnName
	}
	tpl["options"].(map[string]any)["reasoning_effort_level"] = v5EffortLevel(effort)

	um := tpl["input"].(map[string]any)["user_message"].(map[string]any)
	um["messages"] = []any{map[string]any{"type": "text", "text_content": prompt}}

	rc := tpl["run_context"].(map[string]any)["base_render_context"].(map[string]any)["render_context"].(map[string]any)
	var vars map[string]any
	_ = json.Unmarshal([]byte(rc["variables"].(string)), &vars)
	if vars == nil {
		vars = map[string]any{}
	}
	vars["input"] = prompt
	vars["raw_input"] = prompt
	vars["conversation_name"] = "New chat"
	now := time.Now().In(time.FixedZone("CST", 8*3600))
	vars["date"] = now.Format("2006-01-02")
	vars["current_time"] = now.Format("2006-01-02 15:04:05")
	uid := a.DeviceID
	if uid == "" {
		uid = a.UID
	}
	vars["unique_user_id"] = uid
	vars["external_memory_context"] = `{"schemaVersion":1,"enabled":false,"status":"disabled"}`
	for _, k := range []string{
		"workspace_folder", "workspace_folders", "workspace_path", "workspace_id",
		"project_name", "project_id_for_chat_memory", "chat_memory_folder",
		"user_data_dir", "upload_dir", "global_rule", "workspace_rule",
		"environment_context", "runtime_environment_context",
	} {
		vars[k] = ""
	}
	vars["home_dir"] = "/root"
	bv, _ := json.Marshal(vars)
	rc["variables"] = string(bv)

	cap := tpl["run_context"].(map[string]any)["capabilities"].(map[string]any)
	if len(tools) > 0 {
		names := sortedToolKeys(tools)
		cap["available_tool_list"] = []string{"ToolSearch", "DeferExecuteTool"}
		cap["mcp_tool_names"] = map[string]any{"client": names}
		mcpTools := make([]map[string]any, 0, len(names))
		for _, n := range names {
			td := tools[n]
			mcpTools = append(mcpTools, map[string]any{
				"name": td.Name, "full_label": td.Name, "description": td.Description, "input_schema": td.Parameters,
			})
		}
		cap["mcp_tools"] = []any{
			map[string]any{
				"server_name": "client", "defer_loading_server_name": "client", "tools": mcpTools,
			},
		}
	} else {
		cap["available_tool_list"] = []string{}
		cap["mcp_tool_names"] = map[string]any{}
		cap["mcp_tools"] = []any{}
	}
	return tpl
}

func stripRateSuffixV5(s string) (string, bool) {
	i := strings.LastIndex(s, "(")
	if i <= 0 || !strings.HasSuffix(s, ")") {
		return s, false
	}
	inner := strings.TrimSpace(s[i+1 : len(s)-1])
	if strings.HasSuffix(inner, "x") || strings.HasSuffix(inner, "X") {
		return strings.TrimSpace(s[:i]), true
	}
	return s, false
}

func (c *Client) postV5(ctx context.Context, a *auth.Auth, payload map[string]any) (io.ReadCloser, int, []byte, error) {
	plain, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, nil, err
	}
	body, pin, at, err := sealV5(plain)
	if err != nil {
		return nil, 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.v5Base()+v5Path, strings.NewReader(body))
	if err != nil {
		return nil, 0, nil, err
	}
	for k, vals := range v5Headers(a, body, pin, at, time.Now()) {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.v5HTTPClient().Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return nil, resp.StatusCode, raw, nil
	}
	return resp.Body, resp.StatusCode, nil, nil
}

// v5RoundResult 汇总一轮 v5 SSE 中需要桥接的状态。
type v5RoundResult struct {
	contextID string
	historyID []string
	usage     map[string]any
	status    string
	finish    string
	calls     []*v5ParsedCall
	streamErr *SOLOStreamError
}

type v5ParsedCall struct {
	ID     string
	Name   string
	Target string
	Args   map[string]any
}

// translateWithFirst 用已打开的 firstBody 作为首轮响应流，随后按需跟随内部 ToolSearch 轮次，
// 把结果实时写成 SOLO SSE 到 pipe（与 v3 solosse.go 消费格式完全一致）。
func (c *Client) translateWithFirst(ctx context.Context, pipe *io.PipeWriter, a *auth.Auth, firstBody io.ReadCloser, body []byte, firstPayload map[string]any) {
	defer func() {
		if err := ctx.Err(); err != nil {
			_ = pipe.CloseWithError(err)
		} else {
			_ = pipe.Close()
		}
	}()
	defer firstBody.Close()
	writeEvent := func(event string, data any) error {
		b, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if _, err = io.WriteString(pipe, "event: "+event+"\n"); err != nil {
			return err
		}
		_, err = io.WriteString(pipe, "data: "+string(b)+"\n\n")
		return err
	}

	tools, _, toolChoice := parseV5Tools(body)
	if strings.EqualFold(strings.TrimSpace(toolChoice), "none") {
		tools = map[string]v5ToolDef{}
	}

	var currentBody io.ReadCloser = firstBody
	payload := firstPayload
	for round := 0; round < v5MaxInnerRounds; round++ {
		if ctx.Err() != nil {
			return
		}
		var rc io.ReadCloser
		if currentBody != nil {
			rc = currentBody
			currentBody = nil
		} else {
			var status int
			var errBody []byte
			var err error
			rc, status, errBody, err = c.postV5(ctx, a, payload)
			if err != nil {
				_ = writeEvent("error", map[string]any{"code": 1003, "message": "v5 transport error"})
				return
			}
			if rc == nil || status >= 400 {
				if rc != nil {
					rc.Close()
				}
				msg := "v5 upstream http " + fmt.Sprint(status)
				if len(errBody) > 0 {
					var ej map[string]any
					if json.Unmarshal(errBody, &ej) == nil {
						if m, ok := ej["message"].(string); ok && m != "" {
							msg = m
						}
					}
				}
				_ = writeEvent("error", map[string]any{"code": status, "message": msg})
				return
			}
		}

		rr, _ := c.readV5Round(ctx, rc, writeEvent, tools)
		rc.Close()
		if ctx.Err() != nil {
			return
		}

		next, done := nextV5Round(rr, payload, tools, toolChoice, writeEvent)
		if done {
			return
		}
		payload = next
	}
	_ = writeEvent("error", map[string]any{"code": 1004, "message": "v5 inner loop exceeded round limit"})
}

// nextV5Round 判定一轮结束后是已经向客户端完整收尾（返回 done=true），
// 还是需要发起下一轮内部请求（返回新的续轮 payload）。
func nextV5Round(rr *v5RoundResult, first map[string]any, tools map[string]v5ToolDef, toolChoice string, writeEvent func(string, any) error) (map[string]any, bool) {
	if rr.streamErr != nil {
		_ = writeEvent("error", map[string]any{"code": rr.streamErr.Code, "message": rr.streamErr.Msg})
		return nil, true
	}
	finish := rr.finish
	if finish == "" {
		finish = "stop"
	}
	if finish == "tool_calls" && len(rr.calls) > 0 {
		var clientCalls []map[string]any
		var searches []*v5ParsedCall
		for _, call := range rr.calls {
			if call.Name == "ToolSearch" && toolChoice != "none" {
				searches = append(searches, call)
				continue
			}
			name, args, ok := resolveV5ClientCall(call, tools)
			if !ok {
				continue
			}
			ab, _ := json.Marshal(args)
			clientCalls = append(clientCalls, map[string]any{
				"index": len(clientCalls),
				"id":    call.ID,
				"type":  "function",
				"function": map[string]any{
					"name":      name,
					"arguments": string(ab),
				},
			})
		}
		if len(clientCalls) > 0 {
			_ = writeEvent("output", map[string]any{"tool_calls": clientCalls})
			if rr.usage != nil {
				_ = writeEvent("token_usage", cleanV5Usage(rr.usage))
			}
			_ = writeEvent("done", map[string]any{"finish_reason": "tool_calls"})
			return nil, true
		}
		if len(searches) > 0 && rr.contextID != "" {
			results := make([]map[string]any, 0, len(searches))
			for _, s := range searches {
				results = append(results, map[string]any{
					"tool_call_id": s.ID, "tool_name": "ToolSearch", "status": "success",
					"content": v5ToolSearchText(s.Args, tools), "is_truncated": false,
				})
			}
			return map[string]any{
				"context_id":      rr.contextID,
				"history_id_list": rr.historyID,
				"input": map[string]any{
					"tool_results": map[string]any{
						"results": results,
						"materials": map[string]any{
							"goal": map[string]any{"reason": 4}, "session_initial_items": nil,
						},
					},
				},
				"turn_context":                     first["turn_context"],
				"options":                          first["options"],
				"render_state":                     first["render_state"],
				"turn":                             first["turn"],
				"biz_context":                      first["biz_context"],
				"compaction_capabilities":          first["compaction_capabilities"],
				"output_length_recovery_supported": true,
				"trustlayer_context":               map[string]any{},
			}, false
		}
		if len(tools) > 0 && rr.contextID != "" {
			return buildV5ContinuePayload(first, rr, "Please call your declared tools through ToolSearch first and then DeferExecuteTool."), false
		}
	}
	if rr.usage != nil {
		_ = writeEvent("token_usage", cleanV5Usage(rr.usage))
	}
	_ = writeEvent("done", map[string]any{"finish_reason": finish})
	return nil, true
}

func (c *Client) readV5Round(ctx context.Context, r io.Reader, writeEvent func(string, any) error, tools map[string]v5ToolDef) (*v5RoundResult, bool) {
	res := &v5RoundResult{}
	type callAcc struct {
		id, name, target string
		pieces           []string
	}
	acc := map[string]*callAcc{}
	var order []string

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	event := ""
	clientStreamed := false
	ended := false
	for sc.Scan() {
		if ctx.Err() != nil {
			return res, clientStreamed
		}
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			event = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, ":") || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var d map[string]any
		if json.Unmarshal([]byte(data), &d) != nil {
			continue
		}
		if evName, ok := d["event"].(string); ok && evName != "" && event == "" {
			event = evName
		}
		switch event {
		case "context_config":
			if cid, ok := d["context_id"].(string); ok && cid != "" {
				res.contextID = cid
			}
		case "history":
			if h, ok := d["history"].(map[string]any); ok {
				if hid, ok := h["history_id"].(string); ok && hid != "" {
					already := false
					for _, x := range res.historyID {
						if x == hid {
							already = true
							break
						}
					}
					if !already {
						res.historyID = append(res.historyID, hid)
					}
				}
			}
		case "reasoning_delta":
			if s, ok := d["delta"].(string); ok && s != "" {
				_ = writeEvent("output", map[string]any{"reasoning_content": s})
			}
		case "output_text_delta":
			if s, ok := d["delta"].(string); ok && s != "" {
				_ = writeEvent("output", map[string]any{"response": s})
			}
		case "tool_call_delta":
			key := ""
			if v, ok := d["tool_call_id"].(string); ok && v != "" {
				key = v
			} else if v, ok := d["id"].(string); ok && v != "" {
				key = v
			} else {
				key = fmt.Sprint(d["index"])
			}
			ca, ok := acc[key]
			if !ok {
				ca = &callAcc{id: key}
				if v, ok := d["tool_call_id"].(string); ok {
					ca.id = v
				}
				acc[key] = ca
				order = append(order, key)
			}
			if v, ok := d["tool_name"].(string); ok && v != "" {
				ca.name = v
			}
			if v, ok := d["execution_target"].(string); ok && v != "" {
				ca.target = v
			}
			if v, ok := d["arguments_delta"].(string); ok && v != "" {
				ca.pieces = append(ca.pieces, v)
			}
		case "token_usage":
			if res.usage == nil {
				res.usage = map[string]any{}
			}
			for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "reasoning_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
				if n, ok := toInt64V5(d[k]); ok {
					if cur, ok2 := toInt64V5(res.usage[k]); ok2 {
						res.usage[k] = cur + n
					} else {
						res.usage[k] = n
					}
				}
			}
		case "error":
			code := int64(1000)
			if n, ok := toInt64V5(d["code"]); ok {
				code = n
			}
			msg, _ := d["message"].(string)
			if msg == "" {
				msg = fmt.Sprint(d["msg"])
			}
			res.streamErr = &SOLOStreamError{Code: code, Msg: msg}
			return res, clientStreamed
		case "request_completion":
			res.status, _ = d["status"].(string)
			res.finish, _ = d["finish_reason"].(string)
			if res.finish == "" {
				res.finish, _ = d["stop_reason"].(string)
			}
			if res.finish == "" && res.status == "completed" {
				res.finish = "stop"
			}
			ended = true
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		res.streamErr = &SOLOStreamError{Code: 1003, Msg: "v5 stream interrupted: " + err.Error()}
		return res, clientStreamed
	}
	for _, key := range order {
		ca := acc[key]
		if ca.name == "" {
			continue
		}
		res.calls = append(res.calls, &v5ParsedCall{ID: ca.id, Name: ca.name, Target: ca.target, Args: mergeV5Pieces(ca.pieces)})
	}
	_ = ended
	_ = clientStreamed
	return res, false
}

func toInt64V5(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

func cleanV5Usage(u map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "reasoning_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		if n, ok := toInt64V5(u[k]); ok && (k == "prompt_tokens" || k == "completion_tokens" || k == "total_tokens" || n > 0) {
			out[k] = n
		}
	}
	return out
}

func buildV5ContinuePayload(first map[string]any, rr *v5RoundResult, text string) map[string]any {
	return map[string]any{
		"context_id":      rr.contextID,
		"history_id_list": rr.historyID,
		"input": map[string]any{
			"user_message": map[string]any{"messages": []any{map[string]any{"type": "text", "text_content": text}}},
		},
		"turn_context":                     first["turn_context"],
		"options":                          first["options"],
		"render_state":                     first["render_state"],
		"turn":                             first["turn"],
		"biz_context":                      first["biz_context"],
		"compaction_capabilities":          first["compaction_capabilities"],
		"output_length_recovery_supported": true,
		"trustlayer_context":               map[string]any{},
	}
}

func resolveV5ClientCall(call *v5ParsedCall, tools map[string]v5ToolDef) (string, map[string]any, bool) {
	name := call.Name
	args := call.Args
	if name == "DeferExecuteTool" {
		if len(tools) == 0 {
			return "", nil, false
		}
		tn := ""
		for _, k := range []string{"toolName", "tool_name", "name"} {
			if s, ok := args[k].(string); ok && s != "" {
				tn = s
				break
			}
		}
		resolved := resolveV5ToolName(tools, tn)
		if resolved == "" {
			return "", nil, false
		}
		var params map[string]any
		for _, pk := range []string{"params", "arguments", "input", "args"} {
			if raw, ok := args[pk]; ok {
				switch pv := raw.(type) {
				case map[string]any:
					params = pv
				case string:
					_ = json.Unmarshal([]byte(pv), &params)
				}
				if params != nil {
					break
				}
			}
		}
		if params == nil {
			params = map[string]any{}
		}
		return resolved, params, true
	}
	if resolved := resolveV5ToolName(tools, name); resolved != "" {
		return resolved, args, true
	}
	return "", nil, false
}

func normV5ToolName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func resolveV5ToolName(tools map[string]v5ToolDef, raw string) string {
	key := strings.TrimSpace(raw)
	if key == "" {
		return ""
	}
	if _, ok := tools[key]; ok {
		return key
	}
	lk := strings.ToLower(key)
	for name := range tools {
		if strings.ToLower(name) == lk {
			return name
		}
	}
	nk := normV5ToolName(key)
	for name := range tools {
		if normV5ToolName(name) == nk {
			return name
		}
	}
	if len(nk) >= 2 {
		found := ""
		for name := range tools {
			nn := normV5ToolName(name)
			if strings.Contains(nn, nk) || strings.Contains(nk, nn) {
				if found != "" {
					return ""
				}
				found = name
			}
		}
		return found
	}
	return ""
}

// mergeV5Pieces 合并 DeferExecuteTool 等分段 JSON（实测可能出现 {"a":1}{"b":2} 连续拼接）。
func mergeV5Pieces(pieces []string) map[string]any {
	joined := strings.Join(pieces, "")
	whole := decodeOneJSONObject(joined)
	if whole != nil {
		return whole
	}
	out := map[string]any{}
	for _, p := range pieces {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// 单段内也可能包含多个连续 JSON 对象
		for len(p) > 0 {
			obj, rest, ok := decodeOneJSONObjectPrefix(p)
			if !ok {
				break
			}
			mergeV5Maps(out, obj)
			p = strings.TrimSpace(rest)
		}
	}
	return out
}

func decodeOneJSONObject(s string) map[string]any {
	var m map[string]any
	if json.Unmarshal([]byte(s), &m) == nil {
		return m
	}
	return nil
}

func decodeOneJSONObjectPrefix(s string) (map[string]any, string, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	tok, err := dec.Token()
	if err != nil {
		return nil, s, false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, s, false
	}
	obj := map[string]any{}
	if err := decodeMapAfterOpen(dec, obj); err != nil {
		return nil, s, false
	}
	n := int(dec.InputOffset())
	if n > len(s) {
		n = len(s)
	}
	return obj, s[n:], true
}

func decodeMapAfterOpen(dec *json.Decoder, out map[string]any) error {
	for dec.More() {
		tk, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := tk.(string)
		var val any
		if err := dec.Decode(&val); err != nil {
			return err
		}
		out[key] = val
	}
	_, err := dec.Token() // closing '}'
	return err
}

func mergeV5Maps(dst, src map[string]any) {
	for k, v := range src {
		if vs, ok := v.(string); ok {
			if cur, ok2 := dst[k].(string); ok2 && cur != "" && !strings.HasPrefix(vs, cur) {
				dst[k] = cur + vs
			} else {
				dst[k] = vs
			}
			continue
		}
		if vm, ok := v.(map[string]any); ok {
			cur, _ := dst[k].(map[string]any)
			if cur == nil {
				cur = map[string]any{}
				dst[k] = cur
			}
			mergeV5Maps(cur, vm)
			continue
		}
		dst[k] = v
	}
}

func v5ToolSearchText(args map[string]any, tools map[string]v5ToolDef) string {
	var rawNames []string
	switch v := args["tool_names"].(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				rawNames = append(rawNames, s)
			}
		}
	case string:
		rawNames = append(rawNames, v)
	}
	if len(rawNames) == 0 {
		if s, ok := args["query"].(string); ok {
			rawNames = append(rawNames, s)
		}
	}
	seen := map[string]bool{}
	var matched []v5ToolDef
	for _, rn := range rawNames {
		if name := resolveV5ToolName(tools, rn); name != "" && !seen[name] {
			seen[name] = true
			matched = append(matched, tools[name])
		}
	}
	if len(matched) == 0 {
		for _, k := range sortedToolKeys(tools) {
			if len(matched) >= 40 {
				break
			}
			matched = append(matched, tools[k])
		}
	}
	if len(matched) == 0 {
		return "No tools are available to this client."
	}
	var parts []string
	for _, td := range matched {
		var pretty bytes.Buffer
		if json.Indent(&pretty, []byte(td.Parameters), "", "  ") != nil {
			pretty.WriteString(td.Parameters)
		}
		parts = append(parts, fmt.Sprintf("## %s\n%s\n\nParameters:\n```json\n%s\n```", td.Name, td.Description, pretty.String()))
	}
	return fmt.Sprintf("Found %d tool(s). Use DeferExecuteTool to invoke them.\n\n%s", len(matched), strings.Join(parts, "\n\n"))
}

// V5AgentHost Trae CN v5 对话网关。
const V5AgentHost = "https://api5-normal.mchost.guru"
