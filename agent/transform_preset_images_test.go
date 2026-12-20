package agent

import (
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/utils/el"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 消息自带图片不按能力注册表降级：注册表按模型名子串判定，误判时静默剥图。
func TestConvertRuleMsg_ImagesAlwaysMultimodal(t *testing.T) {
	// glm-5 在注册表里无 vision
	body := `{"messages":[{"role":"user","content":[{"type":"text","text":"识别图片"},{"type":"image_url","image_url":{"url":"https://example.com/a.jpg"}}]}]}`
	msg := types.NewMsg(0, "chat.completions", types.JSON, types.NewMetadata(), body)

	input, err := ConvertRuleMsgToAgentInput(&mockRuleContext{}, msg, nil, false, "", nil, nil, "GLM-5.3-Flash", "agent-1", nil)
	require.NoError(t, err)
	require.Len(t, input.Messages, 1)

	var images []string
	for _, p := range input.Messages[0].UserInputMultiContent {
		if p.Type == schema.ChatMessagePartTypeImageURL && p.Image != nil && p.Image.URL != nil {
			images = append(images, *p.Image.URL)
		}
	}
	assert.Equal(t, []string{"https://example.com/a.jpg"}, images)
}

func TestConvertRuleMsg_PresetImages(t *testing.T) {
	varTmpl, err := el.NewTemplate("${img_url}")
	require.NoError(t, err)
	staticTpl, err := el.NewTemplate("https://example.com/preset.jpg")
	require.NoError(t, err)
	emptyVarTmpl, err := el.NewTemplate("${missing_var}")
	require.NoError(t, err)

	metadata := types.NewMetadata()
	metadata.PutValue("img_url", "https://example.com/from-metadata.jpg")
	body := `{"messages":[{"role":"user","content":"第一问"},{"role":"assistant","content":"上一轮回复"},{"role":"user","content":"再看看"}]}`
	msg := types.NewMsg(0, "chat.completions", types.JSON, metadata, body)

	input, err := ConvertRuleMsgToAgentInput(&mockRuleContext{}, msg, nil, false, "", nil,
		[]el.Template{varTmpl, staticTpl, emptyVarTmpl}, "GLM-5.3-Flash", "agent-1", nil)
	require.NoError(t, err)
	require.Len(t, input.Messages, 3)

	// 只追加到末条 user 消息
	assert.Empty(t, input.Messages[0].UserInputMultiContent)
	assert.Empty(t, input.Messages[1].UserInputMultiContent)

	last := input.Messages[2]
	require.Len(t, last.UserInputMultiContent, 3)
	assert.Equal(t, schema.ChatMessagePartTypeText, last.UserInputMultiContent[0].Type)
	assert.Equal(t, "再看看", last.UserInputMultiContent[0].Text)
	// 变量渲染成功的与静态的都保留，渲染为空的丢弃
	assert.Equal(t, "https://example.com/from-metadata.jpg", *last.UserInputMultiContent[1].Image.URL)
	assert.Equal(t, "https://example.com/preset.jpg", *last.UserInputMultiContent[2].Image.URL)
	assert.Empty(t, last.Content)
}

func TestConvertRuleMsg_PresetImagesWithRawFallbackMessage(t *testing.T) {
	// 请求体里没有消息时用原始数据充当 user 消息，预置图片同样要追加
	tpl, err := el.NewTemplate("https://example.com/preset.jpg")
	require.NoError(t, err)

	msg := types.NewMsg(0, "TEST_MSG", types.JSON, types.NewMetadata(), `{"temperature":0.7}`)

	input, err := ConvertRuleMsgToAgentInput(&mockRuleContext{}, msg, nil, false, "", nil, []el.Template{tpl}, "m", "agent-1", nil)
	require.NoError(t, err)
	require.Len(t, input.Messages, 1)

	parts := input.Messages[0].UserInputMultiContent
	require.Len(t, parts, 2)
	assert.Equal(t, `{"temperature":0.7}`, parts[0].Text)
	assert.Equal(t, "https://example.com/preset.jpg", *parts[1].Image.URL)
}

func TestConvertRuleMsg_PresetImagesNoUserMessage(t *testing.T) {
	tpl, err := el.NewTemplate("https://example.com/preset.jpg")
	require.NoError(t, err)

	body := `{"messages":[{"role":"assistant","content":"hi"}]}`
	msg := types.NewMsg(0, "chat.completions", types.JSON, types.NewMetadata(), body)

	input, err := ConvertRuleMsgToAgentInput(&mockRuleContext{}, msg, nil, false, "", nil, []el.Template{tpl}, "m", "agent-1", nil)
	require.NoError(t, err)
	for _, m := range input.Messages {
		assert.Empty(t, m.UserInputMultiContent)
	}
}

func TestConvertRuleMsg_PresetImagesOntoMultimodalMessage(t *testing.T) {
	// 末条 user 消息已带图：预置图片接在其后
	tpl, err := el.NewTemplate("https://example.com/preset.jpg")
	require.NoError(t, err)

	body := `{"messages":[{"role":"user","content":[{"type":"text","text":"识别图片"},{"type":"image_url","image_url":{"url":"https://example.com/a.jpg"}}]}]}`
	msg := types.NewMsg(0, "chat.completions", types.JSON, types.NewMetadata(), body)

	input, err := ConvertRuleMsgToAgentInput(&mockRuleContext{}, msg, nil, false, "", nil, []el.Template{tpl}, "m", "agent-1", nil)
	require.NoError(t, err)

	var urls []string
	for _, p := range input.Messages[0].UserInputMultiContent {
		if p.Type == schema.ChatMessagePartTypeImageURL && p.Image != nil && p.Image.URL != nil {
			urls = append(urls, *p.Image.URL)
		}
	}
	assert.Equal(t, []string{"https://example.com/a.jpg", "https://example.com/preset.jpg"}, urls)
}

func TestRenderTemplates(t *testing.T) {
	staticTpl, err := el.NewTemplate("https://example.com/a.jpg")
	require.NoError(t, err)
	varTmpl, err := el.NewTemplate("${base}/b.jpg")
	require.NoError(t, err)
	missingTpl, err := el.NewTemplate("${missing_var}")
	require.NoError(t, err)

	env := map[string]any{"base": "https://example.com"}
	assert.Equal(t, []string{"https://example.com/a.jpg", "https://example.com/b.jpg"}, renderTemplates([]el.Template{staticTpl, varTmpl}, env))
	// 整条模板只有缺失变量时渲染为空，连同 nil 模板一起丢弃
	assert.Equal(t, []string{"https://example.com/a.jpg"}, renderTemplates([]el.Template{nil, staticTpl, missingTpl}, nil))
	assert.Nil(t, renderTemplates(nil, env))
}
