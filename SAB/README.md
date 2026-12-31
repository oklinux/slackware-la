# sai-build

跟随上游自动构建 Slackware loongarch 安装器 initrd 的流水线。

## 它做什么

1. 从上游拉文件（官方 source 树 + loong 二进制安装树）
2. 与基线 sha256 比对，报告 NEW / CHANGED / 未变
3. 解包官方 initrd.img，按仓库顶层 `patches/initrd/` 顺序打补丁，再用 `files/initrd/` 覆盖文件
4. 重新打包成 `out/initrd.img`
5. 回读产物，确认 inittab 已指向 `/sbin/rc.sai`、rc.sai 在位
6. 可选：用 xorriso 把新 initrd 塞回原 ISO

## 快速开始

```sh
cd /opt/sai-build
./sab --mkinitrd --check    # 只比对上游，不构建
./sab --mkinitrd            # 完整构建
./sab --mkinitrd --iso      # 顺便出 ISO（需在 build.conf 设 ISO_BASE）
```

单目标调试：

```sh
./sab --mkinitrd --only initrd          # 只处理 initrd
./sab --mkinitrd --only initrd --no-refresh   # 用缓存，不重新下载
```

## 目录

```
sab                   主程序（Go 单二进制，--mkinitrd/--saitest/--add/--mkiso…）
build.conf            源地址、STRICT、ISO_BASE 等
targets.list          要跟随的上游文件清单
manifest/upstream.sha256   基线，只在人工确认后刷新
../patches/initrd/*.patch  按文件名排序应用，先 dry-run 预检
files/initrd/              整文件投放，patch 之后覆盖
upstream/                  上游缓存
stage/                     解包组装区，失败时保留
out/                       产物与 REPORT.txt
log/run.log                全量执行日志
log/err.log                仅错误
deploy/                    systemd unit 与 timer
```

## 加一个补丁

1. 从 `upstream/initrd/initrd.img` 解包：`sab --mkinitrd --only initrd --no-refresh` 跑一遍后看 `stage/initrd`（程序内置 cpio 解包）
2. 在 `/tmp/x` 里改，`diff -U2` 生成补丁，路径前保留 `a/` `b/`
3. 存为 `../patches/initrd/00N-说明.patch`
4. `./sab --mkinitrd --only initrd --no-refresh` 验证

补丁预检失败会整体 FAIL 并保留 stage，不会自动跳过或模糊匹配。上游变了以后补丁错位，这里是最早暴露的地方。

## 新增整文件

放 `files/initrd/<目标路径>`，构建时原样覆盖进去。适合 rc.sai 这类新增脚本。

## 日志

- `log/run.log`：每行 `[时间] [阶段] [内容]`
- `log/err.log`：只写错误
- `log/target/`：预留单目标日志
- `out/REPORT.txt`：本次上游 sha 与产物 md5

每阶段结束打一行 `RESULT <阶段> OK|FAIL rc=<码> 耗时=<秒>`，可直接 grep。

## 后台运行

```sh
install -d /var/log/sai-build
cp deploy/sai-build.service /etc/systemd/system/
cp deploy/sai-build.timer   /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now sai-build.timer
systemctl list-timers sai-build.timer
```

手动触发一次：`systemctl start sai-build.service`

脚本自带 flock，timer 与手工同时跑不会叠。

## 退出码

| 码 | 含义 |
|---|---|
| 0 | 全部成功 |
| 10 | 上游有变化（--check/--strict 下停止） |
| 20 | 有失败，看 log/err.log |

## 前提

- `curl`、`xz`、`patch`（cpio 打包/解包、sha256、单实例锁都在 `sab` 里，不再依赖 `cpio`/`sha256sum`/`flock`/`python3`）
- 可选：`xorriso`（要出 ISO 才需要）
- 目标机需能访问 `mirrors.nju.edu.cn`

## 已知边界

- loong 镜像站没有源码树，只有二进制安装树；initrd 骨架只能从官方 `slackware64-current/source/installer/` 拿
- 用骨架重建只能得到不含完整工具链的 initrd，所以默认以官方 `initrd.img` 产物为基线改
- ISO 组装依赖原始 ISO 存在且路径写在 `ISO_BASE`

---

# 全量编译源码树

`--mkinitrd` 管定制 initrd，主程序本体管把 Slackware 源码树整棵编出来。

## 用法

```sh
./sab --sync                     # 先同步源码树（rsync，按组）
./sab --list                     # 看会编哪些包
./sab --group a --add attr       # 单包验证
./sab                            # 全量，多轮迭代
./sab --install                  # 编完立刻装进 SYSROOT
./sab --reset                    # 清状态和产物重来
```

## 它是怎么编的

对每个包目录执行它自己的 `<pkg>.SlackBuild`，环境：

```
TMP=work/tmp/<pkg>  OUTPUT=out/packages  ARCH=loongarch64
BUILD=1  TAG=""  PKGTYPE=txz  MAKEFLAGS=-j<nproc>
```

产物落在 `out/packages/*.txz`，就是 install tree 的输入。

## 两个架构相关的坑，脚本已经处理

1. **三元组**：SlackBuild 常写 `--host=$ARCH-slackware-linux`，`ARCH=loong64` 会让 `config.sub` 报 `machine not recognized`。所以编译时用 `ARCH=loongarch64`，产物名再统一换成 `-loong64-` 后缀（`PKG_ARCH`）。

2. **老包不认 loongarch64**：attr 2.6.0 这类旧包的 `config.sub` 早于龙芯支持。构建前用 `/usr/share/automake-*/config.sub` 覆盖包内旧版本，前提是系统那份认 `loongarch64-slackware-linux`。

## 顺序与多轮

组顺序 `a ap d e f k l n t tcl x xap`，组内按目录名。单遍必然编不全，脚本按轮推进：本轮有成功就再来一轮，只重试失败的，直到全绿或一轮毫无进展。

报错分两类处理。日志里能抽出缺失依赖（`cannot find -lX`、`fatal error: X: No such file`、`ModuleNotFoundError`、`command not found`、pkg-config 找不到）时，先把依赖落到本地包名，就地编出来装好，再重试当前包，最多往下两层；这类失败不跳过，留给后面的轮次。日志里没有依赖线索的，记进 `out/SKIPPED.txt` 并把该包标成 `SKIP`，后面的轮次不再重试，整轮继续往下跑。

全量编译默认**只编不装**：产物落在 out/packages，根里保持干净。后序包真正缺某个库或工具、重试时，才把这个依赖装进根里（`ensureInstalled`），装完再试一次。要回到编完即装，加 `--install`，这样后序包直接拿前序装好的库：

```sh
SYSROOT=/srv/sysroot ./sab --install
```

`SYSROOT` 需先有一个可用的种子系统（现有 Slackware 或官方 loong 包的解包结果），否则 glibc、gcc 这类基础包没有编译环境。

## 状态与日志

- `out/.state`：每包 `OK` / `FAIL`，断点续编
- `log/pkg/<pkg>.log`：单包完整输出
- `log/compile.log`：总流程与每轮统计
- `out/FAILED.txt`：失败清单 + 产物列表
- `out/SKIPPED.txt`：非依赖类报错被跳过的包，一行一个

## 前提

必须在 Slackware 宿主机上跑，需要 `makepkg`、`installpkg`、`lzip`、`gcc`、`make`。非 Slackware 机器只能验证到 `make`，最后一步会因缺 `makepkg` 失败（退出 127）。

---

# 不污染宿主的做法：chroot 沙箱

`--chroot` 把每个 SlackBuild 关进一个独立根里跑，宿主机只多一个目录，删掉就干净。

```sh
sudo ./sab --mkimage --full                  # 造沙箱根 /srv/sysroot（rsync 官方包 + installpkg 解包）
sudo SYSROOT=/srv/sysroot ./sab --chroot --group a
```

`--mkimage` 从官方 loong 二进制树 rsync 下 a / d / l / ap / tcl 五组包，用 Go 版 installpkg 解成一个可用的种子系统，再补 `/bin/sh`、跑 `ldconfig`、自检 gcc/make/makepkg/lzip。

构建只认 Go 配方（`go/sb_recipes_gen.go`，由 `buildllvm/sb2go` 从签到树的 SlackBuild 解析出 configure/cmake/meson 参数、变量表和补丁清单生成）。SlackBuild 脚本本身不参与编译：全量编译、`--buildllvm`/`--buildgcc` 工具链编译走的是同一个 `buildrecipe.go`。

`--chroot` 做的事：

1. `mount --bind $PWD /srv/sysroot/__sai`，源码、work、out 在沙箱里照常可见
2. bind `/proc /sys /dev /dev/pts`
3. 每个包用 `env -i ... chroot $SYSROOT /bin/sab --run-recipe <包名> --root /__sai` 执行（跑 Go 配方：参数、补丁、make 命令都在配方里，不读 SlackBuild，也不经 bash）
4. 编完 `chroot $SYSROOT /bin/sab --upgradepkg` 装进沙箱本身，下一包的依赖直接从沙箱拿
5. 退出时 `trap` 逆序 umount

宿主只被读：源码树、日志目录。所有写入都发生在 `$SYSROOT` 里。

## 为什么不用 Docker / LXC

| | 宿主增量 | 依赖 | 适合 |
|---|---|---|---|
| chroot | 一个目录 | 无，pkgtools 自带 | 本场景最优 |
| LXC | 守护进程 + cgroup + 网络配置 | 要在 Slackware 上自己编 | 需要独立 PID/net namespace |
| Docker | dockerd 常驻 + /var/lib/docker + iptables | 要编 docker，还得有 overlayfs/cgroup v2 | 要镜像分发才有价值 |

编译沙箱不需要独立内核视图，也不需要镜像分发，chroot 已经够。唯一缺的是 PID namespace（编译脚本不太可能杀掉宿主进程），真在意就上 LXC。

## 注意

- 种子阶段先跳过 doinst.sh（那时根里还没有 `/bin/sh`），装完再补 `/bin/sh` 和 `ldconfig`；之后装包都由 `sab --upgradepkg` 按 FILE LIST 做文件级替换，doinst.sh 交给同一个 Go 解释器执行。个别包缺符号链接时按自检输出补装。
- `fix_triplets()` 优先用 `$SYSROOT/usr/share/automake-*/config.sub`，保证修补和编译环境同源。
