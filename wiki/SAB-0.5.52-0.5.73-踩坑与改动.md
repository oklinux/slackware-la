# SAB 0.5.52→0.5.73：踩过的坑与改动记录

这段区间一共 22 个版本，主线只有一条：把自举从 docker 容器挪到 chroot 换根，中间靠一份宿主清单灌 rootfs，最后在 g3 上从空根跑通 29 步。下面按版本列改动，再把反复撞的几类坑单独归类，方便以后回头看。

## 逐版改动

| 版本 | 改了什么 | 起因 |
|---|---|--- |
| 0.5.52 | 灌宿主目录加超时；SlackBuild 补丁入库：gcc 的 LANGS 去掉 go、glibc 的 libmemusage 去掉 | 灌目录偶尔挂死；go 前端缺 bootstrap 二进制，libmemusage 在 loong 上编不出 |
| 0.5.53～0.5.54 | 按新清单重跑观察，没有独立代码改动 | 验证 0.5.52 的清单与补丁 |
| 0.5.55 | glibc 主包改 raw tar 换根，不走 installpkg；已装判定只认主包 | installpkg 装 glibc 时 loader 被替换，半装退出 |
| 0.5.56 | 自举链首补 isl（试验版本） | gcc configure 要求 isl 0.15 以上 |
| 0.5.57 | 镜像清单补 rustc/cargo、rustlib、librustc_driver | gcc 的 rust 前端编到一半找不到 rustc，只能手工灌 |
| 0.5.58 | isl 正式进链并入库，与镜像清单同步 | 0.5.56 的临时做法收口 |
| 0.5.59 | gettext 五族库进 hostLibPatterns | msgfmt 动态链 libgettextsrc，缺库直接 Error 127，gcc stage1 被判死 |
| 0.5.60 | 新增 chreboot 模式：chroot 自建 rootfs 换根，`--chreboot` | dockerd 24.0.9 的 SIGBUS panic 与容器根不可见 |
| 0.5.61 | 宿主清单加 libfmt | ccache 动态链 libfmt |
| 0.5.62 | 删掉 libfmt，改为整条排除 ccache | 不该为宿主缓存工具往根里塞库 |
| 0.5.63 | 加 seed 闸门 `seedCutoff`：第二次 gcc 之后不再灌宿主头文件、数据、二进制；镜像 tar 排除 ccache | 用户立的规则：glibc 和 gcc 编出来之后不应再加任何二进制库 |
| 0.5.64 | rootfs 路径以 `${` 或 `$` 开头时回落默认；写清单前过滤空行 | build.conf 未赋值的 `${SYSROOT:-}` 被当字面路径，清单混空条目，启动即崩 |
| 0.5.65 | 清单把 `usr/bin`、`usr/sbin` 整目录带走 | 逐文件白名单漏了 `cmp` 这类编译期随手工具，stage1 的 s-tm-texi 失败 |
| 0.5.66 | 加 `mustRebuildInChain`，texinfo 必须在本根内重编 | 旧产物里的 Perl XS 绑定宿主 perl 5.40，新根 perl 是 5.44，报 API 版本不匹配 |
| 0.5.67 | `--bootstrap` 默认走 chreboot，只有显式 `--docker` 才走容器 | g3 上 docker 已卸载 |
| 0.5.68 | 链加 icu4c（tcl 之后、sqlite 之前），链变 28 步 | sqlite 缺 `unicode/utypes.h` |
| 0.5.69 | 加 `fixLibLinks`：自动补 libm、libc、libpthread 等 `usr/lib/*.so` 链接 | `-L/usr/lib` 先命中静态 `libm.a`，该库缺 `__scalbn`，sqlite 链接失败 |
| 0.5.70 | 链补 python-setuptools（python3 之后、meson 之前），链变 29 步 | meson 的 setup.py 报 `No module named 'setuptools'` |
| 0.5.71 | 新增 `go/clean.go` 与 `--clean [root\|pkgs\|all]`：先递归卸绑定再删 | rootfs 里 `__sai` 绑回宿主 `$ROOT`，直接 rm 会把宿主整棵删掉 |
| 0.5.72 | 链前期包注入 `MAKEINFO=true`（先只列 binutils） | 从空根跑时 bfd 的 `doc/bfd.info` Error 127 |
| 0.5.73 | 清单补 `usr/lib64/perl5` 与 `libperl.so*`，清单 945→947 条 | 带进了 `/usr/bin/perl` 却没带 `libperl.so`，makeinfo 一跑就崩，`MAKEINFO=true` 被子 configure 覆盖，兜不住 |

## 反复撞的五类坑

第一类，清单是白名单，漏一个就 Error 127。cmp、ccache、libperl 三次都是同一个形状：工具在，依赖不在，报错只写一行 `cannot open shared object file`。结论是整目录带走比逐文件白名单可靠，辅以库名模式扫描。

第二类，有产物就 skip，导致这一版从来没真编过。前几轮 gcc、sqlite、python3 都"过了"，实际吃的是上一版留下的 txz。直到清空产物从零跑，才在 binutils 第一步就撞上缺 perl。现在的做法是：重复项（gcc 第二遍）强制重编，依赖链前期产物进 `mustRebuildInChain`。

第三类，版本错配。texinfo 是典型：二进制换了、绑定的 perl 没换，Perl XS 直接报 API 版本不匹配。判断标准不是"有没有产物"，而是"这份产物是不是在本根里编的"。

第四类，只装了一半。isl 装包后 `libisl.so` 在、`usr/include/isl/version.h` 不在，gcc configure 判 isl 不可用。装包成功不等于内容齐全，要看 configure 的探测结果。

第五类，链接顺序与静态库。loong 布局里 `.so` 在 `/usr/lib64`、`/usr/lib` 只剩 `.a`，任何 `-L/usr/lib` 都会先命中静态库；这份 `libm.a` 还缺对象。修法是补链接，不改链接行。

## 三条结构性改动

seed 闸门。`bootstrapChain` 里记下第二次 gcc 的下标，之前的步骤允许灌宿主头文件、数据、二进制，之后一律不再灌，缺什么补源码。这条是用户明确立的规矩，也是"链要自洽"的落点。

chreboot 换根。`ensureChrootRoot` 用同一份清单 tar 出 rootfs，把 `/proc`、`/sys`、`/dev`、`/run` 绑进去，再把 `$ROOT` 绑到 `sysroot/__sai`；glibc 走 `installGlibcRawChroot`，宿主 tar 解包、根内 loader 验证、`ldconfig`、补写包记录。收尾不 umount，根留在盘上。

安全删除。`--clean` 是这轮踩出来的：手工删 rootfs 时被 `overlay` 与 `/dev/root` 的绑定卡住，还差点顺着 `__sai` 动到宿主。现在的顺序是先按路径长度倒序 `umount`，循环到 `/proc/mounts` 里一条不剩，再复查 `__sai`、`proc`、`sys`、`dev` 是空目录，最后才 `RemoveAll`。实测释放 30.3 GB，宿主 `go/`、`upstream/` 完好。

## 当前状态

0.5.70 在 g3 上跑通了 29/29：gcc 第二遍耗时约 70 分钟产出 21 个包，sqlite、python-setuptools、meson 都是链内真编，换根校验通过，rootfs 保留。docker 已彻底卸净，二进制、数据目录、服务脚本、netns 与 overlay 挂载全部清掉。

0.5.71～0.5.73 只改了源码、还没提交 JK 仓库。0.5.73 正在做空根从零验证，第一个观测点是 binutils，后面每过一个链前期包都算一次真编确认。
