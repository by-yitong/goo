#!/bin/sh
# 从源码构建并安装 Goo VS Code 扩展（Linux / macOS）
# 用法：在仓库根目录执行 ./install.sh
set -e
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) target=linux-x64 ;;
  Darwin-arm64) target=darwin-arm64 ;;
  *) echo "不支持的平台，请手动打包" >&2; exit 1 ;;
esac
mkdir -p vscode-goo/server bin
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o vscode-goo/server/goo ./cmd/goo
cd vscode-goo
npm install
version=$(node -p "require('./package.json').version")
npx @vscode/vsce package --target "$target" --out "../bin/goo-${version}-${target}.vsix"
cd ..
code --install-extension "bin/goo-${version}-${target}.vsix" --force
echo "安装完成，重启或重载 VS Code 窗口后生效。"
