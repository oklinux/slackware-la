> 飞书知识库同步副本，原文：https://my.feishu.cn/wiki/UT2ywKCz8in0nMkzHiIcU7P6nmc
> 同步时间：2026-12-08，内容以飞书原文为准。

<title>Slackware loongarch64 自动编译流水线</title>

从《SAI Slackware 自动安装器设计》拆出的编译侧内容：跟随上游源码树的构建流水线，以及在 g3 上跑通的全量编译。安装器本体与验证环境见 SAI 文档，内核定制单独成篇。

# 构建流水线

目标是一条命令从上游同步到 ISO 产物，可无人值守后台跑，上游变更时不静默失败。前提是一个实测事实：loong 镜像站不提供源码树，slackwareloong64-current 下只有 kernels、EFI、slackware64 这些二进制目录；完整 source 树只在官方的 slackware64-current 里，initrd 的骨架源码是 source/installer/sources/initrd/skeleton_initrd.tar.gz。所以流水线必须分两路。

| 来源 | 取得内容 | 处理 |
|-|-|-|
| 官方 source 树 | skeleton_initrd.tar.gz、通用包 SlackBuild | 解包、打补丁、重打包 |
| loong 二进制树 | kernels/、EFI/、slackware64/\*.txz | rsync 跟随并校验，不打补丁 |

## 目录

```text
sai-build/
├── build.sh
├── build.conf              # 源地址、strict 开关、产物目录
├── manifest/
│   ├── upstream.sha256     # 每个上游文件的基线
│   └── targets.list        # 要构建/跟随的清单
├── patches/initrd/
│   ├── 001-inittab-sai.patch
│   └── 002-rc-s-hook.patch
├── files/                  # 整文件投放，不走 patch
│   ├── sbin/rc.sai
│   └── sbin/sai
├── upstream/               # 上游缓存
├── stage/                  # 解包组装区，失败保留
├── out/                    # 产物
└── log/
```

## 主流程

1. flock 单实例锁，已有实例在跑则直接退出并记一行日志。
2. sync：按 targets.list 拉官方 source 与 loong 二进制树到 upstream/。
3. verify：与 manifest/upstream.sha256 比对，变化的文件记 CHANGED；strict 模式直接停。
4. stage：解包骨架到 stage/initrd，按序号应用 patches/initrd 下的补丁，再用 files/ 整文件覆盖 rc.sai 与 sai 二进制。
5. pack：find . | cpio -o -H newc | xz -9 生成 initrd.img。
6. assemble：xorriso 重制 ISO，替换 isolinux/initrd.img，改写 EFI/BOOT/grub.cfg 菜单。
7. verify：回读产物，确认 inittab 已指向 /sbin/rc.sai、sai 在位、initrd 能正常解包。
8. report：输出摘要与产物 md5，落 out/。

## 补丁与文件

- 补丁放 patches/<目标>/NNN-名称.patch，按文件名排序应用。
- 应用前一律 patch -p1 --forward --dry-run 预检，禁用 fuzz，不用 --force。
- 预检失败即整个目标 FAIL，stage 原样保留供 diff，不自动跳过、不自动模糊匹配。补丁错位是上游漂移最早暴露的地方，压过去等于掩盖问题。
- 整文件新增或覆盖放 files/<目标>/ 下，执行顺序排在 patch 之后，避免两者互相踩。

## 日志

三个去处，不并成一个：

- run.log：全量 stdout，每行带 [时间] [阶段] [目标] 前缀，供回看。
- err.log：只收 stderr 与失败摘要，供告警侧直接 grep。
- log/target/<目标>.log：单目标独立日志，失败时追加最后 40 行与 stage 路径。

每阶段结束打一行机器可读结果：RESULT 目标 OK|FAIL rc=码 耗时=秒，便于外部分析与画趋势。

## 后台运行

```ini
[Service]
Type=oneshot
ExecStart=/opt/sai-build/build.sh --auto
StandardOutput=append:/var/log/sai-build/run.log
StandardError=append:/var/log/sai-build/err.log
TimeoutStartSec=0
```

用 systemd 而不用 nohup：oneshot 配 timer 每日跑一次，TimeoutStartSec=0 允许长时间构建，stdout 与 stderr 直接 append 到文件，异常退出由 systemd 留痕。

## 漂移处理

- upstream.sha256 记录每个拉取文件的基线，上游变化只记 CHANGED，不中止正常构建。
- 基线只能人工 --update-baseline 刷新。上游静默更新后补丁错位，比构建直接失败更难查。
- 退出码约定：0 全绿，10 有变更但构建成功，20 有失败。timer 侧按退出码决定是否告警。

# 全量编译

第 15 节的 build.sh 只负责重打包定制的 initrd。compile.sh 是另一条线：直接从 Slackware 官方 source 树，把每个包自己的 SlackBuild 跑一遍，产出整套 txz。这两件事互不替代——initrd 定制跟二进制，全系统编译跟源码。

## 调用方式

```sh
./compile.sh --sync              # 只同步源码树
./compile.sh --list              # 列出将编译的包
./compile.sh --group a --only bash   # 单包试
./compile.sh                     # 全量，多轮迭代
./compile.sh --chroot            # 在 SYSROOT 里编
./compile.sh --docker            # 在容器里编
./compile.sh --reset             # 清状态和产物重来
```

对每个包目录执行它自己的 `<pkg>.SlackBuild`，环境为 `TMP` 指向 `work/tmp/<pkg>`、`OUTPUT` 指向 `out/packages`、`ARCH=loongarch64`、`BUILD=1`、`TAG` 空、`PKGTYPE=txz`、`MAKEFLAGS=-j32`。状态写 `out/.state`，断点续编；每包日志在 `log/pkg/<pkg>.log`。

## 两种沙箱

宿主要保持干净，编译不能直接落在 g3 上。两条路径共用同一份 rootfs，区别只在隔离方式和运行开销。

| 维度 | chroot | Docker |
|-|-|-|
| 宿主增量 | 一个目录 /srv/sysroot | dockerd 常驻 + /var/lib/docker |
| 隔离 | 仅文件系统 | PID、网络、挂载全隔离 |
| 启动开销 | 0 | 一次容器常驻，编译期零开销 |
| 依赖 | Slackware 自带 pkgtools | 需要 loongarch64 的 docker 运行时 |
| 可复现 | 目录状态即环境 | 镜像 + tag，可回滚 |

chroot 的做法是 `mount --bind` 把源码树挂进 `/srv/sysroot/__sai`，再 bind /proc /sys /dev /dev/pts，用 `env -i ... chroot` 执行 SlackBuild，退出时 trap 逆序 umount。

Docker 的做法是把同一份 rootfs 通过 `docker import` 变成镜像，起一个 `/bin/sleep infinity` 的常驻容器，源码树挂到 `/__sai`，每个包用 `docker exec` 执行。编完立刻在容器内 `installpkg`，后续包直接拿到依赖。

## 沙箱根从哪来

`setup-sysroot.sh` 从官方 loong 二进制树 rsync 六个组（a ap d e l n）的 txz，用 `installpkg --root` 解成可用系统，再补 `/bin/sh`、跑 `ldconfig`、自检 gcc/make/makepkg/lzip。实测约 965 个包、11 GB，其中 d 组给了工具链，n 组给了 openssl 和 gnutls，少了 n 组会有大批包卡在 libcrypto。

## 实测结果

g3（Slackware 15.0+ / loongarch64 / 32 核 63 GB）上的成绩演进。前两行是早期只跑 a 组的试点，后四行是 1150 包全量：

| 轮次 | 成功 | 失败 | 说明 |
|-|-|-|-|
| 第一轮（a 组 129 包） | 85 | 44 | 种子系统不完整、config.sub 未修补 |
| 补 n 组后 | 105 | 24 | openssl、libgcrypt 到位 |
| 全量第 1 轮 | 701 | 446 | 1150 包全量；容器无 privileged，python 包 unshare 全挂 |
| 开 privileged 后 | 711 | 437 | ccache 等由 FAIL 转 OK；deps.tsv 膨胀到 20 GB 导致流水线卡死 |
| 工具链修补后 | 755 | 395 | setuptools/meson/cargo 升级；因 installpkg 未生效，净增仅 7 |
| 第 7 轮 | 进行中 | — | 编完即装进沙箱，依赖开始累加 |

## 已修复的问题

1. **GROUPS 撞 bash 内置只读数组**。赋值被静默忽略，实际取到用户组 ID，组名变成 `0`，第一次同步直接 404。改名 `SYS_GROUPS`。
2. **老式 SlackBuild 不认 OUTPUT**。attr 这类早期包把 txz 直接写进 `$TMP`，`out/packages` 一直是空的且不报错。每次编完先把 `$TMP` 里的 txz 收编到 `out/packages`，再用前后差集确定本次新增的包。
3. **config.sub 只吃命令行参数，不读 stdin**。原写法 `printf ... | config.sub` 永远返回 missing argument，修补逻辑从未生效，失败被 pipefail 掩盖。
4. **修补时机错了**。SlackBuild 每次都 `tar xvf` 重新解压，事先修补的 config.sub 会被覆盖。改为在沙箱里放一个 tar wrapper，解压后用 ctime 找出刚解出来的 config.sub / config.guess 并替换。
5. **三元组与包名的矛盾**。configure 只认 `loongarch64-slackware-linux`，而 Slackware loong 的包名约定是 `-loong64-`。编译时用 `ARCH=loongarch64`，产物名再统一换回 `-loong64-`。

**第六个：包自带的 config.sub 老补丁与 triplet 替换打架。**minicom 在编 lrzsz 时执行 `zcat config.sub-x86_64.diff.gz | patch -p1`，而 sai 已把解压出来的 config.sub 换成认 loongarch64 的新版，补丁两个 hunk 全部失配、`patch` 返回非 0、整个包被判失败。修法不进上游补丁：沙箱里放一个 patch wrapper，只在 `config.sub.rej` / `config.guess.rej` 这一种情况下把失败降级为成功，其它任何失配照旧致命。wrapper 放在 `files/sandbox/patch`，docker 和 chroot 两种沙箱在 prepare 阶段幂等安装。

**第七个：emacs 缺 X 库把 gettext 拖死。**gettext 编到 po-mode.elc 会调用 emacs，而种子系统里的 emacs 29.4 对 `ldd` 显示 47 个 `not found`（整套 X 栈都没装），直接 `Error 127`。为这一个可选的 elisp 产物去装齐 X 库不划算，改法是把 `/usr/bin/emacs-[0-9]*` 改名为 `.off`，让 configure 判定"没有 emacs"从而跳过 elisp 部分。这一步也在 docker_prepare 里幂等执行。

修完这两条，a 组从 107 到 **109 成功 / 17 失败 / 3 SKIP**。

## 剩余失败分类

24 个失败分三类，性质完全不同。

- **x86 专用，不该编**：cpufrequtils（x86 cpuid.h）、intel-microcode、iucode_tool、isapnptools（ISA PnP）、syslinux（-march=i386）、floppy、mkinitrd（走 x86 SHA-NI 路径）。这类直接进 `SKIP_PKGS`。
- **缺依赖**：bin 缺 bison、dbus 的 X11 autolaunch 没关、inotify-tools 与 thin-provisioning-tools 的 cargo 拿不到 crate、kmscon 的 meson 调用 git 失败、ndctl 缺 libtraceevent、kernel-firmware 的源码树没有 linux-firmware、udisks2 依赖 libblockdev。
- **SlackBuild 落后上游**：xfsprogs 还在拷上游已删除的 doc/PORTING，grub 2.16 在 loongarch 上直接 make 失败，nvi 打包路径不对。这类需要逐包补丁，属于长期维护成本。

## docker 模式的坑

loongarch64 没有官方 Slackware docker 包。运行时是从 loongnix-server 23.3 的 rpm 里提取的 `dockerd`、`containerd`、`docker` 加 23.2 的 `runc`，另外补了一份 `libsystemd.so.0` 放在 `/opt/docker/lib`，靠启动脚本设 `LD_LIBRARY_PATH` 解决 Slackware 没有 systemd 的问题。

两个兼容性问题：一是 cgroup v1 下没有 memory controller，docker 会报 `memory cgroup not supported`，不影响编译但容器不能限制内存；二是频繁 `docker rm -f` 会触发 dockerd 的 SIGBUS 崩溃，改为容器常驻复用、退出只 `stop`，并且遇到 dead 状态先 `rm` 再建。

## 出网与证书

容器里拉源码依赖两件事，缺一个就大面积失败。

一是代理。容器没有稳定的国际出口，git clone、curl、cargo 全部走 `PROXY`（默认 JK 的 9880）。docker run 和 docker exec 都带上 http_proxy / https_proxy 及其大写形式，no_proxy 放行 10.0.0.0/8 和 NJU 镜像，国内源不绕远路。chroot 模式的 `env -i` 会清空环境，代理变量要单独补回去。

二是 git 协议。git:// 走 9418 端口，完全无视 http_proxy，而上游不少 SlackBuild 正是用 git:// 拉仓库。沙箱里必须配 `url."https://".insteadOf git://`，把协议改写成 https 再交给代理，否则代理配了也白配。

最隐蔽的是 CA 证书。种子 rootfs 只解出了 ca-certificates 包，它的 doinst.sh 没有执行，`/etc/ssl/certs` 下只有一个 crt 文件、没有 c_rehash 生成的散列链接。curl 在这种目录上默认走 CApath 而不是 CAfile，结果是代理连得上、握手也完成，唯独校验不过，报 SSL peer certificate not OK——和"网络不通"的表现几乎一样，很容易误判成缺依赖。docker_prepare 里检测目录条目少于 10 个就从宿主 tar 一份补进去，setup-sysroot.sh 也补了 update-ca-certificates --fresh，重建种子时不再复现。

修完的实测：容器内 curl 访问 github 返回 200，git ls-remote 正常；a 组从 107 提升到 109，kmscon 和 inotify-tools 这两个靠 git 和 cargo 拉取的包直接通过。

## 镜像备份

沙箱镜像 `sai-build:loong64` 约 13.8 GB，导入一次两分钟。容器写入的是自己的可写层，镜像本身不会被污染，所以这份镜像始终是干净的初始 rootfs。备份三件套：

```sh
docker tag sai-build:loong64 sai-build:loong64-init     # 别名，防误删
docker save sai-build:loong64-init > /srv/backup/sai-build-loong64-init.tar
sha256sum /srv/backup/sai-build-loong64-init.tar > .../init.tar.sha256
```

裸 tar 14 GB、三分钟导完，压缩到 4 GB 却要多花十几分钟且恢复更慢，磁盘充裕时不值得换。恢复就是 `docker load -i`。

## 工具链修补与依赖入沙箱

全量编译从 701 卡到 755 之后停滞，根因不在包本身，而在流水线的三处缺陷。全部已修进 `compile.sh`，容器重建后自动重放。

### 按版本号幂等补齐工具链

`toolchain_upgrade()` 在沙箱就绪后执行，版本够就跳过，`--no-tc` 可关闭。

- setuptools 固定在 78\~81：78 起支持 PEP 639 的 `project.license` 字符串写法，82 起移除 `pkg_resources` 让老式 setup.py 报 `ModuleNotFoundError`，两头都要卡住。
- meson 提到 1.11 以上：fontconfig 2.18.4 的 meson.build 要求 `>= 1.11.0`，种子里的 1.6.0 直接拒配，连带 45 个 X 栈下游。
- cargo 提到 1.85 以上：9 个 Rust 包使用 edition2024，1.83 不认。走 rustup minimal stable，loongarch64 属 tier 2，实测装到 1.100.1。

### 编出来的包必须真装进沙箱

原来 `installpkg` 的准入条件是 `[ -n "$SYSROOT" ]`，而 `SYSROOT` 只有 `--chroot` 才赋值，docker 模式下恒为空，整段从未执行。结果是 fontconfig 编出来了、躺在 `out/packages` 里，容器内却查不到，45 个下游每轮重复失败。条件放宽为 `[ -n "$SYSROOT" ] || [ "$DO_DOCKER" = 1 ]`。

### pkg-config 搜索路径

Slackware64 的 pkg-config 默认只搜 `/usr/lib64/pkgconfig` 与 `/usr/share/pkgconfig`，而 fontconfig 的 `.pc` 装在 `/usr/lib/pkgconfig`。编译时统一注入 `PKG_CONFIG_PATH=/usr/lib64/pkgconfig:/usr/share/pkgconfig:/usr/lib/pkgconfig`。

### deps.tsv 膨胀事故

`extract_missing()` 曾把旧表 `cat` 进 `while read` 管道重新处理，且只读两列，三列数据被拼成四列，`sort -u` 无法去重，每编一个失败包就整体翻一倍。文件涨到 20 GB、1.54 亿行后 `cat` 卡在 `anon_pipe_write`，整条流水线静止。改为 awk 直接拼三列、不再回读旧表。

### protobuf 自编译串味

容器里装着 protobuf 28.3 的头和库，protobuf 自己编译时命中的是老头，模板签名全对不上，刷出几千行 `RepeatedPtrField`、incomplete type 错误。`prebuild_hook()` 在编它之前把 `/usr/include/google` 与 `libprotobuf*.so*` 改名屏蔽，编完由新包覆盖。

## 假成功与分阶段构建

第 7 轮收于 773/1150（67.2%），逐轮新增归零后仍剩 377 个失败。其中最大的一处不是依赖缺失，而是流水线把失败记成了成功。

x11 在 `out/.state` 里是 OK，`out/packages` 下却只有一个 14K 的 `x11-skel`，libX11、libXrender 这些一个都没出来：

```text
checking for mkfontdir... no
configure: error: mkfontdir is required to build font-xfree86-type1
make: *** No targets specified and no makefile found.
=== end rc=0
```

原因在 x11.SlackBuild 自己：make 失败时只 `touch ${SLACK_X_BUILD_DIR}/${PKGNAME}.failed` 然后 `continue`，脚本从头到尾不检查这个标记，最后返回 0。build_one 只判断「这次有没有新产物」，x11-skel 算有，于是整包被判 OK，43 个下游包报 `Package 'xrender' required by 'pango' not found`。

再往里看，x11.SlackBuild 开头有段注释直接说明了问题：

```text
# Better have some binaries installed first, as this may not be
# in the "magic order".  I built mine by hand through trial-and-error
# before getting this script to work.
```

它按 `proto data util xcb lib app doc xserver driver font` 十类顺序遍历源码，但 xorg-macros 这类工具本身要先装进系统，官方构建时是手工装好再跑的。容器里一个都没有，从 proto 阶段就开始报 `Package xorg-macros was not found in the pkg-config search path`，全链崩掉。

### 四处修正

- 跳过条件收紧：`.state` 标 OK **且** 产物清单齐全才跳过。产物清单记在 `out/.artifacts/<pkg>`，每包成功后写入；没有清单的历史状态用包名前缀近似判断，所以 x11 这种「标 OK 但文件不在」的会被重新翻出来
- 日志哨兵：rc=0 但日志里出现 `configure: error:`、`No targets specified`、`*** [xx] Error` 时判 rc=4，不再让子构建失败混进成功数
- modularize 核对：带 `modularize` 清单的包（x11 有 283 项）在失败时逐项核对产物，缺失清单写到 `out/<pkg>-missing.txt`
- 分阶段构建：对带 `modularize` 的包按十类源码顺序分别调用 `x11.SlackBuild <stage>`，每个阶段的产物先 `installpkg` 进容器再进下一阶段。`--no-stage-build` 可关闭

### 分阶段实测

`./compile.sh --docker --install --only x11` 跑起来后阶段推进正常：

```text
14:01:40 x11 分阶段 proto
14:01:51 x11 分阶段 data
14:02:04 x11 分阶段 util
14:02:32 x11 分阶段 xcb
14:02:43 x11 分阶段 lib
```

proto 阶段立刻产出 `util-macros-1.20.2`、`xorg-cf-files-1.0.9`、`imake-1.0.11`、`makedepend`，xcb 阶段出了 `libxcb-1.17.0`，都是之前一个都没有的包。产物总数从 786 涨到 801。

### 遗留

日志里有一句 `expr: syntax error: unexpected argument '8'`，来自 NUMJOBS 的 `expr $(nproc) + 1`，-j 参数没算出来但不影响构建，待改成 shell 算术或直接传 `-j$JOBS`。

## 依赖链定位：一个 m4 宏卡住 257 个子包

分阶段改造上线后，x11 十个阶段全部跑通（15:56 proto 起，19:18 font 止，共 3 小时 22 分），每阶段稳定 20 分钟，中途没有崩溃。但整包仍然判 `FAIL rc=4`，产物只从 804 涨到 810，`out/x11-missing.txt` 记录仍缺 257 个子包。

顺着日志往回追，四百多个失败里最粗的那一支收敛到一个 m4 宏上：

```text
xtrans: configure.ac:623: error: undefined or overquoted macro: XTRANS_CONNECTION_FLAGS
⇒ 没有产出 xtrans.pc
libX11: configure: error: Package requirements (xproto >= 7.0.25 xextproto xtrans xcb) were not met
⇒ libXext / libXrender / libXcursor 依次失败
⇒ x11 子包缺 257 个
⇒ pango: Package 'xrender', required by 'pango', not found（43 个下游包）
```

### 根因

`xtrans` 的 `configure.ac` 第 623 行使用 `XTRANS_CONNECTION_FLAGS`，这个宏定义在源码树里的 `xtrans.m4`，autoconf 只在 `/usr/share/aclocal` 和 `ACLOCAL_PATH` 指定的目录里找。容器里没有这份 m4，xtrans 自身构建即失败，后面整条 X 库链一环接一环断掉。

注意 xtrans 属于 lib 类（源码在 `src/lib/xtrans-1.6.0.tar.xz`），不在 proto 阶段；`build/xtrans` 文件只是一个数字标记，真正的构建逻辑由 `x11.SlackBuild` 按类别统一处理，所以没法靠单改某个子包脚本绕开。

### 修复（已落到 compile.sh）

- `seed_aclocal_m4()`：x11 分阶段开始前，从 `src/lib/xtrans-*.tar.xz` 里抽出 `xtrans.m4` 写进容器 `/usr/share/aclocal/`，成功打 `aclocal 已种入 xtrans.m4`，抽不到打 warn。不改上游 SlackBuild，一个文件的事
- 日志哨兵补一种形态：`configure.ac:N: error: undefined or overquoted macro`、`possibly undefined macro` 也判 `rc=4`。此前只认 `configure: error:`，xtrans 这种报错会漏过，导致白白跑完剩下 5 个阶段

### 边编边装的两个坑

- **comm 静默返回空集**：`.installed_stage` 由容器 `ls /var/log/packages` 加工而来，`.now` 由宿主 `ls out/packages` 而来，两侧 locale 不同、容器输出还带 `\r`，`comm` 直接判定输入未排序并输出空，装包循环一个都不执行，而 `|| true` 把错误吞了。修法是两侧统一 `LC_ALL=C sort`、`tr -d '\r'`，并给 `comm` 加 `--nocheck-order`
- **覆盖运行中的脚本**：编译跑到一半用 scp 覆盖 g3 上的 `compile.sh`，bash 边读边执行，读到混杂内容后报 `line 851: unexpected EOF while looking for matching '"'`，收尾流程被打断。以后改脚本先停编译，或先写临时文件再 `mv` 原子替换——`mv` 换 inode，运行中的进程读的仍是旧内容

### 自检与验收

脚本加了 `--selftest`：构造两个假目录验证 comm 差集逻辑，期望新包 1 个、实际 1 个才算过，顺带把 `aaa_`/`glibc` 这类基础包排除规则一起验。改动后先跑 `bash compile.sh --selftest` 再上传。

验收只看一个硬指标，不看阶段是否推进：容器内 `pkg-config --modversion xtrans xcb x11 xext` 四个值是否全部有版本号。

## SAB 自举：从本机工具链到初始化镜像

全量编译跑在容器里，但容器自己的 gcc / binutils / glibc 来自两年前的 rootfs，和源码树里那套版本对不上。镜像自带旧库阻挡新编库，这个问题在 glib 上已经吃过一次亏（容器 /usr/lib64 是 2.82.2，源码树编出 2.90.2）。所以 SAB 增加 `--bootstrap`，在容器内把工具链自己重编一遍，再固化成初始化镜像，后面的全量构建一律基于这个镜像。

### 四步链

```text
binutils → gcc → glibc → gcc
```

第二遍 gcc 是必须的：第一遍 gcc 链的是容器旧 glibc，glibc 换新之后要让 gcc 重新链接一遍，否则新工具链和运行时不自洽。每一步编完立刻 `installpkg` 进容器，下一步用的就是上一步的产物，而不是宿主残留。

### 流程实现

1. **seed 镜像**：当前容器本来就来自本机 rootfs，直接 `docker commit` 成 `sab-seed:loong64`，作为“本机工具链”的固化点。已存在则跳过，不重复 commit。
2. **容器内重编**：按四步链调 `buildOne`，走的是和全量构建完全相同的路径（SlackBuild + 分阶段 + 边编边装），不另写一套。
3. **工具链校验**：`gcc --version` 与 `ld --version` 都取不到内容就判失败，不产出镜像。避免把坏镜像当成品。
4. **固化**：commit 成 `sab-toolchain:<日期-时刻>`，镜像名同时写入 `out/bootstrap.image`。

### 两个容易踩的点

- **glibc 不在 d 组**：Slackware 把 glibc 放在 `l/glibc`，不是 `d/glibc`。按组查包会漏，`findPkg` 做了回退：指定组里找不到就依次试 d、a、l 三组。
- **基线包过滤**：全量构建里有 BASE_PKG_SKIP，防止 glibc、gcc 这类包被重复 installpkg 覆盖容器。自举必须绕过这个过滤，否则新工具链装了等于没装。自举走的是 `collectArtifacts` 里的直接安装路径，不经过基线过滤。

### 镜像自动接管

自举产出的镜像名写进 `out/bootstrap.image`。SAB 启动读配置时按这样的优先级取镜像：`build.conf` 里显式写的 `DOCKER_IMAGE` 最高，其次是 `out/bootstrap.image`，最后才是内置默认值。也就是说自举之后不用手改配置，下一次全量直接就跑在新工具链上；想临时回退旧镜像，在 build.conf 里写死即可。

### 实测进度

```text
01:03:38 [1/4] d/binutils
01:04:57 包名架构后缀统一为 loong64（51 个）
01:04:58 [2/4] d/gcc
```

binutils 2.47 编出 `binutils-2.47-loong64-1.txz`（5.7M，rc=0）并装入容器，全程约 80 秒。gcc 是这条链上最慢的一步，预计一小时以上；glibc 那步会覆盖容器自身的 glibc，是自举里风险最高的一环，一旦失败容器内命令可能全部不可用，需要从 seed 镜像重建容器再重来。

## SAB 造镜像：十二个坑与对应改进（0.5.2 → 0.5.29）

需求是把“根据本机工具链建镜像 → 启动容器重编工具链 → 产出初始化镜像”做进 SAB。第一版走错了一次方向：去官方仓库拉六个组的包重建 rootfs，本质是重下一套 2.1G，而宿主本身就是同版本工具链，完全没必要。改成直接从宿主打包后，体积从 11.8G 降到 605M，时间从十几分钟降到两分钟，且零下载。

### 三条命令

```text
./sab --mkimage      # 第一步：本机工具链 → sai-build:loong64
./sab --bootstrap    # 第二步：容器内 binutils → gcc → glibc → gcc，commit 成 sab-toolchain:*
./sab                # 第三步：用 out/bootstrap.image 自动接管，跑全量
./sab --AMI          # 三步一条命令
```

### 踩过的坑

| 现象 | 根因 | 处置 |
|-|-|-|
| `gcc: cannot execute 'cc1'` | cc1 在 `/usr/libexec/gcc`，不在 `/usr/lib64/gcc` | 清单加 `usr/libexec/gcc` |
| `cannot find crt1.o / crti.o` | 只带了 `.so*`，没带启动文件 | 按确切名字加 `crt*.o`、`*crt1.o`、`gcrt*.o`，加 `libc.so` 这类文本链接脚本 |
| `link /bin/basename: no such file` | 跨目录硬链接只带了其中一端 | `tar --hard-dereference`，把硬链接展开成真实文件 |
| `duplicates of file paths not supported` | 清单里父目录和子文件同时存在 | 父目录已覆盖就不再列子项 |
| `ld: libctf.so.0 not found`，但 ldd 明明跑过 | ldd 依赖 ld.so 加载，ld 缺库时 ldd 自己也失败，拿不到它的依赖 | 改用 `readelf -d` 抽 NEEDED 做 BFS，ldd 只作补充 |
| tar 卡住不退，docker CLI 变 defunct | tar 直接写管道给 import，import 退出后管道满，无读端 | 先落地成 tar 文件，再 `docker import 文件` |
| `Cannot connect to Docker daemon` / `invalid character 'U'` | dockerd 24.0.9 在 loongarch 上会 SIGBUS panic，或进入半死状态回非 JSON | docker 调用统一包装：命中特征就 `rc.docker start` 并轮询 60 秒到可用再重试 |
| `/tmp/t.c: No such file` | import 出来的镜像里没有 /tmp | 清单加 `tmp` 目录、排除 `tmp/*` 内容 |
| 镜像 1295M | 整个 `/usr/libexec` 都带进来了 | 只带 `usr/libexec/gcc`，再排 `adalib`、`adainclude` |
| 镜像 877M | `*.so` 宽通配把几百个链接及其目标都拉进来 | 只加链接本身不追目标；真库已由 NEEDED 闭包带过 |
| `--mkimage` 前面白跑六分钟 rsync | 源码树缺失组检查在造镜像分支之前 | 分支前移到检查之前，造镜像完全不碰源码树 |
| `-c` 传大段验证脚本被 docker 解析坏 | 多层引号叠加 | 脚本写成 `out/check.sh`，用 `-v` 挂进容器执行 |

### 结构性改进

- **已编的不重编**：`--bootstrap` 每完成一个工具链包就写状态并落盘；下次先查 `out/packages` 有没有产物，有就只 `installpkg` 补装进新容器，几秒钟的事。
- **依赖库与容器解耦**：`deps.db` 始终在宿主 `out/` 下，容器只挂 `/__sai` 读写包文件，不碰库。删容器、删镜像、重启 dockerd 都不影响；只有 `--reset` 会删，且三个文件（db / -wal / -shm）一起删，防 WAL 把旧数据恢复回来。
- **镜像自动接管**：自举产出的镜像名写进 `out/bootstrap.image`，优先级是 build.conf 显式 `DOCKER_IMAGE` > bootstrap.image > 内置默认值。自举之后不用改配置。
- **失败分层**：造镜像失败是材料问题（宿主路径、依赖闭包），自举失败是编译问题（configure、源码）。分开跑，日志和诊断不会搅在一起。

### 实测数据

```text
清单 1009 条目（动态库 63 个，readelf NEEDED 递归）
tar 585 MB → sai-build:loong64  605 MB
容器内 gcc 编译 C 程序通过，产物 23592 字节
宿主 gcc 14.2.0 / ld 2.43.1 / glibc 2.40
```

605M 是这台机器的下限：`/usr/libexec/gcc` 里 cc1、cc1plus、lto1 约 150M，`/usr/lib64/gcc` 129M，动态库 100M，头文件 40M，`/bin /sbin /etc` 70M。要再做小只能砍掉 C++ 前端和 Ada/Fortran 前端，变成纯 C 编译环境。

## 自举链：18 步及其依据（SAB 0.5.36 → 0.5.39）

这一版把「第一个镜像」和「自举要编什么」彻底分开：第一个镜像只负责让编译器能跑，python3、perl、tcl、meson 全部在自举阶段从 upstream/source 编出来，一个字节都不下载。

### 第一个镜像的边界：605M，只装编译器

清单 1009 条目、63 个动态库、tar 产物 585MB、import 后 605MB，容器内 hello 编译通过。清单里**没有** python3、perl、tcl、meson，也没有任何 site-packages。

曾试过往清单里塞 python3 + perl + tcl + meson，体积涨到 708MB，而且连带三个坑：python3 起来了但 `libpython3.12.so.1.0` 找不到；`/usr/bin/meson` 是 python 入口脚本，靠 `importlib.metadata` 查版本，缺 `meson-*.dist-info` 就抛 `PackageNotFoundError`；带上 `*-nspkg.pth` 会让 site 初始化串报 `AttributeError: 'NoneType' object has no attribute 'loader'`。这些依赖本不该由镜像承担，所以整段回退，镜像回到 605M。

### python3 到底要不要：要，但不是镜像要

实测数据：`upstream/source` 里 **173** 个 SlackBuild 用 meson，**147** 个直接引用 python3。`/usr/bin/meson` 只有 948 字节，是一段 python 入口脚本，真实现全在 `site-packages/mesonbuild`。没有 python3，整个 gnome/x11 分支一个包都编不出来。

但 gcc、glibc、binutils 自身的 configure 不碰 python3 —— 所以第一步自举能过，全量过不去。结论：python3 属于「自举阶段必须产出」的东西，不属于「第一个镜像必须携带」的东西。

### meson 1.6.0 的真相

容器里那个 1.6.0 是宿主机 Slackware 15.0 自带的版本，代码里 `meson < 1.11` 的闸打的就是它。而 `upstream/source/d/meson/` 里躺着的是 **meson-1.12.1.tar.lz** —— 闸的 1.11 正是对着这棵树定的。所以不是补包能解决，是必须走到自举第 18 步从源码编出 1.12.1，闸自然满足。

### tcl 缺失是环境问题，不是代码问题

宿主机 `/usr/lib64/tcl8.6` 只有 80KB 空壳，`/usr/bin/tclsh8.6` 根本不存在。`ap/sqlite` 的 `sqlite-check-tcl` 因此必然 FAIL，往镜像里塞任何东西都救不了 —— 只能像现在这样把 `tcl/tcl` 放进自举链，先编出 tclsh8.6 再编 sqlite。

### 18 步顺序

顺序不按 a/d/l 分组排，按「谁先能编出来」排：

| 步 | 包 | 为什么在这个位置 |
|-|-|-|
| 1 | d/binutils | 一切的前置 |
| 2 | d/gcc（第一遍） | 链宿主 glibc |
| 3 | l/glibc | 新 libc，风险最高的一步 |
| 4 | d/gcc（第二遍） | 链新 glibc。唯一允许重复的项，必须强制重编，不能吃第一遍的产物 |
| 5 | d/perl | automake、autoconf 和 openssl 的 Configure 都靠它 |
| 6 | l/zlib | 几乎所有包的基础 |
| 7 | a/bzip2 | python3 的 bz2 模块 |
| 8 | a/xz | python3 的 lzma 模块，也是 txz 解压工具 |
| 9 | l/expat | python3.SlackBuild 第 105 行 `--with-system-expat` 写死 |
| 10 | l/gdbm | 第 104 行 `--with-dbmliborder=gdbm:ndbm` |
| 11 | l/ncurses | readline 与 python3 的基础 |
| 12 | l/readline | python3 的 readline 模块 |
| 13 | l/libffi | ctypes 模块 |
| 14 | n/openssl | \_ssl 模块 |
| 15 | tcl/tcl | sqlite 的 tcl 检查要 tclsh8.6，宿主没有 |
| 16 | ap/sqlite | 第 106 行 `--enable-loadable-sqlite-extensions` |
| 17 | d/python3 | 带 `--enable-optimizations`，三轮 PGO，这一段最慢 |
| 18 | d/meson | 1.12.1，编完顶掉宿主 1.6.0 |

与实现对应的三处改动：`bootstrapChain` 从 4 项变成 18 项；循环里加 `seen` 计数，重复出现的包（只有 gcc）第二次强制重编；每步成功后立即 `st.Save()`，产物留在 `out/packages`，删容器也不重编。

### 三个新坑（0.5.31 → 0.5.39）

**坑一：readelf 闭包只从 seeds 出发。**清单靠 `readelf -d` 的 NEEDED 做 BFS，而 seeds 只有 gcc 内部目录和 hostBins 白名单。python3、perl 这类后来直接 `set[p]=true` 塞进清单的东西，NEEDED 从来没被遍历 —— 二进制进了，`libpython3.12.so.1.0` 没进，镜像里 python3 报 `cannot open shared object file`。教训：凡是要被 exec 的入口，必须同时进 seeds，否则它的依赖闭包是空的。

**坑二：installpkg 依赖 rev 和 flock，缺了 rc 还是 0。**`/sbin/installpkg` 第 428 行用 `rev` 取扩展名，第 598、677、714 行用 `flock` 加锁。缺 rev 时直接 `exit status 5`；缺 flock 时三处报警但仍返回 `rc=0`，包半装进去，`ld` 报 `libbfd-2.47.so: cannot open shared object file` —— 表面成功、实际残废，最坑的一种失败。实测把这批 util-linux 小件（rev、col、flock、hexdump、getopt、od、fold、split、tsort 等）补齐全之后，`ld --version` 才正常输出 `GNU ld (GNU Binutils) 2.47`。

**坑三：造镜像不能和自举并行。**在 `--bootstrap` 跑着的时候去 `docker import` 新镜像，dockerd 24.0.9 又 SIGBUS，daemon 重启把容器打成 `Exited (137)`，8.7MB 的 gcc 日志白跑。现在造镜像是 `--mkimage --nolock` 单独执行，自举期间一律不碰 docker daemon。

另一个相关改动：`--mkimage` 原来会被自举持有的 flock 挡住，加了 `--nolock` 跳过文件锁，只读动作不再被正在跑的任务拦下。

实测时点：605MB 镜像 import 校验通过（gcc 14.2.0、ld 2.47、hello 编译成功、容器内无 python3）；容器里手动补齐 rev + flock 后 `installpkg` 正常，`ld`、`as` 均为 2.47；自举已进入 `[2/18] d/gcc`。

## 自举超时：1800 秒不够（0.5.40）

2026-12-08 自举跑到第 2 步 gcc 时被终止，日志只写了一行「超时 1800s，已终止：gcc」，rc=124，整个自举停住，18 步里的后 16 步一步没动。

**现象**：11:05 开始编 d/gcc，11:35 到点被杀，gcc.log 已经积到 25MB，停下时正好在 libsanitizer 那层，不是编译报错，是时间不够。杀进程之后 make 还在收尾，所以末尾会看到 make: 32566 bootstrap Error 2，那是被杀带出来的连带失败，不是根因。

**原因**：gcc 16.2.0 走的是完整 bootstrap（stage1 编 stage2、stage2 编 stage3），在龙芯上单包 30 分钟远远不够；而 SAB 之前只有一个全局 PkgTimeout=1800，写在 core.go 的 defaultConfig 里，build.conf 也没有任何能单独覆盖它的键。

**改动**：Config 增加 BootTimeout，默认 7200 秒；loadBuildConf 新增两个可覆盖键，PKG_TIMEOUT 管普通包、BOOT_TIMEOUT 管自举阶段；bootstrap() 进入时把 PkgTimeout 临时切到 BootTimeout，函数返回时还原，不影响后面的普通构建。启动日志会打印一行「自举阶段单包超时 7200s（普通构建 1800s）」，用来确认生效。

**配置写法**：在 build.conf 里加 PKG_TIMEOUT=1800、BOOT_TIMEOUT=7200 即可覆盖默认值；任一键设为 0 表示不限时，与 PkgTimeout 原来的语义一致。

**部署**：本地重编 sab 与 sab-loong64，g3 是 loongarch64，传的是后者；dockerd 掉线用 /etc/rc.d/rc.docker start 拉起，不要直接敲 dockerd，Slackware 上二进制在 /opt/docker/bin 下；sai-build-run 容器先删再重建。

**结果**：14:47 重跑，日志第一行确认 7200 秒生效，binutils 复用已有产物跳过，gcc 重新开编。注意 gcc 的工作目录被清空过，这次是从头编，不能指望续用上一次的 .o。

**遗留**：meson 和 cargo 的升级仍然失败（容器里找不到 meson、rustup 代理不可达），与本条无关，但会让 meson 与 edition2024 的包继续卡住。
## libgo 不支持 loongarch64：gcc 卡住的真正原因（0.5.41）

0.5.40 把自举单包超时提到 7200 秒后，gcc 这一轮跑了约 115 分钟，压线跑完，没有再被超时杀掉，但退出码是 1。日志 44544 行附近是真正的错：

```
configure: error: "could not determine GOARCH from loongarch64-slackware-linux-gnu"
make[1]: *** [Makefile:24111: configure-target-libgo] Error 1
```

问题不在超时，在 go 语言。源码树里 go 是齐的：`gcc-16.2.0/libgo` 目录存在，`slack-desc.gcc-go` 也在，`gcc.SlackBuild` 有完整的 gcc-go 打包块。缺的是 libgo 的架构表——`libgo/configure.ac` 里 `ALLGOARCH` 只有 386、alpha、amd64、amd64p32、arm、armbe、arm64、arm64be、ia64、m68k、mips 系列、nios2、ppc 系列、riscv 系列、s390 系列、sh 系列、sparc 系列、wasm，没有 loong；下面的 `case ${host}` 也没有 `loongarch64-*` 分支，推导出 `GOARCH=unknown` 就直接 `AC_MSG_ERROR` 退出。也就是说 GCC 16.2.0 自带的 libgo 还没做龙芯 runtime，不是源码里没 go。

连锁反应在于打包块没有条件保护：`gcc.SlackBuild` 第 72 行 `LANGS` 写死含 `go`，libgo 一失败，第 655 行起的 gcc-go 块照旧去 `mv` 那批 libgo 产物，块末 `) || exit 1` 把整个 gcc 判为失败，日志末尾一串 `mv: cannot stat` 就是这么来的。

## 修法：SlackBuild 补丁机制，把 go 摘掉

上游 SlackBuild 每次刷新都会被覆盖，直接改 `upstream` 目录等于一次性修复，所以一律走补丁：

- 在解包目录里按 `patch/slackbuild/<包名>*.patch` 查找补丁，用 `patch -p1` 应用；应用失败即中止该包，不带着病继续编。
- 默认补丁根目录是 `<root>/patch`，也就是 g3 上的 `/root/sai-build/patch`。

gcc 的补丁 `gcc-SlackBuild-no-go.patch` 改两处：`LANGS` 去掉 `go`；第 651 行整段 gcc-go 打包块（连同收尾的 `|| exit 1`）换成注释加空操作。这样 gcc 不再为 libgo 跑 configure，也不再产出 gcc-go 包，gcc 主包照常编出。

同时 `BOOT_TIMEOUT` 默认值从 7200 提到 10800：115 分钟离 120 分钟只剩 5 分钟余量，机器一慢就会重演。

龙芯 gccgo 本身是另一个问题，要给 libgo 补 `GOARCH` 映射和 loong64 runtime 目录，属于移植工程，不在这条自举流水线里。
