package resilience

import (
	"runtime"
	"sync"
	"testing"
	"time"

	prom "github.com/prometheus/client_golang/prometheus"
)

func sharedGuardsLen() int {
	sharedGuardsMu.Lock()
	defer sharedGuardsMu.Unlock()
	return len(sharedGuards)
}

// #231 回归：sharedGuards 不得永久驻留新建 registry+namespace 的 collector。
// 每个新 registry 的 4 个 collector 键在 collector/registry 可回收后必须被
// 回收钩子删除；全部 collector 与 Metrics 丢弃并 GC 后表回到基线大小。
func TestSharedGuardsReclaimedAfterGC(t *testing.T) {
	// 先回收历史残留，建立基线。
	runtime.GC()
	var baseline int
	deadline := time.Now().Add(2 * time.Second)
	for {
		baseline = sharedGuardsLen()
		if baseline == 0 || time.Now().After(deadline) {
			break
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}

	const n = 100
	func() {
		for i := 0; i < n; i++ {
			reg := prom.NewRegistry()
			_ = NewMetrics(reg, "probe")
		}
	}()

	// 未 GC 前键已建（4 个 collector/实例）。
	if got := sharedGuardsLen(); got < baseline+n*4 {
		t.Fatalf("前置条件失真：新建 %d 个 registry 应有 ≥%d 条 guard 键，got %d", n, baseline+n*4, got)
	}

	// 丢弃引用后多次 GC，等待 AddCleanup 回调删键。
	var after int
	deadline = time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		after = sharedGuardsLen()
		if after <= baseline {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sharedGuards 未回收：baseline=%d after=%d（%d 个 registry 的 collector 被全局 map 永久驻留）", baseline, after, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 并发下弱键共享语义不变：同 registry+namespace 仍共享同一 guard，且并发
// 构造不因回收钩子/锁交互 panic 或 race。
func TestSharedGuardsConcurrentReuse(t *testing.T) {
	reg := prom.NewRegistry()
	const workers = 8
	guards := make([]*cardinalityGuard, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			defer wg.Done()
			guards[i] = NewMetrics(reg, "concurrent").guard
		}(i)
	}
	wg.Wait()
	for i := 1; i < workers; i++ {
		if guards[i] != guards[0] {
			t.Fatalf("同 registry+namespace 并发构造应共享同一 guard: [%d]=%p [0]=%p", i, guards[i], guards[0])
		}
	}
}
