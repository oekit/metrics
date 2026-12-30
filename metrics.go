package metrics

import (
	"errors"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/oekit/core/version"

	"github.com/oekit/metrics/internal/warn"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Registry 是自定义的 Prometheus 注册器。
// 传入 ekit/middleware 的 PrometheusMetrics 时使用，避免全局 Registry 冲突。
var Registry = prometheus.NewRegistry()

var (
	// BuildInfo 暴露构建元数据（commit、branch、build_time、go_version）。
	BuildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "app_build_info",
		Help: "Build information about the service",
	}, []string{"service", "commit", "branch", "build_time", "go_version"})

	// StartTimeSeconds 记录进程启动的 Unix 时间戳。
	StartTimeSeconds = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "app_start_time_seconds",
		Help: "Unix timestamp of service start time",
	})
)

// initOnceBody 把 initMetrics 的非撞名失败升级为 panic（见 initOnce 契约）。
func initOnceBody() {
	if err := initMetrics(); err != nil {
		panic(err)
	}
}

// initOnce 用 sync.OnceFunc 而非 sync.Once（Go 1.21+，#90）：OnceFunc 的
// f panic 后，后续每次调用都会把同一 panic 值再炸出来——Init 因非撞名的
// 注册错误失败时**绝不静默**。对比 sync.Once「panic 即算完成」：重调 Init
// 整体跳过 f，注册半途而废、app_build_info 永久缺失且零线索（#90 实测）。
var initOnce = sync.OnceFunc(initOnceBody)

// initState 是 Init 首调原子发布的单一快照：生效 service 名 + 注册目标。
// 此前 currentService 与 initRegV 是两次独立 atomic 发布，并发首调时
// CAS 赢家写名字后、写注册目标前，另一 goroutine 可能已先执行 initOnce，
// 读到「名字已定、注册目标未定（回退包级 Registry）」的 split-brain。合并
// 成一次 CAS 发布后，initOnce 体内只读同一份快照，二者永远同源。
type initState struct {
	service string
	reg     prometheus.Registerer
}

// initStateV 保存 Init 首调生效的完整快照（nil = 尚未调用 Init）。
// 仅 CAS 首调写入；CurrentService 与 initMetrics 读同一快照，并发安全。
var initStateV atomic.Pointer[initState]

// initAfterPublishHook 是测试专用暂停缝（export_test.go 的
// setInitAfterPublishHook 注入）：首调 CAS 发布快照之后、进入 initOnce 之前
// 同步调用，用于确定性编排并发首调交错；生产始终为 nil（零开销 no-op）。
var initAfterPublishHook func()

// Init 注册所有通用指标并设置初始值。
// 参数 serviceName 用于 app_build_info 的 service 标签，如 "fuxi_engine"、"moyu-server"。
// 必须在 main.go 中调用，且在启动 Hertz server 之前。
//
// opts 可定制注册目标（WithRegistry，#215）：不传时注册进包级
// metrics.Registry（既有行为，零兼容负担）；与生效 service 名一样
// **首调即定**——落选调用的 opts 不生效（若落选调用显式传入与生效目标
// 不同的 WithRegistry，打 stderr WARN 提示，不再静默忽略）。多数调用方
// 零参即用：
//
//	metrics.Init("my-service")
//
// serviceName 为空是配置错误（配置零值透传最常见形态）——构造期
// fail-fast panic（#140；Init 无 error 出口故用 panic，与本仓注册面的
// fail-fast 同款纪律）：空名会让 CurrentService()=="" 的「未调用」判据
// 失效（本仓测试与下游初始化守卫都在用），app_build_info{service=""}
// 与未初始化同值不可分且零告警，指标面/日志面/状态查询面三处都看不见
// 「没配 service」这个配置错误。
//
// 多次调用是安全的，只有第一次调用会注册指标；service 标签也取**第一次**
// 调用传入的名字——进程内 service 名首调即定，后续调用传入不同的
// serviceName 不会生效（打 stderr WARN 提示，不再静默丢弃，#49），
// 如需更名请重启进程。当前生效值可用 CurrentService() 查询。
//
// # 撞名容忍（#90）
//
// 消费方在 Init 之前把导出变量（BuildInfo/StartTimeSeconds）或同名指标
// 自行注册进 Registry 是运行期组合态而非启动期配置错误（与
// resilience.registerReuse 同一哲学），不再 panic：
//   - 同一实例已在 Registry 上 → 幂等跳过，初始值照常写（写的就是
//     抓取面上的同一实例）；
//   - 同名同描述符的其它 collector → 复用既有实例：BuildInfo/
//     StartTimeSeconds 的初始值写进既有实例（app_build_info 不缺席），
//     go/process collector 序列等价直接跳过；偏离默认态各打一行 stderr
//     WARN 指明「谁占了位」；
//   - 同名异型 → 降级 stderr WARN，跳过注册与写值（既有实现占住抓取面）。
//
// 非撞名的注册错误（同名不同形状等组合态错误）显式 panic——且因
// sync.OnceFunc 的 panic 传播语义，后续**每次** Init 都会重炸同一错误，
// 修复 Registry 上的冲突前不可能静默假装成功；契约：修冲突、重启进程。
// InitOption 是 Init 的函数选项（#215：WithRegistry 定制注册目标，
// resilience.NewMetrics reg 形参同款先例）。
type InitOption func(*initConfig)

type initConfig struct {
	reg prometheus.Registerer
	// regSet 标记 WithRegistry 是否被显式调用（含传入 nil = 显式回退包级
	// Registry）。用于后续 Init 调用检测「显式传了不同的注册目标」并打
	// stderr WARN（首调即定契约不便，但静默忽略是误用零线索）。
	regSet bool
}

// registry 返回生效注册目标：显式定制优先，零值回退包级 Registry。
func (c *initConfig) registry() prometheus.Registerer {
	if !isNilRegisterer(c.reg) {
		return c.reg
	}
	return Registry
}

// WithRegistry 定制 Init 的注册目标：内置指标（go/process collector、
// app_build_info、app_start_time_seconds）注册进该 Registerer——自有
// registry 的宿主（多环境隔离、测试注入、自管 /metrics 抓取面）不再被迫
// 接受包级全局。零值/未传 = 包级 metrics.Registry（既有行为，零兼容负担）；
// nil 参数 = 显式回退包级 metrics.Registry（Option 总则②，与
// resilience.NewMetrics 的 reg 形参 nil 回退同口径）。注册目标与生效
// service 名同为「首调即定」（见 Init）。
func WithRegistry(reg prometheus.Registerer) InitOption {
	return func(c *initConfig) {
		c.regSet = true
		if !isNilRegisterer(reg) {
			c.reg = reg
		}
	}
}

// currentInitReg 返回本次进程级初始化的生效注册目标（未初始化或快照
// 未携带注册目标时回退包级 Registry）。
func currentInitReg() prometheus.Registerer {
	if st := initStateV.Load(); st != nil && !isNilRegisterer(st.reg) {
		return st.reg
	}
	return Registry
}

func Init(serviceName string, opts ...InitOption) {
	// 空名 fail-fast（#140）：先于 CAS 与 initOnce——panic 后无任何全局
	// 副作用，CurrentService()=="" 保持只表示「未调用」。
	if serviceName == "" {
		panic("metrics.Init: serviceName 不能为空——空名会让 CurrentService()==\"\" 的「未调用」判据失效" +
			"（app_build_info{service=\"\"} 与未初始化同值不可分、零告警），" +
			"配置零值透传最常见形态（#140）")
	}
	cfg := initConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	// 首调即定（#49 契约不变）：OnceFunc 的 f 无参，生效 service 名与注册
	// 目标（#215）打包成单一快照一次 CAS 发布——原子序与「首次调用」一一
	// 对应，initMetrics 读到的名字与注册目标必来自同一赢家（消除两步发布
	// 的 split-brain）；落选调用在尾部统一 WARN。
	first := initStateV.CompareAndSwap(nil, &initState{
		service: serviceName,
		reg:     cfg.registry(),
	})
	if first && initAfterPublishHook != nil {
		initAfterPublishHook()
	}

	initOnce()

	if effective := CurrentService(); effective != serviceName {
		// stderr WARN 与 resilience.registerReuse 的降级 WARN 同款手法：
		// 本仓不引 logx——metrics 是矩阵底层仓（httpx/middleware/hertz/kitex
		// 均依赖），为零频次的启动期误用告警增加日志门面依赖不值。
		warn.Warnf("Init(%q) 与首次调用生效的 service=%q 不一致，本次参数被忽略"+
			"——app_build_info{service} 仍是首次值，按 service 聚合的看板/告警会错标；"+
			"如需更名请重启进程",
			serviceName, effective)
	}
	// 后续调用显式传入 WithRegistry 且目标与首调生效值不同：打 WARN 而非
	// 静默忽略（注册目标同为「首调即定」，误以为换 registry 成功会让内置
	// 指标在预期抓取面上整体缺席）。未传 WithRegistry 的重复 Init 不告警。
	if !first && cfg.regSet {
		if requested, effective := cfg.registry(), currentInitReg(); !sameRegisterer(requested, effective) {
			warn.Warnf("Init(%q) 的 WithRegistry 与首次调用生效的注册目标不一致，本次 WithRegistry 被忽略"+
				"——内置指标仍注册在首次注册目标上；如需更换注册目标请重启进程",
				serviceName)
		}
	}
}

// isNilRegisterer 判定 reg 是否为 nil（含 typed-nil，#246）：无类型 nil
// 直接判等；指针/映射/切片/通道/函数等可 nil 种类用反射 IsNil 判定。接口
// 恒等判定只挡无类型 nil，(*prometheus.Registry)(nil) 这类 typed-nil 会绕过
// 守卫被安装为注册目标，Init 在 reg.Register 上 nil 解引用 panic（且经
// sync.OnceFunc 传播，后续每次 Init 重炸同一错误）。与 resilience#241 的
// isNilRegisterer 同口径（子包隔离不可直接复用）。
func isNilRegisterer(reg prometheus.Registerer) bool {
	if reg == nil {
		return true
	}
	rv := reflect.ValueOf(reg)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// sameRegisterer 判定两个 Registerer 是否指向同一目标（指针/可比类型按
// 身份，nil 与 nil 相等；动态类型不可比时保守判不等）。注册目标身份比较
// 不能直接写 a == b：接口动态类型若含不可比字段，比较会运行期 panic。
func sameRegisterer(a, b prometheus.Registerer) bool {
	aNil, bNil := isNilRegisterer(a), isNilRegisterer(b)
	if aNil || bNil {
		return aNil && bNil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Type().Comparable() {
		return a == b
	}
	return false
}

// initMetrics 注册内置指标并写初始值（经 initOnce 全进程恰好执行一次）。
// 注册目标为 CAS 首调所选（currentInitReg：WithRegistry 定制或包级
// Registry 回退）。只有非撞名的注册失败才返回 error；撞名已在各
// register* 内降级处置。
func initMetrics() error {
	// 同一快照读取生效 service 名与注册目标（Init 的 CAS 在 initOnce 之前，
	// 且整份快照一次发布：二者不会 split-brain）。
	st := initStateV.Load()
	service := ""
	var reg prometheus.Registerer = Registry
	if st != nil {
		service = st.service
		if !isNilRegisterer(st.reg) {
			reg = st.reg
		}
	}
	if err := registerStateless(reg, collectors.NewGoCollector(), "go collector"); err != nil {
		return err
	}
	if err := registerStateless(reg, collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}), "process collector"); err != nil {
		return err
	}
	buildInfo, err := registerBuildInfo(reg)
	if err != nil {
		return err
	}
	startTime, err := registerStartTime(reg)
	if err != nil {
		return err
	}

	// service 名此刻必然已定：Init 先 CAS 发布含 service/reg 的快照再触发 initOnce。
	if buildInfo != nil {
		buildInfo.WithLabelValues(
			service,
			version.BuildCommit,
			version.BuildBranch,
			version.BuildTime,
			runtime.Version(),
		).Set(1)
	}
	if startTime != nil {
		startTime.Set(float64(version.StartTime.Unix()))
	}
	return nil
}

// registerStateless 注册无状态 collector（go/process collector：Init 自建
// 自弃，不保留引用），撞名容忍（#90）：既有实例供给的序列与内置版本等价，
// 幂等跳过即可——但跳过是偏离默认态的组合事件，stderr WARN 一行指明
// 「谁占了位」，替代旧版 MustRegister 的 panic（信号方向要对，#90）。
// 其余错误原样上抛，交由 initOnce 的 panic 契约处置。
func registerStateless(reg prometheus.Registerer, fresh prometheus.Collector, what string) error {
	if err := reg.Register(fresh); err != nil {
		var are prometheus.AlreadyRegisteredError
		if !errors.As(err, &are) {
			return err
		}
		warn.Warnf("Init 跳过内置 %s——Registry 已有同名 collector（%T）占位，"+
			"序列以既有实例供给；如需内置版本请勿预注册同名指标",
			what, are.ExistingCollector)
	}
	return nil
}

// registerBuildInfo 注册导出变量 BuildInfo，撞名容忍契约与共享内核见
// registerTolerant（#90/#99：两函数此前是 25 行复制粘贴，收敛后各自退化为
// 一个带泛型实例化与文案参数的薄封装）。异型降级返回 nil：初始值写值跳过，
// app_build_info 序列以既有实现供给。
func registerBuildInfo(reg prometheus.Registerer) (*prometheus.GaugeVec, error) {
	return registerTolerant(reg, BuildInfo, "app_build_info", "metrics.BuildInfo")
}

// registerStartTime 注册导出变量 StartTimeSeconds，撞名容忍语义与
// registerBuildInfo 完全同款（#90），共享内核见 registerTolerant。注意
// Gauge 是接口而非 *GaugeVec 那样的具体结构（NewGauge 的实现类型不导出）
// ——泛型实例化 T = prometheus.Gauge 接口类型，同型判定与初始值写值都经
// 接口完成。
func registerStartTime(reg prometheus.Registerer) (prometheus.Gauge, error) {
	return registerTolerant(reg, StartTimeSeconds, "app_start_time_seconds", "metrics.StartTimeSeconds")
}

// CurrentService 返回当前生效的 service 名，即首次 Init 传入的名字。
// Init 尚未调用时返回空字符串——Init 拒绝空名（#140：空名直接 panic），
// 故空串只可能是「未调用」这一种情形，判据不再与「Init("")」混淆。
// 并发安全。
func CurrentService() string {
	if st := initStateV.Load(); st != nil {
		return st.service
	}
	return ""
}
