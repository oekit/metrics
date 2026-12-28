// Package resilience 提供客户端弹性设施（熔断器/重试）的共享 Prometheus
// 指标集，供 network/httpx 与 nns/endpoint 等弹性栈消费方复用，保证
// 全库熔断/重试可观测性的指标命名与标签基数规范一致（平台契约 §5.5）。
//
// # 标签约定（#159 语义单源）
//
//   - service: **目标服务名**（被熔断/重试的下游，受控低基数）。本族全部
//     序列的 service 一律代表目标方——谁调用它（上游）不属于 service。
//   - caller:  **调用方标识**（发起调用的上游服务名，受控低基数）。各打点
//     入口的 caller 均为显式 string 尾参：未标识时显式传空串 ""（PromQL 中
//     空 label 与缺席等价），按 sum by (service, kind) 聚合的既有看板/告警
//     不受影响；需要调用方维度拆分时按 caller 聚合。httpx 历史上把调用方
//     标识写进了 service（metrics#159）：跨仓对齐在后续波完成，metrics 侧
//     先提供语义明确的第二 label 与常量/入口，不阻塞消费方渐进迁移。
//   - kind:    弹性栈标识（如 "httpx" / "nns-http" / "nns-grpc"，固定有限集）
//   - from/to: 熔断状态迁移端点（closed/half_open/open，固定有限集）
//
// 标签名以 Label* 常量为单源（LabelService/LabelCaller/LabelKind/LabelFrom/
// LabelTo）；消费方构造 PromQL、文档与测试时引用常量，禁止手写字面量。
//
// 禁止将实例地址、方法名等高基数来源作为标签。
//
// 基数防护（#105）：每个指标 family 的标签组合数有运行期上限（缺省
// DefaultLabelLimit，NewMetrics 的 WithLabelLimit 可调）——超限的新组合在
// 首次写入时 fail-fast panic（fail-fast 而非静默丢弃：静默丢打点同样让
// 指标说谎），高基数误用不会无界增长。
//
// 生命周期: Stable
package resilience

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"weak"

	"github.com/oekit/metrics"
	"github.com/oekit/metrics/internal/register"
	"github.com/oekit/metrics/internal/warn"
	prom "github.com/prometheus/client_golang/prometheus"
)

// 弹性指标族标签名常量（#159 单源）。
//
// 消费方构造 PromQL、看板、文档与测试时引用这些常量，禁止手写 "service" /
// "caller" 等字面量——标签名一旦演进只需改本处，不必全矩阵 grep。
// 语义见包文档「标签约定」：service 恒为目标服务，caller 永远是调用方标识。
const (
	// LabelService 目标服务名（被熔断/重试的下游）。
	LabelService = "service"
	// LabelCaller 调用方标识（发起调用的上游；空串表示未标识）。
	LabelCaller = "caller"
	// LabelKind 弹性栈标识（如 "httpx" / "nns-http" / "nns-grpc"）。
	LabelKind = "kind"
	// LabelFrom 熔断状态迁移的起点（closed/half_open/open）。
	LabelFrom = "from"
	// LabelTo 熔断状态迁移的终点（closed/half_open/open）。
	LabelTo = "to"
)

// CircuitState 熔断器状态（类型化）。
//
// 数值与 gobreaker.State 一致（Closed=0 / HalfOpen=1 / Open=2）。本包不依赖
// gobreaker——一致性由**消费侧的编译期钉子**保证（如 httpx/options.go：
// `var _ [0]struct{} = [int(resilience.CircuitStateOpen) - int(gobreaker.StateOpen)]struct{}{}`），
// 谁改动这里的数值，httpx / nns-endpoint 等消费方立刻编译失败，
// 而不是运行期把熔断状态标签悄悄记反。
//
// 用类型化值而非裸 int 传递状态的理由：矩阵内存在两套状态机且**数值序不同**
// （gobreaker：Closed=0/HalfOpen=1/Open=2；concurrency/breaker：Closed=0/Open=1/HalfOpen=2），
// 裸 int 在两套之间流转时编译器无法察觉错位。
//
// 与 concurrency/breaker 互转一律走本包官方转换桥：CircuitStateFromBreakerValue /
// BreakerValue（数值序转换）或 CircuitStateFromName（语义名，零裸 int 路径），
// 禁止消费方手写映射 switch 或两机裸 int 直传——数值序不同，直传会静默把
// open 记成 half_open（#39）。
type CircuitState int

const (
	// CircuitStateClosed 正常放行。
	CircuitStateClosed CircuitState = 0
	// CircuitStateHalfOpen 半开：放行探测流量。
	CircuitStateHalfOpen CircuitState = 1
	// CircuitStateOpen 熔断打开：拒绝请求。
	CircuitStateOpen CircuitState = 2
)

// String 返回该状态写入 Prometheus label 的标签值。
//
// 合法取值（三个枚举常量）映射 closed / half_open / open。非法取值（未受
// 构造约束的强转，如 CircuitState(99)）**不再兜底成 "open"**（此前把非法
// 值伪装成 open 同样让指标说谎：标签看起来是合法状态，告警/看板无法分辨
// 「真的 open」与「枚举错传」），改为返回 "invalid"——非法状态在抓取面上
// 显式可见，不会被误读为三个合法档位之一。
//
// 本方法为**纯函数**（#104）：不打印 stderr 告警。Stringer 会被 %v、
// panic dump、pprof 标签、调试器间接调用——String 里做 I/O 副作用，消费方
// 循环传非法态时告警逐事件刷屏且无法关闭。fail-loud 告警收敛到**显式转换/
// 打点入口**：CircuitStateFromIntChecked / ObserveBreakerStateTyped /
// ObserveTransitionTyped（打点入口对非法值 WARN；迁移入口另拒绝本次计数，
// 不把 "invalid" 写进迁移矩阵标签，#139）。需要 error 的判定走
// BreakerValue / CircuitStateFromIntChecked（非法值返回 ErrInvalidState）。
func (s CircuitState) String() string {
	switch s {
	case CircuitStateClosed:
		return "closed"
	case CircuitStateHalfOpen:
		return "half_open"
	case CircuitStateOpen:
		return "open"
	default:
		return "invalid"
	}
}

// validateCircuitState 校验类型化状态是否落在合法枚举域（closed/half_open/
// open）。内部统一校验单源：CircuitStateFromIntChecked / BreakerValue /
// ObserveBreakerStateTyped / ObserveTransitionTyped 共用，取代原先
// typed→int→typed 的往返校验；导出 API 不变。
func validateCircuitState(s CircuitState) error {
	switch s {
	case CircuitStateClosed, CircuitStateHalfOpen, CircuitStateOpen:
		return nil
	default:
		return fmt.Errorf("%w：CircuitState 取值 %d（合法域 0/1/2）", ErrInvalidState, int(s))
	}
}

// CircuitStateFromIntChecked 把 gobreaker 序 int 状态映射为类型化状态：非法数值
// 返回 ErrInvalidState 包装错误，绝不静默兜底——与 CircuitStateFromBreakerValue /
// CircuitStateFromName 同一哲学（兜底会把非法值伪装成 closed，#39/#66）。
// 入参数值序为 gobreaker 序（= 本包枚举序，closed/half-open/open = 0/1/2）；
// concurrency/breaker 序（closed/open/half-open = 0/1/2）的数值**不同序**，
// 请走 CircuitStateFromBreakerValue——走错入口会把 open/half_open 互换（#39）。
//
// （历史 int 入口 StateClosed/StateHalfOpen/StateOpen、CircuitStateFromInt、
// StateName、ObserveBreakerState、ObserveTransition 已于 v0.4.0 删除——
// kitex/httpx/nns-endpoint 等 org 内消费方已同批迁移 Typed 形态。）
func CircuitStateFromIntChecked(state int) (CircuitState, error) {
	s := CircuitState(state)
	if err := validateCircuitState(s); err != nil {
		return 0, fmt.Errorf("%w：gobreaker 序状态数值 %d（合法域 0/1/2）", ErrInvalidState, state)
	}
	return s, nil
}

// DefaultLabelLimit 单 collector family 的标签组合（child）数缺省上限（#105）。
//
// 本族指标的合法标签（service/kind/from/to）都是受控低基数域——真实组合数
// 在十的量级；1024 对任何健康用法都是宽裕上界，同时把「请求 ID/实例地址这类
// 高基数来源被误作标签」的爆炸限制在千级（而非无界增长到内存泄漏 + /metrics
// 爆序列）。
const DefaultLabelLimit = 1024

// MetricsOption 是 NewMetrics 的函数选项（XxxOption 命名，AGENTS 硬规则）。
type MetricsOption func(*metricsConfig)

type metricsConfig struct {
	labelLimit int
}

// WithLabelLimit 定制单 collector family 的标签组合（child）数上限（#105）。
// n <= 0 回退缺省 DefaultLabelLimit（nil/零值参数 = 显式回退默认值，总则②）。
//
// 防护口径：每个 family（breaker_state/breaker_transitions/breaker_rejected/
// retry_attempts）独立记账；新标签组合首次写入时若已超限，**fail-fast panic**
// ——高基数来源（实例地址、请求 ID、方法名）作标签会让 prometheus child map
// 永久增长（内存泄漏 + /metrics 爆序列），这是构造/配置层面的错误信号，静默
// 丢弃打点等于「指标说谎」的软柿子（本仓 #39/#66 反复清剿的形态）。panic 消息
// 携带 family、上限与本次组合，按消息改标签来源或用本选项调整上限。
func WithLabelLimit(n int) MetricsOption {
	return func(c *metricsConfig) {
		if n > 0 {
			c.labelLimit = n
		}
	}
}

// cardinalityGuard 标签基数防护（#105）：记录每个指标 family 已写入的标签
// 组合数，新组合将超出上限时 fail-fast panic。记账只覆盖本包 Observe* 打点
// 路径（与 vec 的实际 child 一一对应：全部写入都经 WithLabelValues 守卫）。
type cardinalityGuard struct {
	limit int
	mu    sync.Mutex
	seen  map[string]map[string]struct{}
}

func newCardinalityGuard(limit int) *cardinalityGuard {
	return &cardinalityGuard{limit: limit, seen: make(map[string]map[string]struct{})}
}

// allow 判定 family+labels 组合可否写入：已见组合放行（热路径一次 map 读）；
// 新组合在限额内记账放行；超限 panic（fail-fast，上限经 WithLabelLimit 调整）。
func (g *cardinalityGuard) allow(family string, labels ...string) {
	key := strings.Join(labels, "\x00")
	g.mu.Lock()
	defer g.mu.Unlock()
	set := g.seen[family]
	if set == nil {
		set = make(map[string]struct{})
		g.seen[family] = set
	}
	if _, ok := set[key]; ok {
		return
	}
	if len(set) >= g.limit {
		panic(fmt.Sprintf("resilience: 指标 %s 的标签组合数达到上限 %d，拒绝新增组合 %q——"+
			"高基数来源（实例地址/请求 ID/方法名等）禁止作标签（包文档「标签约定」节）；"+
			"确需更高上限用 resilience.WithLabelLimit 显式调整（#105）", family, g.limit, key))
	}
	set[key] = struct{}{}
}

// has 报告 family+labels 组合是否已记账（= 本实例已写过该序列）。
// 与 allow 同一记账面：全部写入都经 allow 守卫，已记账即序列已存在。
func (g *cardinalityGuard) has(family string, labels ...string) bool {
	key := strings.Join(labels, "\x00")
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.seen[family][key]
	return ok
}

// sharedGuards 以共享 collector 的**弱引用**为键（#231）：registerReuse 保证
// 同 registry+namespace 返回同一组 collector；collector 复用即 series 共享，
// 二者天然同生命周期，也无需依赖 Registerer 的可比性。同一 registry+
// namespace 的多个 Metrics 实例经任意共享 collector 找回同一 guard。
//
// 键不是强引用：此前以 collector 实例指针直接作 map 键，表只增不删——每个
// 新建 registry+namespace 的 4 个 collector 永久驻留并连带钉住 registry 整棵
// 对象图。现在键是 weak.Pointer，collector 可回收时 runtime.AddCleanup 删掉
// 对应键；全部键删完后 guard 也随之可回收，map 回到基线大小。
var (
	sharedGuardsMu sync.Mutex
	sharedGuards   = make(map[any]*cardinalityGuard)
)

// sharedGuardKeyLocked 返回 collector 的弱引用键（调用方须持有 sharedGuardsMu）。
// 仅支持本文件登记进共享表的 collector 具体类型（GaugeVec/CounterVec）；
// 新增 family 类型时须在此补齐（未支持类型 fail-fast panic，避免静默失去共享）。
func sharedGuardKeyLocked(c any) any {
	switch v := c.(type) {
	case *prom.GaugeVec:
		if v == nil {
			return nil
		}
		return weak.Make(v)
	case *prom.CounterVec:
		if v == nil {
			return nil
		}
		return weak.Make(v)
	default:
		panic(fmt.Sprintf("resilience: unsupported shared guard collector type %T", c))
	}
}

// deleteSharedGuardKey 是 runtime.AddCleanup 的回调：collector 被回收后删掉
// 其弱引用键（键是弱指针，不阻止 collector 回收，也不携带 collector 引用）。
func deleteSharedGuardKey(key any) {
	sharedGuardsMu.Lock()
	delete(sharedGuards, key)
	sharedGuardsMu.Unlock()
}

// bindSharedGuardLocked 把 guard 绑定到 collector 的弱引用键；首次绑定该
// collector 时挂回收钩子（重复 NewMetrics 不重复挂载）。
func bindSharedGuardLocked(c any, g *cardinalityGuard) {
	key := sharedGuardKeyLocked(c)
	if key == nil {
		return
	}
	if _, exists := sharedGuards[key]; exists {
		sharedGuards[key] = g
		return
	}
	sharedGuards[key] = g
	switch v := c.(type) {
	case *prom.GaugeVec:
		runtime.AddCleanup(v, deleteSharedGuardKey, key)
	case *prom.CounterVec:
		runtime.AddCleanup(v, deleteSharedGuardKey, key)
	}
}

// sharedCardinalityGuard 返回绑定到共享 collector 的进程级基数守卫：同一
// registry+namespace 多次 NewMetrics 拿到同一 guard（seen/limit 同一份）——
// 此前 guard 按实例创建，N 个共享 collector 的实例各自记账会让实际标签
// 组合数放大到 N×limit，且 InitService 的「已写过即幂等」判据跨实例失效
// （后建实例把已推进的 breaker_state 重置回 closed）。limit 以首次构造为准
// （同一 family 在抓取面只有一个基数宇宙）。任一 collector 命中既有 guard
// 即复用并补齐映射（个别 family 异型降级成未注册 fresh 时其余 family 仍共享）。
func sharedCardinalityGuard(limit int, collectors ...any) *cardinalityGuard {
	sharedGuardsMu.Lock()
	defer sharedGuardsMu.Unlock()
	for _, c := range collectors {
		key := sharedGuardKeyLocked(c)
		if key == nil {
			continue
		}
		if g, ok := sharedGuards[key]; ok {
			for _, other := range collectors {
				bindSharedGuardLocked(other, g)
			}
			return g
		}
	}
	g := newCardinalityGuard(limit)
	for _, c := range collectors {
		bindSharedGuardLocked(c, g)
	}
	return g
}

// Metrics 弹性指标集。
//
//	{ns}_breaker_state{service,caller,kind}                     Gauge   当前熔断状态（0 closed/1 half-open/2 open）
//	{ns}_breaker_transitions_total{service,caller,kind,from,to} Counter 状态迁移计数
//	{ns}_breaker_rejected_total{service,caller,kind}            Counter 熔断打开期间被拒绝的调用数
//	{ns}_retry_attempts_total{service,caller,kind}              Counter 额外重试尝试计数（不含首次）
//
// service 恒为**目标服务**、caller 为**调用方标识**（#159，见包文档
// 「标签约定」）。caller 为显式尾参：未标识时传空串，序列仍可按
// sum by (service, kind) 聚合。
//
// 标签基数防护（#105）：每个 family 的标签组合数有上限（缺省
// DefaultLabelLimit，WithLabelLimit 可调），超限的新组合在首次写入时
// fail-fast panic——高基数标签来源的误用不会静默无界增长。
type Metrics struct {
	breakerState       *prom.GaugeVec
	breakerTransitions *prom.CounterVec
	breakerRejected    *prom.CounterVec
	retryAttempts      *prom.CounterVec
	guard              *cardinalityGuard
}

// NewMetrics 创建并注册弹性指标集。reg 为 nil 时回退到包级
// metrics.Registry（平台 /metrics 端点暴露的自定义 registry）——与
// metrics.Init 的注册目标同一处，弹性指标才能被平台抓到。此前回退
// prom.DefaultRegisterer，httpx/nns-endpoint 等弹性栈指标全部落进默认
// 全局 registry，/metrics 抓不到熔断/重试指标，可观测性静默丢失（#50）。
// 确需进默认全局 registry 的调用方显式传 prom.DefaultRegisterer。
// namespace 为空时用 "resilience"。同一 Registry + namespace 重复创建时
// 复用已注册的 collector（多 Client/工厂共享指标是常态）。
// opts 定制标签基数防护（WithLabelLimit，#105）。
//
// ⚠️ NewMetrics 只注册 collector，**不预写任何序列**（#138）：返回时
// breaker_state 一条 series 都没有，service/caller/kind 在首次 Observe*
// 之前完全缺席——breaker_state==2 类告警在「新服务刚接入、还没发生过迁移」的窗口
// 内不触发，看板上是空白而不是 0=closed。需要「序列从创建即存在」的消费方
// 构造后立即调用 InitService 显式补位（httpx 的熔断 gauge 初始化行即此
// 义务的既有手补形态）。
func NewMetrics(reg prom.Registerer, namespace string, opts ...MetricsOption) *Metrics {
	if isNilRegisterer(reg) {
		reg = metrics.Registry
	}
	if namespace == "" {
		namespace = "resilience"
	}
	cfg := metricsConfig{labelLimit: DefaultLabelLimit}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	m := &Metrics{}
	m.breakerState = registerReuse(reg, prom.NewGaugeVec(prom.GaugeOpts{
		Name:      "breaker_state",
		Namespace: namespace,
		Help:      "Circuit breaker state: 0=closed 1=half_open 2=open.",
	}, []string{LabelService, LabelCaller, LabelKind}))
	m.breakerTransitions = registerReuse(reg, prom.NewCounterVec(prom.CounterOpts{
		Name:      "breaker_transitions_total",
		Namespace: namespace,
		Help:      "Total number of circuit breaker state transitions.",
	}, []string{LabelService, LabelCaller, LabelKind, LabelFrom, LabelTo}))
	m.breakerRejected = registerReuse(reg, prom.NewCounterVec(prom.CounterOpts{
		Name:      "breaker_rejected_total",
		Namespace: namespace,
		Help:      "Total number of calls rejected while the circuit breaker was open.",
	}, []string{LabelService, LabelCaller, LabelKind}))
	m.retryAttempts = registerReuse(reg, prom.NewCounterVec(prom.CounterOpts{
		Name:      "retry_attempts_total",
		Namespace: namespace,
		Help:      "Total number of retry attempts (excluding the initial attempt).",
	}, []string{LabelService, LabelCaller, LabelKind}))
	// 基数守卫绑定到实际共享的 collector 实例（同 registry+namespace 复用
	// 同一组实例 ⇒ 同一份 seen/limit），跨实例共享限额与 InitService 幂等面。
	m.guard = sharedCardinalityGuard(cfg.labelLimit,
		m.breakerState, m.breakerTransitions, m.breakerRejected, m.retryAttempts)
	return m
}

// InitService 为 (service, caller, kind) 预写 breaker_state=0（closed），让
// 序列**从创建即存在**（#138）：breaker_state==2 类告警与按服务看板对「新接
// 入、尚未发生过迁移」的服务有信号（缺席序列不满足比较——告警盲区；看板
// 空白无法区分「没接入」与「正常关闭」）。
//
// service 为目标服务、caller 为调用方标识（#159，见包文档「标签约定」）。
// caller 是显式尾参：未标识时传空串（PromQL 中空 label 与缺席等价）。
//
// NewMetrics 只注册 collector、不预写任何序列，本方法是那个缺口的显式
// 补位（httpx 构造期手补一行 ObserveBreakerStateTyped(..., Closed) 的
// 单源化，义务从消费方注释升格为库方法）。应在构造期、任何 Observe*
// 之前调用：本实例已写过该组合时幂等跳过（不把已推进的状态重置回
// closed）；跨实例共享 collector 的场景请在各自构造期调用——迟到调用
// 可能把已反映真实状态的 gauge 写回 0（状态此后由 ObserveBreakerStateTyped /
// ObserveTransitionTyped 维护）。
func (m *Metrics) InitService(service, kind, caller string) {
	if m.guard.has("breaker_state", service, caller, kind) {
		return // 幂等：序列已由本实例创建/写过，不重置已推进的状态
	}
	m.guard.allow("breaker_state", service, caller, kind)
	m.breakerState.WithLabelValues(service, caller, kind).Set(0)
}

// ObserveBreakerStateTyped 记录熔断器当前状态（迁移时置新状态）。
//
// service 为目标服务、caller 为调用方标识（#159）；未标识时传空串。
//
// 「创建时置 closed」不在本方法也不在 NewMetrics——序列的创建由
// InitService 显式完成（#138：NewMetrics 只注册 collector，本方法在
// 首次调用前对该 service/caller/kind 没有任何可写的「创建时」）。
//
// 状态以类型化 CircuitState 传入：数值序与 gobreaker.State 一致
// （Closed=0/HalfOpen=1/Open=2），错位在编译期即被消费侧的钉子挡住，
// 调用方无需（也不应）裸传 int。
//
// 非法取值（未受构造约束的强转，如 CircuitState(99)）不静默原样写入——
// gauge 数值被 help 文本解释为状态档位，写歪即「指标说谎」（#39/#66 同族）。
// 非法值降级为 fail-loud：stderr WARN 可观测 + gauge 归 2（=
// CircuitStateOpen，宁可假警报，不谎报健康，#69）。
func (m *Metrics) ObserveBreakerStateTyped(service, kind string, state CircuitState, caller string) {
	cs := state
	if err := validateCircuitState(state); err != nil {
		warn.Warnf("ObserveBreakerStateTyped 收到非法状态值 %d，gauge 按 open 兜底（fail-loud，#69）：%v",
			int(state), err)
		cs = CircuitStateOpen
	}
	m.guard.allow("breaker_state", service, caller, kind)
	m.breakerState.WithLabelValues(service, caller, kind).Set(float64(cs))
}

// ObserveTransitionTyped 记录一次状态迁移（同时刷新当前状态 gauge）。
//
// service 为目标服务、caller 为调用方标识（#159）；未标识时传空串。
//
// 状态以类型化 CircuitState 传入：标签值由枚举决定，调用方无需（也不应）
// 自己拼字符串或裸传 int——数值错位在编译期即被消费侧的钉子挡住。
//
// 两端先各过 validateCircuitState，与 gauge 同一校验口径（#139）：
// 任一端非法 ⇒ **拒绝本次迁移计数**并打 WARN——不把非法值经 String() 的
// "invalid" 写进 from/to 标签，那会往迁移矩阵记一次从未发生的迁移
// （指标说谎，#39/#66 同族）；当前状态 gauge 照常刷新（非法 to 由
// ObserveBreakerStateTyped 按既有口径 WARN + 归 open，两条 WARN 各说各的
// 事实：计数被拒 / gauge 兜底）。from/to 标签与 gauge 数值永远出自同一
// 校验口径，不再「一个方法两套处置」。
//
// 时序与历史入口保持一致：先校验，再写 counter，最后刷 gauge。
func (m *Metrics) ObserveTransitionTyped(service, kind string, from, to CircuitState, caller string) {
	errFrom := validateCircuitState(from)
	errTo := validateCircuitState(to)
	if err := errors.Join(errFrom, errTo); err != nil {
		warn.Warnf("ObserveTransitionTyped 收到非法状态端点（from=%d, to=%d），拒绝本次迁移计数"+
			"——不兜底写成 open 污染迁移矩阵（fail-loud，#139）：%v",
			int(from), int(to), err)
	} else {
		m.guard.allow("breaker_transitions", service, caller, kind, from.String(), to.String())
		m.breakerTransitions.WithLabelValues(service, caller, kind, from.String(), to.String()).Inc()
	}
	m.ObserveBreakerStateTyped(service, kind, to, caller)
}

// ObserveRejected 记录一次熔断打开期的调用拒绝。
//
// service 为目标服务、caller 为调用方标识（#159）；未标识时传空串。
func (m *Metrics) ObserveRejected(service, kind, caller string) {
	m.guard.allow("breaker_rejected", service, caller, kind)
	m.breakerRejected.WithLabelValues(service, caller, kind).Inc()
}

// ObserveRetry 记录一次额外重试尝试（不含首次）。
//
// service 为目标服务、caller 为调用方标识（#159）；未标识时传空串。
func (m *Metrics) ObserveRetry(service, kind, caller string) {
	m.guard.allow("retry_attempts", service, caller, kind)
	m.retryAttempts.WithLabelValues(service, caller, kind).Inc()
}

// registerReuse 注册 collector，同名已注册时复用既有实例（多 Client/工厂
// 共享同一 Registry + namespace 的常态路径），其余错误仍 panic。
//
// 同名同描述符（fqName + help + 标签名都一致）但**类型不同**时，
// prometheus 返回的是 AlreadyRegisteredError（而非直接拒绝）——此时既有
// collector 无法当作请求的那个类型复用。此前直接 `.(T)` 会 panic 成一句
// 不可定位的 "interface conversion: prometheus.Collector is
// *prometheus.CounterVec, not *prometheus.GaugeVec"；改为换成人能读懂的错误
// （既有类型 vs 请求类型 + 怎么改）。
//
// #148：骨架（Register → errors.As AlreadyRegisteredError → 类型断言 →
// 复用/异型处置 → panic）下沉 internal/register 单源内核，本函数退化为
// WithForeignFresh 处置选项的实例化薄壳。异型降级返回**未注册 fresh**是
// 本面文档化语义（#44 可观测降级 + #73 指标黑洞叙事：降级实例从未注册进
// Registry，写它不进任何抓取面，唯一信号是那条 stderr WARN；对齐「其余
// 错误仍 panic」的边界：Register 的其它错误依旧 panic）——与根包
// registerTolerant 的「返回零值」不可互换，勿在收敛时抹平。
// isNilRegisterer 判定 reg 是否为 nil（metrics#241）：接口恒等判定
// （reg == nil）只挡无类型 nil，挡不住装了 nil 指针的接口值
// （如 (*prom.Registry)(nil)）——typed-nil 放行后会在 registerReuse 的
// Register 调用上裸 nil-deref panic。可 nil 的底层种类按 reflect.IsNil 同判。
func isNilRegisterer(reg prom.Registerer) bool {
	if reg == nil {
		return true
	}
	v := reflect.ValueOf(reg)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}

func registerReuse[T prom.Collector](reg prom.Registerer, fresh T) T {
	got, err := register.Reuse(reg, fresh, register.WithForeignFresh())
	if err != nil {
		panic(err)
	}
	return got
}
