// failover.go 模型端点容灾路由。
//
// 主端点重试耗尽后按序切换备用端点(failover 配置);每个端点配独立熔断器,
// 连续失败进入指数冷却(30s 起倍增,封顶 10 分钟),冷却期内跳过,成功即复位。
// 全部端点冷却时快速失败,不继续冲击上游。
//
// 流式容灾只覆盖建立阶段:已有增量交付下游后中断不切换端点——重放会把
// 已输出内容重复发给下游,与 Client.Stream 的重试边界一致。
//
// 工具图片不做配置门控:带图请求直接发,被端点模型以 4xx 打回时在端点内
// 去图重发一次,成功则登记该模型(imgsupport),有效期内不再附图;降级不
// 算端点失败,不触发熔断与切换。
package lite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/rulego/rulego/api/types"

	"github.com/rulego/rulego-components-ai/utils/imgsupport"
)

// FailoverEndpoint 备用模型端点配置。
type FailoverEndpoint struct {
	Url   string `json:"url"`
	Key   string `json:"key"`
	Model string `json:"model,omitempty"` // 空=沿用主端点 model
}

// 熔断冷却参数:基础冷却可配(circuitCooldownSec,0=默认 60s,与 eino 版一致),
// 持续失败逐次翻倍,封顶 10 分钟。
const (
	defaultBreakerCooldown = 60 * time.Second
	breakerMaxCooldown     = 10 * time.Minute
)

// breakerCooldown 配置秒数转基础冷却;非正值用默认。
func breakerCooldown(sec int) time.Duration {
	if sec <= 0 {
		return defaultBreakerCooldown
	}
	return time.Duration(sec) * time.Second
}

// chatEndpoint 一次请求里的可用端点;model 为该端点自有模型名,空=沿用请求 model。
type chatEndpoint struct {
	client *Client
	model  string
}

// endpointBreaker 连续失败计数与冷却截止时间。
type endpointBreaker struct {
	fails         int
	cooldownUntil time.Time
}

// chatRouter 多端点容灾路由。单端点配置等价直连,不参与熔断
// (没有可切换的对象,熔断只会白白拒绝服务)。
type chatRouter struct {
	mu       sync.Mutex
	breakers map[string]*endpointBreaker
	base     time.Duration // 基础冷却时长
	now      func() time.Time
	// logger 由节点 Init 注入,仅初始化期赋值,请求期只读,不加锁。
	logger types.Logger
}

func newChatRouter(base time.Duration) *chatRouter {
	return &chatRouter{breakers: map[string]*endpointBreaker{}, base: base, now: time.Now}
}

// debugf/warnf nil 安全:宿主未注入 logger 时静默。
func (r *chatRouter) debugf(format string, v ...any) {
	if r.logger != nil {
		r.logger.Debugf(format, v...)
	}
}

func (r *chatRouter) warnf(format string, v ...any) {
	if r.logger != nil {
		r.logger.Warnf(format, v...)
	}
}

// setNow 注入时间源(测试用)。
func (r *chatRouter) setNow(now func() time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = now
}

// breakerLocked 取或建端点熔断器;调用方须已持 r.mu。
func (r *chatRouter) breakerLocked(url string) *endpointBreaker {
	b := r.breakers[url]
	if b == nil {
		b = &endpointBreaker{}
		r.breakers[url] = b
	}
	return b
}

func (r *chatRouter) open(url string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.breakers[url]
	return b != nil && r.now().Before(b.cooldownUntil)
}

// failure 记一次失败,冷却时长自基础值起随连续失败次数指数增长。
func (r *chatRouter) failure(url string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.breakerLocked(url)
	b.fails++
	cooldown := r.base
	for i := 1; i < b.fails && cooldown < breakerMaxCooldown; i++ {
		cooldown *= 2
	}
	if cooldown > breakerMaxCooldown {
		cooldown = breakerMaxCooldown
	}
	b.cooldownUntil = r.now().Add(cooldown)
}

// success 复位熔断状态。
func (r *chatRouter) success(url string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.breakerLocked(url)
	b.fails = 0
	b.cooldownUntil = time.Time{}
}

// applyModel 端点 model 非空时覆盖请求 model。
func applyModel(req Request, ep chatEndpoint) Request {
	if ep.model != "" {
		req.Model = ep.model
	}
	return req
}

// allOpenError 全部端点冷却时的错误,附最近恢复时间。
func (r *chatRouter) allOpenError() error {
	r.mu.Lock()
	now := r.now()
	soonest := time.Time{}
	for _, b := range r.breakers {
		if now.Before(b.cooldownUntil) && (soonest.IsZero() || b.cooldownUntil.Before(soonest)) {
			soonest = b.cooldownUntil
		}
	}
	r.mu.Unlock()
	if soonest.IsZero() {
		return errors.New("无可用模型端点")
	}
	return fmt.Errorf("全部模型端点均处于熔断冷却,约 %s 后恢复重试", soonest.Sub(now).Round(time.Second))
}

// streamResult Stream 双返回值的打包,让 Complete/Stream 共用 attempt 的单结果泛型。
type streamResult struct {
	finish string
	usage  Usage
}

// hasToolImages 请求是否带有工具图片消息。
func hasToolImages(req Request) bool {
	for _, m := range req.Messages {
		if m.ToolImages {
			return true
		}
	}
	return false
}

// stripToolImages 整条移除工具图片消息(提示文本与图同生同死);不动入参自带的
// 显式图片(user 消息 image_url 与 images 配置的预置图片)。返回新切片,不动原请求。
func stripToolImages(req Request) Request {
	out := make([]Message, 0, len(req.Messages))
	for _, m := range req.Messages {
		if m.ToolImages {
			continue
		}
		out = append(out, m)
	}
	req.Messages = out
	return req
}

// imageRejected 错误是否为模型对图片内容的 4xx 拒绝。鉴权/限流/超时/不存在
// 一类与内容无关的状态码不算,避免把普通失败误登记成"拒绝图片"。
func imageRejected(err error) bool {
	var se *httpStatusError
	if !errors.As(err, &se) || se.status < 400 || se.status >= 500 {
		return false
	}
	switch se.status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return true
}

// attempt 单端点内的一次对话尝试,Complete/Stream 共用。是否附工具图片由该端点
// 的有效模型(applyModel 后)决定:已登记拒绝图片的模型直接去图;带图请求被 4xx
// 打回(非鉴权/限流类)时去图重发一次,重发成功登记该模型(imgsupport.TTL 内不再
// 附图)。降级发生在端点内部,不视为端点失败——调用方不得据此熔断或切换端点。
func attempt[T any](r *chatRouter, ctx context.Context, ep chatEndpoint, req Request, call func(context.Context, Request) (T, error)) (T, error) {
	out := applyModel(req, ep)
	sent := hasToolImages(out)
	if sent && imgsupport.RejectsImages(out.Model) {
		r.debugf("模型 %s 已登记拒绝图片,本次请求不再附带工具图片", out.Model)
		out = stripToolImages(out)
		sent = false
	}
	res, err := call(ctx, out)
	if err == nil || !sent || !imageRejected(err) {
		return res, err
	}
	r.warnf("模型 %s 拒绝工具图片(%v),去掉图片重试一次", out.Model, err)
	res2, err2 := call(ctx, stripToolImages(out))
	if err2 != nil {
		// 去图也失败:按第一次的原始错误返回,不登记。
		return res, err
	}
	imgsupport.MarkRejectsImages(out.Model)
	r.warnf("模型 %s 去图后重发成功,已登记 %s 内不再向该模型附带工具图片", out.Model, imgsupport.TTL)
	return res2, nil
}

// Complete 非流式请求:按端点顺序尝试,失败(该端点重试耗尽)切换下一端点。
func (r *chatRouter) Complete(ctx context.Context, eps []chatEndpoint, req Request) (*Response, error) {
	if len(eps) == 1 {
		return attempt(r, ctx, eps[0], req, func(c context.Context, rq Request) (*Response, error) {
			return eps[0].client.Complete(c, rq)
		})
	}
	var lastErr error
	for _, ep := range eps {
		if r.open(ep.client.baseURL) {
			continue
		}
		resp, err := attempt(r, ctx, ep, req, func(c context.Context, rq Request) (*Response, error) {
			return ep.client.Complete(c, rq)
		})
		if err == nil {
			r.success(ep.client.baseURL)
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, err // 调用方已取消,切换端点没有意义
		}
		r.failure(ep.client.baseURL)
	}
	if lastErr == nil {
		return nil, r.allOpenError()
	}
	return nil, fmt.Errorf("主端点与全部备用端点均失败,最后错误: %w", lastErr)
}

// Stream 流式请求:建立阶段失败(尚无增量交付)切换下一端点;已有增量
// 交付后中断直接返回错误,不切换不重放。
func (r *chatRouter) Stream(ctx context.Context, eps []chatEndpoint, req Request, onDelta StreamHandler) (string, Usage, error) {
	if len(eps) == 1 {
		res, err := attempt(r, ctx, eps[0], req, func(c context.Context, rq Request) (streamResult, error) {
			finish, usage, err := eps[0].client.Stream(c, rq, onDelta)
			return streamResult{finish: finish, usage: usage}, err
		})
		return res.finish, res.usage, err
	}
	var lastErr error
	for _, ep := range eps {
		if r.open(ep.client.baseURL) {
			continue
		}
		// 降级重发共用 delivered 标记:任一次尝试交付过增量,就不再切换端点。
		delivered := false
		res, err := attempt(r, ctx, ep, req, func(c context.Context, rq Request) (streamResult, error) {
			finish, usage, err := ep.client.Stream(c, rq, func(d StreamDelta) error {
				delivered = true
				return onDelta(d)
			})
			return streamResult{finish: finish, usage: usage}, err
		})
		if err == nil {
			r.success(ep.client.baseURL)
			return res.finish, res.usage, nil
		}
		lastErr = err
		if delivered || ctx.Err() != nil {
			return "", res.usage, err
		}
		r.failure(ep.client.baseURL)
	}
	if lastErr == nil {
		return "", Usage{}, r.allOpenError()
	}
	return "", Usage{}, fmt.Errorf("主端点与全部备用端点均失败,最后错误: %w", lastErr)
}
