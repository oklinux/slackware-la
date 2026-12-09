package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ---------- chreboot：不用 docker，chroot 换根自举 ----------
//
// 思路抄 oktools/f21sys：先把宿主工具链按精确清单灌成一个真实 rootfs，
// 把 /proc /sys /dev /run 绑进去，chroot 之后所有编译都在根里跑；
// 装完 glibc 再用 loader 显式验一次，新根立刻生效（换根 = re-boot）。
// 和 docker 方案的区别：根在磁盘上看得见、能留现场、进程出不去。

// 换根后校验用的 loader 路径（loongarch64 的固定名字）
const chrootLoader = "/lib64/ld-linux-loongarch-lp64d.so.1"

// mustRebuildInChain：依赖链前期产物的包，必须在本根内重编，不能吃旧产物。
func mustRebuildInChain(name string) bool {
	switch name {
	case "texinfo": // Texinfo 的 Perl XS 绑定旧 perl 时，新根里 makeinfo 直接报 API 版本不匹配
		return true
	}
	return false
}

func (a *App) bootstrapChroot() int {
	c := a.cfg
	// build.conf 里的 ${SYSROOT:-} 未赋值时会原样保留，不能拿它当路径
	if c.Sysroot == "" || strings.HasPrefix(c.Sysroot, "${") || strings.HasPrefix(c.Sysroot, "$") {
		c.Sysroot = filepath.Join(c.Root, "sysroot")
	}
	a.log.Build("SAB chreboot 自举：rootfs=%s", c.Sysroot)

	if err := a.ensureChrootRoot(); err != nil {
		a.log.Err("准备 rootfs 失败：%v", err)
		return 1
	}
	c.DoChroot, c.DoInstall, c.DoDocker = true, true, false
	a.sbx.cid = ""

	if c.BootTimeout > 0 {
		old := c.PkgTimeout
		c.PkgTimeout = c.BootTimeout
		defer func() { c.PkgTimeout = old }()
		a.log.Info("自举阶段单包超时 %ds（普通构建 %ds）", c.PkgTimeout, old)
	}

	instLog := filepath.Join(c.Root, "log", "pkg", "bootstrap-install.log")
	seen := map[string]int{}
	for i, name := range bootstrapChain {
		p, ok := a.findPkg(name)
		if !ok {
			a.log.Err("链里的 %s 在源码树里找不到", name)
			return 1
		}
		seen[name]++

		// 重复项（gcc 两遍）必须真编，不能吃上一遍的产物；
		// texinfo 依赖 perl，宿主 perl 编的 XS 与根里新 perl 的 API 版本对不上，也必须重编
		if seen[name] > 1 || mustRebuildInChain(name) {
			a.log.Build("[%d/%d] %s 第 %d 次，强制重编（不吃上一遍的产物）", i+1, len(bootstrapChain), name, seen[name])
			if rc := a.buildOne(p); rc != 0 {
				a.log.Err("自举失败于 %s（第 %d 次，rc=%d）", name, seen[name], rc)
				return 1
			}
			continue
		}

		if art := a.pkgArtifact(name, p.Dir); art != "" {
			a.log.Skip("[%d/%d] %s 已有产物 %s，不重编", i+1, len(bootstrapChain), name, art)
			if !a.installedInSandbox(name, p.Dir) {
				list := a.outForPkg(p.Dir)
				if len(list) == 0 {
					list = []string{art}
				}
				a.log.Info("rootfs 里没有 %s，补装 %d 个包", name, len(list))
				for _, one := range list {
					if err := a.installPkgOne(one, instLog); err != nil {
						a.log.Err("补装 %s 失败：%v", one, err)
						return 1
					}
				}
				if !a.installedInSandbox(name, p.Dir) {
					a.log.Err("补装 %s 后 rootfs 里仍看不到该包（/var/log/packages 无记录）", name)
					return 1
				}
				if name == "glibc" {
					if err := a.chrootRevalidate(); err != nil {
						a.log.Err("换根失败：%v", err)
						return 1
					}
				}
			}
			continue
		}

		a.log.Build("[%d/%d] chroot 内编译工具链：%s/%s", i+1, len(bootstrapChain), p.Group, name)
		if rc := a.buildOne(p); rc != 0 {
			a.log.Err("自举失败于 %s（rc=%d）", name, rc)
			return 1
		}
	}

	if err := a.chrootRevalidate(); err != nil {
		a.log.Err("收尾换根校验失败：%v", err)
		return 1
	}
	a.log.Info("自举链全部完成，rootfs 保留在 %s（自囚根，不清理）", c.Sysroot)
	return 0
}

// ensureChrootRoot 造根：空根用宿主精确清单灌满，然后把 proc/sys/dev/run 与工程目录绑进去。
func (a *App) ensureChrootRoot() error {
	root := a.cfg.Sysroot
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}

	if !exists(filepath.Join(root, "bin", "bash")) || !exists(filepath.Join(root, chrootLoader)) {
		a.log.Info("rootfs 为空，按镜像清单灌一个（同一份清单，docker 与 chroot 共用）")
		list, nlib := a.buildHostList()
		a.log.Info("清单 %d 条，其中动态库 %d 个", len(list), nlib)
		lf := filepath.Join(a.cfg.Work, "chreboot.list")
		if err := os.MkdirAll(filepath.Dir(lf), 0o755); err != nil {
			return err
		}
		var b strings.Builder
		for _, e := range list {
			if e = strings.TrimSpace(e); e != "" {
				b.WriteString(e + "\n")
			}
		}
		if err := os.WriteFile(lf, []byte(b.String()), 0o644); err != nil {
			return err
		}
		sh := fmt.Sprintf("tar -cf - -C / --exclude=usr/bin/ccache --files-from %q 2>/dev/null | tar -xf - -C %q", lf, root)
		if out, err := exec.Command("bash", "-c", sh).CombinedOutput(); err != nil {
			return fmt.Errorf("灌 rootfs 失败：%v %s", err, strings.TrimSpace(string(out)))
		}
		a.log.Info("rootfs 就绪：%s", root)
	} else {
		a.log.Info("rootfs 已存在，复用：%s", root)
	}

	// 内层要能跑 gcc/installpkg，proc、dev 这些必须是真的
	for _, m := range [][2]string{
		{"/proc", "proc"}, {"/sys", "sys"}, {"/dev", "dev"}, {"/run", "run"},
	} {
		if err := bindMount(m[0], filepath.Join(root, m[1])); err != nil {
			return err
		}
	}
	// 源码树、产物目录、日志都挂在 /__sai 下，与 docker 版路径保持一致
	if err := bindMount(a.cfg.Root, filepath.Join(root, "__sai")); err != nil {
		return err
	}
	a.fixLibLinks(root)
	return nil
}

// fixLibLinks 补 /usr/lib 下的 -l 用链接。
// loong 这套布局把 .so 放在 /usr/lib64，/usr/lib 只有 .a；SlackBuild 里一句 -L/usr/lib
// 就能让 ld 跳到 libm.a，静态库里 __scalbn 缺定义直接炸（sqlite 就是这么挂的）。
func (a *App) fixLibLinks(root string) {
	for _, n := range []string{
		"libm", "libc", "libpthread", "libdl", "librt", "libutil",
		"libresolv", "libanl", "libcrypt", "libnsl", "libmvec", "libBrokenLocale",
	} {
		dst := filepath.Join(root, "usr/lib", n+".so")
		if exists(dst) {
			continue
		}
		for _, cand := range []string{n + ".so.6", n + ".so"} {
			src := filepath.Join(root, "lib64", cand)
			if exists(src) || exists(filepath.Join(root, "usr/lib64", cand)) {
				os.MkdirAll(filepath.Join(root, "usr/lib"), 0o755)
				target := "../../lib64/" + cand
				os.Symlink(target, dst)
				a.log.Info("补链接 usr/lib/%s.so → %s", n, target)
				break
			}
		}
	}
}

func bindMount(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	if exec.Command("mountpoint", "-q", dst).Run() == nil {
		return nil
	}
	if out, err := exec.Command("mount", "--rbind", src, dst).CombinedOutput(); err != nil {
		return fmt.Errorf("bind %s → %s 失败：%v %s", src, dst, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// chrootRevalidate 换根校验：用根里自己的 loader 起 /bin/sh，跑得起来才算根是活的。
func (a *App) chrootRevalidate() error {
	root := a.cfg.Sysroot
	cmd := exec.Command("chroot", root, chrootLoader,
		"--library-path", "/lib64:/usr/lib64", "/bin/sh", "-c", "echo CHROOT_OK")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("chroot 内 /bin/sh 起不来：%v %s", err, strings.TrimSpace(string(out)))
	}
	exec.Command("chroot", root, chrootLoader,
		"--library-path", "/lib64:/usr/lib64", "/sbin/ldconfig").Run()
	a.log.Info("换根校验通过：%s 的 loader 可用", root)
	return nil
}
