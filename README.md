# Goo

Goo 是 Go 的语法增强语言：保留完整 Go 语法和工具链，只补上 Go 一直缺的几样东西——命名参数、尾随块、lambda、Json 字面量、错误处理语法糖、中文标识符与拼音补全。

`.goo` 文件在内部转换为标准 Go 再交给原生工具链，转换结果放在系统缓存里，源码目录不产生生成文件。`.goo` 和普通 `.go` 文件可以在同一个包里混用。

```go
package main

import "fmt"
import "errors"

pub func 绘制线条(x int, y int, {width int = 1, color string = "black"}) {
    fmt.Printf("(%d,%d) width=%d color=%s\n", x, y, width, color)
}

func 获取数据(ok bool) (string, error) {
    if !ok { return "", errors.New("请求失败") }
    return "实时数据", nil
}

func 演示() (string, error) {
    res := 获取数据(false) catch (err) {
        fmt.Println(err)
        backup := 获取数据(true)?
        yield backup
    }
    return res, nil
}

func main() {
    绘制线条(10, 20, color: "red")          // 命名参数，带默认值
    data := {"name": "goo", "tags": ["go", "ui"], "extra": null}
    fmt.Println(data["name"], data["tags"][0])
    value, err := 演示()
    fmt.Println(value, err)
}
```

## 安装

需要先装 [Go 1.27+](https://go.dev/dl/)（编译和编辑器分析都要用）。

### VS Code 扩展（推荐）

到 [Releases](https://github.com/by-yitong/goo/releases) 下载对应平台的 `.vsix`（Windows 选 `win32-x64`，Linux 选 `linux-x64`，Apple Silicon 选 `darwin-arm64`），然后任选一种方式安装：

- VS Code 里打开扩展面板，右上角 `...` →「从 VSIX 安装」
- 或命令行：`code --install-extension goo-0.2.2-win32-x64.vsix`

扩展内置 goo 语言服务（原生 LSP，不依赖 gopls），装完重载窗口即可。`.goo` 文件由 Goo 扩展处理，`.go` 文件继续用官方 Go 扩展，互不干扰。

### 从源码安装

```powershell
git clone https://github.com/by-yitong/goo
cd goo
.\install.ps1        # Windows
```

```sh
git clone https://github.com/by-yitong/goo
cd goo
./install.sh         # Linux / macOS
```

脚本会构建语言服务、打包扩展并自动安装（需要 Node.js 和 VS Code 的 `code` 命令）。

### 只装命令行

```sh
go build -o bin/goo ./cmd/goo
./bin/goo version
cd examples/basic
../../bin/goo run .
```

命令：`goo run`、`build`、`test` 接受 Go 命令参数；`goo check` 转换并类型检查；`goo fmt` 格式化源文件；`goo lsp` 启动语言服务。

## 语法一览

### 命名参数与默认值

参数组写在 `{}` 里，调用时用 `名字: 值`，可以省略有默认值的参数：

```go
pub func 绘制线条(x int, y int, {width int = 1, color string = "black"}) {}
绘制线条(10, 20)
绘制线条(10, 20, color: "red")
```

### 尾随块与 lambda

函数最后一个参数是函数类型时，可以把块写在调用后面；匿名函数不用写 `func`：

```go
func Column(content func()) { content() }

Column() {
    fmt.Println("尾随块")
}
task := () { fmt.Println("匿名函数") }
task()
```

### Json 字面量

直接写 JSON 形态的字面量，嵌套索引、区分「键不存在」和 `null`，标量用 `AsString`、`AsBool`、`Int64` 等方法显式转换：

```go
data := {"name": "goo", "tags": ["go", "ui"], "extra": null}
fmt.Println(data["name"], data["tags"][0])
```

### 错误处理

`?` 直接把错误返回给调用方；`catch` 是内联错误块，`yield` 提供替代结果，`return` 返回所在函数：

```go
res := 获取数据()?

res := 获取数据() catch (err) {
    if 可以恢复(err) { yield 备用数据() }
    return "", err
}
```

### 中文标识符与 pub

中文函数默认包内可见，`pub` 公开（`pub func` / `pub type` / `pub var` / `pub const`，结构体字段单独标 `pub` 才导出）。普通 Go 的大写导出规则保持不变。公开的中文名在生成代码里带 `Goo_` 前缀，源码和编辑器里始终是原名。

结构体声明可以简写：

```go
struct Name {
    Nick string `json:"nick"`
}
```

点导入 `import . "path"` 可以直接用包里的公开符号，也保留包名限定访问。

## 编辑器功能

原生 LSP，与 gopls 对齐的日常体验：

- **补全**：包成员、方法、命名参数、关键字、内置函数；函数补全自动带 `()` 并弹参数提示；未导入的标准库/依赖包自动加 import，多个 import 合并成分组块
- **中文拼音补全**：`hzxt`、`huizhixt`、全拼或直接打中文都能补出 `绘制线条`
- **package / import 补全**：文件顶部补 `package <目录名>`，`im` / `ims` 导入片段，导入路径覆盖标准库和已下载依赖
- **结构体标签补全**：字段后打反引号，按字段名生成 `json:"nick"`、`json:"user_name"` 等
- **粘贴 JSON 转结构体**：顶层空白处粘贴 JSON 自动转成结构体；选中 JSON 时快速修复里也有「JSON 转为结构体」
- **JSON 展开/收缩**：光标放在 Json 字面量里，快速修复可展开为多行或收缩为一行
- **`.var` / `.catch` 后缀补全**：`http.Get("").var` 展开多返回值声明，`.catch` 展开错误处理块
- **返回值自动加括号**：`func f() string` 后打逗号自动变 `(string,)`
- 悬停、跳转定义、引用、重命名、语义高亮、inlay hint、签名提示、code lens（引用计数、run test）、type hierarchy、document link、保存自动格式化与 organize imports

## 说明

- 当前版本 0.2.2，开发中，语法和行为可能调整
- `.goo` 是主代码、`.go` 是普通 Go 文件时体验最完整；不要在 `.go` 文件里引用 `.goo` 包（Go 扩展不认识）
- 编辑器分析需要系统 PATH 里有 `go`

## 许可证

[MIT](LICENSE)
