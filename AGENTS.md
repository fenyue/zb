# zb — 项目说明（面向 AI agent 与贡献者）

zb 是本地知识库 / 错误集服务：会话注入、全文检索、用量分析、Web 人审、围栏。
单 Go exe，零 cgo，数据在本地数据根（与 repo 分离）。

## 构建与验证

```bash
bash scripts/build.sh        # 三平台产物到 dist/（Windows: scripts\build.cmd）
go build ./...               # 快速编译检查
go test ./...                # 全量测试（离线、零真实用户环境）
bash scripts/test.sh         # 增量测试（改动包 + 反向依赖闭包）
gofmt -l . && go vet ./...
```

改动前先起计划（多文件/跨包时写 `task/YYYY-MM-DD-任务名.md`）；改完必须
`go build ./...` + 受影响包 `go test` 通过才能声称完成。

## 目录

```
cmd/zb/                  CLI 入口与子命令分发
internal/
  parser/ store/ query/  知识条目解析、SQLite 双库、检索
  inject/ mcp/ serve/    hook 注入、MCP 工具、服务生命周期
  httpapi/               Web UI / REST（static/ 前端零构建）
  mcpbridge/             http MCP 的 stdio 桥接（连接重试 + 缓存回放）
  guard/                 围栏规则与路径分析
  ops/                   每日 integrate / tune 确定性引擎
  ledger/ exp/ memory/   项目台账、实验循环、记忆压缩
  templates/assets/      内置模板（go:embed）
testdata/                合成测试夹具（禁止放真实个人数据）
scripts/                 构建 / 安装 / 测试
docs/                    SETUP 与功能说明
```

## 代码约定

- 显式错误处理：错误不吞（禁 `_ = err` 形态）、无未检查返回值、决策逻辑无魔法数。
- 写路径单事务单入口；MCP 查询侧只读。
- SQL 全参数化；核心逻辑不耦合 IO/框架。
- 注释只写 Why 与不变量；代码含必要断言。
- 源文件 UTF-8 无 BOM；Go 源码 LF。
- 测试一律临时目录 + 合成夹具，零真实环境。

## 提交

Conventional Commits，body 注 Why；一个提交只做一件事。
