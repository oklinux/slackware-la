package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ---------- --rustpkg：官方预编译 Rust 工具链 → Slackware 包 ----------
//
// 为什么单列一个功能：从源码自举 rust 要一个与 src/stage0 完全对版的上一版
// 编译器，而官方发布的成品就是 rustc + cargo + std
// （<组件>-<版本>-<三元组>.tar.xz），装上去直接能用，也能反过来当 stage0。
// 手工拼装的几处硬坑写进代码，免得每次重踩：
//   - 官方 install.sh 的 --destdir / --components 在这个目标上实测不生效
//     （lib 落到宿主 /lib64，rust-std 与 driver lib 漏装），只能自己按目录映射；
//   - lib 必须落 usr/lib64，落 usr/lib 时 /usr/bin/rustc 启动器找不到 driver，
//     报出来的版本还是系统里那个旧的；
//   - makepkg 在 $PKG 目录名不以 package- 开头时会把当前目录整个打进包，
//     所以这里直接 tar，不调 makepkg；
//   - .tar.gz 变体在慢链路上超时、.tar.zst 变体 404，只认 .tar.xz；
//   - curl -C - 续传会把 tar 拼坏，所以失败就整个重下，完整性交给 tar -tJf 判。
//
// 用法：
//   ./sab --rustpkg                       默认三件套，装好的包落 out/packages
//   ./sab --rustpkg --rust-version 1.99.0 --rust-triple loongarch64-unknown-linux-gnu
//   ./sab --rustpkg --rust-list           只列出组件与下载地址，不下载
//   ./sab --rustpkg --rust-src /path/dist 直接用本地已有的 tar.xz
//   ./sab --rustpkg --install             打完顺手解到 SYSROOT 里
//   ./sab --rustpkg --rust-clean          清缓存

var rustDefaultComps = []string{"rustc", "rust-std", "cargo"}

func (a *App) runRustPkg() int {
	c := a.cfg

	comps := c.RustWith
	if len(comps) == 0 {
		comps = rustDefaultComps
	}
	cache := c.RustCache
	if cache == "" {
		cache = filepath.Join(c.Work, "cache", "rust")
	}
	dir := filepath.Join(cache, c.RustVersion+"-"+c.RustTriple)

	if c.RustClean {
		os.RemoveAll(dir)
		os.RemoveAll(filepath.Join(c.Work, "rustpkg"))
		a.log.Info("rustpkg：缓存与暂存已清空 %s", dir)
		if !c.RustList {
			return 0
		}
	}

	a.log.Info("rustpkg：rust %s for %s，组件 %s", c.RustVersion, c.RustTriple, strings.Join(comps, ","))
	a.log.Info("rustpkg：缓存 %s 镜像 %s", dir, c.RustMirror)

	if c.RustList {
		for _, name := range comps {
			base := rustCompBase(name, c.RustVersion, c.RustTriple)
			f := filepath.Join(dir, base+".tar.xz")
			st := "未下载"
			if fi, err := os.Stat(f); err == nil {
				st = fmt.Sprintf("已缓存 %d 字节", fi.Size())
			}
			fmt.Printf("%-28s %-34s %s\n", base, strings.TrimRight(c.RustMirror, "/")+"/"+base+".tar.xz", st)
		}
		return 0
	}

	mkdirp(dir)

	stage := filepath.Join(c.Work, "rustpkg", "stage")
	os.RemoveAll(stage)
	mkdirp(stage)

	for _, name := range comps {
		file, err := a.fetchRustComp(dir, name)
		if err != nil {
			a.log.Err("rustpkg：取 %s 失败：%v", name, err)
			return 1
		}
		root, err := a.unpackRustComp(dir, name, file)
		if err != nil {
			a.log.Err("rustpkg：解 %s 失败：%v", file, err)
			return 1
		}
		if err := a.stageRustComp(root, stage); err != nil {
			a.log.Err("rustpkg：布局 %s 失败：%v", name, err)
			return 1
		}
		a.log.Pkg("rustpkg：%s 已归位", name)
	}

	if err := rustWriteInstall(stage, c.RustPkgName, c.RustVersion, c.RustTriple, comps); err != nil {
		a.log.Err("rustpkg：写 install/ 失败：%v", err)
		return 1
	}

	base := fmt.Sprintf("%s-%s-%s-%s.txz", c.RustPkgName, c.RustVersion, c.PkgArch, c.RustBuild)
	mkdirp(c.Out)
	out := filepath.Join(c.Out, base)
	// 先写 .part：半截包不能被 artifactsOK 当成产物认走
	part := out + ".part"
	os.Remove(part)
	if err := tarRustPkg(stage, part); err != nil {
		a.log.Err("rustpkg：打包失败：%v", err)
		return 1
	}
	if err := os.Rename(part, out); err != nil {
		a.log.Err("rustpkg：落盘失败：%v", err)
		return 1
	}
	if fi, err := os.Stat(out); err == nil {
		a.log.Info("rustpkg：产出 %s（%d 字节）", out, fi.Size())
	}

	a.st.Set(c.RustPkgName, "OK")
	a.cfg.saveArtifacts(c.RustPkgName, []string{base})

	if c.DoInstall || c.WantInstall {
		if err := a.installRustPkg(out); err != nil {
			a.log.Err("rustpkg：装根失败：%v", err)
			return 1
		}
	}
	return 0
}

func rustCompBase(name, ver, triple string) string {
	return fmt.Sprintf("%s-%s-%s", name, ver, triple)
}

// 取一个组件：缓存 → 本地 dist 目录 → 镜像。落地前必须能 tar -tJf 通过。
func (a *App) fetchRustComp(dir, name string) (string, error) {
	c := a.cfg
	base := rustCompBase(name, c.RustVersion, c.RustTriple)
	dst := filepath.Join(dir, base+".tar.xz")

	if rustTarOK(dst) {
		a.log.Pkg("rustpkg：%s 命中缓存", base)
		return dst, nil
	}
	os.Remove(dst)

	if c.RustSrcDir != "" {
		src := filepath.Join(c.RustSrcDir, base+".tar.xz")
		if rustTarOK(src) {
			a.log.Pkg("rustpkg：从本地 %s 取 %s", c.RustSrcDir, base)
			if err := rustCopyFile(src, dst); err != nil {
				return "", err
			}
			return dst, nil
		}
		a.log.Warn("rustpkg：本地 %s 里没有可用的 %s.tar.xz，改走镜像", c.RustSrcDir, base)
	}

	url := strings.TrimRight(c.RustMirror, "/") + "/" + base + ".tar.xz"
	part := dst + ".part"
	for i := 1; i <= 3; i++ {
		os.Remove(part)
		a.log.Pkg("rustpkg：下载 %s（第 %d 次）", url, i)
		code, err := rustCurl(part, url)
		if code == "404" || code == "403" || code == "410" {
			return "", fmt.Errorf("%s 不存在（HTTP %s），版本或三元组不对", url, code)
		}
		if err == nil && rustTarOK(part) {
			if err := os.Rename(part, dst); err != nil {
				return "", err
			}
			return dst, nil
		}
		a.log.Warn("rustpkg：%s 没下成或包不完整（http=%q err=%v），整文件重来", base, code, err)
	}
	return "", fmt.Errorf("%s 连续三次失败", url)
}

func rustCurl(dst, url string) (string, error) {
	out, err := exec.Command("curl", "-fL",
		"--retry", "3", "--retry-delay", "2",
		"--connect-timeout", "20",
		"--speed-limit", "1024", "--speed-time", "120",
		"-o", dst, "-w", "%{http_code}", url).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func rustTarOK(f string) bool {
	fi, err := os.Stat(f)
	if err != nil || fi.Size() < 1024 {
		return false
	}
	cmd := exec.Command("tar", "-tJf", f)
	cmd.Stdout, cmd.Stderr = nil, nil
	return cmd.Run() == nil
}

func rustCopyFile(src, dst string) error {
	part := dst + ".part"
	os.Remove(part)
	if err := exec.Command("cp", "-f", src, part).Run(); err != nil {
		return err
	}
	if !rustTarOK(part) {
		os.Remove(part)
		return fmt.Errorf("%s 复制后校验失败", src)
	}
	return os.Rename(part, dst)
}

// 解开一个组件，返回真正的组件根（带 manifest.in 的那层）
func (a *App) unpackRustComp(dir, name, file string) (string, error) {
	x := filepath.Join(dir, "x-"+name)
	os.RemoveAll(x)
	mkdirp(x)
	if err := exec.Command("tar", "-xJf", file, "-C", x).Run(); err != nil {
		return "", err
	}
	ents, err := os.ReadDir(x)
	if err != nil {
		return "", err
	}
	var tops []string
	for _, e := range ents {
		if e.IsDir() {
			tops = append(tops, filepath.Join(x, e.Name()))
		}
	}
	if len(tops) == 0 {
		return "", fmt.Errorf("%s 里没有目录", file)
	}
	top := tops[0]
	sub, err := os.ReadDir(top)
	if err == nil {
		for _, e := range sub {
			if !e.IsDir() {
				continue
			}
			if exists(filepath.Join(top, e.Name(), "manifest.in")) {
				return filepath.Join(top, e.Name()), nil
			}
		}
	}
	return top, nil
}

// 目录映射：dist 的组件目录 → Slackware 根布局
func (a *App) stageRustComp(root, stage string) error {
	c := a.cfg
	libdir := c.RustLibDir
	if libdir == "" {
		libdir = "lib64"
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		var dst string
		switch e.Name() {
		case "bin":
			dst = "usr/bin"
		case "sbin":
			dst = "usr/sbin"
		case "lib":
			dst = filepath.Join("usr", libdir)
		case "libexec":
			dst = "usr/libexec"
		case "share":
			dst = "usr/share"
		case "etc":
			dst = "usr/etc"
		case "include":
			dst = "usr/include"
		default:
			a.log.Warn("rustpkg：%s 下不认识的目录 %s，跳过", root, e.Name())
			continue
		}
		t := filepath.Join(stage, dst)
		mkdirp(t)
		// cp -a 保权限；lib 里全是实体 .so，不留符号链接
		if err := copyTree(filepath.Join(root, e.Name()), t); err != nil {
			return err
		}
	}
	return nil
}

func rustWriteInstall(stage, name, ver, triple string, comps []string) error {
	isdir := filepath.Join(stage, "install")
	if err := os.MkdirAll(isdir, 0o755); err != nil {
		return err
	}
	desc := []string{
		fmt.Sprintf("%s: %s (official prebuilt Rust toolchain)", name, name),
		fmt.Sprintf("%s:", name),
		fmt.Sprintf("%s: Rust %s prebuilt binaries for %s.", name, ver, triple),
		fmt.Sprintf("%s: Components: %s.", name, strings.Join(comps, ", ")),
		fmt.Sprintf("%s:", name),
		fmt.Sprintf("%s: Layout: bin -> usr/bin, lib -> usr/lib64,", name),
		fmt.Sprintf("%s: libexec -> usr/libexec, share -> usr/share, etc -> usr/etc.", name),
		fmt.Sprintf("%s: The upstream install.sh is not used: its --destdir and", name),
		fmt.Sprintf("%s: --components options do not take effect on this target.", name),
		fmt.Sprintf("%s:", name),
		fmt.Sprintf("%s: Homepage: https://www.rust-lang.org/", name),
	}
	if err := os.WriteFile(filepath.Join(isdir, "slack-desc"), []byte(strings.Join(desc, "\n")+"\n"), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(isdir, "doinst.sh"), []byte("ldconfig\n"), 0o755)
}

// 直接 tar，不走 makepkg：$PKG 不叫 package-* 时 makepkg 会把当前目录打进去。
// xz 用 -T0 吃满核：rustc 的 lib 单一 116 MB，单线程压要好几分钟。
func tarRustPkg(stage, out string) error {
	args := []string{"--format=gnu", "-C", stage, "-I", "xz -T0 -6", "-cf", out, "."}
	if os.Geteuid() == 0 {
		args = append([]string{"--owner=0", "--group=0", "--numeric-owner"}, args...)
	}
	cmd := exec.Command("tar", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// 装根：upgradepkg 对同版本号会假成功（版本没变），直接解包覆盖
func (a *App) installRustPkg(pkg string) error {
	c := a.cfg
	if c.Sysroot == "" {
		return fmt.Errorf("没配 SYSROOT，不知道该装哪")
	}
	a.log.Info("rustpkg：解 %s 到 %s", filepath.Base(pkg), c.Sysroot)
	if err := exec.Command("tar", "-xJf", pkg, "-C", c.Sysroot).Run(); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		cmd := exec.Command("chroot", c.Sysroot, "/sbin/ldconfig")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			a.log.Warn("rustpkg：根里 ldconfig 失败（%v），手动跑一次", err)
		}
	}
	a.log.Info("rustpkg：已装进根，rustc --version 验证一下")
	return nil
}
