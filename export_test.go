package metrics

// setInitAfterPublishHook 安装/清除 Init 首调发布快照后的测试暂停钩子
// （仅测试构建编译；生产二进制不含本文件，钩子变量保持 nil）。用于确定性
// 编排「赢家已发布状态、尚未进入 initOnce」的并发首调交错。
func setInitAfterPublishHook(fn func()) { initAfterPublishHook = fn }
