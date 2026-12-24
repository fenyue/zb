package serve

// addrInUseErr 判断绑定失败是否为「端口被占用」（各平台错误文案不同；
// 测试注入的模拟错误不含这些片段，不会触发僵尸清理）。

import "strings"

func addrInUseErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{
		"address already in use",              // unix / 常见
		"only one usage of each socket",       // windows
		"通常每个套接字地址",                           // windows 中文
		"bind: an attempt was made",           // windows 另一种
		"forbidden by its access permissions", // windows 部分环境
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}
