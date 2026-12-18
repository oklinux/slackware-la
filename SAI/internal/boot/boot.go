// Package boot 负责 GRUB 安装与 grub.cfg 生成。
//
// 两个坑必须记住：
//  1. 镜像 /sbin 里没有任何 grub 命令，chroot 前要先把 ISO 的 grub 包装进目标根；
//  2. 龙芯固件写 NVRAM 参差，必须同时铺 removable fallback（EFI/BOOT/BOOTLOONGARCH64.EFI）
//     和 startup.nsh，三个落点全铺，合计不到 2MB。
package boot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sai/internal/log"
	"sai/internal/run"
)

// Options 是安装参数。
type Options struct {
	Root    string // 目标根，通常 /mnt
	Dev     string // 整盘设备，如 /dev/sda
	SrcDir  string // 安装源根，如 /cdrom
	Kver    string // 内核版本，对应 initrd-<版本>.gz
	Kernel  string // /boot 下带版本的内核文件名，如 vmlinuz-generic-6.12.18
	BootDir string // 保留兼容，默认 vmlinuz
	// NoNVRAM 用于容器/无 efivars 的环境：grub-install 只铺文件，不写固件启动项
	NoNVRAM bool
}

// Install 完整走一遍：bind 挂载 → 装 grub 包 → grub-install → fallback → grub.cfg → 卸载。
func Install(ctx context.Context, o Options) error {
	if o.Root == "" {
		o.Root = "/mnt"
	}
	if o.BootDir == "" {
		o.BootDir = "vmlinuz"
	}

	if err := bindMounts(ctx, o.Root); err != nil {
		return err
	}
	defer func() {
		if err := unbindMounts(ctx, o.Root); err != nil {
			log.Warn("卸载 chroot 视图失败：%v", err)
		}
	}()

	if err := ensureGrubPkg(ctx, o); err != nil {
		return err
	}

	log.Step("grub-install 到 %s", o.Dev)
	args := []string{
		o.Root,
		"grub-install",
		"--target=loongarch64-efi",
		"--efi-directory=/boot/efi",
		"--bootloader-id=Slackware",
		"--recheck",
	}
	if o.NoNVRAM {
		args = append(args, "--no-nvram")
	}
	if _, err := run.Do(ctx, "chroot", args...); err != nil {
		return fmt.Errorf("grub-install 失败：%w", err)
	}

	if err := fallback(ctx, o.Root); err != nil {
		log.Warn("铺 removable fallback 失败：%v", err)
	}
	if err := startupNSH(o.Root); err != nil {
		log.Warn("写 startup.nsh 失败：%v", err)
	}
	if err := writeCfg(o.Root, o.Kver, o.Kernel); err != nil {
		return err
	}

	log.Info("GRUB 安装完成。若固件未写入 NVRAM，开机进固件 setup 手动添加 \\EFI\\BOOT\\BOOTLOONGARCH64.EFI")
	return nil
}

// bindMounts chroot 前把内核视图挂进目标根，UEFI 下 efivars 不能省，grub-install 要写 NVRAM。
func bindMounts(ctx context.Context, root string) error {
	log.Step("挂载 chroot 视图")
	pairs := [][2]string{
		{"/dev", "dev"},
		{"/proc", "proc"},
		{"/sys", "sys"},
		{"/sys/firmware/efi/efivars", "sys/firmware/efi/efivars"},
	}
	for _, p := range pairs {
		dst := filepath.Join(root, p[1])
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return err
		}
		if _, err := run.Do(ctx, "mount", "--bind", p[0], dst); err != nil {
			return fmt.Errorf("bind %s 失败：%w", p[0], err)
		}
	}
	return nil
}

// unbindMounts 倒着来：efivars → sys → proc → dev。
func unbindMounts(ctx context.Context, root string) error {
	seq := []string{"sys/firmware/efi/efivars", "sys", "proc", "dev/pts", "dev"}
	for _, s := range seq {
		run.Quiet(ctx, "umount", "-l", filepath.Join(root, s))
	}
	return nil
}

// ensureGrubPkg 镜像里没有 grub 命令，先把 ISO 里的包装进目标根。
func ensureGrubPkg(ctx context.Context, o Options) error {
	if _, err := os.Stat(filepath.Join(o.Root, "usr/sbin/grub-install")); err == nil {
		return nil
	}
	cands, _ := filepath.Glob(filepath.Join(o.SrcDir, "slackware64/a/grub-*.txz"))
	if len(cands) == 0 {
		cands, _ = filepath.Glob(filepath.Join(o.SrcDir, "slackware64/*/grub-*.txz"))
	}
	if len(cands) == 0 {
		return fmt.Errorf("安装源里找不到 grub 包（%s/slackware64/a/grub-*.txz）", o.SrcDir)
	}
	log.Step("把 %s 装进目标根", filepath.Base(cands[0]))
	if _, err := run.Do(ctx, "installpkg", "--root", o.Root, "--terse", cands[0]); err != nil {
		return fmt.Errorf("安装 grub 包失败：%w", err)
	}
	return nil
}

// fallback 拷 removable 路径。少了这一步，NVRAM 没写进去时固件找不到启动项，人以为装失败了。
func fallback(ctx context.Context, root string) error {
	src := filepath.Join(root, "boot/efi/EFI/Slackware/grubloongarch64.efi")
	if _, err := os.Stat(src); err != nil {
		// 名字可能是 grubx64 变体，扫一遍目录
		ents, _ := os.ReadDir(filepath.Join(root, "boot/efi/EFI/Slackware"))
		for _, e := range ents {
			if strings.HasSuffix(strings.ToLower(e.Name()), ".efi") {
				src = filepath.Join(root, "boot/efi/EFI/Slackware", e.Name())
				break
			}
		}
	}
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("找不到 %s 下的 efi 文件", filepath.Join(root, "boot/efi/EFI/Slackware"))
	}
	dstDir := filepath.Join(root, "boot/efi/EFI/BOOT")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	if _, err := run.Do(ctx, "cp", "-f", src, filepath.Join(dstDir, "BOOTLOONGARCH64.EFI")); err != nil {
		return err
	}
	log.Info("已铺 removable fallback：EFI/BOOT/BOOTLOONGARCH64.EFI")
	return nil
}

// startupNSH 只有固件自动进 Shell 时才生效，但成本只有几十字节。
func startupNSH(root string) error {
	body := "@echo -off\n\\EFI\\BOOT\\BOOTLOONGARCH64.EFI\n"
	return os.WriteFile(filepath.Join(root, "boot/efi/EFI/BOOT/startup.nsh"), []byte(body), 0o644)
}

// writeCfg 自写，不用 grub-mkconfig：安装器完全知道自己把系统装在哪。
func writeCfg(root, kver, kernel string) error {
	dir := filepath.Join(root, "boot/grub")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if kernel == "" {
		kernel = "vmlinuz-" + kver
	}
	initrd := "initrd-" + kver + ".gz"
	cfg := fmt.Sprintf(`set timeout=3
set default=0

menuentry "Slackware (loongarch64, %s)" {
    search --no-floppy --file --set=root /etc/sai-root-id
    linux  /boot/%s ro quiet
    initrd /boot/%s
}
`, kver, kernel, initrd)
	if err := os.WriteFile(filepath.Join(dir, "grub.cfg"), []byte(cfg), 0o644); err != nil {
		return err
	}
	log.Info("grub.cfg 写入 /boot/grub/grub.cfg（内核 %s）", kver)
	return nil
}
