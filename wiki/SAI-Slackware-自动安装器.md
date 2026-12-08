> 飞书知识库同步副本，原文：https://my.feishu.cn/wiki/JI9cwKpgRiy86nkNZe9ceT7innb
> 同步时间：2026-12-08，内容以飞书原文为准。

<title>SAI Slackware 自动安装器（loongarch64 / Go）</title>

SAI 是跑在 initramfs 里的 Slackware 安装器：Go 单进程，tcell 终端界面与 net/http Web 服务共用同一套业务状态，同一时间只有一端能操作，另一端只读。全程不依赖 X11、Wayland、Qt、GTK。

磁盘操作、包安装、引导部署一律调用系统原生工具：lsblk、sfdisk、cfdisk、mkfs.\*、mkswap、swapon、installpkg、grub-install。不重写分区算法，不重写包管理器，保证与 Slackware 原生行为一致。

# 边界与前提

- 只支持 loongarch64。引导只有 `loongarch64-efi` 一条路，没有 BIOS 传统引导。
- ISO 是唯一介质，只读。不能往介质写配置文件、日志或令牌。
- 分区方案只有 GPT + ESP。
- 运行身份 root，无 TLS，Web 只面向内网。
- 纯 Go，`CGO_ENABLED=0`，交叉编译到 loong64，产出单个静态二进制。

# 技术选型

| 能力 | 选型 | 说明 |
|-|-|-|
| 终端界面 | tcell/v2 | 纯 Go，内置上万条 terminfo，不依赖系统 terminfo 数据库 |
| Web 服务 | net/http 标准库 | 不需要第三方 HTTP 框架 |
| 页面资源 | go:embed | HTML、CSS 编进二进制，不依赖外部文件 |
| 外部命令 | os/exec + context | 超时、捕获输出、错误链全走标准库 |
| 日志 | log/slog | 结构化，多路输出 |
| 并发 | goroutine + sync | 终端与 Web 各一个 goroutine，状态用 RWMutex |

整个项目只有一个第三方依赖：`github.com/gdamore/tcell/v2`。其余全部标准库。这是 Go 相对 C++ 最直接的收益——不用 Crow、不用 asio、不用手写 HTTP 解析、不用管 terminfo 文件。

# 架构

## State

全局唯一实例，包级变量 + 构造函数。用 `sync.RWMutex`，读多写少：渲染和接口读快照走 RLock，状态推进走 Lock。锁的临界区必须短，绝不跨越命令执行——`mkfs` 跑三分钟若持锁，`/api/state` 会全部卡死，前端会以为服务挂了。

```go
type State struct {
    mu    sync.RWMutex
    phase Phase
    owner Owner
    ownerAddr string
    ownerSeen time.Time
    progress  int
    task      string
    // ...
}

func (s *State) Snapshot() Snapshot {
    s.mu.RLock()
    defer s.mu.RUnlock()
    return Snapshot{ /* 值拷贝 */ }
}

func (s *State) SetProgress(p int, task string) {
    s.mu.Lock()
    s.progress, s.task = p, task
    s.mu.Unlock()
}
```

渲染一律用 `Snapshot()`：拷出值，解锁，再画。

## 控制权

执行期间不需要控制权——没有人发指令，也不需要谁点按钮。只在等输入和出错时检查。

```go
type Phase int
const (
    WaitingInput Phase = iota
    Running
    Error
    Done
)

type Owner int
const (
    NoOwner Owner = iota
    Term
    Web
)
```

| 阶段 | 谁能操作 | 空闲超时 |
|-|-|-|
| WaitingInput | owner，无主则认领 | 5 分钟释放 |
| Running | 全部只读 | 不计时，锁死 |
| Error | owner，无主则认领 | 5 分钟释放 |
| Done | 只读，只剩重启与 chroot | 不计时 |

Running 阶段所有抢占请求返回 409，终端按键忽略，只刷进度。出错转 Error 时 Running 自动解除，这时才允许“重试 / 切专家 / 进 shell”。

## 两个后端

- **终端后端**：主 goroutine 用 tcell。`PollEvent` 拿按键与尺寸事件，配合 `time.Ticker` 定时重绘，一个 `select` 同时处理事件、定时刷新和退出信号。经典蓝底白字、反白高亮、单线边框。方向键、回车、ESC、PageUp/PageDown。串口 vt100 自动关彩色。
- **Web 后端**：独立 goroutine 跑 `http.Server`。页面深蓝底、白字、选中行高亮，手机与电脑都能用，界面中文。前端每秒轮询 state 与 log。

终端文案全部 ASCII。原因不是 locale——tcell 自己处理 UTF-8 和宽字符，不依赖 glibc locale——而是内核控制台默认字体没有汉字字形，即使字节正确屏幕上也是方块。要中文得 `setfont` 加载 unifont 之类的 CJK 字体，1.5 MB 起步，为一个救急界面不值。Web 端浏览器自带字体，中文随便用。

## 业务核心与工具层

业务核心纯逻辑，无 UI 输出：disk、flow、pkg、sysconf、boot、detect。工具层统一封装 `exec.CommandContext`：设超时、分别捕获 stdout 与 stderr、记录退出码、全部写日志、失败返回包了上下文的 error。

```go
func Run(ctx context.Context, name string, args ...string) (string, error) {
    ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
    defer cancel()
    cmd := exec.CommandContext(ctx, name, args...)
    var out, errb bytes.Buffer
    cmd.Stdout, cmd.Stderr = &out, &errb
    err := cmd.Run()
    log.Info(name, "args", args, "out", out.String(), "err", errb.String())
    if err != nil {
        return out.String(), fmt.Errorf("%s: %w (%s)", name, err, errb.String())
    }
    return out.String(), nil
}
```

分区与格式化命令一律用结构化参数传，不拼字符串；执行前把完整命令行打进日志，出问题能一眼看出格式化的是哪块盘。

## 目录结构

```text
sai/
├── go.mod
├── main.go
├── Makefile
└── internal/
    ├── state/      状态、阶段、控制权
    ├── detect/     介质判定、显示器与串口探测
    ├── disk/       磁盘枚举、分区、格式化、挂载
    ├── flow/       自动模式、专家模式
    ├── pkg/        包安装
    ├── sysconf/    时区、主机名、用户、rc.d、initrd
    ├── boot/       GRUB 安装与 grub.cfg 生成
    ├── run/        命令封装
    ├── log/        环形缓冲与文件输出
    ├── term/       tcell 后端
    └── web/        http 后端
        └── assets/index.html
```

# 启动时序

1. main 无参数启动，初始化日志，写启动时间。
2. 从 `/proc/cmdline` 读参数：`sai.lang`、`sai.pkg` 等，作为默认值来源。
3. detect 判定是否由 ISO 根启动，结果只影响提示文案，不影响权限模型。
4. 探测显示输出：`/sys/class/drm/card*-*/status` 是否有 `connected`，`/proc/cmdline` 是否有 `console=ttyS*`。
5. 初始化 State。
6. 起 Web goroutine，绑端口，结果回写状态；失败标记不可用，不阻断终端。
7. 按探测结果决定是否初始化 tcell。有屏或有串口就初始化，真无头跳过。
8. 两个后端各自读快照、渲染、处理输入；写操作先校验控制权。
9. 退出时先 `server.Shutdown`，再关 screen，最后等 goroutine 收敛。

“有没有显示器”不能靠初始化失败来判断：无显示器时 tcell 照样能初始化，只是往一块没人看的 tty 写。只能看 drm 状态和 cmdline。

| 探测结果 | 判定 | 行为 |
|-|-|-|
| 有 connected 输出口 | 有显示器 | 正常初始化终端，终端是主入口 |
| 无输出口但有 console=ttyS | 只有串口 | 正常初始化，强制关彩色 |
| 两者都没有 | 真无头 | 跳过终端，只留 Web |

# Web 服务

## 端口与监听

绑 `:0` 让内核分配，不硬编码 8080/8081/8082，端口占用这类失败直接消失。用 `net.Listen("tcp", ":0")` 拿到实际地址后传给 `server.Serve`，端口写进日志与终端提示。监听 `0.0.0.0`。

## 接口

| 接口 | 方法 | 权限 | 说明 |
|-|-|-|-|
| `/` | GET | 只读 | 向导页面 |
| `/api/state` | GET | 只读 | 状态快照 JSON |
| `/api/log` | GET | 只读 | 增量日志，带 since 游标 |
| `/api/claim` | POST | 认领 | 取得控制权，下发 cookie |
| `/api/action` | POST | 需控制权 | 推进流程 |
| `/api/shell` | POST | 需控制权 | 执行 shell，串行 |

## 认领

- `GET /` 只返回页面，不触发认领。
- 页面加载完，前端 JS 立刻 `POST /api/claim`。只有真正渲染了页面的浏览器才会提交，扫描器与端口探测只发 GET，不会抢先。
- owner 为空时把请求 IP 记为 owner，下发 `sai_owner` cookie；已有 owner 时返回 viewer 角色与控制端地址。
- 校验用 IP + cookie 双因子：IP 挡跨网段，cookie 区分同一出口 IP 下的不同浏览器。
- owner 空闲 5 分钟自动释放（仅 WaitingInput / Error 计时），清了缓存或换手机后能重新认领。
- 写操作额外校验 `Origin`：必须是本机 IP 和端口，或为空（命令行 curl）。
- 来源非 RFC1918 一律 403，不依赖“内网”这个假设。

## 幂等与日志游标

幂等靠阶段校验：每个 action 绑定一个 expect step，不匹配直接 409 并返回当前步骤。手机连点第二下时步骤已推进，天然被拒；Running 阶段一律拒绝。请求体可带 req_id，服务端留最近 16 个防网络重发。

日志环形缓冲按 seq 递增编号，不能用切片下标——回绕后下标失效。

```text
GET /api/log?since=87
→ {"lines": [...], "oldest": 87, "next": 104}
since < oldest - 1 时返回 {"gap": true, ...}，前端标断档，不假装连续
```

# 业务流程

## 自动模式

1. 环境校验：启动方式、内存、磁盘最低容量，过滤不达标设备。
2. 列出磁盘，标注哪些已有分区数据。识别 `/dev/sdX`、`/dev/nvme0n1`、`/dev/mmcblk0` 三种命名，分区拼名按设备类型取分隔符。
3. 目标盘正被挂载、属于 LVM PV 或 mdraid 成员时，拒绝并说明原因。
4. 选择目标盘，弹出高危二次确认：整盘数据将清除。
5. 选择分区方案：EFI 标准 / EFI 无 swap 两档。
6. 选择包策略：完整安装 / 精简基础安装。
7. 配置收集：时区、主机名、root 密码、可选普通用户。
8. 执行链路：分区 → 格式化 → 挂载 → 校验安装源 → 装包 → 生成 fstab → 系统配置 → 装 GRUB。
9. 完成：重启系统 / 进入 chroot 调试。

## 专家模式

对齐原版 setup 自由度：不自动分区，调 cfdisk 手工分区；手工指定挂载点，支持独立 /boot、/home、/data；手工勾选包组甚至单包；手工配置时区、主机名、用户、rc.d 开关；手工确认 GRUB 位置与参数。执行过程与日志同样同步到网页。

## 出错处理

任务失败进入 Error，解除 Running 锁，给三个选项：重试、切专家模式、进 shell 排查。重试从失败的那一步重新开始，不退回起点。

# 磁盘与引导

## 分区与卷标

只做 GPT + ESP。卷标统一不超过 11 个字符——FAT32 的 ESP 只认这么长，全系统跟着这条走。

| 挂载点 | 文件系统 | 卷标 |
|-|-|-|
| /boot/efi | vfat (FAT32) | SLK-ESP |
| /boot | ext4（非必选） | SLK-BOOT |
| / | ext4 | SLK-ROOT |
| /home | ext4（非必选） | SLK-HOME |
| /data | ext4（非必选） | SLK-DATA |
| swap | swap | SLK-SWAP |

mkfs 显式写 block size：`mkfs.ext4 -b 4096 -L SLK-ROOT`。LoongArch 内核页大小有 4K 和 16K 两种，block 大于 page 挂不上。重装同一块盘前先 `wipefs -a`，卷标撞名会解析错。

fstab 全部用卷标，最后两列别写错：根是 `1 1`，其它 ext4 是 `0 2`，ESP 是 `0 1`，swap 是 `0 0`。

```text
LABEL=SLK-ROOT  /         ext4  defaults    1 1
LABEL=SLK-ESP   /boot/efi vfat  umask=0077  0 1
LABEL=SLK-HOME  /home     ext4  defaults    0 2
LABEL=SLK-SWAP  none      swap  sw          0 0
```

## 安装 GRUB

chroot 之前先把内核视图挂进目标根，UEFI 下 efivars 不能省，grub-install 要写 NVRAM。

```sh
mount --bind /dev  /mnt/dev
mount --bind /proc /mnt/proc
mount --bind /sys  /mnt/sys
mount --bind /sys/firmware/efi/efivars /mnt/sys/firmware/efi/efivars

chroot /mnt grub-install --target=loongarch64-efi \
    --efi-directory=/boot/efi --bootloader-id=Slackware --recheck
```

龙芯固件对 efibootmgr 写启动项的支持参差，必须同时铺一份 removable fallback：

```sh
mkdir -p /mnt/boot/efi/EFI/BOOT
cp /mnt/boot/efi/EFI/Slackware/grubloongarch64.efi \
   /mnt/boot/efi/EFI/BOOT/BOOTLOONGARCH64.EFI
```

少了这一步，NVRAM 没写进去时固件找不到启动项，人以为装失败了。

上面这些 grub 工具不在 initramfs 里。实测该镜像的 /sbin 目录没有任何 grub 命令，chroot 进去第一条就会 command not found。要先把 ISO 里的 grub 包装进目标根，再 chroot 执行：

```sh
ROOT=/mnt installpkg /cdrom/slackware64/a/grub-*.txz
```

## grub.cfg 自写

不用 grub-mkconfig。安装器完全知道自己把系统装在哪，不需要探测，也就不需要 grub-probe 和 `/dev/disk/by-uuid`，os-prober 那一堆问题一并消失。

```text
search --no-floppy --label SLK-ROOT --set=root
linux  /boot/vmlinuz root=LABEL=SLK-ROOT ro quiet
initrd /boot/initrd.gz
```

代价是失去多系统自动探测，装新系统的场景可以不要这笔。卸载顺序倒着来：efivars → sys → proc → dev → 根挂载点。

## 老固件的备选引导

昆仑固件各版本对 efibootmgr 的支持参差，早期板子存在写不进 NVRAM、或断电后启动项丢失的情况。安装器不去判断固件型号，直接把三个落点全部铺好，合计不到 2 MB。

| 落点 | 路径 | 可靠性 |
|-|-|-|
| NVRAM 启动项 | efibootmgr 写入，无路径 | 新固件正常，g3 实测可写 |
| Removable fallback | `EFI/BOOT/BOOTLOONGARCH64.EFI` | UEFI 规范默认路径，多数固件自动扫 |
| Shell 脚本 | `EFI/BOOT/startup.nsh` | 仅当固件自动进 Shell 时生效 |

脚本内容两行：

```text
@echo -off
\EFI\BOOT\BOOTLOONGARCH64.EFI
```

三个落点都失败时，完成页给出人工路径：开机进固件 setup，在启动项里手动添加 `\EFI\BOOT\BOOTLOONGARCH64.EFI`。这条提示要写进日志，否则用户对着黑屏无从下手。

边界：3A4000 及更早是 mips64，引导走 PMON 配 `boot.cfg`，与 GRUB 完全两套。本版不覆盖，后续再单独规划；本版只对 loongarch64 负责。

# 包安装

installpkg 没有 --root 参数，目标根靠环境变量。

```sh
mkdir -p /mnt/var/log/packages /mnt/var/log/scripts
env ROOT=/mnt PATH=/mnt/sbin:/mnt/bin:/sbin:/bin:/usr/sbin:/usr/bin \
    installpkg /tmp/pkgs/foo.txz
```

- doinst.sh 里的 ldconfig 会更新 initramfs 自己的 cache，不是目标系统的。装完全部包后统一收尾一次：`chroot /mnt /sbin/ldconfig`。
- 按包组顺序装：a → ap → d → l → n → x → xap → xfce → kde → t → tcl → y。aaa_base、aaa_elflibs 必须在前面，不能并行。
- initramfs 里要带 pkgtools 全套、bash、tar、gzip、xz、zstd、coreutils 子集。busybox 覆盖不全，稳妥做法是带真的 bash 和 tar。

# 系统配置

- 密码走 stdin，不走命令行，避免出现在 ps 里：`printf '%s:%s\n' root "$PASS" | chroot /mnt chpasswd`。Web 表单传密码本身是明文 HTTP，只能保证不写日志、不回显、不进历史。
- 生成 initrd 必须带卷标，否则 root=LABEL= 是空的：`mkinitrd_command_generator.sh -k $KVER -f ext4 -r LABEL=SLK-ROOT -o /boot/initrd.gz`。generic 内核跳过这步重启就是 kernel panic。
- Slackware 特有：服务开关是文件权限 `chmod +x /etc/rc.d/rc.sshd`；`/etc/mtab` 软链到 `/proc/mounts`；`hwclock --systohc --utc` 并在 `/etc/clock` 写 UTC。

# 日志

内存环形缓冲供 Web 实时读，持久化只有两个位置：`/tmp/sai-install.log`（tmpfs，重启即失）和安装完成后拷到目标系统的 `/var/log/sai-install.log`。ISO 只读，不能往介质写。

用 `log/slog` 输出结构化文本，字段：时间、级别、内容。级别 INFO 流程、WARN 风险、ERROR 失败。Web shell 的每条命令与输出一并写入。安装结束打印日志路径。

# 降级

| 情况 | 结果 |
|-|-|
| 终端正常、Web 失败 | 仅终端可用，提示网页服务无法启动 |
| 终端失败、Web 成功 | 纯网页远程安装 |
| 两者都失败 | 控制台文本报错退出，提示手动安装 |
| 真无头、Web 失败 | 无法自救，只能重启重试。靠绑 0 端口、DHCP 兜底、驱动齐全把这类失败压到最低 |

网络侧兜底：DHCP 三轮各 15 秒，全失败转 link-local 并开 mDNS。无头机器最常见的就是网线插着但没拿到地址。串口存在时日志同时输出一份到 `console=ttyS*`，这是现场唯一的窗口。

# 构建与打包

```makefile
GOARCH ?= loong64
TAGS   ?=

sai:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) \
	go build $(if $(TAGS),-tags "$(TAGS)") \
	    -trimpath -ldflags="-s -w" -o sai .

all: sai
```

```sh
make                 # 双后端都在，约 9 MB
make TAGS="noweb"    # 只留终端，极小
make TAGS="noterm"   # 只留网页
```

- `CGO_ENABLED=0` 就是纯静态，不需要 `-static`。产出的 `sai` 不依赖任何 .so，initramfs 里只放二进制。
- tcell 内置 terminfo，**不需要带 `/etc/terminfo` 目录**，这一整块工作消失了。
- 裁剪用 build tag：`//go:build !noweb` 包住 web 包，`//go:build !noterm` 包住 term 包。
- 产物 9–10 MB，`-s -w` 后约 8 MB。若嫌大可加 `upx --lzma` 压到 3 MB 左右，代价是启动多几十毫秒、部分内核配置下无法执行，initramfs 场景一般不用。
- 在 g3 本机编译，也可在任意机器交叉编译：`GOOS=linux GOARCH=loong64`。
- 参数从 `/proc/cmdline` 读，如 `sai.lang=zh_CN sai.pkg=full`，做自定义 ISO 时在菜单里加一行即可，不用重编。
- initramfs 自带工具见 14.4。实测只需补 grub 的 loongarch64-efi 包，其余 pkgtools、busybox、bash、tar/xz、e2fsprogs、parted 镜像里都已经有，不必再带。

# 测试清单

1. EFI 环境自动模式完整安装，重启能进系统。
2. eMMC / SD 卡作为目标盘，`mmcblk0` 命名与分区拼名正确。
3. NVRAM 写启动项失败时，`BOOTLOONGARCH64.EFI` 仍能启动。
4. 目标盘正被挂载、属于 LVM PV 或 mdraid 成员时拒绝并提示。
5. 分区完成、装包前断电，重入后识别残留并允许继续。
6. 专家模式手工分区、自定义挂载点、自选包组。
7. Web 认领：第一个打开的浏览器成为控制端，第二个只读并显示控制端地址。
8. 控制端关闭 5 分钟后被接管；安装超过 5 分钟（Running）不被误释放。
9. 浏览器中途断开重连，状态与日志连续，日志断档时给出 gap 标记。
10. 串口终端运行自动关彩色，字符不乱码。
11. 端口随机分配后提示正确，手机能访问。
12. DHCP 失败转 link-local 后仍可通过 mDNS 发现。
13. Web 服务启动失败降级、终端失效降级两条路径。
14. Web shell 串行执行、命令与输出完整入日志。
15. 不同固件版本（3A5000 / 3A6000）启动验证。
16. 并发：安装期间持续轮询 state 与 log，界面不卡、无 data race（`-race` 构建跑一遍）。

# 实测：镜像与 initrd 结构

样本：slackware64-current-loong64-2024112609-DVD.iso，4,422,221,824 字节，md5 acd3031cd698209d56fc6e059e47bfc9。以下均为对该镜像实际解包核实的结论，不是推测。

## 引导链

- EFI/BOOT/BOOTLOONGARCH64.EFI 加 EFI/BOOT/grub.cfg，默认第一项直接引导。
- 内核在 /kernels/generic/vmlinuz。
- initrd 实际路径是 /isolinux/initrd.img，44M，xz 压缩 cpio；EFI/BOOT/initrd.img 是同一份副本。
- 默认 cmdline 已含 console=ttyS0,115200 console=tty vga=normal load_ramdisk=1 prompt_ramdisk=0 ro nomodeset；第二菜单项去掉 nomodeset 走 KMS。无头机器开箱即有串口输出，不用自己加参数。

## initramfs 内部

3652 个条目。init 不是脚本：

```text
/init  ->  sbin/init  ->  bin/busybox
```

inittab 只有一条 sysinit：

```text
::sysinit:/etc/rc.d/rc.S
```

rc.S 的执行顺序：挂 proc/sys/efivarfs → instrootpw 设 root 密码 → swapon → ldconfig → syslogd/klogd → modprobe loop → udev（指定 noudev 时改走老式 USB 探测）→ zram swap → fakedate → rc.inet1 → LVM → 写 motd → read BOGUS_LOGIN 假登录（阻塞等回车）→ 返回后由 inittab 的 respawn 起一个 sh。

## 接入点修正

原设计写“改 init”不成立，init 是 busybox 二进制。实际接入点改为改 inittab 一行：

```text
::sysinit:/sbin/rc.sai
```

配一个 wrapper，rc.S 原样保留：

```sh
#!/bin/sh
if [ -x /sbin/sai ]; then
  /sbin/sai
fi
exec /bin/sh /etc/rc.d/rc.S
```

顺序上 SAI 必须早于 rc.S 里的 read BOGUS_LOGIN，否则无头机器会卡在假登录等回车。

## 已具备的工具，不必自带

initramfs 里已经有的东西，原设计把它们列为“需要搬进去”的工作量，可以直接划掉：

- pkgtools：/sbin/installpkg、/sbin/pkgtool。
- 分区：sgdisk、gdisk、sfdisk、cfdisk、parted、partprobe、partx。
- 文件系统：mkfs.ext4、mke2fs、mkfs.fat、mkdosfs、mkfs.vfat、e2label、tune2fs、resize2fs、swaplabel。
- 挂载与切换：mount、chroot、switch_root、pivot_root、losetup、blkid。
- shell 与界面：/bin/bash、sed、awk、dialog。
- 远程：dropbear、ssh、scp。
- 压缩：xz、xzcat、cpio、tar。

SAI 只需放入自己的 Go 二进制（约 9MB），不用复制工具链。

## 缺 GRUB

/sbin 下没有任何 grub 工具。chroot 装引导前必须先 installpkg 装 a/grub 包，见 7.2 的补充。

## 已有的无人值守钩子

- instrootpw=<密码>：rc.S 读内核参数直接 chpasswd，不需要交互。
- SeTnet boot：/usr/lib/setup/SeTnet boot 读配置自动配网。
- SLACK_KERNEL=<名>：把内核名传给 setup。
- noudev：跳过 udev 走老式探测。
- kbd=<布局>：跳过键盘选择，直接 loadkeys。

SAI 复用这套命名约定，不另发明参数。

## 差异汇总

1. 接入点从“改 init”改为“改 inittab 的 sysinit”。
2. 工具链自带的工作量作废，initramfs 已齐全。
3. GRUB 需先装包，7.2 已补一步。
4. 内核参数复用 instrootpw、SeTnet、SLACK_KERNEL，不自造。

# 模拟与验证环境

安装器要动块设备，验证必须分两层：一层验证"装得对不对"，一层验证"装完能不能起"。前者用 Docker 加 loop 镜像，秒级重置、能进 CI；后者必须虚拟机加真实固件，慢但对。两条不能互相替代。

## Docker 能覆盖什么

分区、格式化、挂载、installpkg、生成 fstab、写 grub.cfg 都是普通块设备与文件操作，privileged 容器加 loop 镜像完全够用。一份十六 G 的 raw 镜像当磁盘，出错删了重来。

```bash
# 宿主建盘
truncate -s 16G /srv/test/disk.img
losetup -fP --show /srv/test/disk.img     # 假设 /dev/loop0

# 容器里跑，把 loop 设备与安装源都挂进去
docker run --rm --privileged \
  -v /srv/test:/t -v /cdrom:/cdrom \
  --device /dev/loop0 \
  sai-build:loong64 /sai/sai
```

Docker 覆盖不到的四件事：grub-install 写 NVRAM（容器里没有 efivars）、装完能不能启动、/proc/cmdline 与 drm 探测（看到的是宿主内核，detect 会读错）、固件对 EFI/BOOT 默认路径的扫描行为。

## 前置改造：非交互入口

终端与网页两个入口在容器里都用不了：没有 tty，也没人点网页。要加一套环境变量入口，和 cmdline 的 sai.\* 是同一组语义。

```bash
SAI_AUTO=1 \
SAI_DISK=/dev/loop0 \
SAI_SCHEME=swap \
SAI_PKG=base \
SAI_ROOTPASS=test123 \
/sai/sai
```

跑完以退出码表示结果，日志照旧落 /var/log/sai.log。这就是 CI 的形态：一条命令、一个退出码、一份产物。

## 已知障碍

- disk.List() 现在把 loop\* 全部跳过，模拟盘不会出现在列表里。要么 SAI_DISK 显式指定时绕过枚举，要么加 SAI_ALLOW_LOOP。
- grub-install 要写 NVRAM，容器里 /sys/firmware/efi/efivars 不存在。容器路径下改传 --no-nvram，removable fallback 与 startup.nsh 照跑，这部分仍可验证。
- detect 读的是宿主 /proc/cmdline 和宿主 drm，容器里必然误判。要支持 SAI_FAKE_DISPLAY 与 SAI_FAKE_SERIAL 覆盖探测结果。
- 容器内的 parted、mkfs.vfat、mkfs.ext4、mkswap 版本必须与安装镜像一致，否则 4K block 之类的行为差异会掩盖真问题。

## KVM 端到端

只有这里能回答"固件能不能从 EFI/BOOT/BOOTLOONGARCH64.EFI 找到启动项、内核能不能起到登录、initrd 里模块够不够"。g3 是 loongarch 真机，/dev/kvm 可用，可硬件加速；但系统里没有 qemu，Slackware 包也没有 loongarch 版，需要源码编（七以上版本才支持 loong64）。另外需要一份 loongarch UEFI 固件，edk2-loongarch64 或板子固件 dump。

## g3 现状实测

| 项 | 状态 |
|-|-|
| /dev/kvm | 存在，crw-rw-rw- 1 root kvm 10,232 |
| /dev/loop-control | 存在，loop 镜像可用 |
| docker 镜像 | sai-build:loong64 与 loong64-init，各 13.8G |
| qemu-system-loongarch64 | 不存在，需源码编译 |
| loongarch UEFI 固件 | 未准备 |

顺序上先走 Docker 这条：用 loop 镜像跑一遍基础包装机，逐项核对分区表、fstab、grub.cfg 三个产物；稳定之后再编 qemu 做启动验证。