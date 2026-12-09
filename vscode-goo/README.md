# Goo for VS Code

Go 语法增强：命名参数、Json、尾随块、中文 pub 函数、catch/yield 和 ?。

Windows x64 扩展包内置 Goo 服务程序。安装 Go 1.27+ 与 gopls 后打开 .goo 文件即可启用。

中文补全支持全拼、首字母、混合输入和多音字。输入 hzxt、huizhixiantiao 或 huizhixt，可以补全 绘制线条；插入的是中文名称。

含 .goo 的模块中，普通 .go 自动使用 Goo 的官方 gopls 适配服务，支持 Go/Goo 双向跳转；状态栏显示 Go (Goo project)。纯 Go 模块继续使用原有 Go 扩展。编辑和运行不在项目目录创建生成源码。可通过 goo.serverPath 指定 Goo 程序，通过 goo.goplsPath 指定 gopls。
