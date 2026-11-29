// statusbarjs.go：状态条前端脚本的编译期嵌入（2026-11-24 M2）。
// 独立文件独立 embed 变量：/api/statusbar/js 端点供 asar 注入 loader 拉
// 取，不与 /static/ 页面资产（staticFS）混用——脚本随 exe 版本走，内容
// 与 static/statusbar.js 同源（go:embed 允许同文件被多 pattern 命中，
// 去重后单份入 FS）。
//
// 响应首行是显式 build id（2026-11-26）：window.__ZB_BUILD__="<12 位 hex>";。
// Why 显式 id：客户端热更新巡检需要一个确定的版本可比——对自身全文另取
// 一次算指纹，基线与实际执行的内容存在竞态；id 随脚本一起下发，执行到的
// 那份就是基线，真机也能直接读出线上版本。id＝sha256(脚本文节) 前 6 字节
// 的 hex，进程内恒定，惰性计算（首个请求才付哈希成本）。
package httpapi

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"sync"
)

//go:embed static/statusbar.js
var statusbarJS []byte

// statusbarBuildID 是嵌入脚本的 build id（12 位 hex）；sync.OnceValue 保证
// 只算一次。
var statusbarBuildID = sync.OnceValue(func() string {
	sum := sha256.Sum256(statusbarJS)
	return hex.EncodeToString(sum[:6])
})

// StatusbarJS 返回端点响应字节＝build 行＋原脚本文节。每次调用新分配
// （不外泄 embed 底层数组），调用方只读。
func StatusbarJS() []byte {
	out := make([]byte, 0, len(statusbarJS)+len(`window.__ZB_BUILD__="";`)+1)
	out = append(out, `window.__ZB_BUILD__="`...)
	out = append(out, statusbarBuildID()...)
	out = append(out, `";`...)
	out = append(out, '\n')
	return append(out, statusbarJS...)
}
