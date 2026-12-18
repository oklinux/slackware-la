// Package disk 负责磁盘枚举、分区、格式化、挂载。
//
// 只做 GPT + ESP。卷标统一不超过 11 个字符——FAT32 的 ESP 只认这么长，
// 全系统跟着这条走，fstab 也全部用卷标，不用 UUID。
package disk

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"sai/internal/log"
	"sai/internal/run"
)

// 卷标常量。11 字符上限，别改长。
const (
	LabelESP  = "SLK-ESP"
	LabelBoot = "SLK-BOOT"
	LabelRoot = "SLK-ROOT"
	LabelHome = "SLK-HOME"
	LabelData = "SLK-DATA"
	LabelSwap = "SLK-SWAP"
)

// Scheme 是分区方案。
type Scheme int

const (
	EFIWithSwap Scheme = iota // ESP + swap + root
	EFIOnly                   // ESP + root
)

// Disk 是一块候选磁盘。
type Disk struct {
	Dev      string   `json:"dev"`
	Name     string   `json:"name"`
	Model    string   `json:"model"`
	Size     string   `json:"size"`
	Bytes    uint64   `json:"bytes"`
	Mounted  []string `json:"mounted"`
	LVMPV    bool     `json:"lvm_pv"`
	MDMember bool     `json:"md_member"`
	HasData  bool     `json:"has_data"` // 已有分区或文件系统签名
}

// List 枚举候选磁盘，过滤 loop / ram / sr / rom / dm。
func List() ([]Disk, error) {
	ents, err := os.ReadDir("/sys/block")
	if err != nil {
		return nil, err
	}
	var out []Disk
	for _, e := range ents {
		name := e.Name()
		if skipDevice(name) {
			continue
		}
		d := Disk{Dev: "/dev/" + name, Name: name}
		d.Model = readTrim("/sys/block/" + name + "/device/model")
		d.Size = readTrim("/sys/block/" + name + "/size")
		if n, err := strconv.ParseUint(d.Size, 10, 64); err == nil {
			d.Bytes = n * 512
			d.Size = human(d.Bytes)
		}
		d.Mounted = mountsOf(d.Dev)
		d.LVMPV = isLVMPV(d.Dev)
		d.MDMember = isMDMember(name)
		d.HasData = hasPartitions(name)
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func skipDevice(name string) bool {
	for _, p := range []string{"loop", "ram", "sr", "fd", "dm-", "zram"} {
		if strings.HasPrefix(name, p) {
			// 容器里用 loop 镜像模拟整盘：只有显式放行时才列出来
			if p == "loop" && os.Getenv("SAI_ALLOW_LOOP") == "1" {
				continue
			}
			return true
		}
	}
	return false
}

func readTrim(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func human(b uint64) string {
	const g = 1 << 30
	if b >= g {
		return fmt.Sprintf("%.1fG", float64(b)/float64(g))
	}
	return fmt.Sprintf("%.0fM", float64(b)/(1<<20))
}

// mountsOf 返回该设备及其分区当前挂载点。
func mountsOf(dev string) []string {
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if f[0] == dev || strings.HasPrefix(f[0], dev) {
			out = append(out, f[1])
		}
	}
	return out
}

func isLVMPV(dev string) bool {
	b, err := os.ReadFile("/proc/mounts")
	_ = b
	if err != nil {
		return false
	}
	// LVM PV 不挂在 /proc/mounts，用 lvm 的元数据目录判断
	if _, err := os.Stat("/etc/lvm/backup"); err == nil {
		out, _ := run.Quiet(context.Background(), "pvs", "--noheadings", "-o", "pv_name")
		if out != nil && strings.Contains(out.Out, dev) {
			return true
		}
	}
	return false
}

func isMDMember(name string) bool {
	if _, err := os.Stat("/sys/block/" + name + "/md"); err == nil {
		return true
	}
	b, err := os.ReadFile("/proc/mdstat")
	if err != nil {
		return false
	}
	return strings.Contains(string(b), name)
}

func hasPartitions(name string) bool {
	base := "/sys/block/" + name + "/" + name
	ents, err := os.ReadDir("/sys/block/" + name)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), name) && e.Name() != name {
			return true
		}
	}
	_ = base
	return false
}

// PartName 按设备类型拼分区名：sdX1 / nvme0n1p1 / mmcblk0p1。
func PartName(dev string, idx int) string {
	base := filepath.Base(dev)
	if strings.HasPrefix(base, "nvme") || strings.HasPrefix(base, "mmcblk") ||
		strings.HasPrefix(base, "md") {
		return fmt.Sprintf("%s%d", dev, idx)
	}
	// sdX / vdX / hdX 直接接数字
	if len(base) > 0 && base[len(base)-1] >= '0' && base[len(base)-1] <= '9' {
		return fmt.Sprintf("%sp%d", dev, idx)
	}
	return fmt.Sprintf("%s%d", dev, idx)
}

// CheckTarget 校验目标盘能否安装。
func CheckTarget(d Disk) error {
	if len(d.Mounted) > 0 {
		return fmt.Errorf("%s 正在被挂载（%s），不能作为安装目标", d.Dev, strings.Join(d.Mounted, ", "))
	}
	if d.LVMPV {
		return fmt.Errorf("%s 是 LVM 物理卷，请先在 LVM 里处理", d.Dev)
	}
	if d.MDMember {
		return fmt.Errorf("%s 是 mdraid 成员，请先停掉阵列", d.Dev)
	}
	if d.Bytes < 8<<30 {
		return fmt.Errorf("%s 只有 %s，小于 8G 下限", d.Dev, d.Size)
	}
	return nil
}

// Layout 描述一棵待创建的树。
type Layout struct {
	Dev     string
	Scheme  Scheme
	SwapMiB int // EFIWithSwap 时生效，0 表示按内存大小自动算
}

// Parts 是分区结果。
type Parts struct {
	ESP  string
	Swap string
	Root string
}

// Prepare 清签名并按方案分区。
func Prepare(ctx context.Context, l Layout) (Parts, error) {
	var p Parts
	log.Step("准备磁盘 %s", l.Dev)

	// 重装同一块盘前先 wipefs，卷标撞名会解析错
	if _, err := run.Do(ctx, "wipefs", "-a", l.Dev); err != nil {
		log.Warn("wipefs 清理签名失败（可忽略）：%v", err)
	}
	if _, err := run.Do(ctx, "parted", "-s", l.Dev, "mklabel", "gpt"); err != nil {
		return p, fmt.Errorf("写 GPT 失败：%w", err)
	}

	const (
		espStart = "1MiB"
		espEnd   = "513MiB"
	)
	p.ESP = PartName(l.Dev, 1)
	if _, err := run.Do(ctx, "parted", "-s", l.Dev, "mkpart", "ESP", "fat32", espStart, espEnd); err != nil {
		return p, fmt.Errorf("创建 ESP 失败：%w", err)
	}
	if _, err := run.Do(ctx, "parted", "-s", l.Dev, "set", "1", "esp", "on"); err != nil {
		return p, fmt.Errorf("设置 esp 标志失败：%w", err)
	}

	switch l.Scheme {
	case EFIWithSwap:
		swapMiB := l.SwapMiB
		if swapMiB == 0 {
			swapMiB = autoSwapMiB()
		}
		// 按内存算出来的 swap 可能比盘还大（容器里看到的是宿主内存），
		// 必须按实际盘容量截断，并给根分区留够空间
		if lim := swapLimitMiB(l.Dev); swapMiB > lim {
			log.Warn("swap %dMiB 超过盘容量允许值，截到 %dMiB", swapMiB, lim)
			swapMiB = lim
		}
		swapStart := "513MiB"
		swapEnd := fmt.Sprintf("%dMiB", 513+swapMiB)
		p.Swap = PartName(l.Dev, 2)
		if _, err := run.Do(ctx, "parted", "-s", l.Dev, "mkpart", "swap", "linux-swap", swapStart, swapEnd); err != nil {
			return p, fmt.Errorf("创建 swap 失败：%w", err)
		}
		p.Root = PartName(l.Dev, 3)
		if _, err := run.Do(ctx, "parted", "-s", l.Dev, "mkpart", "root", "ext4", swapEnd, "100%"); err != nil {
			return p, fmt.Errorf("创建根分区失败：%w", err)
		}
	case EFIOnly:
		p.Root = PartName(l.Dev, 2)
		if _, err := run.Do(ctx, "parted", "-s", l.Dev, "mkpart", "root", "ext4", espEnd, "100%"); err != nil {
			return p, fmt.Errorf("创建根分区失败：%w", err)
		}
	}

	if _, err := run.Do(ctx, "partprobe", l.Dev); err != nil {
		log.Warn("partprobe 返回非零，继续尝试格式化：%v", err)
	}
	log.Info("分区完成：ESP=%s swap=%s root=%s", p.ESP, p.Swap, p.Root)
	return p, nil
}

// swapLimitMiB 返回 swap 分区可用的上限：整盘容量减去 ESP、根分区预留。
func swapLimitMiB(dev string) int {
	b, err := os.ReadFile("/sys/block/" + filepath.Base(dev) + "/size")
	if err != nil {
		return 2048
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 2048
	}
	total := int(n * 512 / (1 << 20))
	lim := total - 513 - 4096 // 根分区至少留 4G
	if lim < 512 {
		lim = total - 513 - 1024
	}
	if lim < 256 {
		lim = 256
	}
	return lim
}

func autoSwapMiB() int {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 2048
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				if kb, err := strconv.Atoi(f[1]); err == nil {
					mib := kb / 1024
					switch {
					case mib < 2048:
						return 2048
					case mib > 8192:
						return 8192
					default:
						return mib
					}
				}
			}
		}
	}
	return 2048
}

// Format 格式化。block size 显式写 4096：LoongArch 有 4K/16K 两种页大小，
// block 大于 page 会挂不上。
func Format(ctx context.Context, p Parts) error {
	log.Step("格式化分区")
	if _, err := run.Do(ctx, "mkfs.vfat", "-F", "32", p.ESP); err != nil {
		return fmt.Errorf("格式化 ESP 失败：%w", err)
	}
	if p.Swap != "" {
		if _, err := run.Do(ctx, "mkswap", p.Swap); err != nil {
			return fmt.Errorf("格式化 swap 失败：%w", err)
		}
	}
	if _, err := run.Do(ctx, "mkfs.ext4", "-b", "4096", "-F", p.Root); err != nil {
		return fmt.Errorf("格式化根分区失败：%w", err)
	}
	return nil
}

// Target 是挂载后的目标根。
type Target struct {
	Root string // 通常是 /mnt
}

// Mount 建立挂载树。
func Mount(ctx context.Context, p Parts, t Target) error {
	log.Step("挂载到 %s", t.Root)
	if err := os.MkdirAll(t.Root, 0o755); err != nil {
		return err
	}
	if _, err := run.Do(ctx, "mount", p.Root, t.Root); err != nil {
		return fmt.Errorf("挂载根分区失败：%w", err)
	}
	for _, d := range []string{"boot", "boot/efi", "home", "data", "proc", "sys", "dev"} {
		if err := os.MkdirAll(filepath.Join(t.Root, d), 0o755); err != nil {
			return err
		}
	}
	if _, err := run.Do(ctx, "mount", p.ESP, filepath.Join(t.Root, "boot/efi")); err != nil {
		return fmt.Errorf("挂载 ESP 失败：%w", err)
	}
	if p.Swap != "" {
		if _, err := run.Do(ctx, "swapon", p.Swap); err != nil {
			log.Warn("启用 swap 失败：%v", err)
		}
	}
	return nil
}

// Unmount 倒序卸载：efivars → sys → proc → dev → 根。
func Unmount(ctx context.Context, t Target) error {
	log.Step("卸载 %s", t.Root)
	seq := []string{"sys/firmware/efi/efivars", "sys", "proc", "dev/pts", "dev", "boot/efi", ""}
	var firstErr error
	for _, sub := range seq {
		p := filepath.Join(t.Root, sub)
		// 根和 ESP 用普通 umount，确保数据落盘；其余 bind 视图可以懒卸载
		if sub == "" || sub == "boot/efi" {
			if _, err := run.Quiet(ctx, "umount", p); err != nil {
				if _, err2 := run.Quiet(ctx, "umount", "-l", p); err2 != nil {
					if firstErr == nil && sub == "" {
						firstErr = err2
					}
				}
			}
			continue
		}
		run.Quiet(ctx, "umount", "-l", p)
	}
	if _, err := run.Do(ctx, "swapoff", "-a"); err != nil {
		log.Warn("swapoff 失败：%v", err)
	}
	return firstErr
}
