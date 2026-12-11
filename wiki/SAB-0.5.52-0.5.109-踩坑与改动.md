# SAB 0.5.52→0.5.109：踩过的坑与改动记录

这段区间一共 58 个版本，分三段：0.5.52～0.5.88 把自举从 docker 容器挪到 chroot 换根，靠一份宿主清单灌 rootfs，在 g3 上从空根跑通 29 步、删根重验后 30/30 全通；0.5.89～0.5.106 换成种子根做 1150 包全量编译，边跑边挖根环境里的毛病，收敛到 870 成功、0 失败；0.5.107～0.5.109 加补编模式，能单独点名重编或重判某几个包。下面先按版本列前段改动，再单独写全量编译阶段与补编模式，最后统一记当前状态。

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

## 全量编译阶段（0.5.89→0.5.106）

0.5.88 跑通的是自举链 30 个包。这一阶段换成"种子根 + 全量"：用宿主铺的 20G 种子根 `/root/sai-build/fullroot`，对 `a ap d e f k612 l n t tcl x xap` 共 1150 个 Slackware 包做全量编译，边跑边修。真正的难点不在编译器，而在根环境——一路挖出六层硬伤，最后收敛到 870 成功、0 失败。

### 逐版改动

| 版本 | 改了什么 | 起因 |
|-|-|-|
| 0.5.89 | 非依赖类失败写进 `out/.state` 记 SKIP，不再每轮重试 | 1150 个包里大量包每轮重复失败，一轮跑不完 |
| 0.5.90 | 全量编译默认只编不装，别的包缺它时才按需安装 | 边编边装会污染构建根，掩盖真实的链接问题 |
| 0.5.92 | 加 `watchAux`：编译期每 700ms 扫 `work/tmp/<包>`，发现 config.sub 就地修三元组 | tarball 自带十几年前的 config.sub，`loongarch64-slackware-linux` 不被识别，configure 直接 exit 4 |
| 0.5.93 | 带 `modularize` 的多子包包体：脚本退出 0 且有产物就整包收下，子构建报错只记 warn，新增 `countFatal` | `xf86-input-vmmouse` 要 x86 的 ioperm，一个子包失败把整个 x11 打死 |
| 0.5.94～0.5.95 | 加 tar 钩子：包一层 `/usr/local/bin/tar`，解压完当场修 config.sub | 轮询监听有竞态，configure 常常抢先读到旧 config.sub（aspell 就是这么挂的） |
| 0.5.96 | `ensureGccTriple`：给 `loongarch64-unknown-linux-gnu` 建指向 `loongarch64-slackware-linux` 的软链 | clang 22 按 vendor 段找 gcc 运行时，报 `cannot find crtbeginS.o`、`-lgcc`，llvm 的 cmake 自检就死在这 |
| 0.5.97～0.5.98 | 依赖措辞正则补全：`X 版本 or higher is required`（自动转小写）、`configure: error: X is needed`、`Dependency "X" not found`、`Package requirements (...) were not met` | 缺依赖的包被误判成"不是依赖问题"跳过，一次白丢三百多个包 |
| 0.5.99 | tar 钩子的路径匹配从 `/tmp/*` 改成 `/tmp/*\|*/tmp/*` | 实际解包目录是 `/__sai/work/tmp/<包>`，钩子一次都没命中，等于没装 |
| 0.5.100 | 加 `RETRY_SKIP` 开关；依赖名修剪尾随标点（`vga:` → `vga`） | SKIP 一写入就永不重试，每改一次规则都要手工清状态表 |
| 0.5.101 | `needInstall`：按 `包名-版本-架构-构建号` 精确比对，版本不一致就升级安装，前缀必须完整匹配 | 根里已有旧版（libnftnl 1.2.8，而 nftables 要 1.3.2），按需安装只判"有没有同名包"，永远不升级 |
| 0.5.102 | `syncGroups`：只同步真正缺的组；判"组未同步"只认目录不存在 | f、k612 目录在但包少，每轮都触发整树 rsync，四十多分钟陪跑 |
| 0.5.103 | `installedBase` 同时读 `var/lib/pkgtools/packages` 与 `var/log/packages`，取条目多的那份 | 新式 pkgtools 真库在 `var/lib`，旧路径只是入口，装成功的包永远查不到 |
| 0.5.104 | `outFilesForDir`：直接扫 `out/packages` 按目录名匹配产物 | 产物名靠正则扒 SlackBuild 里的 `${TMP}/名字-`，写法一变就扒空，产物在却当没有 |
| 0.5.105 | `buildDepsFirst` 不再重编已判 SKIP 的依赖 | mlt 每轮连带重编 rnnoise，一次白烧五分钟 |
| 0.5.106 | `listPkgDirs` 改用 os.Stat 跟随软链；`findSlackBuild` 优先取与目录同名的 `<名字>.SlackBuild` | `l/libclc → ../d/llvm`、`d/libgccjit → ../d/gcc` 这类入口是软链，扫描时被当文件跳过，状态是 FAIL 却没有日志 |

### 根环境的六层硬伤

1. **包数据库被清空**：`fullroot/var/log/packages` 只剩 1 条（linuxdoc-tools），原本 1655 条；512 条旧记录躺在 `var/log/removed_packages`，全是 `-upgraded-2026-12-10/11`。恢复办法是把宿主基线 1655 条复制回去，再用 removed_packages 里最新的一份覆盖同名条目。
2. **包库路径分裂**：真库在 `var/lib/pkgtools/packages`（1660 条，含我们自己编的 leptonica 1.87、python3 3.14.10），`var/log/packages` 只是兼容入口。两边不一致时，安装成功也查不到，于是"装成功→查不到→判缺→重装"死循环。处理：把 `var/log/{packages,scripts}` 改成指向 `../../var/lib/pkgtools/*` 的相对软链，代码里再双路兜底。
3. **lib 与 lib64 两套重复库**：种子根是 `/usr/lib` 布局，Slackware 包往 `/usr/lib64` 装。链接时新 `libgio` 配旧 `libglib`，tesseract 报 `undefined reference to g_variant_builder_init_static`。处理：把 lib64 用 `--ignore-existing` 补进 lib（新文件不覆盖），再把 `/usr/lib64` 改成指向 `lib` 的软链，重跑 ldconfig。
4. **版本升级不生效**：见 0.5.101。补 `needInstall` 之后，libnftnl 1.3.2、leptonica 1.87、libblockdev 3.6 这类升级才真正落进根。
5. **产物名解析不可靠**：见 0.5.104，改成以文件名和目录名为准，不再猜 SlackBuild 的写法。
6. **软链子包漏扫**：见 0.5.106。

另外补了三个 Python 打包模块：根里 python3.14 缺 `build` 与 `installer`（\`python3 -m build\` 报 `No module named build.__main__`，那个 `build/` 是个空壳命名空间目录），setuptools 干脆没有（`setuptools.build_meta is not available`）。从宿主 3.12 拷进 `build 1.2.2`、`pyproject_hooks`、`packaging`、`installer`，再装自己编的 `python-setuptools 84.2.1`。

### 新增的三个 SlackBuild 补丁

- `pcre-nojit.patch`：pcre8 的 JIT 没有 loongarch 实现，SlackBuild 写死 `--enable-jit`，编译到 `pcre_jit_compile.c` 直接 `#error Unsupported architecture`。
- `rnnoise-os_support.patch`：rnnoise v0.2 是 x86 专用，`vec.h` 在非 AVX/NEON 分支引 opus 的 `os_support.h`（tarball 里没有），`src/x86/x86cpu.c` 是裸 cpuid 汇编。补 `OPUS_CLEAR` 的最小头，并把 x86cpu.c 换成返回 0 的桩；它的 SSE 编译单元（`-msse4.1`）仍然绕不过，最终记跳过。
- `seamonkey-ldpath.patch`：SlackBuild 里 `LD_LIBRARY_PATH=/tmp/seamonkey-build-deps/usr/lib...` 写死 `/tmp`，而 SAB 的工作目录在 `/__sai/work/tmp`，它自编的 python3.11 找不到 `libpython3.11.so.1.0`。改成 `$TMP` 并多挂一个 `usr/lib`。

### 结果

1150 个包里 **870 成功 / 280 跳过 / 0 失败**，`out/packages` 下 1085 个 txz、1.2 GB（比 870 多是因为 x11 这类包拆出几十个子包）。

| 组 | 成功 | 跳过 |
|-|-|-|
| l | 375 | 131 |
| n | 142 | 24 |
| a | 105 | 25 |
| ap | 77 | 21 |
| d | 67 | 17 |
| x | 66 | 33 |
| xap | 34 | 22 |
| t | 2 | 1 |
| tcl | 1 | 5 |
| e | 1 | 1 |

280 个跳过按原因分：没有日志的旧判定 96、Python 打包规范 60、缺依赖或缺工具 45、源码级编译错误 36、三元组旧判定 32（日志里留着 `config.sub ... loongarch64-slackware-linux failed`，是 tar 钩子修好之前判的）、x86 专有代码 8（cpufetch、cpufrequtils、cryfs、dev86、isapnptools、iucode_tool、lensfun、rnnoise）、架构不支持 3（MPlayer、qt5、syslinux）。真正上游不支持的只有二十来个，其余是旧判定残留，打开 `RETRY_SKIP` 还能再捞一批。

## 补编模式（0.5.107→0.5.109）

全量只挑 .state 里状态不是 OK 的包，一个已经 OK 但需要重编的包（换工具链、改补丁、怀疑产物是旧的）只能手改状态文件或清盘；反过来，一个判错的 SKIP 想重判，也得动状态文件。补编把这件事收成一条命令：点名单、强制重编、跑完就退，不动全局盘面。

```bash
./sab --chroot --add bc,less
```

逗号、空格、分号都能分隔，`--add` 可重复给，`--only` 留作别名。名单里的包缺依赖时，按依赖树顺序先补依赖再编本体。

### 语义

- 不看旧状态：OK 也重编，SKIP 也重判，不用碰 .state。
- 单轮：跑完名单就退，不参与全量的多轮收敛。
- 失败还原：补编前记下原状态，失败后写回原值，盘面统计不变。
- 名单校验：源码树里找不到的名字先报 ERR 剔除，剔空返回 2，不再混进「失败」里冒充编译错误。
- 退出码：0/20 只看名单本身，同时跳过全量的「共 1150，成功 870，失败 280」汇总，免得只看两个包的人被全局盘面带偏。

### 实测（g3，--chroot）

| 命令 | 结果 | 退出码 |
| --- | --- | --- |
| `--add bc,zzz-not-exist` | zzz-not-exist 报找不到后剔除，bc 强制重编成功 | 0 |
| `--add bc,less` | 两个 OK 状态的包强制重编，产物刷新 | 0 |
| `--add mlt` | 原 SKIP，重判仍失败，状态还原为 SKIP | 20 |

失败的包不写 SKIP，也不写 FAIL：原状态保持，痕迹只落在 `log/pkg/<包>.log` 与 `out/FAILED.txt`。这三个版本提交在 `43199dd`。

## 当前状态

0.5.109 在 g3 上用种子根 `/root/sai-build/fullroot`（198G，proc 已挂）跑全量 1150 包：870 成功、280 跳过、0 失败，`out/packages` 下 1085 个 txz、1.2 GB。按需安装随时把依赖装进根，需要单独重编或重判的包走 `--add` 补编，不碰盘面统计，版本升级（libnftnl 1.3.2、leptonica 1.87、libblockdev 3.6）正常生效。自举链那 30 包的记录保留在上一节：0.5.88 从空根跑通 30/30、耗时 2 小时 07 分，rootfs 留在 `/root/sai-build/sysroot`，未再改动。

0.5.89～0.5.106 的改动提交在 `31e97fb`（9 个文件，+511/−31），三个 SlackBuild 补丁与 `patches/dep-map.txt` 一起入库；补编的 0.5.107～0.5.109 提交在 `43199dd`。旧包库与旧 lib64 各留了一份 `.stale-bak`／`.seed-bak` 以便回滚。
