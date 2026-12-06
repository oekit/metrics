# API 兼容口径

本仓按 oekit 的 api-lifecycle 治理清单管理导出面稳定性：`api-lifecycle.yaml`
是声明面，各包 package doc 的 `// 生命周期: <级别>` 标记是可执行面，
`matrix-tools/scripts/api_lifecycle_gate.py` 在 CI 双向核对「清单 ↔ 包注释
标记 ↔ 生产包集合」三处一致（新增包未登记 / level 与标记不一致 / 标记缺失或
重复 ⇒ 红）。

## 三档定义

- **Experimental**：可随时改、删、拆，不承诺任何兼容；升级风险自负。适用于
  `internal/` 内部件与消费方为零或接口仍在演进的包。
- **Stable**：同一 minor 线内只允许 additive（新增导出符号、新增方法且给零值
  默认实现、新增错误值）；跨 minor 需要破坏性变更时，先走降级流程（降为
  Experimental + 公告）再改。breaking = 改已有导出符号的签名 / 改可观测语义 /
  改默认值 / 删导出符号。
- **Deprecated**：本身仍按 Stable 兼容，但必须给替代符号与迁移路径；删除只
  发生在 minor 版本边界，且 CHANGELOG 必须带 BREAKING 段。本波无 Deprecated。

## 本仓承诺

| 包 | 级别 | since | 说明 |
|---|---|---|---|
| `.`（根包） | Stable | v0.1.0 | Registry / BuildInfo / StartTimeSeconds / Init / InitService / RegisterReuse |
| `resilience` | Stable | v0.1.0 | 弹性指标族 + 类型化 CircuitState + 跨机转换桥 |
| `internal/register` | Experimental | v0.4.3 | 模块内注册复用骨架，Go internal 规则挡住外部引用 |
| `internal/warn` | Experimental | v0.3.0 | 模块内降级告警出口，Go internal 规则挡住外部引用 |

Stable 承诺覆盖：导出符号的存在性、签名、文档化的可观测语义（指标名/标签
语义/降级行为）。不覆盖：未导出符号、指标内部实现、日志/告警文案的逐字措辞
（`internal/warn` 的格式单源仍属模块私有约定）。

0.x 阶段仓级 SemVer 允许 minor 带 breaking；**Stable 包在生命周期清单下按更
严的包级承诺执行**：同一 minor 内 additive，跨 minor breaking 先降级公告。
机制落地（v0.4.3）之前的历史变更不追溯判定；`since` 记录包文件最早出现的
已发布 tag（`git log --diff-filter=A` + `git tag --contains`）。

## 分级依据（可复算）

消费方口径：oekit 工作区内除 metrics 自身外的全部 git 仓，逐仓扫 HEAD 源码
里 `github.com/oekit/metrics` 与 `github.com/oekit/metrics/resilience` 的
import；计数单位是「消费方仓数 + import 文件数」，测试文件单列。

- **根包**：5 个仓（bootstrap、hertz、httpx、kitex、middleware），8 处 import
  （3 处测试）。近三个 minor（v0.2→v0.4）根包零 BREAKING，仅 additive：
  CurrentService（v0.1.14）、RegisterReuse（v0.3.0）、InitService（v0.4.1）。
  ⇒ 有真实下游且判据面定型，Stable。
- **resilience**：3 个仓（httpx、kitex/nacosgov、nns-endpoint），12 处 import
  （2 处测试）。近三个 minor 唯一 BREAKING 在 v0.4.0（删除历史 int 入口五件
  套），三个下游同批迁移；此后仅 additive（InitService v0.4.1、caller label
  v0.4.3）。⇒ 类型化判据面已定型，Stable。
- **internal/register、internal/warn**：Go 可见性规则挡住外部引用，实测外部
  消费方 0 个；登记只为清单覆盖全部生产包，按 Experimental 管理，不承诺兼容。

## 维护纪律

- 新增生产包 ⇒ 同步登记 `api-lifecycle.yaml` + 在 package doc 加标记，否则
  CI 的 API Lifecycle job 判红；
- 包定级变更（升/降级）⇒ 同步改清单、包注释标记与本文档；
- 退役导出符号 ⇒ 源码标 `// Deprecated:` 并在清单 `symbols:` 段登记
  since/remove/reason/replacement，到期未删即门禁红。
