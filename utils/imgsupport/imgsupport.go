// Package imgsupport 记录运行期学到的"模型拒绝图片输入"，进程内按模型名共享。
//
// 取代按模型名子串猜视觉能力的能力注册表门控：带工具图片的请求被模型以 4xx
// 拒绝、去掉图片重发成功，才登记该模型；有效期内不再附图，到期再试，误登记
// 可自愈。
package imgsupport

import (
	"strings"
	"sync"
	"time"
)

// TTL 登记有效期，到期后恢复带图重试。
const TTL = 30 * time.Minute

var (
	mu      sync.RWMutex
	rejects map[string]time.Time // 模型名 → 登记时刻
	now     = time.Now
)

// normalize 与能力注册表同口径：去空白、转小写。
func normalize(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

// RejectsImages 模型是否在"拒绝图片"有效期内；空模型名恒为 false。
func RejectsImages(model string) bool {
	key := normalize(model)
	if key == "" {
		return false
	}
	mu.RLock()
	defer mu.RUnlock()
	at, ok := rejects[key]
	return ok && now().Sub(at) < TTL
}

// MarkRejectsImages 登记模型拒绝图片，有效期自此重新起算。
func MarkRejectsImages(model string) {
	key := normalize(model)
	if key == "" {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if rejects == nil {
		rejects = map[string]time.Time{}
	}
	t := now()
	for k, at := range rejects {
		if t.Sub(at) >= TTL {
			delete(rejects, k)
		}
	}
	rejects[key] = t
}

// Reset 清空登记，测试用。
func Reset() {
	mu.Lock()
	rejects = nil
	mu.Unlock()
}
