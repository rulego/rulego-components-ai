package agent

import (
	"encoding/json"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/rulego/rulego-components-ai/config"
	imageutil "github.com/rulego/rulego-components-ai/utils/image"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/components/base"
	"github.com/rulego/rulego/utils/el"
)

// isBase64Image 检查是否为 base64 格式图片
func isBase64Image(s string) bool {
	return imageutil.IsBase64Image(s)
}

// isLocalFilePath 检查是否为本地文件路径
func isLocalFilePath(s string) bool {
	return imageutil.IsLocalFilePath(s)
}

// parseBase64Image 解析 base64 图片，返回 mimeType 和 base64Data
func parseBase64Image(s string) (mimeType, base64Data string) {
	return imageutil.ParseBase64Image(s)
}

// loadLocalImage 加载本地图片并转为 base64 格式（带压缩）
func loadLocalImage(path string) (string, error) {
	return imageutil.LoadLocalImage(path)
}

// ChatMessageTemplate 上下文消息/用户消息模板
type ChatMessageTemplate struct {
	Role            string
	ContentTemplate el.Template
}

// ConvertRuleMsgToAgentInput 将 RuleMsg 转换为 Eino AgentInput，支持系统提示词模板和预设消息模板
// presetMessages: 预设消息模板列表，用于定时任务等场景，当 RuleMsg 中没有消息时使用
// presetImageTmpls: 预置图片模板列表（节点 images 配置），渲染后追加到末条 user 消息
// modelName: 模型名称，仅用于日志
// agentID: 智能体 ID，用于隔离存储图片等资源。如果为空，将尝试从消息元数据中提取
// logger: 日志器，用于输出调试信息
func ConvertRuleMsgToAgentInput(ctx types.RuleContext, msg types.RuleMsg, systemPromptTemplate el.Template, hasVar bool, systemPromptRaw string, presetMessages []ChatMessageTemplate, presetImageTmpls []el.Template, modelName string, agentID string, logger types.Logger) (*adk.AgentInput, error) {
	input := &adk.AgentInput{
		Messages: make([]*schema.Message, 0),
	}

	data := msg.GetData()
	env := base.NodeUtils.GetEvnAndMetadata(ctx, msg)

	if logger != nil {
		logger.Debugf("[ConvertRuleMsgToAgentInput] modelName=%s, dataType=%s", modelName, msg.DataType)
	}

	if msg.DataType == types.JSON {
		parseChatMessages(data, agentID, input, logger)
	}

	// 如果没有解析到消息，检查是否有预设消息模板
	if len(input.Messages) == 0 {
		appendPresetOrRawMessages(input, data, presetMessages, env)
	}

	appendPresetImages(input, renderTemplates(presetImageTmpls, env), logger)

	// 添加系统提示词（System Prompt），支持动态模板变量解析
	if systemPromptRaw != "" {
		appendSystemPrompt(input, systemPromptRaw, systemPromptTemplate, hasVar, env)
	}

	return input, nil
}

// renderTemplates 渲染模板列表，丢弃空结果（模板仅含一个缺失变量时渲染为空）
func renderTemplates(tmpls []el.Template, env map[string]any) []string {
	var out []string
	for _, t := range tmpls {
		if t == nil {
			continue
		}
		if v := t.ExecuteAsString(env); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// parseChatMessages 解析对话消息并添加到 AgentInput
func parseChatMessages(data string, agentID string, input *adk.AgentInput, logger types.Logger) {
	var chatRequest config.MultiTurnChatRequest
	if err := json.Unmarshal([]byte(data), &chatRequest); err != nil {
		if logger != nil {
			logger.Warnf("[ConvertRuleMsgToAgentInput] failed to unmarshal chat request: %v", err)
		}
		return
	}

	// 预分配切片容量
	if len(chatRequest.Messages) > 0 {
		input.Messages = make([]*schema.Message, 0, len(chatRequest.Messages)+1) // +1 为可能的 system prompt 预留
	}

	for _, m := range chatRequest.Messages {
		processSingleMessage(m, agentID, input, logger)
	}
}

// processSingleMessage 处理单条消息并添加到 AgentInput
func processSingleMessage(m config.ChatMessage, agentID string, input *adk.AgentInput, logger types.Logger) {
	allImages := m.GetAllImages()

	if logger != nil {
		logger.Debugf("[ConvertRuleMsgToAgentInput] message role=%s, images count=%d", m.Role, len(allImages))
		for i, img := range allImages {
			// 截断 base64 数据，只显示前 50 个字符
			imgPreview := img
			if len(img) > 50 {
				imgPreview = img[:50] + "..."
			}
			logger.Debugf("[ConvertRuleMsgToAgentInput] image[%d]: %s", i, imgPreview)
		}
	}

	content := m.GetContentAsString()

	// 纯文本消息优化：直接添加
	if len(allImages) == 0 {
		if sm := buildSchemaMessage(m, content, nil, nil); sm != nil {
			input.Messages = append(input.Messages, sm)
		}
		return
	}

	// 图片不按能力注册表降级：注册表按模型名子串判定，误判时静默剥图，模型只能答
	// "没图"且无从排查；模型确实不支持时由供应商报错更直观
	finalContent, extra := processImages(allImages, content, agentID, logger)
	if logger != nil {
		logger.Debugf("[ConvertRuleMsgToAgentInput] using multimodal format")
	}

	multiContent := buildVisionMultiContent(allImages, finalContent, logger)

	if sm := buildSchemaMessage(m, "", extra, multiContent); sm != nil {
		input.Messages = append(input.Messages, sm)
	}
}

// appendPresetImages 把预置图片追加到末条 user 消息，没有 user 消息时忽略。
// 预置图片不落盘也不进 Extra，只作为多模态 part 送模型。
func appendPresetImages(input *adk.AgentInput, images []string, logger types.Logger) {
	if len(images) == 0 {
		return
	}
	for i := len(input.Messages) - 1; i >= 0; i-- {
		m := input.Messages[i]
		if m.Role != schema.User {
			continue
		}
		imageParts := buildImageParts(images, logger)
		if len(imageParts) == 0 {
			return
		}
		if len(m.UserInputMultiContent) == 0 && m.Content != "" {
			m.UserInputMultiContent = append(m.UserInputMultiContent, schema.MessageInputPart{
				Type: schema.ChatMessagePartTypeText,
				Text: m.Content,
			})
			m.Content = ""
		}
		m.UserInputMultiContent = append(m.UserInputMultiContent, imageParts...)
		if logger != nil {
			logger.Debugf("[ConvertRuleMsgToAgentInput] appended %d preset image(s) to last user message", len(imageParts))
		}
		return
	}
}

// buildSchemaMessage 构建 schema.Message，并保留工具调用历史字段。
// 既无内容也无工具调用的 assistant 返回 nil（调用方跳过），
// 避免向下游端点发送 {"role":"assistant"} 空壳触发 400。
func buildSchemaMessage(m config.ChatMessage, content string, extra map[string]any, multiContent []schema.MessageInputPart) *schema.Message {
	if m.Role == string(schema.Assistant) && content == "" && len(m.ToolCalls) == 0 && len(multiContent) == 0 {
		return nil
	}
	msg := &schema.Message{
		Role:    schema.RoleType(m.Role),
		Content: content,
		Extra:   extra,
	}

	if len(multiContent) > 0 {
		msg.UserInputMultiContent = multiContent
		msg.Content = ""
	}

	if len(m.ToolCalls) > 0 {
		msg.ToolCalls = make([]schema.ToolCall, 0, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{
				ID:   tc.ID,
				Type: tc.Type,
				Function: schema.FunctionCall{
					Name:      tc.Function.Name,
					Arguments: normalizeToolCallArguments(tc.Function.Arguments),
				},
			})
		}
	}

	if m.ToolCallID != "" {
		msg.ToolCallID = m.ToolCallID
	}

	return msg
}

// normalizeToolCallArguments 确保工具调用参数始终是合法 JSON 字符串。
func normalizeToolCallArguments(arguments string) string {
	args := strings.TrimSpace(arguments)
	if args == "" || args == "null" {
		return "{}"
	}

	var check map[string]any
	if err := json.Unmarshal([]byte(args), &check); err != nil {
		return "{}"
	}
	return args
}

// processImages 处理图片，生成包含图片引用的文本内容和扩展字段
func processImages(allImages []string, content string, agentID string, logger types.Logger) (string, map[string]any) {
	var imageInfo strings.Builder
	imageInfo.Grow(len(allImages) * 64) // 预分配足够的空间

	// 收集图片引用，存入 Extra 字段供工具/切面访问
	imageRefs := make([]string, 0, len(allImages))

	for _, img := range allImages {
		if imageInfo.Len() > 0 {
			imageInfo.WriteString("\n")
		}
		// 判断图片类型并格式化
		if isBase64Image(img) {
			// 将 base64 图片保存到本地文件，以便模型可以通过文件路径传递给图像分析工具
			filePath, err := imageutil.SaveBase64WithContext(img, agentID)
			if err == nil && filePath != "" {
				imageInfo.WriteString("[图片：")
				imageInfo.WriteString(filePath)
				imageInfo.WriteString("]")
				imageRefs = append(imageRefs, filePath)
				if logger != nil {
					logger.Debugf("[ConvertRuleMsgToAgentInput] saved base64 image to temp file: %s", filePath)
				}
			} else {
				imageInfo.WriteString("[图片：Base64格式]")
				if logger != nil {
					logger.Warnf("[ConvertRuleMsgToAgentInput] failed to save base64 image to temp file: %v", err)
				}
			}
		} else if isLocalFilePath(img) {
			imageInfo.WriteString("[图片：")
			imageInfo.WriteString(img)
			imageInfo.WriteString("]")
			imageRefs = append(imageRefs, img)
		} else {
			// URL 格式
			imageInfo.WriteString("[图片链接：")
			imageInfo.WriteString(img)
			imageInfo.WriteString("]")
			imageRefs = append(imageRefs, img)
		}
	}

	// 组合最终内容
	finalContent := content
	if imageInfo.Len() > 0 {
		if content != "" {
			finalContent = content + "\n" + imageInfo.String()
		} else {
			finalContent = imageInfo.String()
		}
	}

	// 将图片引用存入 Extra 字段，供工具/切面通过 metadata 访问
	var extra map[string]any
	if len(imageRefs) > 0 {
		extra = make(map[string]any, 1)
		if jsonRefs, err := json.Marshal(imageRefs); err == nil {
			extra["images"] = string(jsonRefs)
		}
	}

	return finalContent, extra
}

// buildImageParts 把图片列表转为多模态 content parts（base64/本地文件转 base64，URL 透传）
func buildImageParts(allImages []string, logger types.Logger) []schema.MessageInputPart {
	parts := make([]schema.MessageInputPart, 0, len(allImages))

	for _, img := range allImages {
		if isBase64Image(img) {
			// Base64 格式图片
			mimeType, base64Data := parseBase64Image(img)
			if mimeType != "" && base64Data != "" {
				if logger != nil {
					logger.Debugf("[ConvertRuleMsgToAgentInput] adding base64 image: mimeType=%s, dataLen=%d", mimeType, len(base64Data))
				}
				parts = append(parts, createBase64ImagePart(mimeType, base64Data))
			} else {
				if logger != nil {
					logger.Warnf("[ConvertRuleMsgToAgentInput] failed to parse base64 image: mimeType=%s, dataLen=%d", mimeType, len(base64Data))
				}
			}
		} else if isLocalFilePath(img) {
			// 本地文件路径：读取并转为 base64
			base64Img, err := loadLocalImage(img)
			if err != nil {
				// 加载失败，跳过此图片
				if logger != nil {
					logger.Warnf("[ConvertRuleMsgToAgentInput] failed to load local image: %s, error: %v", img, err)
				}
				continue
			}
			// 解析生成的 base64 数据
			mimeType, base64Data := parseBase64Image(base64Img)
			if mimeType != "" && base64Data != "" {
				if logger != nil {
					logger.Debugf("[ConvertRuleMsgToAgentInput] adding local image: path=%s, mimeType=%s", img, mimeType)
				}
				parts = append(parts, createBase64ImagePart(mimeType, base64Data))
			}
		} else {
			// URL 格式图片：直接传递 URL，由大模型自行读取
			if logger != nil {
				logger.Debugf("[ConvertRuleMsgToAgentInput] adding URL image: %s", img)
			}
			imgURL := img // 创建局部变量以获取安全的指针
			parts = append(parts, schema.MessageInputPart{
				Type: schema.ChatMessagePartTypeImageURL,
				Image: &schema.MessageInputImage{
					MessagePartCommon: schema.MessagePartCommon{
						URL: &imgURL,
					},
					Detail: "auto",
				},
			})
		}
	}

	return parts
}

// buildVisionMultiContent 构建支持视觉模型的多模态内容
func buildVisionMultiContent(allImages []string, finalContent string, logger types.Logger) []schema.MessageInputPart {
	multiContent := buildImageParts(allImages, logger)

	// 添加文本内容（使用包含图片路径的 finalContent）
	if finalContent != "" {
		multiContent = append(multiContent, schema.MessageInputPart{
			Type: schema.ChatMessagePartTypeText,
			Text: finalContent,
		})
	}

	return multiContent
}

// createBase64ImagePart 创建 base64 图片的 MessageInputPart
func createBase64ImagePart(mimeType, base64Data string) schema.MessageInputPart {
	// 拷贝变量，防止指针共享问题
	mData := base64Data
	return schema.MessageInputPart{
		Type: schema.ChatMessagePartTypeImageURL,
		Image: &schema.MessageInputImage{
			MessagePartCommon: schema.MessagePartCommon{
				Base64Data: &mData,
				MIMEType:   mimeType,
			},
			Detail: "auto",
		},
	}
}

// appendPresetOrRawMessages 添加预设消息或原始数据消息
func appendPresetOrRawMessages(input *adk.AgentInput, data string, presetMessages []ChatMessageTemplate, env map[string]interface{}) {
	if len(presetMessages) > 0 {
		// 使用预设消息模板，支持模板变量解析
		for _, tmpl := range presetMessages {
			content := tmpl.ContentTemplate.ExecuteAsString(env)
			input.Messages = append(input.Messages, &schema.Message{
				Role:    schema.RoleType(tmpl.Role),
				Content: content,
			})
		}
	} else {
		// 没有预设消息，使用原始数据作为用户消息
		input.Messages = append(input.Messages, &schema.Message{
			Role:    schema.User,
			Content: data,
		})
	}
}

// appendSystemPrompt 添加系统提示词
func appendSystemPrompt(input *adk.AgentInput, systemPromptRaw string, systemPromptTemplate el.Template, hasVar bool, env map[string]interface{}) {
	systemPrompt := systemPromptRaw
	if hasVar && systemPromptTemplate != nil {
		systemPrompt = systemPromptTemplate.ExecuteAsString(env)
	}

	// 检查是否已存在系统消息
	hasSystemMessage := false
	for _, m := range input.Messages {
		if m.Role == schema.System {
			hasSystemMessage = true
			break
		}
	}

	// 如果没有系统消息，则在消息列表开头添加
	if !hasSystemMessage {
		input.Messages = append([]*schema.Message{schema.SystemMessage(systemPrompt)}, input.Messages...)
	}
}
