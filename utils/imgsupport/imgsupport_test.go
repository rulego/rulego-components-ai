package imgsupport

import (
	"sync"
	"testing"
	"time"
)

func TestRejectsImagesEmptyModel(t *testing.T) {
	Reset()
	MarkRejectsImages("  ")
	if RejectsImages("") || RejectsImages(" ") {
		t.Fatal("空模型名不应被登记")
	}
}

func TestRejectsImagesMarkAndExpire(t *testing.T) {
	Reset()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cur := base
	now = func() time.Time { return cur }
	defer func() { now = time.Now }()

	if RejectsImages("glm-x") {
		t.Fatal("未登记的模型不应拒图")
	}
	MarkRejectsImages(" GLM-X ")
	if !RejectsImages("glm-x") {
		t.Fatal("登记后有效期内应拒图（模型名大小写/空白不敏感）")
	}
	cur = base.Add(TTL - time.Second)
	if !RejectsImages("glm-x") {
		t.Fatal("到期前仍应拒图")
	}
	cur = base.Add(TTL)
	if RejectsImages("glm-x") {
		t.Fatal("到期后应恢复带图")
	}
}

func TestTTLBounded(t *testing.T) {
	// 太短会让纯文本模型频繁付出失败调用，太长会放大误登记的影响。
	if TTL < 5*time.Minute || TTL > 2*time.Hour {
		t.Fatalf("TTL 取值不合理: %v", TTL)
	}
}

func TestRejectsImagesRemarkExtends(t *testing.T) {
	Reset()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cur := base
	now = func() time.Time { return cur }
	defer func() { now = time.Now }()

	MarkRejectsImages("m1")
	cur = base.Add(TTL / 2)
	MarkRejectsImages("m1")
	cur = base.Add(TTL)
	if !RejectsImages("m1") {
		t.Fatal("重复登记应从最后一次起算有效期")
	}
}

func TestRejectsImagesSweepsExpired(t *testing.T) {
	Reset()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cur := base
	now = func() time.Time { return cur }
	defer func() { now = time.Now }()

	MarkRejectsImages("old")
	cur = base.Add(TTL + time.Minute)
	MarkRejectsImages("new")
	if _, ok := rejects["old"]; ok {
		t.Fatal("过期条目应在登记时被清理")
	}
	if !RejectsImages("new") {
		t.Fatal("新登记的条目应有效")
	}
}

func TestRejectsImagesConcurrent(t *testing.T) {
	Reset()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			MarkRejectsImages("concurrent")
			_ = RejectsImages("concurrent")
		}()
	}
	wg.Wait()
	if !RejectsImages("concurrent") {
		t.Fatal("并发登记后应拒图")
	}
}
