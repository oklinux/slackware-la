// Package flow 编排安装流程：自动模式与专家模式共用同一批步骤。
//
// 重试从失败那一步继续，不退回起点。步骤名同时作为幂等校验的 expect step。
package flow

import (
	"context"
	"fmt"
	"os"
	"strings"

	"sai/internal/boot"
	"sai/internal/disk"
	"sai/internal/log"
	"sai/internal/pkg"
	"sai/internal/run"
	"sai/internal/state"
	"sai/internal/sysconf"
)

// Config 是整个安装过程收集到的输入。
type Config struct {
	Disk     string
	Scheme   disk.Scheme
	PkgMode  string // full | base
	TZ       string
	Hostname string
	RootPass string
	User     string
	UserPass string
	SrcDir   string // 安装源，通常 /cdrom
	Target   string // 目标根，通常 /mnt

	// ResumeFrom 是上次失败的那一步，重试时从它开始。
	ResumeFrom string
}

// Result 保留中间产物，供后续步骤和完成页使用。
type Result struct {
	Parts  disk.Parts
	Kver   string
	Kernel string
}

// Step 是一个可执行步骤。
type Step struct {
	Name string
	Desc string
	Run  func(ctx context.Context, c *Config, r *Result) error
}

// Steps 是自动模式的完整链路：分区 → 格式化 → 挂载 → 校验安装源 → 装包 → fstab → 系统配置 → 装 GRUB。
func Steps() []Step {
	return []Step{
		{"partition", "分区", stepPartition},
		{"format", "格式化", stepFormat},
		{"mount", "挂载", stepMount},
		{"source", "校验安装源", stepSource},
		{"packages", "安装软件包", stepPackages},
		{"fstab", "生成 fstab", stepFstab},
		{"sysconf", "系统配置", stepSysconf},
		{"initrd", "生成 initrd", stepInitrd},
		{"grub", "安装 GRUB", stepGrub},
	}
}

// Auto 跑完整链路。
func Auto(ctx context.Context, c *Config, r *Result, onStep func(name string)) error {
	if c.Target == "" {
		c.Target = "/mnt"
	}
	st := state.Get()
	steps := Steps()

	start := 0
	if c.ResumeFrom != "" {
		for i, s := range steps {
			if s.Name == c.ResumeFrom {
				start = i
				log.Warn("从失败步骤 %s 重试", s.Name)
				break
			}
		}
	}

	for i, s := range steps {
		if i < start {
			continue
		}
		st.SetStep(s.Name)
		if onStep != nil {
			onStep(s.Name)
		}
		st.SetProgress(i*100/len(steps), s.Desc)
		log.Step("[%d/%d] %s", i+1, len(steps), s.Desc)
		if err := s.Run(ctx, c, r); err != nil {
			return fmt.Errorf("%s: %w", s.Desc, err)
		}
	}
	// 安装完成后必须真正卸载并 sync，否则用户直接复位/重启会丢刚写的 grub.cfg
	if err := Cleanup(ctx, c.Target); err != nil {
		log.Warn("安装完成后的卸载清理失败：%v", err)
	}
	st.SetProgress(100, "完成")
	return nil
}

func stepPartition(ctx context.Context, c *Config, r *Result) error {
	if c.Disk == "" {
		return fmt.Errorf("没有选择目标磁盘")
	}
	ds, err := disk.List()
	if err != nil {
		return err
	}
	var target *disk.Disk
	for i := range ds {
		if ds[i].Dev == c.Disk {
			target = &ds[i]
		}
	}
	if target == nil {
		return fmt.Errorf("找不到 %s", c.Disk)
	}
	if err := disk.CheckTarget(*target); err != nil {
		return err
	}
	parts, err := disk.Prepare(ctx, disk.Layout{Dev: c.Disk, Scheme: c.Scheme})
	if err != nil {
		return err
	}
	r.Parts = parts
	return nil
}

func stepFormat(ctx context.Context, c *Config, r *Result) error {
	if r.Parts.Root == "" {
		return fmt.Errorf("分区结果丢失，请从上一步重试")
	}
	return disk.Format(ctx, r.Parts)
}

func stepMount(ctx context.Context, c *Config, r *Result) error {
	return disk.Mount(ctx, r.Parts, disk.Target{Root: c.Target})
}

func stepSource(ctx context.Context, c *Config, r *Result) error {
	gs, err := pkg.Scan(c.SrcDir, c.PkgMode)
	if err != nil {
		return err
	}
	n := 0
	for _, g := range gs {
		n += len(g.Pkgs)
	}
	log.Info("安装源就绪：%d 个包", n)
	return nil
}

func stepPackages(ctx context.Context, c *Config, r *Result) error {
	mode := c.PkgMode
	if mode == "" {
		mode = "full"
	}
	gs, err := pkg.Scan(c.SrcDir, mode)
	if err != nil {
		return err
	}
	st := state.Get()
	return pkg.Install(ctx, c.Target, gs, func(p int, desc string) {
		// 装包占整体进度的大头，映射到 40-85
		st.SetProgress(40+p*45/100, "安装 "+desc)
	})
}

func stepFstab(ctx context.Context, c *Config, r *Result) error {
	return sysconf.Fstab(ctx, disk.Target{Root: c.Target}, r.Parts, c.Scheme == disk.EFIWithSwap)
}

func stepSysconf(ctx context.Context, c *Config, r *Result) error {
	t := disk.Target{Root: c.Target}
	if err := sysconf.Timezone(ctx, t, c.TZ); err != nil {
		return err
	}
	if err := sysconf.Hostname(t, c.Hostname); err != nil {
		return err
	}
	if err := sysconf.Services(ctx, t); err != nil {
		return err
	}
	if err := sysconf.RootPassword(ctx, t, c.RootPass); err != nil {
		return err
	}
	if err := sysconf.AddUser(ctx, t, c.User, c.UserPass); err != nil {
		return err
	}
	kver, err := sysconf.KernelVersion(t)
	if err != nil {
		return err
	}
	kfile, err := sysconf.KernelFile(t)
	if err != nil {
		return err
	}
	r.Kver = kver
	r.Kernel = kfile
	return nil
}

func stepInitrd(ctx context.Context, c *Config, r *Result) error {
	t := disk.Target{Root: c.Target}
	if r.Kver == "" {
		k, err := sysconf.KernelVersion(t)
		if err != nil {
			return err
		}
		r.Kver = k
	}
	return sysconf.Initrd(ctx, t, r.Kver)
}

func stepGrub(ctx context.Context, c *Config, r *Result) error {
	return boot.Install(ctx, boot.Options{
		Root:    c.Target,
		Dev:     c.Disk,
		SrcDir:  c.SrcDir,
		Kver:    r.Kver,
		Kernel:  r.Kernel,
		NoNVRAM: os.Getenv("SAI_NO_NVRAM") == "1",
	})
}

// Cleanup 完成页的重启前清理：卸载目标树。
func Cleanup(ctx context.Context, target string) error {
	if target == "" {
		target = "/mnt"
	}
	if err := disk.Unmount(ctx, disk.Target{Root: target}); err != nil {
		log.Warn("卸载失败：%v", err)
		return err
	}
	if _, err := run.Do(ctx, "sync"); err != nil {
		log.Warn("sync 失败：%v", err)
	}
	return nil
}

// NormalizeSrc 把用户填的安装源规范化，去掉尾部斜杠。
func NormalizeSrc(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "/cdrom"
	}
	return strings.TrimRight(s, "/")
}
