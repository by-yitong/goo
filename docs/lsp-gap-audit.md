# goo 原生 LSP 与 gopls 能力缺口审计

- 审计日期：2026-12-10
- goo 侧：HEAD `597b5bf`（审计开始时为 `3e40290`，期间另一轮提交并入，注册表无变化）
- gopls 侧：`golang.org/x/tools/gopls v0.24.0`（`~/go/bin/gopls`），以真实 `initialize` 握手 + 方法探测为准
- 方法：读 `internal/lsp/native.go`（`nativeHandlers` 注册表 + `nativeCapabilities()`）；
  对 gopls 发 `initialize`（空 client caps 与全量 client caps 各一次）并逐方法探测：
  `-32601` = 未实现；进入分发后报错（如 `no views`）= 方法已实现。
- 结论：gopls 支持的方法中，goo 缺 5 项（含 2 项部分实现可算缺口）；另有 7 项 gopls 自己也不支持，不算缺口。

## 已实现（与 gopls 对齐）

| 方法 | goo | 说明 |
|---|---|---|
| `textDocument/completion` | ✅ | 触发符 `.` `(`（gopls 只有 `.`）；含 `.var` 后缀补全、`fmt.` 补全 |
| `completionItem/resolve` | ✅ | 处理函数在册；与 gopls 一致，capabilities 未广告 `resolveProvider` |
| `textDocument/hover` | ✅ | 含 Go 包符号悬停与 catch 变量 |
| `textDocument/definition` | ✅ | 含跨包跳转、方法链 |
| `textDocument/typeDefinition` | ✅ | |
| `textDocument/implementation` | ✅ | |
| `textDocument/references` | ✅ | |
| `textDocument/rename` | ✅ 部分 | 重命名本身已实现；缺 `prepareRename`（见缺口） |
| `textDocument/documentHighlight` | ✅ | |
| `textDocument/documentSymbol` | ✅ | |
| `workspace/symbol` | ✅ | |
| `textDocument/codeAction` | ✅ 部分 | 只提供 `quickfix` + `source.organizeImports`（见缺口） |
| `textDocument/formatting` | ✅ | 整文档格式化（`server.go` 特判，非 `registerNative`）；保存自动格式化由扩展侧接 |
| `textDocument/semanticTokens/full` | ✅ 部分 | 仅 full，无 range/delta（见缺口） |
| `textDocument/inlayHint` | ✅ | 无 resolve，与 gopls 一致 |
| `textDocument/signatureHelp` | ✅ | 触发符 `(` `,`；缺 retrigger `)`（小缺，见备注） |
| `textDocument/foldingRange` | ✅ | |
| `textDocument/selectionRange` | ✅ | 已知小缺：catch 外层少一级（待修） |
| `textDocument/prepareCallHierarchy` | ✅ | |
| `callHierarchy/incomingCalls` | ✅ | |
| `callHierarchy/outgoingCalls` | ✅ | |
| `textDocument/diagnostic` | ✅ | pull 诊断（`interFileDependencies: true`，无 workspace 诊断）；另有 `publishDiagnostics` 推送 |

## 缺口清单（gopls 有、goo 无）

| # | 方法 | goo | 用户侧影响 |
|---|---|---|---|
| 1 | `textDocument/typeHierarchy`（`prepareTypeHierarchy` + `typeHierarchy/subtypes` + `typeHierarchy/supertypes`） | ❌ 无 | 对接口/结构体按 F12 只能跳定义，看不到"谁实现了这个接口 / 这个类型继承了谁"；重构接口时只能靠全文搜索找实现 |
| 2 | `textDocument/documentLink` | ❌ 无 | import 路径、注释里的 URL 不可点击跳转；只能手动复制路径打开 |
| 3 | `textDocument/codeLens` | ❌ 无 | 函数/方法上方不显示"引用次数"、测试入口等行内透镜；想看谁在用某个函数只能手动查引用 |
| 4 | `textDocument/prepareRename` | ❌ 无（rename 本身有） | 重命名前 VS Code 不会先校验光标处是否可重命名、也给不出默认新名字；F2 直接弹框，非法位置要等服务端报错才知道 |
| 5 | `textDocument/semanticTokens/range` | ❌ 无（仅 full） | 大文件滚动/编辑时语义高亮只能整文档重算，着色更新慢、偶有闪烁；小文件无感知 |
| 6 | `workspace/executeCommand`（gopls.* 命令族，如 `gopls.add_test` / `gopls.extract` / `gopls.generate` 等） | ❌ 无 | 没有"生成测试"、"提取函数"、"生成方法存根"这类一键重构命令；只能手写 |

## gopls 自己也不支持——不算缺口

| 方法 | 探测结果 | 备注 |
|---|---|---|
| `textDocument/declaration` | `-32601` | Go 没有独立的声明概念，gopls 与 goo 都不实现 |
| `textDocument/rangeFormatting` | `-32601` | gopls 未实现；goo 的 `unhandledReply` 会回空数组兜底 |
| `textDocument/onTypeFormatting` | `-32601` | gopls 未实现（敲 `}` 不自动缩进调整） |
| `textDocument/moniker` | `-32601` | gopls 未实现 |
| `textDocument/linkedEditingRange` | `-32601` | gopls 未实现（改开标签不同步改闭标签） |
| `textDocument/documentColor` | `-32601` | gopls 未实现（颜色常量无色块预览） |
| `workspace/diagnostic` | `-32601` | gopls 未实现；goo 的 `diagnosticProvider` 同样 `workspaceDiagnostics: false` |
| `textDocument/semanticTokens/full/delta` | `-32601` | gopls 与 goo 都不支持增量 token |

## 备注（小缺，不单独成项）

- `signatureHelp`：goo 缺 retrigger 字符 `)`；gopls 有。影响：输完右括号后签名提示不自动刷新，需重新触发。
- `completion`：goo 与 gopls 的 capabilities 均未广告 `resolveProvider`，但双方都有 `completionItem/resolve` 处理函数，行为一致。
- `textDocument/diagnostic`：gopls v0.24.0 的 `initialize` 不广告 `diagnosticProvider`（默认走 `publishDiagnostics` 推送），但方法本身已分发；goo 两侧都有（pull + push），此处 goo 反而更全。
- `selectionRange`：已实现，已知 `catch` 外层少一级，属实现内的小缺而非方法缺口。

## 推荐先补的前 3 个（按用户价值排）

1. **`textDocument/codeLens`**——引用计数是最常用的"这东西谁在用"入口，比进命令面板查引用快一个数量级；实现成本低（复用现成的 references 统计），每个函数头顶都看得见。
2. **`textDocument/typeHierarchy`**——接口是 goo/Go 代码组织的核心，`pub` 导出与接口实现关系密切；没有它，改接口只能全文搜实现，容易漏，属重构安全缺口。
3. **`textDocument/documentLink`**——成本最低（import 路径、URL 正则匹配即可），每天点 import 跳包能省不少手动操作；且是 gopls 用户习以为常的默认行为，缺了会觉得"跳转不完整"。
