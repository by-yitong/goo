# 为什么这个目录必须存在

`goo` 会把 JSON 运行时合成为一个虚拟包 `basic/internal/gooruntime`
（`internal/gooruntime/goo_runtime_gen.go` 只存在于 overlay 里，不会
落到源码目录）。`goo test` 会跑 `go vet`，而 vet 要 chdir 进这个包
的目录——目录不存在时 vet 直接报错：

```
basic/internal/gooruntime: .../vet: chdir .../internal/gooruntime: no such file or directory
```

所以这个目录必须真实存在，本文件只是占位（不会被编译，也不会被
`goo` 的 prune 清掉）。如果将来工具链修好 vet 对 overlay 包的处理，
这个目录和本文件都可以删掉。
