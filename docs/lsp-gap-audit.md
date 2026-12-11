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
| `textDocument/diagnostic` | ✅ | 只走 `publishDiagnostics` 推送、不广告 `diagnosticProvider`（与 gopls 一致；pull+push 并存会让 VS Code 每条诊断显示两遍，2026-12-11 修） |

## 缺口清单（gopls 有、goo 无）

2026-12-11 对齐轮次已补 1–5（连同 package/import 补全、上下文感知补全、标准库+依赖导入补全、标准库自动导入、结构片段），仅剩 6。

| # | 方法 | goo | 用户侧影响 |
|---|---|---|---|
| 1 | `textDocument/typeHierarchy`（`prepareTypeHierarchy` + `typeHierarchy/subtypes` + `typeHierarchy/supertypes`） | ✅ 2026-12-11 已补（`native_typehierarchy.go`；覆盖模块+已导入包命名类型，空接口不进 supertypes） | — |
| 2 | `textDocument/documentLink` | ✅ 2026-12-11 已补（`native_links.go`；import 路径跳包源码、注释 URL 可点击） | — |
| 3 | `textDocument/codeLens` | ✅ 2026-12-11 已补（`native_codelens.go` + 扩展 `goo.showReferences`/`goo.runTest` 命令；引用计数 + run test/benchmark/example/fuzz，无 debug lens） | — |
| 4 | `textDocument/prepareRename` | ✅ 2026-12-11 已补（与 rename 同一套可重命名检查） | — |
| 5 | `textDocument/semanticTokens/range` | ✅ 2026-12-11 已补 | — |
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
| `workspace/diagnostic` | `-32601` | gopls 未实现；goo 同样不实现（诊断只推送） |
| `textDocument/semanticTokens/full/delta` | `-32601` | gopls 与 goo 都不支持增量 token |

## 备注（小缺，不单独成项）

- `signatureHelp`：goo 缺 retrigger 字符 `)`；gopls 有。影响：输完右括号后签名提示不自动刷新，需重新触发。
- `completion`：goo 与 gopls 的 capabilities 均未广告 `resolveProvider`，但双方都有 `completionItem/resolve` 处理函数，行为一致。
- `textDocument/diagnostic`：gopls v0.24.0 的 `initialize` 不广告 `diagnosticProvider`（默认走 `publishDiagnostics` 推送），但方法本身已分发；goo 原先 pull + push 两侧都有，VS Code 把两份都显示、每条诊断出现两遍，2026-12-11 起与 gopls 一致只推送（pull handler 保留但不广告）。
- `selectionRange`：已实现，已知 `catch` 外层少一级，属实现内的小缺而非方法缺口。

## 推荐先补的前 3 个（按用户价值排）

1. **`textDocument/codeLens`**——引用计数是最常用的"这东西谁在用"入口，比进命令面板查引用快一个数量级；实现成本低（复用现成的 references 统计），每个函数头顶都看得见。
2. **`textDocument/typeHierarchy`**——接口是 goo/Go 代码组织的核心，`pub` 导出与接口实现关系密切；没有它，改接口只能全文搜实现，容易漏，属重构安全缺口。
3. **`textDocument/documentLink`**——成本最低（import 路径、URL 正则匹配即可），每天点 import 跳包能省不少手动操作；且是 gopls 用户习以为常的默认行为，缺了会觉得"跳转不完整"。
