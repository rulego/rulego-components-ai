// agent_node.go ai/agent 的纯标准库轻量实现。
//
// LLM 通道只用 net/http + encoding/json;远程 MCP 经 mark3labs/mcp-go
// (纯 Go,无汇编依赖),386/armv7 可编译。
// 工具来源:RuleConfig UDF 里的 types.MCPToolProvider(注册 key 即
// types.MCPToolProviderKey)与 tools 里声明的远程 MCP server;两者皆无
// 则纯对话。skillsDir 非空时追加内置 skill 工具(SKILL.md 读取)并把
// 技能清单注入 systemPrompt。
//
// 原生 OpenAI delta 协议中 tool_calls 是一等增量(按 index 累积),不存在
// "先叙述后工具调用被误路由"一类流转换问题。
package lite

import (
	"github.com/rulego/rulego"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/utils/el"
	"github.com/rulego/rulego/utils/maps"

	"github.com/rulego/rulego-components-ai/config"
	"github.com/rulego/rulego-components-ai/utils/doomloop"
	"github.com/rulego/rulego-components-ai/utils/token"
)

// NodeType 节点类型标识,与 eino 版 agent 共用同名。同 binary 同时引入
// 两包时先注册者生效;eino 版缺席的构建(32 位等)由本实现顶上。
const NodeType = "ai/agent"

// 默认值,与 eino 版保持一致(同名组件相互替换,已实现字段的缺省行为不得分叉):
// maxStep=agent.DefaultMaxStep、工具输出截断=按 rune、temperature/topP=
// config.DefaultTemperature/DefaultTopP(零值视为未设置,套默认)。
const (
	defaultMaxStep = 50
	// 工具结果逐跳重发进上下文,截断上限过宽会让多步回合的 prompt 膨胀数万 token。
	defaultMaxToolOutput = 16000
	skillToolName        = "skill"
)

// 采样参数默认值与 config.DefaultTemperature/DefaultTopP 同值;不直接引用那两个
// float32 常量——转 float64 会把 0.7 变成 0.699999988… 进请求体。
const (
	defaultTemperature = 0.7
	defaultTopP        = 0.9
)

func init() {
	// eino 版同名组件在场时注册失败(已存在),本包让位。
	_ = rulego.Registry.Register(&AgentLiteNode{})
}

// AgentLiteConfig 节点配置(模板 DSL 的 configuration)。
// url/key/model/systemPrompt/maxStep/maxToolOutputLength/maxRetries/images/params/tools
// 与 agent 包 ChatAgentConfig 同名同义同构;skillsDir/skills 是本实现的技能配置。
type AgentLiteConfig struct {
	Url                 string   `json:"url"`
	Key                 string   `json:"key"`
	Model               string   `json:"model"`
	MaxStep             int      `json:"maxStep"`
	MaxToolOutputLength int      `json:"maxToolOutputLength"`
	MaxRetries          int      `json:"maxRetries"`
	SystemPrompt        string   `json:"systemPrompt"`
	Images              []string `json:"images"`
	SkillsDir           string   `json:"skillsDir"`
	// Tools 工具配置,结构与 agent 包的 config.Tool 相同,两实现读写同一份 DSL。
	// 本实现承接其中不依赖 agent 包运行时的条目:字符串/空类型按名解析为
	// provider 工具允许列表;mcp 展开其 config.tools 为允许列表(self 为进程
	// 内 MCPToolProvider,其余为远程 server,http(s):// 走 streamable http、
	// 否则按 stdio 命令拆分);builtin skill 把 config 里的目录映射为
	// skillsDir/skills。
	// 允许列表非空时,列表外的 provider 工具即使被模型点名也拒绝执行;
	// skill 工具不受此约束,由 skills/skillsDir 决定。
	Tools []config.Tool `json:"tools,omitempty"`
	// Skills 技能名允许列表:空/缺省=skillsDir 下全部启用技能;非空=只载入列表内
	// 技能(未勾选的不进 system prompt,skill 工具也读不到)。与 Tools 同语义。
	Skills []string `json:"skills,omitempty"`
	// VisionModel 覆盖能力注册表的视觉判定,与 eino 版同口径: nil=按 capabilities
	// 自动判定; true=强制把工具返回的图片附进对话; false=强制不附(文本只留占位符)。
	VisionModel *bool `json:"visionModel,omitempty"`
	// Failover 备用模型端点:主端点重试耗尽后按序切换,每端点独立熔断冷却;
	// 端点 model 为空时沿用主 model。eino 版端点的 params 覆盖不承接。
	Failover []FailoverEndpoint `json:"failover,omitempty"`
	// CircuitCooldownSec 熔断基础冷却秒数,0=默认 60;持续失败逐次翻倍封顶 10 分钟。
	CircuitCooldownSec int `json:"circuitCooldownSec,omitempty"`
	Params             struct {
		Temperature float64 `json:"temperature"`
		TopP        float64 `json:"topP"`
		MaxTokens   int     `json:"maxTokens"`
		// ExtraFields 供应商扩展参数,键支持点路径("thinking.type": true),
		// 执行时展开为嵌套对象并入请求体顶层;嵌套 map 值也可直接给。
		ExtraFields map[string]any `json:"extraFields,omitempty"`
	} `json:"params"`
}

// failoverTpl 备用端点的模板三元组。
type failoverTpl struct {
	url, key, model el.Template
}

// AgentLiteNode ReAct 智能体节点。
type AgentLiteNode struct {
	config        AgentLiteConfig
	urlTpl        el.Template
	keyTpl        el.Template
	modelTpl      el.Template
	skillsDirTpl  el.Template
	promptTpl     el.Template
	imageTpls     []el.Template // 预置图片模板（支持 ${} 变量）
	failoverTpls  []failoverTpl
	router        *chatRouter
	skills        []skillEntry
	provider      types.MCPToolProvider
	remoteServers []string // tools 里声明的远程 server 原文(可能含 ${global.*} 模板)
	remotes       []*remoteMCPProvider
	toolAllow     []string
	maxStep       int
	maxToolOut    int
	tracker       *token.TokenTracker
	toolImageModel bool // 主模型多模态：工具图片才附进对话
}

func (n *AgentLiteNode) New() types.Node { return &AgentLiteNode{} }
func (n *AgentLiteNode) Type() string    { return NodeType }

func (n *AgentLiteNode) Destroy() {
	for _, r := range n.remotes {
		r.Close()
	}
}

// visionEnabled 工具图片门控：显式配置优先，缺省按能力注册表。
func visionEnabled(override *bool, model string) bool {
	if override != nil {
		return *override
	}
	return config.SupportsVision(model)
}

func (n *AgentLiteNode) Init(rc types.Config, cfg types.Configuration) error {
	// tools 的字符串条目转成 {"name":x} 对象，mapstructure 才能把整个数组解码进 config.Tool
	config.NormalizeToolsShorthand(cfg)
	if err := maps.Map2Struct(cfg, &n.config); err != nil {
		return err
	}
	if err := n.resolveTools(); err != nil {
		return err
	}
	n.maxStep = n.config.MaxStep
	if n.maxStep <= 0 {
		n.maxStep = defaultMaxStep
	}
	n.maxToolOut = n.config.MaxToolOutputLength
	if n.maxToolOut <= 0 {
		n.maxToolOut = defaultMaxToolOutput
	}
	// 采样参数零值套默认,与 eino 版 applyDefaultLLMParams 一致
	//(需要确定性输出请用 0.001 一类的极小值,0 会被默认值覆盖)。
	if n.config.Params.Temperature == 0 {
		n.config.Params.Temperature = defaultTemperature
	}
	if n.config.Params.TopP == 0 {
		n.config.Params.TopP = defaultTopP
	}
	n.tracker = token.NewTokenTracker()
	n.router = newChatRouter(breakerCooldown(n.config.CircuitCooldownSec))

	// ${global.*} 解析:env 即引擎 Properties(initRuleConfig 从配置 Global 注入)。
	env := map[string]any{}
	if rc.Properties != nil {
		env["global"] = rc.Properties.Values()
	}
	if err := parseTpl([]tplPair{
		{n.config.Url, &n.urlTpl},
		{n.config.Key, &n.keyTpl},
		{n.config.Model, &n.modelTpl},
		{n.config.SkillsDir, &n.skillsDirTpl},
	}); err != nil {
		return err
	}

	// 预置图片逐条建模板，OnMsg 时按消息环境渲染
	if len(n.config.Images) > 0 {
		n.imageTpls = make([]el.Template, 0, len(n.config.Images))
		for _, img := range n.config.Images {
			if img == "" {
				continue
			}
			tpl, err := el.NewTemplate(img)
			if err != nil {
				return fmt.Errorf("%s: image template %q: %w", NodeType, img, err)
			}
			n.imageTpls = append(n.imageTpls, tpl)
		}
	}

	// 工具图片门控与 eino 版同口径：显式配置优先，缺省按能力注册表；
	// 模型名含 ${global.*} 时用解析后的值判定。
	visionModel := n.config.Model
	if n.modelTpl != nil {
		visionModel = n.modelTpl.ExecuteAsString(env)
	}
	n.toolImageModel = visionEnabled(n.config.VisionModel, visionModel)
	for _, f := range n.config.Failover {
		var ft failoverTpl
		if err := parseTpl([]tplPair{
			{f.Url, &ft.url},
			{f.Key, &ft.key},
			{f.Model, &ft.model},
		}); err != nil {
			return err
		}
		n.failoverTpls = append(n.failoverTpls, ft)
	}
	if n.config.SystemPrompt != "" {
		tpl, err := el.NewTemplate(n.config.SystemPrompt)
		if err != nil {
			return fmt.Errorf("%s: systemPrompt template: %w", NodeType, err)
		}
		n.promptTpl = tpl
	}

	if t := n.skillsDirTpl; t != nil {
		if d := t.ExecuteAsString(env); d != "" {
			n.skills = filterSkills(loadSkills(d), n.config.Skills)
		}
	}
	// 远程 MCP server 渲染后登记;连接懒建立,此处不触网。
	for _, s := range n.remoteServers {
		tpl, err := el.NewTemplate(s)
		if err != nil {
			return fmt.Errorf("%s: mcp server template: %w", NodeType, err)
		}
		if addr := tpl.ExecuteAsString(env); addr != "" {
			n.remotes = append(n.remotes, newRemoteMCPProvider(addr))
		}
	}
	if p, ok := rc.GetUdf(types.MCPToolProviderKey, "").(types.MCPToolProvider); ok {
		n.provider = p
	}
	return nil
}

// tplPair 待解析的模板配置对(raw 为空跳过)。
type tplPair struct {
	raw string
	dst *el.Template
}

// resolveTools 展开 tools 配置：工具名并入允许列表，skill 条目映射到技能目录
// 与技能允许列表。目录值可能是 ${global.*} 模板串，写回 SkillsDir 后沿用既有的
// skillsDir 模板渲染流程。
func (n *AgentLiteNode) resolveTools() error {
	for _, t := range n.config.Tools {
		switch t.Type {
		case "":
			if t.Name != "" {
				n.toolAllow = append(n.toolAllow, t.Name)
			}
		case config.ToolTypeMCP:
			server, _ := t.Config["server"].(string)
			if server != "" && server != "self" {
				// 远程 server,可能含 ${global.*} 模板,Init 渲染后登记
				n.remoteServers = append(n.remoteServers, server)
			}
			names, _ := t.Config["tools"].([]interface{})
			for _, v := range names {
				if s, ok := v.(string); ok && s != "" {
					n.toolAllow = append(n.toolAllow, s)
				}
			}
		case config.ToolTypeBuiltin:
			if t.Name != "skill" {
				return fmt.Errorf("%s: builtin 工具 name=%q，本实现只支持 name=skill", NodeType, t.Name)
			}
			if n.config.SkillsDir == "" {
				n.config.SkillsDir = pickSkillDir(t.Config)
			}
			if len(n.config.Skills) == 0 {
				if allowed, ok := t.Config["skills"].([]interface{}); ok {
					for _, v := range allowed {
						if s, ok := v.(string); ok && s != "" {
							n.config.Skills = append(n.config.Skills, s)
						}
					}
				}
			}
		case config.ToolTypeRuleChain, config.ToolTypeAgent:
			return fmt.Errorf("%s: %q 工具依赖 agent 包运行时，本实现不支持", NodeType, t.Type)
		default:
			return fmt.Errorf("%s: tools 中未知工具类型 %q", NodeType, t.Type)
		}
	}
	return nil
}

// pickSkillDir 取 skill 工具配置里的技能目录。本实现只支持单目录，
// 按 localDirs > globalDirs 取第一个（本地技能优先，与 agent 包实现一致）。
func pickSkillDir(objConfig map[string]interface{}) string {
	for _, key := range []string{"localDirs", "globalDirs"} {
		if dirs, ok := objConfig[key].([]interface{}); ok {
			for _, d := range dirs {
				if s, ok := d.(string); ok && s != "" {
					return s
				}
			}
		}
	}
	return ""
}

// parseTpl 解析一组模板,失败时报出节点类型与原文。
func parseTpl(pairs []tplPair) error {
	for _, t := range pairs {
		if t.raw == "" {
			continue
		}
		tpl, err := el.NewTemplate(t.raw)
		if err != nil {
			return fmt.Errorf("%s: template %q: %w", NodeType, t.raw, err)
		}
		*t.dst = tpl
	}
	return nil
}

// tplString nil 安全的模板执行(nil 模板返回空串)。
func tplString(t el.Template, env map[string]any) string {
	if t == nil {
		return ""
	}
	return t.ExecuteAsString(env)
}

// toolDefs 汇总工具定义:provider 工具(按 Tools 允许列表过滤)+ 远程 MCP
// 工具(同样过滤)+ skill 工具。宿主未注入 provider 且无技能/远程时返回
// 空——节点退化为纯对话。主 provider 与远程工具重名时保留先到者(主
// provider 优先),同名 tools 定义会被部分 OpenAI 兼容端点拒绝。
func (n *AgentLiteNode) toolDefs() []types.MCPToolDefinition {
	var defs []types.MCPToolDefinition
	seen := map[string]bool{}
	appendDefs := func(list []types.MCPToolDefinition) {
		for _, d := range list {
			if !seen[d.Name] {
				seen[d.Name] = true
				defs = append(defs, d)
			}
		}
	}
	if n.provider != nil {
		if list, err := n.provider.ListToolDefinitions(); err == nil {
			appendDefs(filterTools(list, n.toolAllow))
		}
	}
	for _, r := range n.remotes {
		if list, err := r.ListToolDefinitions(); err == nil {
			appendDefs(filterTools(list, n.toolAllow))
		}
	}
	if len(n.skills) > 0 {
		defs = append(defs, types.MCPToolDefinition{
			Name:        skillToolName,
			Description: "读取领域技能/操作规程全文。回答某领域问题前若下方可用技能列表里有相关技能,先调用本工具获取完整流程,再按流程执行。",
			InputSchema: []byte(`{"type":"object","properties":{"name":{"type":"string","description":"技能名"}},"required":["name"]}`),
		})
	}
	return defs
}

// allowAll 允许列表含 "*" 即全量开放。
func allowAll(allow []string) bool {
	for _, name := range allow {
		if name == "*" {
			return true
		}
	}
	return false
}

// filterTools 按允许列表过滤 provider 工具;空列表或含 "*"=不过滤。
func filterTools(defs []types.MCPToolDefinition, allow []string) []types.MCPToolDefinition {
	if len(allow) == 0 || allowAll(allow) {
		return defs
	}
	set := make(map[string]bool, len(allow))
	for _, name := range allow {
		set[name] = true
	}
	out := make([]types.MCPToolDefinition, 0, len(defs))
	for _, d := range defs {
		if set[d.Name] {
			out = append(out, d)
		}
	}
	return out
}

// filterSkills 按允许列表过滤技能;空列表=不过滤(全部启用技能)。
func filterSkills(defs []skillEntry, allow []string) []skillEntry {
	if len(allow) == 0 {
		return defs
	}
	set := make(map[string]bool, len(allow))
	for _, name := range allow {
		set[name] = true
	}
	out := make([]skillEntry, 0, len(defs))
	for _, d := range defs {
		if set[d.Name] {
			out = append(out, d)
		}
	}
	return out
}

// toOpenAITools 转成 OpenAI tools 数组。
func toOpenAITools(defs []types.MCPToolDefinition) []Tool {
	out := make([]Tool, 0, len(defs))
	for _, d := range defs {
		out = append(out, Tool{
			Type: "function",
			Function: ToolFunction{
				Name:        d.Name,
				Description: d.Description,
				Parameters:  json.RawMessage(d.InputSchema),
			},
		})
	}
	return out
}

func (n *AgentLiteNode) OnMsg(ctx types.RuleContext, msg types.RuleMsg) {
	runCtx := context.Background()
	if c := ctx.GetContext(); c != nil {
		runCtx = c
	}
	env := ctx.GetEnv(msg, true)
	model := tplString(n.modelTpl, env)
	// 会话级覆盖:宿主(chat 端点)按请求在 metadata 注入,仅影响当次执行。
	if m := msg.GetMetadata().GetValue("_sessionModel"); m != "" {
		model = m
	}
	if model == "" {
		ctx.TellFailure(msg, fmt.Errorf("%s: 对话模型未配置:请设置 model 或对应全局变量后重试", NodeType))
		return
	}
	var sessionExtra map[string]any
	if s := msg.GetMetadata().GetValue("_sessionExtraFields"); s != "" {
		// 非法 JSON 静默忽略,退回节点配置。
		_ = json.Unmarshal([]byte(s), &sessionExtra)
	}

	// 解析 OpenAI chat 请求体。
	var req struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal([]byte(msg.GetData()), &req); err != nil {
		ctx.TellFailure(msg, fmt.Errorf("请求体不是合法的 chat completions JSON: %w", err))
		return
	}

	systemPrompt := appendSkillSection(tplString(n.promptTpl, env), n.skills)
	stream := msg.GetMetadata().GetValue("stream") == "true"
	chat := New(tplString(n.urlTpl, env), tplString(n.keyTpl, env))
	chat.SetMaxRetries(n.config.MaxRetries)
	eps := []chatEndpoint{{client: chat}}
	for _, ft := range n.failoverTpls {
		if url := tplString(ft.url, env); url != "" {
			c := New(url, tplString(ft.key, env))
			c.SetMaxRetries(n.config.MaxRetries)
			eps = append(eps, chatEndpoint{client: c, model: tplString(ft.model, env)})
		}
	}
	tools := toOpenAITools(n.toolDefs())

	messages := make([]Message, 0, len(req.Messages)+8)
	if systemPrompt != "" {
		messages = append(messages, Message{Role: "system", Content: systemPrompt})
	}
	messages = append(messages, req.Messages...)
	presetImages := make([]string, 0, len(n.imageTpls))
	for _, t := range n.imageTpls {
		if v := t.ExecuteAsString(env); v != "" {
			presetImages = append(presetImages, v)
		}
	}
	messages = applyPresetImages(messages, resolveImageRefs(presetImages))

	n.loop(ctx, msg, runCtx, eps, model, tools, messages, stream, doomloop.NewDoomLoopDetector(), sessionExtra)
}

// resolveImageRefs 本地文件路径转为 data: base64 URL(http(s)/data: 引用原样)。
// 与 eino 版 images 的输入口径一致(本地文件可用);eino 额外的压缩重编码
// 与落盘给工具引用的管线不承接。读不到的路径原样透传,由服务端报错。
func resolveImageRefs(images []string) []string {
	if len(images) == 0 {
		return images
	}
	out := make([]string, len(images))
	for i, img := range images {
		out[i] = resolveImageRef(img)
	}
	return out
}

func resolveImageRef(img string) string {
	if strings.HasPrefix(img, "http://") || strings.HasPrefix(img, "https://") ||
		strings.HasPrefix(img, "data:") {
		return img
	}
	data, err := os.ReadFile(img)
	if err != nil {
		return img
	}
	mimeType := http.DetectContentType(data[:min(len(data), 512)])
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// applyPresetImages 预置图片(配置 images)以 image_url parts 追加到末条 user 消息;
// 消息已有 parts(入参自带多模态)则并入其后。无 user 消息时忽略。
func applyPresetImages(messages []Message, images []string) []Message {
	if len(images) == 0 {
		return messages
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		parts := messages[i].ContentParts
		if len(parts) == 0 && messages[i].Content != "" {
			parts = []ContentPart{TextPart(messages[i].Content)}
		}
		for _, img := range images {
			parts = append(parts, ImagePart(img))
		}
		messages[i].ContentParts = parts
		return messages
	}
	return messages
}

// expandDottedPaths 把 {"thinking.type": true} 展开为 {"thinking": {"type": true}},
// 值为嵌套 map 时原样并入。非点路径键先落、点路径键后展开:整体嵌套键
// (节点配置写法)与点路径键(会话覆盖写法)指向同枝时,map 遍历序不定会让
// 结果随机——固定让点路径后展开,细粒度覆盖粗粒度。
func expandDottedPaths(fields map[string]any) map[string]any {
	if len(fields) == 0 {
		return nil
	}
	out := map[string]any{}
	for k, v := range fields {
		if !strings.Contains(k, ".") {
			out[k] = v
		}
	}
	for k, v := range fields {
		if strings.Contains(k, ".") {
			parts := strings.Split(k, ".")
			cur := out
			for i, p := range parts {
				if i == len(parts)-1 {
					cur[p] = v
					break
				}
				next, ok := cur[p].(map[string]any)
				if !ok {
					next = map[string]any{}
					cur[p] = next
				}
				cur = next
			}
		}
	}
	return out
}

// loop ReAct 主循环:LLM → 工具 → LLM … 直到无工具调用或步数耗尽。
// detector 为本次请求私有(会话级),跨轮次累积 doom 历史;
// eps 为容灾端点序列(主端点在前),LLM 调用统一走 n.router。
func (n *AgentLiteNode) loop(ctx types.RuleContext, msg types.RuleMsg, runCtx context.Context,
	eps []chatEndpoint, model string, tools []Tool, messages []Message, stream bool, detector *doomloop.DoomLoopDetector, sessionExtra map[string]any) {

	// 会话覆盖与节点配置同一点路径展开口径(前端思考档位发送的是
	// "thinking.type" 一类点路径原文),会话键冲突时覆盖节点配置。
	merged := map[string]any{}
	for k, v := range n.config.Params.ExtraFields {
		merged[k] = v
	}
	for k, v := range sessionExtra {
		merged[k] = v
	}
	extra := expandDottedPaths(merged)

	// 跨轮累计:metadata 里 prompt_tokens 等键保持「末轮」口径(≈当前上下文
	// 占用,流式仪表消费),acc 键为全程累计(用量账本/预算闸消费)。
	var acc Usage
	req := Request{
		Model:    model,
		Messages: messages,
		Tools:    tools,
		Params: Params{
			Temperature: n.config.Params.Temperature,
			TopP:        n.config.Params.TopP,
			MaxTokens:   n.config.Params.MaxTokens,
		},
		ExtraFields: extra,
	}

	for step := 0; step < n.maxStep; step++ {
		// 每轮重挂最新消息列表:上一轮的 assistant(tool_calls) 与 role:tool 已追加,
		// 构造在循环外会复用陈旧消息。
		req.Messages = messages
		if stream {
			content, calls, usage, err := n.streamTurn(ctx, msg, runCtx, eps, req)
			if err != nil {
				ctx.TellFailure(msg, err)
				return
			}
			n.tracker.Record(usage.PromptTokens, usage.CompletionTokens)
			accUsage(&acc, &usage)
			if len(calls) == 0 {
				n.finishStream(ctx, msg, content, model, &usage, &acc)
				return
			}
			// 记录本轮 assistant(带工具调用),执行工具,继续下一轮。
			messages = append(messages, Message{Role: "assistant", Content: content, ToolCalls: calls})
			messages = n.execTools(ctx, msg, calls, messages, true, detector)
			continue
		}

		resp, err := n.router.Complete(runCtx, eps, req)
		if err != nil {
			ctx.TellFailure(msg, err)
			return
		}
		n.tracker.Record(resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
		accUsage(&acc, &resp.Usage)
		choice := resp.Choices[0]
		if len(choice.Message.ToolCalls) == 0 {
			final := msg.Copy()
			final.SetData(choice.Message.Content)
			n.putUsage(final, &resp.Usage, model, &acc)
			ctx.TellSuccess(final)
			return
		}
		messages = append(messages, Message{Role: "assistant", Content: choice.Message.Content, ToolCalls: choice.Message.ToolCalls})
		messages = n.execTools(ctx, msg, choice.Message.ToolCalls, messages, false, detector)
	}
	// 步数耗尽:如实收尾,不假装成功。
	exhausted := "已达到最大工具调用轮次,未能给出最终回答;请缩小问题范围后重试。"
	if stream {
		n.finishStream(ctx, msg, exhausted, model, nil, &acc)
		return
	}
	final := msg.Copy()
	final.SetData(exhausted)
	n.putUsage(final, nil, model, &acc)
	ctx.TellSuccess(final)
}

// accUsage 把本轮 usage 累进跨轮累计值。
func accUsage(acc, u *Usage) {
	if u == nil {
		return
	}
	acc.PromptTokens += u.PromptTokens
	acc.CompletionTokens += u.CompletionTokens
	acc.TotalTokens += u.TotalTokens
	acc.PromptTokensDetails = &struct {
		CachedTokens int `json:"cached_tokens"`
	}{CachedTokens: acc.CachedTokens() + u.CachedTokens()}
}

// streamFlushEvery 流式 delta 合批闸门(帧数)。思考型模型一轮可产生数千 delta,
// 逐帧 TellNext 每帧各计一次消息跳数,与引擎单消息跳数预算相撞会中途掐断流;
// 按帧数合批后跳数下降两个数量级,对 SSE 消费方只是单帧变大。
const streamFlushEvery = 24

// streamTurn 消费一轮流式响应:正文/思考 delta 合批转发,工具调用增量累积。
// 返回本轮完整正文、合并后的工具调用与 usage。
func (n *AgentLiteNode) streamTurn(ctx types.RuleContext, msg types.RuleMsg, runCtx context.Context,
	eps []chatEndpoint, req Request) (string, []ToolCall, Usage, error) {

	var content strings.Builder
	acc := newToolCallAccumulator()

	var bReasoning, bContent strings.Builder
	batch := 0
	flush := func() {
		if bReasoning.Len() > 0 {
			frame := msg.Copy()
			frame.SetData("")
			frame.Metadata.PutValue(config.KeyChunk, config.ValueTrue)
			frame.Metadata.PutValue(config.KeyReasoningContent, bReasoning.String())
			ctx.TellNext(frame, types.Stream)
			bReasoning.Reset()
		}
		if bContent.Len() > 0 {
			frame := msg.Copy()
			frame.SetData(bContent.String())
			frame.Metadata.PutValue(config.KeyChunk, config.ValueTrue)
			ctx.TellNext(frame, types.Stream)
			bContent.Reset()
		}
		batch = 0
	}

	finish, usage, err := n.router.Stream(runCtx, eps, req, func(d StreamDelta) error {
		if len(d.ToolCalls) > 0 {
			acc.add(d.ToolCalls)
		}
		if d.ReasoningContent != "" || d.Content != "" {
			content.WriteString(d.Content)
			bReasoning.WriteString(d.ReasoningContent)
			bContent.WriteString(d.Content)
			batch++
			if batch >= streamFlushEvery {
				flush()
			}
		}
		return nil
	})
	flush()
	if err != nil {
		return "", nil, usage, err
	}
	_ = finish
	return content.String(), acc.result(), usage, nil
}

// execTools 逐个执行工具调用并追加 role:tool 消息。stream=true 时额外推送
// AGUI 过程帧(START/RESULT/ERROR);非流式静默执行,绝不发任何流式帧
// (否则污染非 SSE 响应导致客户端解析失败)。
func (n *AgentLiteNode) execTools(ctx types.RuleContext, msg types.RuleMsg,
	calls []ToolCall, messages []Message, stream bool, detector *doomloop.DoomLoopDetector) []Message {

	for _, call := range calls {
		result, images := n.callTool(ctx, msg, call, stream, detector)
		messages = append(messages, Message{Role: "tool", ToolCallID: call.ID, Content: result})
		// 图片以 user 消息 parts 送给模型(OpenAI/GLM 口径 image_url 只在 user 角色)。
		// 主模型非多模态时不附图,模型只看文本里的 [图片: mime] 占位,避免 image_url 打到纯文本模型报 400。
		if len(images) > 0 && n.toolImageModel {
			parts := make([]ContentPart, 0, len(images)+1)
			parts = append(parts, TextPart("上一条工具结果附带了图片,请直接查看图片并结合图片内容回答"))
			for _, img := range images {
				parts = append(parts, ImagePart(img))
			}
			messages = append(messages, Message{Role: "user", ContentParts: parts})
		}
	}
	return messages
}

// callTool 执行单个工具并返回给 LLM 的结果文本。doom 检测:BeforeCall 的
// 重复警告前缀进结果、AfterCall 的连续失败警告追加在尾部,提示 LLM 改换调用方式。
func (n *AgentLiteNode) callTool(ctx types.RuleContext, msg types.RuleMsg, call ToolCall,
	stream bool, detector *doomloop.DoomLoopDetector) (string, []string) {

	name := call.Function.Name
	args := call.Function.Arguments
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	if stream {
		n.toolFrame(ctx, msg, "TOOL_CALL_START", call.ID, name, args, "")
	}

	warn := detector.BeforeCall(name, args)
	out, images, failed := n.runTool(ctx, name, args)
	if failed {
		if stream {
			n.toolFrame(ctx, msg, "TOOL_CALL_ERROR", call.ID, name, "", out)
		}
	} else if stream {
		n.toolFrame(ctx, msg, "TOOL_CALL_RESULT", call.ID, name, "", out)
	}

	if afterWarn := detector.AfterCall(name, args, failed, out); afterWarn != "" {
		out += "\n" + afterWarn
	}
	if warn != "" {
		out = warn + "\n" + out
	}
	return out, images
}

// runTool 执行工具并截断过长输出;failed=true 时 out 为错误文本。
func (n *AgentLiteNode) runTool(ctx types.RuleContext, name, args string) (out string, images []string, failed bool) {
	var argsMap map[string]interface{}
	if err := json.Unmarshal([]byte(args), &argsMap); err != nil {
		return fmt.Sprintf("工具参数不是合法 JSON: %v", err), nil, true
	}
	result, images, err := n.invoke(ctx, name, argsMap)
	if err != nil {
		return err.Error(), nil, true
	}
	// 按 rune 截断避免劈开 UTF-8 字符,后缀格式与 eino 版 truncateResult 一致。
	runes := []rune(result)
	if len(runes) > n.maxToolOut {
		result = string(runes[:n.maxToolOut]) + fmt.Sprintf("...(truncated, original: %d bytes)", len(result))
	}
	return result, images, false
}

func (n *AgentLiteNode) invoke(ctx types.RuleContext, name string, args map[string]interface{}) (string, []string, error) {
	if name == skillToolName {
		text, err := n.callSkill(args)
		return text, nil, err
	}
	// 允许列表非空时执行层二次把关:模型点名列表外工具(幻觉/被诱导)不触达 provider。
	if !n.toolAllowed(name) {
		return "", nil, fmt.Errorf("工具 %s 未开放给本智能体(不在工具允许列表),已拒绝执行;可用工具: %s",
			name, strings.Join(n.toolAllow, ", "))
	}
	// 链上下文透传给工具提供者:宿主经 types.WithContext 注入的调用方身份等
	// 值(如 edge 的员工 id)在 provider 侧可取;无链上下文时退回 Background。
	toolCtx := context.Background()
	if ctx != nil {
		if c := ctx.GetContext(); c != nil {
			toolCtx = c
		}
	}
	// 配置了远程 server 时按 toolDefs 的合并顺序路由(主 provider 优先)。
	// 名单都没命中时仍透传主 provider,由其给出未知工具错误。
	if len(n.remotes) > 0 {
		if n.provider != nil {
			if list, err := n.provider.ListToolDefinitions(); err == nil {
				for _, d := range list {
					if d.Name == name {
						return callProviderWithImages(toolCtx, n.provider, name, args)
					}
				}
			}
		}
		for _, r := range n.remotes {
			if r.hasTool(name) {
				return callProviderWithImages(toolCtx, r, name, args)
			}
		}
	}
	if n.provider == nil {
		return "", nil, fmt.Errorf("工具 %s 不可用:工具提供者未注册", name)
	}
	return callProviderWithImages(toolCtx, n.provider, name, args)
}

// ImageCarryingProvider 工具结果可携带图片的 provider 可选扩展。
// 实现者走 CallToolWithImages,图片以 data URL 返回;未实现者退回纯文本。
type ImageCarryingProvider interface {
	CallToolWithImages(ctx context.Context, name string, args map[string]interface{}) (string, []string, error)
}

// callProviderWithImages 统一调用入口:provider 实现了图片扩展接口则带图返回。
func callProviderWithImages(ctx context.Context, p types.MCPToolProvider, name string, args map[string]interface{}) (string, []string, error) {
	if ic, ok := p.(ImageCarryingProvider); ok {
		return ic.CallToolWithImages(ctx, name, args)
	}
	text, err := p.CallTool(ctx, name, args)
	return text, nil, err
}

// toolAllowed 允许列表为空或含 "*"=全量开放;非空=仅列表内工具。
func (n *AgentLiteNode) toolAllowed(name string) bool {
	if len(n.toolAllow) == 0 || allowAll(n.toolAllow) {
		return true
	}
	for _, t := range n.toolAllow {
		if t == name {
			return true
		}
	}
	return false
}

func (n *AgentLiteNode) callSkill(args map[string]interface{}) (string, error) {
	name, _ := args["name"].(string)
	for _, s := range n.skills {
		if s.Name == name {
			return s.Content, nil
		}
	}
	return "", fmt.Errorf("技能 %q 不存在,可用: %s", name, n.skillNames())
}

// toolFrame 推送一个 AGUI 工具过程帧(metadata tool_call=true,data=事件 JSON)。
func (n *AgentLiteNode) toolFrame(ctx types.RuleContext, msg types.RuleMsg, event, id, name, args, content string) {
	payload := map[string]string{
		"type":         event,
		"toolCallId":   id,
		"toolCallName": name,
	}
	if event == "TOOL_CALL_START" {
		payload["arguments"] = args
	} else {
		payload["content"] = content
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	frame := msg.Copy()
	frame.SetData(string(data))
	frame.Metadata.PutValue(config.KeyChunk, config.ValueTrue)
	frame.Metadata.PutValue(config.KeyToolCall, config.ValueTrue)
	ctx.TellNext(frame, types.Stream)
}

// finishStream 收尾流式回合:end 帧 data 恒为空(正文已按 delta 发出,再带
// 全文会 SSE 重复),full_content 的 Success 消息携带全文供运行日志/下游消费。
func (n *AgentLiteNode) finishStream(ctx types.RuleContext, msg types.RuleMsg, content, model string, usage, acc *Usage) {
	end := msg.Copy()
	end.SetData("")
	end.Metadata.PutValue(config.KeyStreamCompleted, config.ValueTrue)
	n.putUsage(end, usage, model, acc)
	ctx.TellNext(end, types.Stream)

	full := msg.Copy()
	full.SetData(content)
	full.Metadata.PutValue(config.KeyFullContent, config.ValueTrue)
	n.putUsage(full, usage, model, acc)
	ctx.TellSuccess(full)
}

// putUsage 把 token 用量写回 metadata。prompt_tokens 等键是「末轮」口径
// (最后一次 LLM 响应,≈当前上下文占用,流式仪表按覆盖式消费);*_acc 键是
// 跨轮累计(多轮 ReAct 全程,用量账本/预算闸消费)。u 为 nil(步数耗尽)时
// 末轮键不写,累计键照写。
func (n *AgentLiteNode) putUsage(m types.RuleMsg, u *Usage, model string, acc *Usage) {
	if model != "" {
		m.Metadata.PutValue("model", model)
	}
	if u != nil {
		putAccum(m, config.KeyPromptTokens, u.PromptTokens)
		putAccum(m, config.KeyCompletionTokens, u.CompletionTokens)
		putAccum(m, config.KeyTotalTokens, u.TotalTokens)
		putAccum(m, "cached_tokens", u.CachedTokens())
	}
	if acc != nil {
		putAccum(m, "prompt_tokens_acc", acc.PromptTokens)
		putAccum(m, "completion_tokens_acc", acc.CompletionTokens)
		putAccum(m, "total_tokens_acc", acc.TotalTokens)
	}
}

// putAccum 读旧值累加后写回;旧值解析失败按 0(不因脏数据丢本轮用量)。
func putAccum(m types.RuleMsg, key string, add int) {
	old, _ := strconv.Atoi(m.Metadata.GetValue(key))
	m.Metadata.PutValue(key, fmt.Sprint(old+add))
}

func (n *AgentLiteNode) skillNames() string {
	names := make([]string, 0, len(n.skills))
	for _, s := range n.skills {
		names = append(names, s.Name)
	}
	return strings.Join(names, ", ")
}

// ---- 工具调用增量累积 ----

// toolCallAccumulator 按 index 合并流式 tool_calls 增量(id/name 首帧出现,
// arguments 逐帧追加;不带 index 的实现按出现顺序)。
type toolCallAccumulator struct {
	order []int
	items map[int]*accItem
}

type accItem struct {
	id, name string
	args     strings.Builder
}

func newToolCallAccumulator() *toolCallAccumulator {
	return &toolCallAccumulator{items: map[int]*accItem{}}
}

func (a *toolCallAccumulator) add(tcs []ToolCallDelta) {
	for _, tc := range tcs {
		idx := tc.Index
		if idx < 0 {
			idx = len(a.order)
		}
		it, ok := a.items[idx]
		if !ok {
			it = &accItem{}
			a.items[idx] = it
			a.order = append(a.order, idx)
		}
		if tc.ID != "" {
			it.id = tc.ID
		}
		if tc.Name != "" {
			it.name = tc.Name
		}
		it.args.WriteString(tc.Arguments)
	}
}

func (a *toolCallAccumulator) result() []ToolCall {
	idx := append([]int(nil), a.order...)
	sort.Ints(idx)
	out := make([]ToolCall, 0, len(idx))
	for _, i := range idx {
		it := a.items[i]
		out = append(out, ToolCall{
			ID:       it.id,
			Type:     "function",
			Function: FuncCall{Name: it.name, Arguments: it.args.String()},
		})
	}
	return out
}
