package metrics

import (
	"strings"
	"testing"

	prom "github.com/prometheus/client_golang/prometheus"
)

// TestInit_WithRegistry_TypedNilFallsBackToGlobal 钉住 #246：WithRegistry 的
// 「nil = 显式回退包级 Registry」守卫必须同时拦住无类型 nil 与 typed-nil
// （(*prom.Registry)(nil)）——接口恒等判定放行 typed-nil 后被安装为注册
// 目标，Init 启动期在 reg.Register 上 nil 解引用 panic（且经 sync.OnceFunc
// 语义后续每次 Init 重炸）。修复后 typed-nil 与 nil 同口径回退包级 Registry。
func TestInit_WithRegistry_TypedNilFallsBackToGlobal(t *testing.T) {
	resetInitState(t)
	var typedNil *prom.Registry
	if p := recoverPanic(t, func() {
		Init("typed-nil-reg-svc", WithRegistry(typedNil))
	}); p != nil {
		t.Fatalf("typed-nil WithRegistry must fall back to package Registry instead of panicking: %v", p)
	}
	assertBuildInfoService(t, Registry, "typed-nil-reg-svc")

	// 后续显式传 typed-nil 与首调生效目标（回退后的包级 Registry）同口径，
	// 不得误报「WithRegistry 被忽略」WARN。
	_, drain := captureStderr(t)
	Init("typed-nil-reg-svc", WithRegistry(typedNil))
	for _, line := range drain() {
		if strings.Contains(line, "WARN") {
			t.Fatalf("typed-nil 回退目标与首调一致，不应打 WARN，got %q", line)
		}
	}
}
