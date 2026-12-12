# 从源码构建并安装 Goo VS Code 扩展（Windows）
# 用法：在仓库根目录执行 .\install.ps1
$ErrorActionPreference = "Stop"
New-Item -ItemType Directory -Force vscode-goo\server, bin | Out-Null
go build -trimpath -ldflags="-s -w" -o vscode-goo\server\goo.exe .\cmd\goo
Push-Location vscode-goo
try {
    npm install
    $version = node -p "require('./package.json').version"
    npx @vscode/vsce package --target win32-x64 --allow-missing-repository --skip-license --out "../bin/goo-$version-win32-x64.vsix"
} finally {
    Pop-Location
}
code --install-extension "bin\goo-$version-win32-x64.vsix" --force
Write-Host "安装完成，重启或重载 VS Code 窗口后生效。"
