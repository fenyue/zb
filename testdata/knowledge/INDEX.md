# 跨项目知识索引

> 本文件供检索未命中时兜底读取；新条目落盘时同步更新所属域。
> 条目行格式：`文件名.md — 一句话内容（验证年月）`
> 条目正文契约：H1 标题 + aliases 行 + 适用条件 + 验证环境与证据 + 结论/步骤 + 坑与修复。

## 交叉编译与构建（CMake / 工具链 / 导入库）
- windows-coff-import-library-generation.md — 自写 MSVC COFF 导入库（.lib）生成：成员布局、短导入对象与对拍方法（验证 2026-01）

## 语言与框架生态（Python / Go / Rust / C++）
- agent-script-vs-compiled-tools.md — Agent 场景脚本与编译工具选型：一次性探针用脚本、复用工具编译成单可执行文件（验证 2026-01）

## 示例领域（demo / sample）
- http-retry-backoff.md — HTTP 重试退避：指数退避、抖动、幂等键与重试预算（验证 2026-01）
- log-rotation.md — 日志轮转：按大小切分、保留窗口、压缩归档与崩溃恢复（验证 2026-01）

## 工具与平台特性（Windows / macOS / 数据分析）
- zcodecli-usage-db-analysis.md — 用量数据库字段口径、幻影峰值判别式与错误审查三层法（验证 2026-01）
