package resilience

import (
	"testing"

	"github.com/oekit/metrics"
	prom "github.com/prometheus/client_golang/prometheus"
)

// TestNewMetrics_TypedNilRegFallsBackToPlatformRegistry 回归 metrics#241：
// typed-nil Registerer（(*prom.Registry)(nil)）必须与 untyped nil 同判——回退
// 包级 metrics.Registry、构造成功；此前只做接口恒等判定，注册时裸 nil-deref panic。
func TestNewMetrics_TypedNilRegFallsBackToPlatformRegistry(t *testing.T) {
	prevRegistry := metrics.Registry
	metrics.Registry = prom.NewRegistry()
	t.Cleanup(func() { metrics.Registry = prevRegistry })

	var typedNil *prom.Registry
	var reg prom.Registerer = typedNil

	m := NewMetrics(reg, "tn241")
	if m == nil {
		t.Fatal("NewMetrics(typed-nil) 返回 nil")
	}
	m.ObserveRetry("typed-nil-svc", "httpx", "")

	// 必须回退到包级 metrics.Registry（平台抓取面）且 series 值正确。
	mfs, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, mf := range mfs {
		if mf.GetName() != "tn241_retry_attempts_total" {
			continue
		}
		for _, mt := range mf.GetMetric() {
			var service, kind string
			for _, lp := range mt.GetLabel() {
				switch lp.GetName() {
				case "service":
					service = lp.GetValue()
				case "kind":
					kind = lp.GetValue()
				}
			}
			if service == "typed-nil-svc" && kind == "httpx" {
				found = true
				if mt.GetCounter().GetValue() != 1 {
					t.Fatalf("tn241_retry_attempts_total{typed-nil-svc,httpx} = %v, want 1", mt.GetCounter().GetValue())
				}
			}
		}
	}
	if !found {
		t.Fatal("typed-nil reg 时指标未回退注册到 metrics.Registry")
	}
}
