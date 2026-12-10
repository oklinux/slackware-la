# SAB 0.5.52→0.5.88：踩过的坑与改动记录

这段区间一共 37 个版本，主线两条：前段把自举从 docker 容器挪到 chroot 换根，靠一份宿主清单灌 rootfs，在 g3 上从空根跑通 29 步；后段删掉根重新从零验证，每轮撞一个缺陷修一个，链从 29 步长到 30 步，最后 30/30 全通。下面按版本列改动，再把反复撞的几类坑单独归类，方便以后回头看。

## 逐版改动

| 版本 | 改了什么 | 起因 |
|-|-|-|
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
| 0.5.71 | 新增 `go/clean.go` 与 \`--clean [root\ | pkgs\ |
| 0.5.72 | 链前期包注入 `MAKEINFO=true`（先只列 binutils） | 从空根跑时 bfd 的 `doc/bfd.info` Error 127 |
| 0.5.73 | 清单补 `usr/lib64/perl5` 与 `libperl.so*`，清单 945→947 条 | 带进了 `/usr/bin/perl` 却没带 `libperl.so`，makeinfo 一跑就崩，`MAKEINFO=true` 被子 configure 覆盖，兜不住 |
| 0.5.74 | 清单补 `usr/share/perl5`，清单 947→948 条 | binutils 报 `Can't locate strict.pm in @INC`：libperl 进来了，纯 Perl 模块没进来 |
| 0.5.75 | 重写 `fixLibLinks`：扫 lib64 与 usr/lib64，取版本号最大的真实文件，在同目录补 .so，再往 /usr/lib 补相对链接 | gcc 第一遍编 libgrust，报 `cannot find -lutil -lrt -lpthread -ldl` |
| 0.5.76 | 新表 `mergedToLibc`：给 libpthread、libdl、librt、libutil 写 `INPUT ( -lc )` 链接脚本 | 这套发行版把这些库并进 libc 后连桩都没留，/var/log/packages 里只有 glibc 一条 |
| 0.5.77 | 删掉往 /lib64 写的 libc 软链，改为只写 /usr/lib，链接目标优先指 usr/lib64 的链接脚本 | `libc.so → libc.so.6` 的软链盖掉了 `usr/lib64/libc.so` 的 GROUP 脚本，libc_nonshared.a 被跳过，atexit 变 undefined |
| 0.5.78 | 头文件白名单改整目录 `usr/include`，tar 排除 boost、clang、llvm、mlir、qt5、qt6，实占 359M | gnatlib 报 gsocket.h 缺 `net/if.h`：根里 /usr/include 765 条，宿主 1370 条 |
| 0.5.79 | tar 排除 `usr/bin/mysql_config`、`usr/bin/mariadb_config` | perl 的 Configure 探到宿主 mysql，报 `Can't link/include C library 'mariadb'` |
| 0.5.80 | 新补丁 `perl-SlackBuild-no-mysql.patch`：DBD-mysql 那段用 `command -v mysql_config` 包起来，探不到就打印跳过 | 排除之后反过来报 `Can't find mysql_config`，make 变成 No targets specified |
| 0.5.81 | 链把 `expat` 提到 perl 之前，排在 m4 之后 | perl 的 XML-Parser 要 expat |
| 0.5.82 | 链把 `openssl` 也提到 perl 之前，并加入 `mustRebuildInChain`，链变 30 步 | perl 的 Net-SSLeay 报 `cannot find -lssl -lcrypto`；链首那遍 openssl 链的是宿主 glibc，换根后必须重编 |
| 0.5.83 | tar 排除 `usr/bin/emacs*`、`usr/share/emacs*`，同时清掉根里已有的 emacs | gettext 走到 `po-mode.elc` 报 Error 127，emacs 缺 `libtiff.so.6` |
| 0.5.84 | `fixLibLinks` 名单加 `libtextstyle`，并支持真实文件在 usr/lib64 时就地补 .so | gettext 安装阶段 libtool relink `libgettextsrc.la`，报 `cannot find -ltextstyle`；根里只有 `libtextstyle.so.0` |
| 0.5.85 | 新增 `purgeStaleInRoot`：装 perl 之前删掉 `usr/lib64/perl5`、`usr/share/perl5`、\`lib64\ | usr/lib64/libperl.so\*\` |
| 0.5.86 | perl 加入 `mustRebuildInChain` | 0.5.85 没生效：perl 走"已有产物不重编"分支，根本没进安装流程，purge 没机会跑 |
| 0.5.87 | `purgeStaleInRoot` 的判断改成 `strings.HasPrefix(name, "perl-")` | 原判断写的是 `name != "perl"`，传进来的是包文件名 `perl-5.44.0-loong64-1.txz`，永远不相等，函数每次直接 return |
| 0.5.88 | 新补丁 `readline-SlackBuild-pkg-link.patch`：rlfe 的 configure 传 `LDFLAGS="-L$PKG/usr/lib${LIBDIRSUFFIX}"` | rlfe 链接的是"当前系统已安装"的 libreadline，空根里刚编出来的还在 `$PKG`，报 `cannot find -lhistory` |

## 反复撞的几类坑

第一类，清单是白名单，漏一个就 Error 127。cmp、ccache、libperl、strict.pm、libtiff、mariadb、libhistory，全是同一个形状：工具在，依赖不在，报错只写一行。整目录带走（usr/bin、usr/include）比逐文件枚举可靠，辅以库名模式扫描。对确实不该进根的工具，直接排除更省事，但排除之后要防 SlackBuild 无条件调用它——DBD-mysql 就是无条件编，只能打补丁改成条件判断。

第二类，有产物就 skip，导致这一版从来没真编过。前几轮 gcc、sqlite、python3 都“过了”，实际吃的是上一版留下的 txz。直到清空产物从零跑，才在 binutils 第一步就撞上缺 perl。现在的做法是：重复项（gcc 第二遍）强制重编，依赖链前期产物进 `mustRebuildInChain`。

第三类，版本错配。texinfo 是典型：二进制换了、绑定的 perl 没换，Perl XS 直接报 API 版本不匹配。这一段里它连着四轮失败在同一个符号 `Perl_newSVsv_flags_NN`，前三次都在查 texinfo 自己，实际是根里那棵 perl 树——perl 换成了 5.44，`usr/lib64/perl5` 整棵还是宿主 2025 年 3 月灌进来的 5.40。判断标准不是“有没有产物”，而是这份库的日期和大小对不对得上。

第四类，清理函数自己写错，看起来改过了其实没跑。0.5.86 给了 mustRebuild，perl 确实重编重装了，但 `purgeStaleInRoot` 内部判断的是 `name != "perl"`，传进来的是完整包文件名，两个值永远不等，函数第一行就返回。日志里看不到“清掉宿主旧 perl 树”，就是没进循环。直到 0.5.87 改成前缀匹配，才打出两行清理，texinfo 当场通过。

第五类，只装了一半。isl 装包后 `libisl.so` 在、`usr/include/isl/version.h` 不在，gcc configure 判 isl 不可用。装包成功不等于内容齐全，要看 configure 的探测结果。

第六类，链接有两个雷。一个是顺序与静态库：loong 布局里 `.so` 在 `/usr/lib64`、`/usr/lib` 只剩 `.a`，任何 `-L/usr/lib` 都会先命中静态库，那份 `libm.a` 还缺对象，修法是补链接、不改链接行。另一个是 `/lib64` 不能随手放软链：glibc 的 `libc.so` 在这套布局里是一份链接脚本，写的是 `GROUP(libc.so.6 libc_nonshared.a …)`，塞一条 `libc.so → libc.so.6` 进去就把脚本盖掉了，`libc_nonshared.a` 不参与链接，`atexit` 变 undefined。

第七类，空根里没有“系统里已经装好的那份”。readline 的 rlfe 注释里就写着它链接当前已安装的 libreadline，在完整系统上这是自然成立的，在空根里刚编出来的库还在 `$PKG` 暂存目录，系统里没有，只能显式 `-L$PKG` 指过去。

第八类，链的顺序也是依赖。perl 的 CPAN 模块要 expat 和 openssl，这两个包原本排在 perl 后面，只能往前挪；挪完链从 29 步变 30 步，而 openssl 在链首那遍链的是宿主 glibc，换根后必须再编一次，于是进了 `mustRebuildInChain`。

## 结构性改动

seed 闸门。`bootstrapChain` 里记下第二次 gcc 的下标，之前的步骤允许灌宿主头文件、数据、二进制，之后一律不再灌，缺什么补源码。这条是用户明确立的规矩，也是“链要自洽”的落点。

chreboot 换根。`ensureChrootRoot` 用同一份清单 tar 出 rootfs，把 `/proc`、`/sys`、`/dev`、`/run` 绑进去，再把 `$ROOT` 绑到 `sysroot/__sai`；glibc 走 `installGlibcRawChroot`，宿主 tar 解包、根内 loader 验证、`ldconfig`、补写包记录。收尾不 umount，根留在盘上。

安全删除。`--clean` 是这轮踩出来的：手工删 rootfs 时被 overlay 与 `/dev/root` 的绑定卡住，还差点顺着 `__sai` 动到宿主。现在的顺序是先按路径长度倒序 `umount`，循环到 `/proc/mounts` 里一条不剩，再复查 `__sai`、`proc`、`sys`、`dev` 是空目录，最后才 `RemoveAll`。实测释放 30.3 GB，宿主 `go/`、`upstream/` 完好。

清理、强制重编、补链接收敛成固定套路。装包前按包名判定要不要清掉宿主旧树，链里的关键包用 `mustRebuildInChain` 强制真编，缺 `.so` 一律由 `fixLibLinks` 在 `/usr/lib` 补，绝不写 `/lib64`。`mustRebuildInChain` 现在装了三个：texinfo、openssl、perl，代价是每轮多花 openssl 约 3 分钟、perl 约 4 分钟。

补丁从三份加到五份，全部是 SlackBuild 级的最小改动：gcc 去 go、glibc 去 memusage、perl 去 mysql、readline 补 `$PKG` 链接，另加 initrd 里的一条。目录上做了归并，全仓补丁集中到顶层 `patches/`，分 `slackbuild` 与 `initrd` 两类。

## 当前状态

0.5.88 在 g3 上从空根跑通 30/30：2026-12-10 13:57 起跑、16:04:31 收尾，共 2 小时 07 分，`out/packages` 下 39 个包。耗时大头仍是 gcc 第二遍，这一轮 97 分钟，比早前那次 70 分钟慢，多花在 libstdc++ 重链接。链内实测 gcc 16.2.0、python3 3.14.10、meson 1.12.1、perl v5.44.0，chroot 进去写文件正常，换根校验通过，rootfs 保留在 `/root/sai-build/sysroot`。

docker 已彻底卸净，二进制、数据目录、服务脚本、netns 与 overlay 挂载全部清掉。0.5.71～0.5.88 的改动一起提交在 `941a007`，补丁目录归并在 `57dd453`。