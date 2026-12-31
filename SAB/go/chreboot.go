package main

import (
	"fmt"
	"sort"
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
	case "openssl": // 链首那遍链的是宿主 glibc，换根后必须用新 glibc 再编一次
		return true
	case "perl":
		// 宿主灌进来的 5.40 旧树必须被新 perl 干净覆盖，skip 就永远盖不上；
		// 盖不上 → texinfo 拿新头链旧库 → Perl_newSVsv_flags_NN undefined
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
		if err := tarInto(lf, root); err != nil {
			return fmt.Errorf("灌 rootfs 失败：%v", err)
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

// 这些库在现代 glibc 里已并入 libc，没有独立 .so
var mergedToLibc = map[string]bool{
	"libpthread": true, "libdl": true, "librt": true, "libutil": true,
}

// fixLibLinks 补 -l 用的 .so 链接。
//
// 两个坑都要躲：
//  1) /usr/lib 里只有 .a，SlackBuild 一句 -L/usr/lib 让 ld 命中 libm.a，静态库缺定义直接炸（sqlite）；
//     所以要在 /usr/lib 补 .so。
//  2) 但绝对不能往 /lib64 里塞 .so 软链：ld 的搜索顺序是 /lib64 /usr/lib64 /lib /usr/lib，
//     glibc 的 libc.so 是**链接脚本**（GROUP(libc.so.6 libc_nonshared.a AS_NEEDED(ld.so))），
//     脚本在 /usr/lib64；/lib64/libc.so 一旦被换成指向 libc.so.6 的软链，
//     libc_nonshared.a 就被跳掉，atexit 这类符号立刻 undefined reference。
func (a *App) fixLibLinks(root string) {
	for _, n := range []string{
		"libm", "libc", "libpthread", "libdl", "librt", "libutil",
		"libresolv", "libanl", "libcrypt", "libnsl", "libmvec", "libBrokenLocale",
		// libtextstyle 是 gettext 自带的样式库，装进 /usr/lib64 只有 .so.0 没有 dev 链；
		// gettext-tools 的 libgettextsrc 重链接要 -ltextstyle，缺链接就 "cannot find -ltextstyle"
		"libtextstyle",
	} {
		usrLib64 := filepath.Join(root, "usr/lib64", n+".so")
		lib64 := filepath.Join(root, "lib64", n+".so")

		// 清掉自己以前塞进 /lib64 的软链（会掩盖 glibc 链接脚本）
		if fi, err := os.Lstat(lib64); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if st, err2 := os.Stat(usrLib64); err2 == nil && !st.IsDir() {
				os.Remove(lib64)
				a.log.Info("移除会掩盖链接脚本的 %s", lib64)
			}
		}

		dst := filepath.Join(root, "usr/lib", n+".so")
		if exists(dst) {
			continue
		}
		os.MkdirAll(filepath.Join(root, "usr/lib"), 0o755)

		// 优先指向 glibc 的链接脚本，其次才是版本化的 .so
		var target string
		for _, p := range []string{usrLib64, lib64} {
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				target = p
				break
			}
		}
		if target == "" {
			var real string
			for _, d := range []string{filepath.Join(root, "lib64"), filepath.Join(root, "usr/lib64")} {
				m, _ := filepath.Glob(filepath.Join(d, n+".so.*"))
				sort.Sort(sort.Reverse(sort.StringSlice(m)))
				if len(m) > 0 && !strings.Contains(m[0], "linuxthreads") {
					real = m[0]
					break
				}
			}
			if real != "" {
				target = real
			}
		}
		if target == "" {
			// glibc 2.34 起并入 libc 的库连桩都没有，rust 的 libc crate 仍要 -lutil，
			// 用 linker script 顶上。
			if mergedToLibc[n] {
				os.WriteFile(dst, []byte("INPUT ( -lc )\n"), 0o644)
				a.log.Info("合成 linker script %s（并入 libc）", dst)
			}
			continue
		}
		// 真实文件在 usr/lib64 时，顺手在那也补一条 dev 链（-L/usr/lib64 要用）。
		// 绝不在 /lib64 干这事：glibc 的链接脚本在 usr/lib64，lib64 里加链会把它盖掉。
		if filepath.Dir(target) == filepath.Join(root, "usr/lib64") {
			same := filepath.Join(root, "usr/lib64", n+".so")
			if !exists(same) {
				os.Symlink(filepath.Base(target), same)
			}
		}
		rel, err := filepath.Rel(filepath.Join(root, "usr/lib"), target)
		if err != nil {
			rel = target
		}
		if os.Symlink(rel, dst) == nil {
			a.log.Info("补链接 usr/lib/%s.so → %s", n, rel)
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
		"--library-path", "/lib64:/usr/lib64", "/bin/true")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("chroot 内 /bin/true 起不来：%v %s", err, strings.TrimSpace(string(out)))
	}
	exec.Command("chroot", root, chrootLoader,
		"--library-path", "/lib64:/usr/lib64", "/sbin/ldconfig").Run()
	a.log.Info("换根校验通过：%s 的 loader 可用", root)
	return nil
}

// tarInto：把 / 下的清单文件列出的内容灌进 root，全程 Go 直连管道，不经 shell。
func tarInto(listFile, root string) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	pack := exec.Command("tar", "-cf", "-", "-C", "/", "--exclude=usr/bin/ccache", "--files-from", listFile)
	pack.Stdout = pw
	pack.Stderr = nil
	unpack := exec.Command("tar", "-xf", "-", "-C", root)
	unpack.Stdin = pr
	unpack.Stdout = os.Stdout
	unpack.Stderr = os.Stderr
	if err := pack.Start(); err != nil {
		pr.Close()
		pw.Close()
		return err
	}
	pw.Close()
	if err := unpack.Start(); err != nil {
		pr.Close()
		pack.Wait()
		return err
	}
	pr.Close()
	uerr := unpack.Wait()
	perr := pack.Wait()
	if uerr != nil {
		return uerr
	}
	return perr
}
