package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/rulego/rulego-components-ai/config"
	"github.com/rulego/rulego-components-ai/utils/imgsink"
	"github.com/rulego/rulego-components-ai/utils/imgsupport"
	"github.com/rulego/rulego/api/types"
)

// captureLogger 记录格式化后的日志（retry_model_test.go 的 mockLogger 只存 format 串）。
type captureLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *captureLogger) logf(level, format string, v ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, level+fmt.Sprintf(format, v...))
}

func (l *captureLogger) Printf(format string, v ...interface{}) { l.logf("", format, v...) }
func (l *captureLogger) Debugf(format string, v ...interface{}) { l.logf("[DEBUG] ", format, v...) }
func (l *captureLogger) Infof(format string, v ...interface{})  { l.logf("[INFO] ", format, v...) }
func (l *captureLogger) Warnf(format string, v ...interface{})  { l.logf("[WARN] ", format, v...) }
func (l *captureLogger) Errorf(format string, v ...interface{}) { l.logf("[ERROR] ", format, v...) }

func (l *captureLogger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// ============================================
// transform 层（纯消息变换，无进程级状态）
// ============================================

func TestToolImageModelTransformVision(t *testing.T) {
	sink := imgsink.NewSink()
	ref := sink.Add("data:image/jpeg;base64,AAA")
	ctx := imgsink.WithSink(context.Background(), sink)

	m := &ToolImageModel{}
	input := []*schema.Message{
		{Role: schema.User, Content: "拍一张"},
		{Role: schema.Assistant, Content: ""},
		{Role: schema.Tool, Content: "【已完成】已拍下。\n图片内容描述: 走廊\n" + imgsink.Marker(ref)},
	}
	out, withImages := m.transform(ctx, input, true)
	if !withImages {
		t.Fatal("应报告已插入图片")
	}
	if len(out) != 4 {
		t.Fatalf("期望插入 1 条 user 消息共 4 条，得到 %d", len(out))
	}
	if out[2].Role != schema.Tool || strings.Contains(out[2].Content, "[图片引用:") {
		t.Fatalf("工具消息应剥离标记: %+v", out[2])
	}
	if out[3].Role != schema.User {
		t.Fatalf("第 4 条应为 user: %+v", out[3])
	}
	parts := out[3].MultiContent
	if len(parts) != 2 || parts[0].Type != schema.ChatMessagePartTypeText ||
		parts[1].Type != schema.ChatMessagePartTypeImageURL ||
		parts[1].ImageURL.URL != "data:image/jpeg;base64,AAA" {
		t.Fatalf("图片 parts 错误: %+v", parts)
	}
}

func TestToolImageModelTransformUnresolvableRef(t *testing.T) {
	sink := imgsink.NewSink()
	ctx := imgsink.WithSink(context.Background(), sink)

	m := &ToolImageModel{}
	input := []*schema.Message{
		{Role: schema.Tool, Content: "结果\n[图片引用:img-9]"},
	}
	out, withImages := m.transform(ctx, input, true)
	if withImages {
		t.Fatal("取不到图不应报告插入")
	}
	if len(out) != 1 || strings.Contains(out[0].Content, "[图片引用:") {
		t.Fatalf("取不到图应只剥标记不插图: %+v", out)
	}
}

func TestToolImageModelTransformRestoreFalse(t *testing.T) {
	sink := imgsink.NewSink()
	ref := sink.Add("data:image/jpeg;base64,AAA")
	ctx := imgsink.WithSink(context.Background(), sink)

	m := &ToolImageModel{}
	input := []*schema.Message{
		{Role: schema.Tool, Content: "描述\n" + imgsink.Marker(ref)},
	}
	out, withImages := m.transform(ctx, input, false)
	if withImages {
		t.Fatal("restore=false 不应插入图片")
	}
	if len(out) != 1 || strings.Contains(out[0].Content, "[图片引用:") {
		t.Fatalf("restore=false 应仅剥离标记不插图: %+v", out)
	}
	if !strings.Contains(out[0].Content, "描述") {
		t.Fatal("原文本不应被破坏")
	}
}

func TestToolImageModelTransformUserMessageMarkerNotRestored(t *testing.T) {
	sink := imgsink.NewSink()
	ref := sink.Add("data:image/jpeg;base64,AAA")
	ctx := imgsink.WithSink(context.Background(), sink)

	m := &ToolImageModel{}
	// 标记按整行锚定；独立行的标记在用户消息里剥除但不还原成图片
	input := []*schema.Message{
		{Role: schema.User, Content: "上一轮那张图\n[图片引用:" + ref + "]"},
	}
	out, withImages := m.transform(ctx, input, true)
	if withImages {
		t.Fatal("用户消息中的标记不应还原成图片")
	}
	if len(out) != 1 || strings.Contains(out[0].Content, "[图片引用:") {
		t.Fatalf("用户消息中的标记应只剥不还原: %+v", out)
	}
	if out[0].MultiContent != nil {
		t.Fatalf("用户消息后不应插入图片消息: %+v", out[0])
	}
	if !strings.Contains(out[0].Content, "上一轮那张图") {
		t.Fatal("原文本不应被破坏")
	}
}

func TestToolImageModelTransformNoMarker(t *testing.T) {
	m := &ToolImageModel{}
	input := []*schema.Message{{Role: schema.User, Content: "普通消息"}}
	out, withImages := m.transform(context.Background(), input, true)
	if withImages {
		t.Fatal("无标记不应插入图片")
	}
	if len(out) != 1 || out[0] != input[0] {
		t.Fatalf("无标记应原样返回: %+v", out)
	}
}

// ============================================
// imageRejected 状态码判定
// ============================================

func TestImageRejectedStatusCodes(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{&openai.APIError{HTTPStatusCode: 400}, true},
		{&openai.APIError{HTTPStatusCode: 422}, true},
		{&openai.APIError{HTTPStatusCode: 401}, false},
		{&openai.APIError{HTTPStatusCode: 403}, false},
		{&openai.APIError{HTTPStatusCode: 404}, false},
		{&openai.APIError{HTTPStatusCode: 408}, false},
		{&openai.APIError{HTTPStatusCode: 429}, false},
		{&openai.APIError{HTTPStatusCode: 500}, false},
		{&openai.APIError{HTTPStatusCode: 399}, false},
		{&openai.APIError{HTTPStatusCode: 0}, false},
		{fmt.Errorf("wrapped: %w", &openai.APIError{HTTPStatusCode: 422}), true},
		// 错误链丢失时按文本兜底（openai.APIError.Error 的格式）
		{errors.New("error, status code: 400, status: Bad Request, message: image not supported"), true},
		{errors.New("error, status code: 429, status: Too Many Requests, message: slow down"), false},
		// 类型命中但没带状态码：退回文本兜底
		{fmt.Errorf("error, status code: 413: %w", &openai.APIError{}), true},
		{errors.New("connection refused"), false},
	}
	for _, c := range cases {
		if got := imageRejected(c.err); got != c.want {
			t.Errorf("imageRejected(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// ============================================
// Generate / Stream 层（imgsupport 是进程级状态，用例不并行）
// ============================================

// scriptedImageChatModel 按脚本逐次应答并记录每轮入参的假模型。
// 脚本越界默认成功（Generate 返回固定应答、Stream 返回单 chunk 流）。
type scriptedImageChatModel struct {
	mu         sync.Mutex
	calls      int
	inputs     [][]*schema.Message
	optSnaps   []string // 每次调用生效的通用选项快照，校验重发没有丢选项
	genErrs    []error  // Generate 按调用次序的应答错误，nil=成功
	streamErrs []error  // Stream 按调用次序的应答错误，nil=成功
}

// optsSnapshot 把通用选项落成可比较的快照。
func optsSnapshot(opts []model.Option) string {
	o := model.GetCommonOptions(nil, opts...)
	name, temp, maxTokens := "", float32(0), 0
	if o.Model != nil {
		name = *o.Model
	}
	if o.Temperature != nil {
		temp = *o.Temperature
	}
	if o.MaxTokens != nil {
		maxTokens = *o.MaxTokens
	}
	return fmt.Sprintf("len=%d model=%q temp=%g maxTokens=%d tools=%d", len(opts), name, temp, maxTokens, len(o.Tools))
}

func (f *scriptedImageChatModel) record(input []*schema.Message, opts []model.Option) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := f.calls
	f.calls++
	f.inputs = append(f.inputs, input)
	f.optSnaps = append(f.optSnaps, optsSnapshot(opts))
	return idx
}

func (f *scriptedImageChatModel) Generate(_ context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	idx := f.record(input, opts)
	f.mu.Lock()
	errs := f.genErrs
	f.mu.Unlock()
	if idx < len(errs) && errs[idx] != nil {
		return nil, errs[idx]
	}
	return &schema.Message{Role: schema.Assistant, Content: "ok"}, nil
}

func (f *scriptedImageChatModel) Stream(_ context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	idx := f.record(input, opts)
	f.mu.Lock()
	errs := f.streamErrs
	f.mu.Unlock()
	if idx < len(errs) && errs[idx] != nil {
		return nil, errs[idx]
	}
	return streamReaderFromChunks("ok"), nil
}

func (f *scriptedImageChatModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return f, nil
}

func (f *scriptedImageChatModel) callsCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *scriptedImageChatModel) callInput(idx int) []*schema.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inputs[idx]
}

func (f *scriptedImageChatModel) callOpts(idx int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.optSnaps[idx]
}

// markedInput 构造带工具图片标记的输入，返回 ctx（含仓）与输入消息。
func markedInput(t *testing.T) (context.Context, []*schema.Message) {
	t.Helper()
	sink := imgsink.NewSink()
	ref := sink.Add("data:image/jpeg;base64,AAA")
	ctx := imgsink.WithSink(context.Background(), sink)
	input := []*schema.Message{
		{Role: schema.User, Content: "拍一张"},
		{Role: schema.Tool, Content: "已拍下。\n" + imgsink.Marker(ref)},
	}
	return ctx, input
}

// newToolImageModel 测试用构造：没有配置 failover 的单模型节点。
func newToolImageModel(inner model.ToolCallingChatModel, model string, logger types.Logger) *ToolImageModel {
	return NewToolImageModel(inner, config.LLMConfig{Model: model}, logger)
}

// hasImagePart 消息列表里是否含图片 part。
func hasImagePart(msgs []*schema.Message) bool {
	for _, m := range msgs {
		for _, p := range m.MultiContent {
			if p.Type == schema.ChatMessagePartTypeImageURL {
				return true
			}
		}
	}
	return false
}

// TestToolImageModelGenerate_PassesImages 未登记时带图直发，成功只调一次。
func TestToolImageModelGenerate_PassesImages(t *testing.T) {
	imgsupport.Reset()
	fake := &scriptedImageChatModel{}
	m := newToolImageModel(fake, "vision-model", &mockLogger{})
	ctx, input := markedInput(t)

	out, err := m.Generate(ctx, input)
	if err != nil {
		t.Fatalf("Generate 失败: %v", err)
	}
	if out.Content != "ok" {
		t.Fatalf("应透传内层应答: %+v", out)
	}
	if calls := fake.callsCount(); calls != 1 {
		t.Fatalf("成功时只应调用一次，got %d", calls)
	}
	if !hasImagePart(fake.callInput(0)) {
		t.Fatal("首次请求应包含图片 part")
	}
	if imgsupport.RejectsImages("vision-model") {
		t.Fatal("成功不应登记")
	}
}

// TestToolImageModelGenerate_DegradesAndRegisters 400 → 去图重发成功并登记，
// 后续调用不再附图。
func TestToolImageModelGenerate_DegradesAndRegisters(t *testing.T) {
	imgsupport.Reset()
	logger := &captureLogger{}
	firstErr := &openai.APIError{HTTPStatusCode: 400}
	fake := &scriptedImageChatModel{genErrs: []error{firstErr}}
	m := newToolImageModel(fake, "text-only-model", logger)
	ctx, input := markedInput(t)

	out, err := m.Generate(ctx, input)
	if err != nil {
		t.Fatalf("去图重发应成功: %v", err)
	}
	if out.Content != "ok" {
		t.Fatalf("应返回重发的应答: %+v", out)
	}
	if calls := fake.callsCount(); calls != 2 {
		t.Fatalf("应恰好调用两次（带图+去图），got %d", calls)
	}
	// 首次带图、第二次无图且标记已剥
	if !hasImagePart(fake.callInput(0)) {
		t.Fatal("首次请求应包含图片 part")
	}
	second := fake.callInput(1)
	if hasImagePart(second) {
		t.Fatal("重发请求不应包含图片 part")
	}
	for _, msg := range second {
		if strings.Contains(msg.Content, "[图片引用:") {
			t.Fatalf("重发请求应剥离标记: %+v", msg.Content)
		}
	}
	if !imgsupport.RejectsImages("text-only-model") {
		t.Fatal("去图成功后应登记模型")
	}

	// 已登记：再调一次不再附图，内层只多调一次
	out2, err2 := m.Generate(ctx, input)
	if err2 != nil || out2.Content != "ok" {
		t.Fatalf("登记后调用应直接成功: %v", err2)
	}
	if calls := fake.callsCount(); calls != 3 {
		t.Fatalf("登记后应只调用一次（共 3 次），got %d", calls)
	}
	if hasImagePart(fake.callInput(2)) {
		t.Fatal("登记后请求不应包含图片 part")
	}
	// 应有 Warn 说明模型与有效期
	found := false
	for _, l := range logger.all() {
		if strings.Contains(l, "text-only-model") && strings.Contains(l, imgsupport.TTL.String()) {
			found = true
		}
	}
	if !found {
		t.Fatalf("应输出带模型名与有效期的 Warn: %v", logger.all())
	}
}

// TestToolImageModelGenerate_BothFailReturnsFirstError 两次都 400 → 返回第一次错误，不登记。
func TestToolImageModelGenerate_BothFailReturnsFirstError(t *testing.T) {
	imgsupport.Reset()
	firstErr := &openai.APIError{HTTPStatusCode: 400, Message: "first"}
	fake := &scriptedImageChatModel{genErrs: []error{firstErr, firstErr}}
	m := newToolImageModel(fake, "text-only-model", nil)
	ctx, input := markedInput(t)

	_, err := m.Generate(ctx, input)
	if !errors.Is(err, firstErr) {
		t.Fatalf("应返回第一次的原始错误, got %v", err)
	}
	if calls := fake.callsCount(); calls != 2 {
		t.Fatalf("应恰好调用两次，got %d", calls)
	}
	if imgsupport.RejectsImages("text-only-model") {
		t.Fatal("两次都失败不应登记")
	}
}

// TestToolImageModelGenerate_UnauthorizedNoRetry 401 不重发、不登记。
func TestToolImageModelGenerate_UnauthorizedNoRetry(t *testing.T) {
	imgsupport.Reset()
	authErr := &openai.APIError{HTTPStatusCode: 401}
	fake := &scriptedImageChatModel{genErrs: []error{authErr}}
	m := newToolImageModel(fake, "text-only-model", nil)
	ctx, input := markedInput(t)

	_, err := m.Generate(ctx, input)
	if !errors.Is(err, authErr) {
		t.Fatalf("应原样返回错误, got %v", err)
	}
	if calls := fake.callsCount(); calls != 1 {
		t.Fatalf("401 不应重发，期望 1 次调用，got %d", calls)
	}
	if imgsupport.RejectsImages("text-only-model") {
		t.Fatal("不应登记")
	}
}

// TestToolImageModelGenerate_ServerErrorsNoRetry 500 与 429 不重发（归重试包装管）、不登记。
func TestToolImageModelGenerate_ServerErrorsNoRetry(t *testing.T) {
	for _, code := range []int{500, 429} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			imgsupport.Reset()
			srvErr := &openai.APIError{HTTPStatusCode: code}
			fake := &scriptedImageChatModel{genErrs: []error{srvErr}}
			m := newToolImageModel(fake, "text-only-model", nil)
			ctx, input := markedInput(t)

			_, err := m.Generate(ctx, input)
			if !errors.Is(err, srvErr) {
				t.Fatalf("应原样返回错误, got %v", err)
			}
			if calls := fake.callsCount(); calls != 1 {
				t.Fatalf("code=%d 不应重发，期望 1 次调用，got %d", code, calls)
			}
			if imgsupport.RejectsImages("text-only-model") {
				t.Fatal("不应登记")
			}
		})
	}
}

// TestToolImageModelGenerate_NoSinkNoRetry ctx 无仓时不会插图，即使 400 也不重发。
func TestToolImageModelGenerate_NoSinkNoRetry(t *testing.T) {
	imgsupport.Reset()
	firstErr := &openai.APIError{HTTPStatusCode: 400}
	fake := &scriptedImageChatModel{genErrs: []error{firstErr}}
	m := newToolImageModel(fake, "text-only-model", nil)
	_, input := markedInput(t)

	_, err := m.Generate(context.Background(), input) // ctx 不带 imgsink
	if !errors.Is(err, firstErr) {
		t.Fatalf("应原样返回错误, got %v", err)
	}
	if calls := fake.callsCount(); calls != 1 {
		t.Fatalf("无图片时 400 不应重发，期望 1 次调用，got %d", calls)
	}
	if imgsupport.RejectsImages("text-only-model") {
		t.Fatal("未发生降级不应登记")
	}
}

// TestToolImageModelGenerate_RegistersSessionModel 登记的是会话模型名，不是节点主模型名。
func TestToolImageModelGenerate_RegistersSessionModel(t *testing.T) {
	imgsupport.Reset()
	fake := &scriptedImageChatModel{genErrs: []error{&openai.APIError{HTTPStatusCode: 400}}}
	m := newToolImageModel(fake, "node-main-model", nil)
	sink := imgsink.NewSink()
	ref := sink.Add("data:image/jpeg;base64,AAA")
	ctx := ContextWithSessionModel(imgsink.WithSink(context.Background(), sink), "session-model")
	input := []*schema.Message{
		{Role: schema.Tool, Content: "已拍下。\n" + imgsink.Marker(ref)},
	}

	if _, err := m.Generate(ctx, input); err != nil {
		t.Fatalf("去图重发应成功: %v", err)
	}
	if !imgsupport.RejectsImages("session-model") {
		t.Fatal("应登记会话模型名")
	}
	if imgsupport.RejectsImages("node-main-model") {
		t.Fatal("不应登记节点主模型名")
	}
}

// TestToolImageModelStream_DegradesOn400 Stream 建流即 400 → 去图重发成功并登记。
func TestToolImageModelStream_DegradesOn400(t *testing.T) {
	imgsupport.Reset()
	fake := &scriptedImageChatModel{streamErrs: []error{&openai.APIError{HTTPStatusCode: 400}}}
	m := newToolImageModel(fake, "text-only-model", nil)
	ctx, input := markedInput(t)

	sr, err := m.Stream(ctx, input)
	if err != nil {
		t.Fatalf("去图重发应成功: %v", err)
	}
	contents, recvErr := drainStream(sr)
	if !errors.Is(recvErr, io.EOF) {
		t.Fatalf("重发流应正常结束(io.EOF), got %v", recvErr)
	}
	if len(contents) != 1 || contents[0] != "ok" {
		t.Fatalf("期望 [ok]，got %v", contents)
	}
	if calls := fake.callsCount(); calls != 2 {
		t.Fatalf("应恰好调用两次，got %d", calls)
	}
	if !hasImagePart(fake.callInput(0)) || hasImagePart(fake.callInput(1)) {
		t.Fatal("首次应带图、重发应无图")
	}
	if !imgsupport.RejectsImages("text-only-model") {
		t.Fatal("去图成功后应登记模型")
	}
}

// TestToolImageModel_RetryForwardsOptions 去图重发必须带上与首次相同的调用选项：
// 丢了 opts，重发那一轮就没有工具定义、模型名和采样参数。
func TestToolImageModel_RetryForwardsOptions(t *testing.T) {
	opts := []model.Option{
		model.WithModel("session-x"),
		model.WithTemperature(0.3),
		model.WithMaxTokens(256),
		model.WithTools([]*schema.ToolInfo{{Name: "cam"}}),
	}
	want := optsSnapshot(opts)
	if !strings.Contains(want, "len=4") || !strings.Contains(want, "tools=1") ||
		!strings.Contains(want, `model="session-x"`) {
		t.Fatalf("快照应体现传入的选项, got %s", want)
	}
	rejected := []error{&openai.APIError{HTTPStatusCode: 400}}
	ctx, input := markedInput(t)

	t.Run("Generate", func(t *testing.T) {
		imgsupport.Reset()
		fake := &scriptedImageChatModel{genErrs: rejected}
		m := newToolImageModel(fake, "text-only-model", nil)
		if _, err := m.Generate(ctx, input, opts...); err != nil {
			t.Fatalf("去图重发应成功: %v", err)
		}
		if fake.callsCount() != 2 || fake.callOpts(0) != want || fake.callOpts(1) != want {
			t.Fatalf("两次调用的选项都应与传入一致: first=%q retry=%q", fake.callOpts(0), fake.callOpts(1))
		}
	})

	t.Run("Stream", func(t *testing.T) {
		imgsupport.Reset()
		fake := &scriptedImageChatModel{streamErrs: rejected}
		m := newToolImageModel(fake, "text-only-model", nil)
		if _, err := m.Stream(ctx, input, opts...); err != nil {
			t.Fatalf("去图重发应成功: %v", err)
		}
		if fake.callsCount() != 2 || fake.callOpts(0) != want || fake.callOpts(1) != want {
			t.Fatalf("两次调用的选项都应与传入一致: first=%q retry=%q", fake.callOpts(0), fake.callOpts(1))
		}
	})
}

// TestToolImageModel_LearnOnlyWhenAttributionClear 拒图登记的归因：请求可能由 failover
// 的备用端点服务，只有全部端点的有效模型都等于本次请求的模型名才登记，否则只降级。
func TestToolImageModel_LearnOnlyWhenAttributionClear(t *testing.T) {
	rejected := []error{&openai.APIError{HTTPStatusCode: 400}}
	ctx, input := markedInput(t)
	cases := []struct {
		name      string
		main      string
		endpoints []string // failover 端点模型，空串=沿用主模型
		session   string
		learned   bool
	}{
		{"没有 failover", "m", nil, "", true},
		{"failover 与主模型同模型", "m", []string{"", "m"}, "", true},
		{"备用端点是别的模型", "m", []string{"backup"}, "", false},
		{"会话切模型后备用的仍是主模型", "m", []string{""}, "session-x", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			imgsupport.Reset()
			var eps []config.FailoverEndpoint
			for _, m := range c.endpoints {
				eps = append(eps, config.FailoverEndpoint{Url: "http://unused", Model: m})
			}
			fake := &scriptedImageChatModel{genErrs: rejected}
			m := NewToolImageModel(fake, config.LLMConfig{Model: c.main, Failover: eps}, nil)

			runCtx := ctx
			effective := c.main
			if c.session != "" {
				runCtx = ContextWithSessionModel(ctx, c.session)
				effective = c.session
			}
			if _, err := m.Generate(runCtx, input); err != nil {
				t.Fatalf("无论是否登记都应去图重发成功: %v", err)
			}
			if fake.callsCount() != 2 {
				t.Fatalf("应带图+去图各一次, got %d", fake.callsCount())
			}
			if got := imgsupport.RejectsImages(effective); got != c.learned {
				t.Fatalf("登记结果=%v, 期望 %v（模型 %s）", got, c.learned, effective)
			}
		})
	}
}

// TestToolImageModelWithTools_KeepsModelAndLogger WithTools 派生实例保留 model/logger，仍能走降级。
func TestToolImageModelWithTools_KeepsModelAndLogger(t *testing.T) {
	imgsupport.Reset()
	logger := &captureLogger{}
	fake := &scriptedImageChatModel{genErrs: []error{&openai.APIError{HTTPStatusCode: 400}}}
	m := newToolImageModel(fake, "derived-model", logger)

	derived, err := m.WithTools(nil)
	if err != nil {
		t.Fatalf("WithTools 失败: %v", err)
	}
	dm, ok := derived.(*ToolImageModel)
	if !ok {
		t.Fatalf("派生实例应是 *ToolImageModel, got %T", derived)
	}
	if dm.model != m.model || dm.logger != m.logger {
		t.Fatal("派生实例应保留 model 与 logger")
	}

	ctx, input := markedInput(t)
	if _, err := derived.Generate(ctx, input); err != nil {
		t.Fatalf("派生实例去图重发应成功: %v", err)
	}
	if calls := fake.callsCount(); calls != 2 {
		t.Fatalf("派生实例应走降级（两次调用），got %d", calls)
	}
	if !imgsupport.RejectsImages("derived-model") {
		t.Fatal("派生实例应按自身 model 登记")
	}
}

// 编译期约束：装饰器实现 model.ToolCallingChatModel；captureLogger 满足 types.Logger
var _ model.ToolCallingChatModel = (*ToolImageModel)(nil)
var _ types.Logger = (*captureLogger)(nil)
