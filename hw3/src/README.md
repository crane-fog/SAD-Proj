## Simple Ops

一个面向个人 Linux 主机的声明式运维控制台。

### 构建

需要 pnpm、go 环境

Windows 下构建 Windows 可执行文件：`./scripts/build_win.ps1`

Windows 下构建 Linux x64 可执行文件：`./scripts/build_linux.ps1`

脚本构建结果会输出在 `./bin` 目录下。

### 参数解释

`-data`：指定数据目录，默认为可执行文件所在目录下的 `data`

`-listen`：指定监听地址，默认 `127.0.0.1:8989`
