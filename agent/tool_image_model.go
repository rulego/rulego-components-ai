package agent

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/rulego/rulego-components-ai/config"
	"github.com/rulego/rulego-components-ai/utils/imgsink"
	"github.com/rulego/rulego-components-ai/utils/imgsupport"
	"github.com/rulego/rulego/api/types"
)

var toolImageMarkerRe = regexp.MustCompile(`(?m)^\[图片引用:(img-\d+)\]$`)

// errStatusCodeRe 从错误文本兜底取 HTTP 状态码（openai.APIError.Error 的格式）。
// 错误链丢失（换 SDK、多层包装后 As 不中）时唯一可靠的来源。
var errStatusCodeRe = regexp.MustCompile(`status code: (\d{3})`)

// ToolImageModel 模型装饰器：把工具结果里的 [图片引用:img-N] 标记还原为
// 紧跟其后的 user 图片消息（OpenAI/GLM 口径 image_url 只进 user 角色）。
// 默认带图透传；被模型以 4xx 打回时同一轮去图重发一次，去图成功才登记该模型
// （imgsupport，进程内共享），有效期内不再附图，到期自愈。
type ToolImageModel struct {
	model.ToolCallingChatModel
	model     string   // 节点配置的主模型名
	endpoints []string // failover 端点的模型名，空=沿用主模型
	logger    types.Logger
}

// NewToolImageModel cfg 只取主模型名与 failover 端点模型，用于拒图归因。
func NewToolImageModel(inner model.ToolCallingChatModel, cfg config.LLMConfig, logger types.Logger) *ToolImageModel {
	var endpoints []string
	for _, ep := range cfg.Failover {
		endpoints = append(endpoints, ep.Model)
	}
	return &ToolImageModel{ToolCallingChatModel: inner, model: cfg.Model, endpoints: endpoints, logger: logger}
}

func (m *ToolImageModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	inner, err := m.ToolCallingChatModel.WithTools(tools)
	if err != nil {
		return nil, err
	}
	return &ToolImageModel{ToolCallingChatModel: inner, model: m.model, endpoints: m.endpoints, logger: m.logger}, nil
}

// learn 去图后成功才登记。请求可能由 failover 备用端点服务，只有全部端点的有效
// 模型都等于本次请求的模型名才能归因；归因不明时只降级不登记，避免把别的模型
// 的拒图记到主模型头上。
func (m *ToolImageModel) learn(name string, rejected error) {
	for _, ep := range m.endpoints {
		if ep == "" {
			ep = m.model
		}
		if ep != name {
			m.logWarnf("[ToolImageModel] model %s rejected tool images (%v); a failover endpoint with another model may have served this request, not registered", name, rejected)
			return
		}
	}
	imgsupport.MarkRejectsImages(name)
	m.logWarnf("[ToolImageModel] model %s rejects images, skip attaching tool images for %s", name, imgsupport.TTL)
}

// modelName 本次请求的实际模型名：会话级切换优先，与 DynamicModelWrapper 选模型同口径。
// 门控不能在 Init 算一次——会话切模型后节点配置的判定即过期。
func (m *ToolImageModel) modelName(ctx context.Context) string {
	if s := SessionModelFromContext(ctx); s != "" {
		return s
	}
	return m.model
}

func (m *ToolImageModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	name := m.modelName(ctx)
	restore := !imgsupport.RejectsImages(name)
	out, withImages := m.transform(ctx, input, restore)
	m.logSkipImages(name, restore, input)

	result, err := m.ToolCallingChatModel.Generate(ctx, out, opts...)
	if err == nil || !withImages {
		return result, err
	}
	if !imageRejected(err) {
		// 429/5xx/网络错误归内层重试包装管；401/403/404 等重发没意义
		return nil, err
	}
	m.logWarnf("[ToolImageModel] model %s rejected tool images: %v, retrying without images", name, err)
	out2, _ := m.transform(ctx, input, false)
	result2, err2 := m.ToolCallingChatModel.Generate(ctx, out2, opts...)
	if err2 != nil {
		// 第二次失败返回第一次的原始错误：被拒原因在图片上，第二次的错误只会更绕
		return nil, err
	}
	m.learn(name, err)
	return result2, nil
}

func (m *ToolImageModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	name := m.modelName(ctx)
	restore := !imgsupport.RejectsImages(name)
	out, withImages := m.transform(ctx, input, restore)
	m.logSkipImages(name, restore, input)

	sr, err := m.ToolCallingChatModel.Stream(ctx, out, opts...)
	if err == nil || !withImages {
		return sr, err
	}
	if !imageRejected(err) {
		return nil, err
	}
	m.logWarnf("[ToolImageModel] model %s rejected tool images: %v, retrying without images", name, err)
	out2, _ := m.transform(ctx, input, false)
	sr2, err2 := m.ToolCallingChatModel.Stream(ctx, out2, opts...)
	if err2 != nil {
		return nil, err
	}
	m.learn(name, err)
	return sr2, nil
}

// logSkipImages 已登记拒图的模型跳过附图时打 Debug（排查"图片没到模型"时看）。
func (m *ToolImageModel) logSkipImages(name string, restore bool, input []*schema.Message) {
	if !restore && hasImageMarkers(input) {
		m.logDebugf("[ToolImageModel] model %s rejects images, strip tool image refs only", name)
	}
}

func (m *ToolImageModel) logDebugf(format string, v ...interface{}) {
	if m.logger != nil {
		m.logger.Debugf(format, v...)
	}
}

func (m *ToolImageModel) logWarnf(format string, v ...interface{}) {
	if m.logger != nil {
		m.logger.Warnf(format, v...)
	}
}

// hasImageMarkers 消息里是否还有图片引用标记。
func hasImageMarkers(input []*schema.Message) bool {
	for _, msg := range input {
		if strings.Contains(msg.Content, "[图片引用:") {
			return true
		}
	}
	return false
}

// transform 在请求模型前处理消息：剥离全部标记行；restore 且 ctx 有仓时，
// 在含标记的工具消息后插入 user 图片消息，withImages=本次是否真的插入了图片。
// 标记对应的图片取不到时只剥标记不插图；非工具角色消息里出现的标记只剥不还原。
func (m *ToolImageModel) transform(ctx context.Context, input []*schema.Message, restore bool) (out []*schema.Message, withImages bool) {
	sink := imgsink.FromContext(ctx)
	if sink == nil {
		restore = false
	}
	if !hasImageMarkers(input) {
		return input, false
	}

	inserted := false
	out = make([]*schema.Message, 0, len(input)+1)
	for _, msg := range input {
		refs := toolImageMarkerRe.FindAllStringSubmatch(msg.Content, -1)
		if len(refs) == 0 {
			out = append(out, msg)
			continue
		}
		clone := *msg
		clone.Content = stripToolImageMarkers(msg.Content)
		out = append(out, &clone)

		if !restore || msg.Role != schema.Tool {
			continue
		}
		parts := []schema.ChatMessagePart{{
			Type: schema.ChatMessagePartTypeText,
			Text: "上一条工具结果附带了图片，请直接查看图片并结合图片内容回答",
		}}
		for _, ref := range refs {
			urls, ok := sink.Resolve(ref[1])
			if !ok {
				continue
			}
			for _, url := range urls {
				parts = append(parts, schema.ChatMessagePart{
					Type:     schema.ChatMessagePartTypeImageURL,
					ImageURL: &schema.ChatMessageImageURL{URL: url},
				})
			}
		}
		if len(parts) > 1 {
			out = append(out, &schema.Message{Role: schema.User, MultiContent: parts})
			inserted = true
		}
	}
	return out, inserted
}

// imageRejected 是否为"模型拒绝图片"类 4xx。
// 排除 401/403/404（重发没意义）与 408/429（归属重试包装），5xx/网络错误也不在此列。
func imageRejected(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *openai.APIError
	if errors.As(err, &apiErr) && apiErr.HTTPStatusCode > 0 {
		return imageRejectStatus(apiErr.HTTPStatusCode)
	}
	if match := errStatusCodeRe.FindStringSubmatch(err.Error()); match != nil {
		code, convErr := strconv.Atoi(match[1])
		if convErr == nil {
			return imageRejectStatus(code)
		}
	}
	return false
}

func imageRejectStatus(s int) bool {
	switch {
	case s < 400 || s >= 500:
		return false
	case s == 401, s == 403, s == 404, s == 408, s == 429:
		return false
	}
	return true
}

func stripToolImageMarkers(content string) string {
	if !strings.Contains(content, "[图片引用:") {
		return content
	}
	return toolImageMarkerRe.ReplaceAllString(content, "")
}
