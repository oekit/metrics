// Package metrics 提供通用的 Prometheus 指标注册和初始化（framework-agnostic）。
//
// oekit 矩阵各服务共享此包，保持指标命名和标签的一致性。
// 本包只暴露 Registry 与指标类型，不绑定任何 HTTP 框架；
// HTTP 适配器位于 github.com/oekit/hertz/metrics（MetricsHandler / MetricsHandlerFor / InitAndRegister）。
//
// # 提供的指标
//
//   - app_build_info{service, commit, branch, build_time, go_version} — 构建信息
//   - app_start_time_seconds — 进程启动时间戳
//
// # 快速接入
//
// 在 main.go 中：
//
//	import (
//		"github.com/oekit/metrics"
//		hmetrics "github.com/oekit/hertz/metrics" // 与 metrics 同名，须起别名
//	)
//
//	metrics.Init("my-service")
//	// Hertz 适配器：
//	h.GET("/metrics", hmetrics.MetricsHandler())
//	// 或一步到位（等价于 metrics.Init + h.GET("/metrics", hmetrics.MetricsHandler(opts...))）：
//	hmetrics.InitAndRegister("my-service", h)
//	// 或使用自定义 Registry（推荐与 middleware.PrometheusMetrics 共享）：
//	h.GET("/metrics", hmetrics.MetricsHandlerFor(metrics.Registry))
//
// # build.sh 改动
//
// 构建元数据符号在 github.com/oekit/core/version（本包 Init 读同一组变量
// 生成 app_build_info），build.sh 注入时 MOD 必须指向 core——此前指向
// ${MOD}/version（metrics 下不存在该子包）时，go tool link 对指向不存在
// 符号的 -X 静默丢弃（exit 0 零线索），app_build_info 恒为 "unknown"（#89）：
//
//	MOD="github.com/oekit/core"
//	LDFLAGS="-X ${MOD}/version.Version=${VERSION} \
//	         -X ${MOD}/version.BuildCommit=${GIT_COMMIT} \
//	         -X ${MOD}/version.BuildBranch=${GIT_BRANCH} \
//	         -X ${MOD}/version.BuildTime=${BUILD_TIME}"
//
// # 自定义 Registry
//
// 使用独立的 Registry 避免与全局 prometheus.DefaultRegisterer 冲突（#106：
// client_golang 导出的是 DefaultRegisterer / DefaultGatherer，不存在
// DefaultRegistry 变量——读者照抄旧文档进代码即编译失败）：
//
//	registry := metrics.Registry
//	// 传给 middleware.NewPrometheusMetrics 或 hmetrics.MetricsHandlerFor
//
// 或自建全新 Registry（与包级 Registry 完全隔离，抓取端自行接线）：
//
//	reg := prometheus.NewRegistry()
//	reg.MustRegister(collectors.NewGoCollector())
//	// 传给 middleware.NewPrometheusMetrics(reg, ...) 或 hmetrics.MetricsHandlerFor(reg)
//
// 生命周期: Stable
package metrics
