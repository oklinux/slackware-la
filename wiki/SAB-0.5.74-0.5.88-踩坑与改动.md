# SAB 0.5.74→0.5.88：踩过的坑与改动记录

这段区间一共 15 个版本，主线是从空根把 30 步自举链真正跑通一次。0.5.73 之前在复用旧 rootfs，缺什么补什么都能糊过去；删掉根从零跑，链前期的每一个包都成了一次真编确认，于是每轮撞一个新缺陷、修一个，版本一路涨到 0.5.88，最后在 2026-12-10 16:04 跑完 30/30。

## 逐版改动

| 版本 | 改了什么 | 起因 |
| --- | --- | --- |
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
| 0.5.85 | 新增 `purgeStaleInRoot`：装 perl 之前删掉 `usr/lib64/perl5`、`usr/share/perl5`、`lib64\|usr/lib64/libperl.so*` | texinfo 报 `libtexinfo-convert.so: undefined reference to Perl_newSVsv_flags_NN`；根里 `CORE/libperl.so` 还是宿主 5.40，新 perl 是 5.44 |
| 0.5.86 | perl 加入 `mustRebuildInChain` | 0.5.85 没生效：perl 走"已有产物不重编"分支，根本没进安装流程，purge 没机会跑 |
| 0.5.87 | `purgeStaleInRoot` 的判断改成 `strings.HasPrefix(name, "perl-")` | 原判断写的是 `name != "perl"`，传进来的是包文件名 `perl-5.44.0-loong64-1.txz`，永远不相等，函数每次直接 return |
| 0.5.88 | 新补丁 `readline-SlackBuild-pkg-link.patch`：rlfe 的 configure 传 `LDFLAGS="-L$PKG/usr/lib${LIBDIRSUFFIX}"` | rlfe 链接的是"当前系统已安装"的 libreadline，空根里刚编出来的还在 `$PKG`，报 `cannot find -lhistory` |

## 反复撞的几类坑

第一类，有产物不等于这份产物是在本根里编的。texinfo 连着四轮失败在同一个符号 `Perl_newSVsv_flags_NN`，前三次都在查 texinfo 自己，实际是根里那棵 perl 树：perl 二进制换了 5.44，`usr/lib64/perl5` 整棵还是宿主 2025 年 3 月灌进来的 5.40。判断标准不能是"有没有产物"，而是这份库的日期和大小对不对得上。修法分两层：装 perl 前先清旧树，以及 perl 必须强制重编——不然清理函数永远等不到触发点。

第二类，清理函数自己写错，看起来改过了其实没跑。0.5.86 给了 mustRebuild，perl 确实重编重装了，但 `purgeStaleInRoot` 内部判断的是 `name != "perl"`，而传进来的是完整包文件名，两个值永远不等，函数每次第一行就返回。日志里看不到"清掉宿主旧 perl 树"这一行，就是没进循环。直到 0.5.87 把判断改成前缀匹配，12:30:34 才打出两行清理，texinfo 当场通过。

第三类，/lib64 不能随手放软链。glibc 的 `libc.so` 在这套布局里是一份链接脚本，写的是 `GROUP(libc.so.6 libc_nonshared.a ...)`。往 /lib64 塞一条 `libc.so → libc.so.6` 的软链，脚本就被盖掉了，`libc_nonshared.a` 不参与链接，`atexit` 变成 undefined；`libc.so.6` 里只导出 `__cxa_atexit`，真正的实现在 `libc_nonshared.a` 的 `atexit.oS` 里。现在的边界是：只往 /usr/lib 补，唯一例外是真实文件待在 usr/lib64 时就在那补 .so，绝不写 /lib64。

第四类，宿主的工具带进来就只带一半。emacs 缺 `libtiff.so.6`、mysql_config 缺 mariadb、perl 缺 `strict.pm`，形状完全一样：工具在，依赖不在，报错只有一行。白名单靠枚举扛不住，`usr/include` 最后改成整目录带走（排除几个确定用不上的大头）。对确实不该进根的工具，直接排除更省事，但排除之后要防 SlackBuild 无条件调用它——DBD-mysql 就是无条件编，只能打补丁改成条件判断。

第五类，空根里没有"系统里已经装好的那份"。readline 的 rlfe 注释里就写着它链接当前已安装的 libreadline，在完整系统上这是自然成立的，在空根里刚编出来的库还在 `$PKG` 暂存目录，系统里没有。这类自链接只能显式 `-L$PKG` 指过去。

第六类，链的顺序也是依赖。perl 的 CPAN 模块要 expat 和 openssl，这两个包原本排在 perl 后面，只能往前挪；挪完链从 29 步变 30 步，而 openssl 在链首那遍链的是宿主 glibc，换根后必须再编一次，于是进了 `mustRebuildInChain`。

## 结构性改动

清理、强制重编、补链接这三件事在这一段里收敛成了固定套路。装包前按包名判定要不要清掉宿主旧树，链里的关键包用 `mustRebuildInChain` 强制真编，缺 `.so` 一律由 `fixLibLinks` 在 /usr/lib 补，不手改链接行。

`mustRebuildInChain` 现在装了三个：texinfo、openssl、perl。texinfo 是因为 Perl XS 绑定版本必须与本根 perl 一致；openssl 是因为链首那一遍链的是宿主 glibc；perl 是因为旧树必须被新树干净覆盖。代价是每轮多花 openssl 约 3 分钟、perl 约 4 分钟，rootfs 干净之后可以评估撤掉 perl 这一条。

补丁从三份加到五份，全部是 SlackBuild 级的最小改动：gcc 去 go、glibc 去 memusage、perl 去 mysql、readline 补 $PKG 链接，另加 initrd 里的一条。目录上做了归并，全仓补丁集中到顶层 `patches/`，分 `slackbuild` 与 `initrd` 两类。

## 当前状态

0.5.88 在 g3 上从空根跑通 30/30，2026-12-10 13:57 起跑、16:04:31 收尾，共 2 小时 07 分，`out/packages` 下 39 个包。耗时大头仍是 gcc 第二遍，这轮 97 分钟，比之前那次 70 分钟慢，多花在 libstdc++ 重链接。

链内实测：gcc 是 16.2.0，python3 是 3.14.10，meson 是 1.12.1，perl 是 v5.44.0（loongarch64-linux-thread-multi），chroot 进去写文件正常。换根校验通过，rootfs 保留在 `/root/sai-build/sysroot`。

代码提交在 `941a007`（0.5.71→0.5.88 一起攒的），补丁目录归并在 `57dd453`。g3 上不再有 docker 的任何痕迹。
