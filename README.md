# slackware-la

Slackware loongarch64 的构建与安装工具集，各块内容彼此独立、互不依赖：

| 目录 | 内容 | 语言 |
|-|-|-|
| `SAB/` | Slackware Auto Builder：跟随上游构建安装器 initrd 与 ISO，以及在容器里全量编译 slackwareloong64 包 | Shell + Go |
| `SAI/` | Slackware 自动安装器：单二进制，终端与网页双前端 | Go |
| `patches/` | 全仓补丁：`slackbuild/` 包构建补丁、`initrd/` 安装器 initrd 补丁、`linux/` 内核补丁 | Patch |
| `wiki/` | 设计与运维文档，从飞书知识库同步 | Markdown |

## SAB

两套东西放在一起：

- `sab --mkinitrd` 系列（`build.conf`、`targets.list`、`files/`）——拉上游 source 树，与 `manifest/upstream.sha256` 比对，解包官方 initrd、打补丁、覆盖文件、重打包，可选用 xorriso 塞回 ISO。入口是 `./sab --mkinitrd`，`--check` 只比对不构建，`--iso` 顺带出 ISO，`--only initrd` 单目标调试。
- `go/` 下的 `sab`（当前 0.5.40）——Go 实现的全量编译器：按依赖树对 `PKG_GROUPS` 排序多轮编译，用 `--bootstrap` 在容器内重编工具链并固化初始化镜像，`--docker` 走容器沙箱，`--deps` 建依赖库。

编译：

```sh
cd SAB/go
go generate ./...                                       # 把顶层 patches/linux/ 拷进嵌入目录
go build -o sab .                                        # 本机
CGO_ENABLED=0 GOOS=linux GOARCH=loong64 go build -o sab-loong64 .   # 龙芯
```

`--bootstrap` 需要 root 和可用的 dockerd；单包超时默认 1800 秒，自举阶段默认 7200 秒，可用 `build.conf` 的 `PKG_TIMEOUT` / `BOOT_TIMEOUT` 覆盖。

## SAI

Slackware loongarch64 自动安装器，无参数启动，终端（tcell）和网页（net/http）两个前端共用同一份全局 State，写操作先校验控制权。纯 Go、无 cgo。

```sh
cd SAI
make build     # 交叉编译到 loongarch64，产物 sai
make local     # 本机架构，开发调试用
```

## wiki

- `Slackware-loongarch64-自动编译流水线.md` —— SAB 的构建流程、坑与自举链
- `SAI-Slackware-自动安装器.md` —— SAI 的架构与安装流程
- `loongarch64-内核定制.md` —— 内核补丁与移植记录

每篇开头保留了飞书原文链接与同步日期，内容以飞书原文为准。

## 许可

GPL-2.0，见 `LICENSE`。
