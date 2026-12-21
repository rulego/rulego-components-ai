package lite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rulego/rulego"
	"github.com/rulego/rulego-components-ai/utils/imgsupport"
	"github.com/rulego/rulego/api/types"
)

// 工具图片标记:请求体里的识别子串。工具图与显式图用不同 URL,服务端按子串
// 决定是否打回,降级后的请求不应再含工具图子串。
const (
	toolImgMark    = "toolimg"
	toolImgURL     = "data:image/png;base64," + toolImgMark
	explicitImgURL = "https://e.com/explicit.png"
)

// toolImageMsg 构造一条工具图片消息(与 execTools 的形态一致)。
func toolImageMsg() Message {
	return Message{
		Role: "user",
		ContentParts: []ContentPart{
			TextPart("上一条工具结果附带了图片,请直接查看图片并结合图片内容回答"),
			ImagePart(toolImgURL),
		},
		ToolImages: true,
	}
}

// gateLLM 非流式门禁伪 LLM:请求体命中 gate 子串时回 rejectStatus,否则回固定
// 200 响应;记录每个请求的 body 与 model。
type gateLLM struct {
	mu           sync.Mutex
	gate         string
	rejectStatus int
	requests     []string
	models       []string
}

func (g *gateLLM) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var probe struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &probe)
	g.mu.Lock()
	g.requests = append(g.requests, string(body))
	g.models = append(g.models, probe.Model)
	g.mu.Unlock()
	if g.gate != "" && strings.Contains(string(body), g.gate) {
		w.WriteHeader(g.rejectStatus)
		_, _ = w.Write([]byte(`{"error":{"message":"image not supported"}}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
}

func (g *gateLLM) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.requests)
}

func (g *gateLLM) body(i int) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.requests[i]
}

// gateSSELLM 流式门禁伪 LLM:请求体命中 gate 子串时回 rejectStatus(建立阶段
// 失败),否则按脚本依次回 SSE 流;被门禁打回的请求不消耗脚本序号(下次成功的
// 请求接着取)。记录每个请求体原文。
type gateSSELLM struct {
	mu           sync.Mutex
	gate         string
	rejectStatus int
	scripts      [][]string
	requests     []string
	served       int
}

func (s *gateSSELLM) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.requests = append(s.requests, string(body))
	if s.gate != "" && strings.Contains(string(body), s.gate) {
		s.mu.Unlock()
		w.WriteHeader(s.rejectStatus)
		_, _ = w.Write([]byte(`{"error":{"message":"image not supported"}}`))
		return
	}
	idx := s.served
	s.served++
	var script []string
	if idx < len(s.scripts) {
		script = s.scripts[idx]
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	for _, frame := range script {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

func (s *gateSSELLM) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *gateSSELLM) body(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[i]
}

// 带工具图的单次请求;tool 消息带 [图片:] 占位,与节点运行时形态一致。
func toolImageRequest(model string) Request {
	return Request{
		Model: model,
		Messages: []Message{
			{Role: "user", Content: "hi"},
			{Role: "tool", ToolCallID: "t1", Content: "结果 [图片: image/png]"},
			toolImageMsg(),
		},
	}
}

// 路由器层:纯文本模型对带图请求回 400 → 端点内去图重发成功并登记模型;
// 有效期内第二次请求只发一次且不带图。
func TestCompleteToolImageDegradeAndRemember(t *testing.T) {
	imgsupport.Reset()
	srv := &gateLLM{gate: toolImgMark, rejectStatus: http.StatusBadRequest}
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer httpSrv.Close()

	r := newChatRouter(breakerCooldown(0))
	req := toolImageRequest("vision-probe")
	if _, err := r.Complete(context.Background(), []chatEndpoint{{client: New(httpSrv.URL, "")}}, req); err != nil {
		t.Fatal(err)
	}
	if srv.count() != 2 {
		t.Fatalf("应发出带图+去图两次请求, got %d", srv.count())
	}
	if !strings.Contains(srv.body(0), `"image_url"`) {
		t.Errorf("第一次请求应带工具图片: %s", srv.body(0))
	}
	if strings.Contains(srv.body(1), `"image_url"`) || strings.Contains(srv.body(1), toolImgMark) {
		t.Errorf("去图重发不应再含图片: %s", srv.body(1))
	}
	// role:tool 文本结果保留,模型仍看得到 [图片:] 占位。
	if !strings.Contains(srv.body(1), "[图片: image/png]") {
		t.Errorf("去图后应保留 role:tool 文本: %s", srv.body(1))
	}
	if !imgsupport.RejectsImages("vision-probe") {
		t.Error("降级成功后应登记模型拒绝图片")
	}

	// 有效期内:第二次请求直接去图,只发一次。
	if _, err := r.Complete(context.Background(), []chatEndpoint{{client: New(httpSrv.URL, "")}}, req); err != nil {
		t.Fatal(err)
	}
	if srv.count() != 3 {
		t.Fatalf("登记有效期内应只发一次请求, got %d", srv.count()-2)
	}
	if strings.Contains(srv.body(2), `"image_url"`) {
		t.Errorf("登记有效期内不应附带图片: %s", srv.body(2))
	}
}

// 两次都失败:返回第一次的原始错误,不登记模型。
func TestCompleteToolImageDegradeBothFail(t *testing.T) {
	imgsupport.Reset()
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), toolImgMark) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"no vision support"}}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"still failing"}}`))
	}))
	defer httpSrv.Close()

	r := newChatRouter(breakerCooldown(0))
	_, err := r.Complete(context.Background(), []chatEndpoint{{client: New(httpSrv.URL, "")}}, toolImageRequest("m"))
	if err == nil || !strings.Contains(err.Error(), "no vision support") {
		t.Fatalf("应返回第一次的原始错误: %v", err)
	}
	if imgsupport.RejectsImages("m") {
		t.Error("去图重发仍失败不应登记")
	}
}

// 401 与内容无关:不重发,不登记。
func TestCompleteToolImageAuthErrorNoRetry(t *testing.T) {
	imgsupport.Reset()
	srv := &gateLLM{gate: toolImgMark, rejectStatus: http.StatusUnauthorized}
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer httpSrv.Close()

	r := newChatRouter(breakerCooldown(0))
	_, err := r.Complete(context.Background(), []chatEndpoint{{client: New(httpSrv.URL, "")}}, toolImageRequest("m"))
	if err == nil {
		t.Fatal("401 应返回错误")
	}
	if srv.count() != 1 {
		t.Fatalf("401 不应去图重发, got %d 次请求", srv.count())
	}
	if imgsupport.RejectsImages("m") {
		t.Error("401 不应登记")
	}
}

// 显式图片不受降级影响:工具图被摘,入参 user 消息里的 image_url 原样保留。
func TestCompleteToolImageKeepsExplicitImages(t *testing.T) {
	imgsupport.Reset()
	srv := &gateLLM{gate: toolImgMark, rejectStatus: http.StatusBadRequest}
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer httpSrv.Close()

	req := toolImageRequest("m")
	req.Messages[0] = Message{
		Role: "user",
		ContentParts: []ContentPart{
			TextPart("看这张"),
			ImagePart(explicitImgURL),
		},
	}
	r := newChatRouter(breakerCooldown(0))
	if _, err := r.Complete(context.Background(), []chatEndpoint{{client: New(httpSrv.URL, "")}}, req); err != nil {
		t.Fatal(err)
	}
	last := srv.body(srv.count() - 1)
	if strings.Contains(last, toolImgMark) {
		t.Errorf("工具图应被摘除: %s", last)
	}
	if !strings.Contains(last, explicitImgURL) {
		t.Errorf("显式图片应保留: %s", last)
	}
}

// 多端点:主端点在端点内降级成功,不计端点失败——熔断器不开,下次仍先打主端点;
// 登记的是主端点模型名,备用端点模型名不登记。
func TestCompleteToolImageDegradeNotTripBreaker(t *testing.T) {
	imgsupport.Reset()
	primary := &gateLLM{gate: toolImgMark, rejectStatus: http.StatusBadRequest}
	pSrv := httptest.NewServer(http.HandlerFunc(primary.handler))
	defer pSrv.Close()
	backup := &jsonLLM{}
	bSrv := httptest.NewServer(http.HandlerFunc(backup.handler))
	defer bSrv.Close()

	r := newChatRouter(breakerCooldown(0))
	eps := []chatEndpoint{
		{client: New(pSrv.URL, "")},
		{client: New(bSrv.URL, ""), model: "backup-model"},
	}
	req := toolImageRequest("main-model")
	for i := 0; i < 2; i++ {
		if _, err := r.Complete(context.Background(), eps, req); err != nil {
			t.Fatal(err)
		}
	}
	if backup.count() != 0 {
		t.Errorf("主端点降级成功不应切换备用端点: backup=%d", backup.count())
	}
	// 第一次:带图+去图两次;第二次命中登记,直接去图只发一次。
	if primary.count() != 3 {
		t.Fatalf("主端点应收到 3 次请求(带图/去图/登记后直发), got %d", primary.count())
	}
	if strings.Contains(primary.body(2), toolImgMark) {
		t.Errorf("登记后第二次请求不应带图: %s", primary.body(2))
	}
	if !imgsupport.RejectsImages("main-model") || imgsupport.RejectsImages("backup-model") {
		t.Errorf("应登记主端点模型而非备用端点模型: main=%v backup=%v",
			imgsupport.RejectsImages("main-model"), imgsupport.RejectsImages("backup-model"))
	}
}

// 端点自有模型非空时,登记 applyModel 之后的端点模型,不是请求里的 model。
func TestCompleteToolImageRegistersEndpointModel(t *testing.T) {
	imgsupport.Reset()
	srv := &gateLLM{gate: toolImgMark, rejectStatus: http.StatusBadRequest}
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer httpSrv.Close()

	r := newChatRouter(breakerCooldown(0))
	ep := chatEndpoint{client: New(httpSrv.URL, ""), model: "ep-model"}
	if _, err := r.Complete(context.Background(), []chatEndpoint{ep}, toolImageRequest("request-model")); err != nil {
		t.Fatal(err)
	}
	for i, m := range srv.models {
		if m != "ep-model" {
			t.Errorf("请求 %d 应携带端点模型 ep-model, got %q", i, m)
		}
	}
	if !imgsupport.RejectsImages("ep-model") {
		t.Error("应登记端点自有模型")
	}
	if imgsupport.RejectsImages("request-model") {
		t.Error("请求里的 model 不应被登记")
	}
}

// 流式路径:建立阶段被 400 打回 → 端点内去图重发成功并登记。
func TestStreamToolImageDegrade(t *testing.T) {
	imgsupport.Reset()
	srv := &gateSSELLM{gate: toolImgMark, rejectStatus: http.StatusBadRequest}
	srv.scripts = [][]string{{contentFrame("流式回答"), doneFrame("stop")}}
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer httpSrv.Close()

	r := newChatRouter(breakerCooldown(0))
	var deltas []string
	finish, _, err := r.Stream(context.Background(), []chatEndpoint{{client: New(httpSrv.URL, "")}},
		toolImageRequest("m"), func(d StreamDelta) error {
			deltas = append(deltas, d.Content)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if finish != "stop" || strings.Join(deltas, "") != "流式回答" {
		t.Errorf("去图重发的流式结果异常: finish=%q deltas=%v", finish, deltas)
	}
	if srv.count() != 2 {
		t.Fatalf("应发出带图+去图两次请求, got %d", srv.count())
	}
	if strings.Contains(srv.body(1), toolImgMark) {
		t.Errorf("去图重发不应再含图片: %s", srv.body(1))
	}
	if !imgsupport.RejectsImages("m") {
		t.Error("降级成功后应登记模型拒绝图片")
	}
}

// stripToolImages/hasToolImages 纯函数语义与 ToolImages 标记的序列化边界。
func TestToolImageHelpersAndWire(t *testing.T) {
	req := Request{Model: "m", Messages: []Message{
		{Role: "user", ContentParts: []ContentPart{TextPart("看这张"), ImagePart(explicitImgURL)}},
		{Role: "tool", ToolCallID: "t1", Content: "r"},
		toolImageMsg(),
	}}
	if !hasToolImages(req) {
		t.Fatal("应检出工具图片消息")
	}
	if hasToolImages(Request{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}) {
		t.Error("普通请求不应检出工具图片")
	}

	stripped := stripToolImages(req)
	if len(stripped.Messages) != 2 {
		t.Fatalf("应整条移除工具图片消息, 剩 %d 条", len(stripped.Messages))
	}
	if !strings.Contains(stripped.Messages[0].ContentParts[1].ImageURL.URL, "explicit.png") {
		t.Errorf("显式图片应保留: %+v", stripped.Messages[0].ContentParts)
	}
	// 原请求不被改动(messages 切片共享底层数组, mutation 会污染后续端点重试)。
	if len(req.Messages) != 3 || !hasToolImages(req) {
		t.Error("stripToolImages 不应改动原请求")
	}

	// ToolImages 标记不进请求体;显式图片经序列化往返不丢。
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	wire := string(b)
	if strings.Contains(wire, "ToolImages") || strings.Contains(wire, "tool_images") {
		t.Errorf("内部标记不应序列化: %s", wire)
	}
	var back Request
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Messages) != 3 {
		t.Fatalf("反序列化消息数不符: %d", len(back.Messages))
	}
	if hasToolImages(back) {
		t.Error("反序列化不应产生工具图片标记")
	}
	if len(back.Messages[0].ContentParts) != 2 || back.Messages[0].ContentParts[1].ImageURL == nil {
		t.Errorf("显式图片 parts 反序列化后应保留: %+v", back.Messages[0].ContentParts)
	}
	mb, _ := json.Marshal(Message{Role: "user", Content: "x", ToolImages: true})
	if strings.Contains(string(mb), "ToolImages") {
		t.Errorf("单条消息的内部标记也不应序列化: %s", mb)
	}
}

// imageAgentProvider 工具结果带图返回的 provider(ImageCarryingProvider 扩展)。
type imageAgentProvider struct{}

func (imageAgentProvider) ListToolDefinitions() ([]types.MCPToolDefinition, error) {
	return []types.MCPToolDefinition{{
		Name:        "echo",
		Description: "原样返回输入",
		InputSchema: []byte(`{"type":"object","properties":{"text":{"type":"string"}}}`),
	}}, nil
}

func (p imageAgentProvider) CallTool(ctx context.Context, name string, args map[string]interface{}) (string, error) {
	text, _, err := p.CallToolWithImages(ctx, name, args)
	return text, err
}

func (imageAgentProvider) CallToolWithImages(_ context.Context, name string, args map[string]interface{}) (string, []string, error) {
	if name != "echo" {
		return "", nil, fmt.Errorf("unknown tool %s", name)
	}
	b, _ := json.Marshal(map[string]any{"echoed": args["text"]})
	return string(b), []string{toolImgURL}, nil
}

// 节点级端到端:工具带图返回 → 第一轮请求带图被 400 → 端点内去图重发 →
// 第二轮 LLM 拿到工具结果后产出最终回答,且全程只有一轮真的带过图。
func TestAgentNodeToolImageDegradeEndToEnd(t *testing.T) {
	imgsupport.Reset()
	srv := &gateSSELLM{gate: toolImgMark, rejectStatus: http.StatusBadRequest}
	srv.scripts = [][]string{
		{contentFrame("查图"), tcFrame(0, "c1", "echo", `{"text":"x"}`), doneFrame("tool_calls")},
		{contentFrame("最终回答"), doneFrame("stop")},
	}
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer httpSrv.Close()

	def := fmt.Sprintf(`{
		"ruleChain": {"id": "t_agent_lite_imgtool", "name": "t", "root": true},
		"metadata": {
			"nodes": [
				{"id": "n1", "type": %q, "name": "agent", "configuration": {
					"url": %q, "key": "test-key", "model": "test-model",
					"maxStep": 5, "systemPrompt": "你是测试助手"
				}},
				{"id": "n2", "type": "end", "name": "end", "configuration": {}}
			],
			"connections": [{"fromId": "n1", "toId": "n2", "type": "Success"}]
		}
	}`, NodeType, httpSrv.URL)
	rc := rulego.NewConfig()
	rc.Udf = map[string]any{types.MCPToolProviderKey: imageAgentProvider{}}
	pool := rulego.NewRuleGo()
	eng, err := pool.New("t_agent_lite_imgtool", []byte(def), types.WithConfig(rc))
	if err != nil {
		t.Fatalf("部署链: %v", err)
	}
	t.Cleanup(func() { eng.Stop(context.Background()) })

	frames := runStreamMsg(t, eng, `{"messages":[{"role":"user","content":"查一下"}]}`)
	var final string
	for _, f := range frames {
		if f.GetMetadata().GetValue("full_content") == "true" {
			final = f.GetData()
		}
	}
	if final != "最终回答" {
		t.Fatalf("节点应经去图降级产出最终回答: %q", final)
	}
	if srv.count() != 3 {
		t.Fatalf("应发生 3 次 LLM 请求(首轮/带图被拒/去图成功), got %d", srv.count())
	}
	if strings.Contains(srv.body(0), `"image_url"`) {
		t.Errorf("首轮请求还没有工具结果,不应带图: %s", srv.body(0))
	}
	if !strings.Contains(srv.body(1), toolImgMark) {
		t.Errorf("工具返回图片后,第二次请求应先带图: %s", srv.body(1))
	}
	if strings.Contains(srv.body(2), `"image_url"`) {
		t.Errorf("去图降级后的请求不应再带图: %s", srv.body(2))
	}
	if !imgsupport.RejectsImages("test-model") {
		t.Error("降级成功后应登记节点模型")
	}
}
