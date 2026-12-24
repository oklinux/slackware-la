> 飞书知识库同步副本，原文：https://my.feishu.cn/docx/W5uvdO1tyoH7OnxWk0vcBbIknne
> 同步时间：2026-12-08，内容以飞书原文为准。

<title>loongarch64 内核定制</title>

从《SAI Slackware 自动安装器设计》拆出的内核侧内容：跟踪源的选择，以及板卡级定制——基线、旧世界固件引导、syscall 兼容与 GRUB 补丁。

# 内核跟踪源

LoongArch 的内核支持进展不在主线，在陈华才（Huacai Chen）的 linux-loongson 树里。主线要等合并窗口才收，追新以 `loongarch-next` 为准，`loongarch-fixes` 只是当期修复收口，稳定但不新——把后者当"稳妥选择"属于滞后，不是稳妥。

三个入口，内容同源：

- 官方：`git://git.kernel.org/pub/scm/linux/kernel/git/chenhuacai/linux-loongson.git`
- GitHub 镜像：`github.com/chenhuacai/linux`，开发分支 `loongarch-next`
- googlesource 镜像（分支与标签列得最全）：`kernel.googlesource.com/pub/scm/linux/kernel/git/chenhuacai/linux-loongson/`

分支体系：`master` 跟随主线打底；`loongarch-next` 是下一个合并窗口的补丁集合，最新支持都在这；`loongarch-fixes` 收当期修复；`loongarch-kvm` 是虚拟化专项；另有一组 `mips-fixes` / `mips-next` / `mips-kvm` 同构分支。标签形如 `loongarch-7.4`、`loongarch-fixes-7.4-1`，对应版本线。

g3 现跑的内核 7.2.0-rc2 即出自这条线，可作为交叉验证的参照。拉取时走容器代理：`PROXY` 已配在 compile.sh，宿主手工 clone 就先 `export http_proxy=http://47.236.139.20:9880`。

**拉取要求：一律尽量拉陈华才的树**，即 `linux-loongson` 的 `loongarch-next`。不要用主线或 `loongarch-fixes` 当替代，前者滞后、后者只是修复收口，都拿不到最新支持。构建 SAI 用的内核、验证 LoongArch 新特性，都以这条线为准。

实操上不要依赖 `git clone`。代理下内核仓库体量大，SSH 会话一断 clone 进程就跟着死，`--depth=1` 也救不回来，重来一次还是从零开始。改用 gitiles 的 archive 接口直接下打包好的 tar，curl 自带断点续传，断了接着下：

```sh
export https_proxy=http://47.236.139.20:9880
cd /srv/kernel
curl -L --retry 5 -C - -o linux-loongarch-next.tar.gz \
  "https://kernel.googlesource.com/pub/scm/linux/kernel/git/chenhuacai/linux-loongson/+archive/loongarch-next.tar.gz"
tar xzf linux-loongarch-next.tar.gz -C linux-loongson
```

包约 250 MB，代理下 1 MB/s 左右，四五分钟。解出来是纯源码树，不含 git 历史，直接 `make defconfig && make -j32` 就能编。要历史再另拉，别为了历史拖慢第一次落地。

# 内核定制

SAI 的内核以陈华才的 loongarch-next 为基线，叠加安同社区（AOSC）的旧世界固件补丁。new-world 固件的机器不加补丁也能起，旧世界固件那代板子（PMON / 老 UEFI）必须这套补丁，否则在 EFI 阶段就停住。

## 基线

内核 7.4.0，取自 `kernel.googlesource.com/pub/scm/linux/kernel/git/chenhuacai/linux-loongson/+archive/loongarch-next.tar.gz`，解压到 `/srv/kernel/linux-next`。补丁来自 AOSC 的 abbs 树 `runtime-kernel/linux-kernel/autobuild/patches/`（该包共 450 个补丁，只挑 loongarch 旧世界相关的那几个）。

## 旧世界固件引导：0368

`0368-AOSCOS-loongarch-basic-boot-support-for-legacy-firmware.patch`，Miao Wang，2024-07-17，改动 efi.c / mem.c / libstub/loongarch.c 三个文件共 37 行。

机制：旧固件在 EFI 系统表、initrd 表、EFI 内存映射表里传下来的全是虚拟地址，补丁把它们无条件转回物理地址——新固件传入的物理地址转换后不变，所以两种固件共用一套逻辑。EFI Stub 侧 `GetMemoryMap()` 在旧固件上返回的项 phys_addr 是虚拟地址、virt_addr 全是 `0x1xxxx`，导致 `SetVirtualAddressMap()` 失败，补丁修正 virt_addr。判定是否旧固件靠读 DMW1 CSR，和旧世界 GRUB 移植同一判据。

## 旧世界 syscall：0375 / 0376 / 0377

`0375` 把旧世界系统调用支持放进树内 `arch/loongarch/ow_syscall/`（systable.c / signal.h / Kbuild / LICENSE / README）；`0376` 补上 `ow_syscall/Kconfig`，符号 `CONFIG_LOONGARCH_OW_SYSCALL`，默认 N。

SAB 的 `0377` 在其上做内建适配：去掉 Kconfig 的 `depends on m`，把与内核原有实现重名的 10 个 signal/select/epoll 封装改名为 `sys_la_ow_*` 并补上原型，使 `CONFIG_LOONGARCH_OW_SYSCALL=y` 时可以直接链接进 `vmlinuz`，不再只作为 `la_ow_syscall.ko` 模块存在。

旧世界 syscall 支持是 liblol 和旧世界程序在内核侧的对接口：应用层的 ABI 1.0 调用最终要落到这里翻译；内建后无需在启动阶段额外加载模块。

## GRUB 侧：0021

`0021-loongarch64-able-to-start-on-legacy-firmware.patch`，同一作者，改 `include/grub/loongarch64/efi/memory.h` 20 行。

旧固件已经把 DMW 打开，指针和 PC 都是虚拟地址。GRUB 本身位置无关不受影响，问题只在 `GRUB_EFI_MAX_USABLE_ADDRESS` 被写死成常量。补丁改成函数：读 CSR `0x181`（DMW1），按 DMW 是否使能动态给出上限，两种固件都能走。

内核 0368 和 GRUB 0021 是一对——引导器先要把自己跑起来，内核才能接管，缺哪个都停在早期阶段。

## 构建

```sh
cd /srv/kernel/linux-next
P=../abbs/runtime-kernel/linux-kernel/autobuild/patches
for n in 0368 0375 0376; do patch -p1 < $P/$n-*.patch; done
# SAB 另应用顶层 patches/linux/ 下的 0377 内建适配补丁
patch -p1 < 0377-SAB-arch-loongarch-ow_syscall-allow-building-into-vm.patch
make defconfig
./scripts/config --enable LOONGARCH_OW_SYSCALL
make olddefconfig
make -j32
```

`defconfig` 默认不开旧世界 syscall，必须显式 `--enable`；SAB 的 `--kernel` 已固定设为 `=y` 并校验，旧世界 syscall 支持会编进 `vmlinuz`。

SAB 的 `--kernel` 默认不再无条件复用本地缓存：每次先查 `loongarch-next` 最新提交，与 `work/kernel/linux-next.rev` 比对；有新提交就重新下载归档、解压源码树并重打补丁。上游检查失败时退回沿用已有源码树或归档；`--kernel-src DIR` 仍强制使用指定源码树。
每次产出新内核包后会自动清理 `out/packages` 和仓库中的旧 `kernel-generic` 包，只保留当前版本及 6.6 系列（`6.6`、`6.6.*`）。

## 实测

在 7.4.0 上：`0368`、`0375`、`0376` 三个干净打上，无 fuzz；`0371`\~`0374`（PCI root 偏移、DSDT 依赖、DMA 地址偏移、HT_RX_INT_TRANS）冲突，属于特定板子的修复，7.4 里代码已变或已被上游收下，不打。

板子级最小补丁集就是 `0368 + 0375 + 0376 + 0377`，外加 GRUB 的 `0021`。

构建产物：`vmlinux` 与 `arch/loongarch/boot/vmlinuz.efi` 均已含内建的 `sys_la_ow_*` 符号，`modules.builtin` 将旧世界 syscall 目标列为内建；不再依赖独立的 `la_ow_syscall.ko`。构建机 `make -j32` 全程 0 error、0 warning，gcc 14.2 编 7.4 没有老代码那种 -Werror 炸锅的问题。

## 与 liblol 的分工

内核管板子能不能起来，liblol 管旧程序能不能跑。liblol 在 `runtime-emulation/liblol`，用 glibc 2.44 加 68 个补丁重编一套用户态库，其中 `0058`\~`0068` 是 ABI 1.0 兼容、sigset/ucontext 适配、seccomp 兼容、clone3 移除这些。两者要配套：只有内核补丁是"起得来但跑不了旧软件"，只有 liblol 是"软件齐但机器不开机"。