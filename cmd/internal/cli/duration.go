package cli

import "time"

// Duration 解析时长参数。失败直接以退出码 1 结束进程。
func Duration(name, value string) time.Duration {
	d, err := time.ParseDuration(value)
	if err != nil {
		Fatalf("参数 -%s 的时间格式错误 %q：%v（可用单位：ns、us、ms、s、m、h）", name, value, err)
	}
	return d
}

// DurationNonNegative 在 Duration 基础上拒绝负数。
//
// 库里的 normalizeIdleTimeout 也会拒绝负数，但那已经是 New() 里的事了；
// 在参数层拦下来，才能告诉用户到底是哪个 flag 写错了。
func DurationNonNegative(name, value string) time.Duration {
	d := Duration(name, value)
	if d < 0 {
		Fatalf("参数 -%s 不能为负数：%q", name, value)
	}
	return d
}
