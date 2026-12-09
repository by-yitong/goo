# Goo

Goo 是基于 Go 1.27 的语言增强项目。增强文件使用 .goo，可与普通 Go 文件同包使用，在内部转换为标准 Go，再调用原生工具链，转换结果保存在系统缓存，源码目录不产生生成文件。当前版本为 0.2.2 开发版。

## 构建

~~~sh
go build -o bin/goo.exe ./cmd/goo
./bin/goo.exe version
cd examples/basic
../../bin/goo.exe run .
~~~

命令：goo run、build、test 接受 Go 命令参数；goo check 执行转换与类型检查；goo gen 将标准 Go 转换结果写入系统缓存；goo fmt 格式化源文件；goo lsp 启动官方 gopls 适配层。使用前需安装 Go 1.27 和 gopls。

## 已接入的语法

~~~go
pub func 绘制线条(x int, y int, {width int = 1, color string = "black"}) {}
绘制线条(10, 20, color: "red")

Column() { Text("hello") }
f := () { println("goo") }

data := {"name": "goo", "tags": ["go", "ui"], "extra": null}

res := 获取数据()? // 所在函数必须以 error 作为最后返回值
res := 获取数据() catch (err) {
    if 可以恢复(err) { yield 备用数据() }
    return "", err
}
~~~

中文函数默认包内可见，pub func 公开；普通 Go 大写导出规则保持。公开中文名称在生成代码里使用 Goo_ 前缀，编辑器和 Goo 源码保持原名。

import . "path" 支持直接访问公开符号，也保留包名限定访问。包名以实际 package 声明为准。

catch 是内联错误块，return 返回所在函数；yield 提供替代成功结果；? 将错误直接返回所在函数。不使用具有特殊返回语义的 .Catch 回调。

Json 支持全部 JSON 值域、嵌套索引、缺失与 null 区分；标量转换使用 AsString、AsBool、Int64 等显式方法。

## 编辑器

Windows x64 扩展包位于 bin/goo-0.2.2-win32-x64.vsix，内置 Goo 服务程序。通过 VS Code 的“从 VSIX 安装”安装；系统需已有 Go 1.27+ 和 gopls。可使用 goo.serverPath、goo.goplsPath 指定程序路径。含有 .goo 的模块中，.go 文件自动使用 Goo 的官方 gopls 适配服务，以支持双向跳转；纯 Go 模块继续使用原有 Go 扩展。

中文补全支持全拼 huizhixiantiao、首字母 hzxt、混合 huizhixt 和直接中文 绘制，候选与插入文本均为 绘制线条。支持局部符号、包成员、方法与命名参数，按作用域及公开规则筛选，支持多音字。拼音候选独立于 gopls 的拉丁前缀过滤，再与普通 Go 补全合并。

补全支持 `package`、`func`、`string`、`return` 等 Go 关键字、内置类型与函数；从原始源码位置生成候选，因此空文件和输入中的不完整代码也能提示。`.go` 和 `.goo` 均支持本地包成员与自动 import，并遵循包别名、局部变量遮蔽和公开规则。

编辑分析采用可取消的后台任务，连续输入会合并分析；新建空文件和未完成 package 声明时，LSP 安全返回空的语义结果。分析完成后自动恢复跳转、符号和语义高亮。

编辑器单词规则显式启用 Unicode，Go 关键字、中文标识符和拼音前缀均可参与自动补全。`cd vscode-goo && npm run test:editor` 使用本机 VS Code 启动独立测试窗口，验证补全弹窗、悬浮、符号与跨包跳转；可通过 `VSCODE_EXECUTABLE` 指定 VS Code 程序。测试使用独立临时工作区和配置，不修改当前项目或用户设置。

扩展源码位于 vscode-goo；运行 npm ci、npm run compile 可编译。打包前将 bin/goo.exe 放入 vscode-goo/server/goo.exe，再运行 npm run package。

## 验证范围与限制

- go test ./...、go vet ./... 和 Windows 可执行文件构建已通过。
- 标准库 6,828 份有效源码通过解析兼容检查；此检查不代表所有 Go 程序的语义兼容已被证明。
- 运行测试覆盖命名参数、默认值声明作用域、泛型参数顺序、尾随块、匿名函数、JSON、中文公开函数与方法、双模式点导入、catch/yield、? 及常见求值顺序。
- 真实 gopls 集成测试覆盖定义跳转、本包及跨包中文重命名、悬浮、引用、文档符号、语义高亮、普通 Go 补全和拼音补全。另有空文件到有效包的恢复、基础关键字、本地包自动导入、Go/Goo 混合调用、请求取消、快速连续编辑、旧版本请求失效、残缺源码、可见性、命名参数与导入编辑映射测试。
- goo fmt 使用 Go 官方排版器配合增强语法还原，已验证幂等性、注释、构建标记和公开方法。
- 分析会取消过期任务，并在生成代码稳定时停止，但仍会加载整个模块；大型项目的编辑延迟还需优化。
- 穿过生成控制流的复杂重构会返回明确错误，避免将生成代码写入 Goo 源文件；不能据此声称所有 gopls 重构都已完整支持。
- 增强语法的所有组合尚未穷尽验证，尤其是 switch/select/for 子句与错误传播的复杂组合。生产使用前应增加目标项目回归测试。
- 运行、构建和测试使用系统缓存中的 Go overlay；LSP 通过私有内存文档提供完整模块，不向源码目录写入生成文件或运行时。旧版带 Goo 标记的生成文件会自动清理，用户文件不会覆盖。
- 转换后的虚拟路径仅用于内部工具链，定义、引用、重命名和诊断映射回原始 .goo；普通 .go 保持原始坐标。Windows 盘符大小写和 URI 转义差异统一识别。
- 已验证纯 Go、Go/Goo 混合包、跨包跳转、中文重命名、go:embed、相对路径读取和程序参数；没有穷尽验证多模块工作区、cgo 和全部第三方构建工具的组合。
