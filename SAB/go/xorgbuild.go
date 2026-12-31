package main

// xorgbuild.go —— X.Org 各原始项目的单包配方与构建路径。
//
// 老的 x11.SlackBuild 把 proto/util/xcb/lib/app/data/font/driver/xserver/doc 十类
// 源码目录里的一堆 tarball 一股脑塞进几个大包（x11-lib、x11-proto…），一个包几百兆，
// 想单独升 libX11 就得整堆重来。这里按上游项目拆开：一个项目一条配方、一个包，
// 源码优先走各自在 gitlab.freedesktop.org 的官方仓库（--update），退回 x.org 官方 tarball。
//
//	sab --buildllvm libX11 --update     从官方 git 拉最新源码编译打包
//	sab --buildgcc  xorg-server         用仓库里的 tarball 编

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// xorgCatOrder：构建先后（proto → util → xcb → lib → data → font → app → driver → xserver → doc）
var xorgCatOrder = map[string]int{}

func init() {
	for i, c := range []string{"proto", "util", "xcb", "lib", "data", "font", "app", "driver", "xserver", "doc"} {
		xorgCatOrder[c] = i
	}
	// 把 X.Org 各项目注册成配方，已有的同名配方不覆盖
	for _, m := range xorgModules {
		if _, exists := SBRecipes[m.Name]; exists {
			continue
		}
		SBRecipes[m.Name] = SBRecipe{
			Name:        m.Name,
			Dir:         "xorg/" + m.Cat + "/" + m.Name,
			PKGNAM:      m.Name,
			VersionExpr: m.Version,
			Build:       "1",
			SourceHint:  m.Name + "-$VERSION.tar.?z*",
			Tool:        "xorg",
			Home:        m.Home,
			Download:    m.Download,
			Git:         m.Git,
			Lines:       0,
		}
	}
}

// xorgCatOf：取某项目所属分类
func xorgCatOf(name string) string {
	for _, m := range xorgModules {
		if m.Name == name {
			return m.Cat
		}
	}
	return ""
}

// xorgBuildOrder：按分类顺序排出来的项目列表（同一类内按名字）
func xorgBuildOrder() []string {
	mods := append([]xorgEntry(nil), xorgModules...)
	sort.SliceStable(mods, func(i, j int) bool {
		if xorgCatOrder[mods[i].Cat] != xorgCatOrder[mods[j].Cat] {
			return xorgCatOrder[mods[i].Cat] < xorgCatOrder[mods[j].Cat]
		}
		return mods[i].Name < mods[j].Name
	})
	out := make([]string, 0, len(mods))
	for _, m := range mods {
		out = append(out, m.Name)
	}
	return out
}

// xorgSlackDesc：项目没有自带 slack-desc 时，按 Slackware 的 11 行格式生成一份
func xorgSlackDesc(name, cat, ver string) string {
	var b strings.Builder
	pad := strings.Repeat(" ", 0)
	fmt.Fprintf(&b, "%s: %s (X.Org %s module)\n", name, name, cat)
	fmt.Fprintf(&b, "%s:%s\n", name, pad)
	fmt.Fprintf(&b, "%s: Built from the official X.Org %s project sources (%s).\n", name, cat, ver)
	fmt.Fprintf(&b, "%s:%s\n", name, pad)
	fmt.Fprintf(&b, "%s: Homepage: https://www.x.org/\n", name)
	fmt.Fprintf(&b, "%s:%s\n", name, pad)
	fmt.Fprintf(&b, "%s: This package is part of the modular X.Org build: one package per\n", name)
	fmt.Fprintf(&b, "%s: upstream project, so a single project can be rebuilt or upgraded alone.\n", name)
	fmt.Fprintf(&b, "%s:%s\n", name, pad)
	fmt.Fprintf(&b, "%s:%s\n", name, pad)
	return b.String()
}

// runBuildXorg：Tool=xorg 的配方走这里
func (a *App) runBuildXorg() int {
	c := a.cfg
	name := c.LLVMPkg
	r, ok := SBRecipes[name]
	if !ok || r.Tool != "xorg" {
		a.log.Err("%q 不是 X.Org 项目配方", name)
		return 2
	}
	cat := xorgCatOf(name)
	pkgDir := filepath.Join(c.Root, "work", "pkg", r.Dir)
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		a.log.Err("建源码目录失败：%v", err)
		return 1
	}
	if c.LLVMDry {
		fmt.Printf("== X.Org 配方：%s（分类 %s，版本 %s）==\n", name, cat, r.VersionExpr)
		fmt.Printf("官方 git：%s\n官方下载：%s\n构建：meson+ninja（有 meson.build）否则 configure && make\n", r.Git, r.Download)
		return 0
	}

	// 1) 源码：--update 走官方 git；否则用仓库里已有的 tarball
	tarball := ""
	ver := r.VersionExpr
	if c.Update {
		got, err := a.updateRecipeSource(&r)
		if err != nil {
			a.log.Err("--update 取源失败：%v", err)
			return 1
		}
		tarball = got
		if v := versionFromTarball(got, r.PKGNAM); v != "" {
			ver = v
		}
	} else {
		ms, _ := filepath.Glob(filepath.Join(pkgDir, "*.tar.*"))
		sort.Strings(ms)
		if len(ms) > 0 {
			tarball = ms[len(ms)-1]
			if v := versionFromTarball(tarball, r.PKGNAM); v != "" {
				ver = v
			}
		}
	}
	if tarball == "" {
		a.log.Err("%s：%s 下没有源码 tarball，也没有 --update 拉取（官方 git %s）", name, pkgDir, r.Git)
		return 1
	}

	buildRoot := filepath.Join(c.Work, "buildxorg", cat, name)
	srcRoot := filepath.Join(buildRoot, "src")
	os.RemoveAll(srcRoot)
	if err := os.MkdirAll(srcRoot, 0o755); err != nil {
		a.log.Err("建构建目录失败：%v", err)
		return 1
	}
	env := xorgEnv(c, &r, ver)
	if err := a.execIn(srcRoot, env, "tar", "-xf", tarball); err != nil {
		a.log.Err("解包 %s 失败：%v", tarball, err)
		return 1
	}
	workDir := ""
	entries, _ := os.ReadDir(srcRoot)
	for _, e := range entries {
		if e.IsDir() {
			workDir = filepath.Join(srcRoot, e.Name())
			break
		}
	}
	if workDir == "" {
		a.log.Err("%s：解包后没有源码目录", name)
		return 1
	}

	pkgRoot := filepath.Join(buildRoot, "pkg")
	os.RemoveAll(pkgRoot)
	os.MkdirAll(pkgRoot, 0o755)
	env["PKG"] = pkgRoot
	env["DESTDIR"] = pkgRoot

	// 2) 构建：有 meson.build 用 meson，否则 autotools
	mesonBuild := filepath.Join(workDir, "meson.build")
	if _, err := os.Stat(mesonBuild); err == nil {
		args := []string{"setup", "builddir", "--prefix=/usr", "--libdir=lib" + libSuffix(c),
			"--buildtype=release", "-Ddocs=false"}
		if out, err := a.tryCmd(workDir, env, "meson", args...); err != nil {
			a.log.Warn("meson 默认参数失败（%v），改用最小参数重试", err)
			if out2, err2 := a.tryCmd(workDir, env, "meson", "setup", "builddir", "--prefix=/usr"); err2 != nil {
				a.log.Err("meson setup 失败：%v %s", err2, strings.TrimSpace(out2))
				return 1
			}
			_ = out
		}
		if out, err := a.tryCmd(workDir, env, "ninja", "-C", "builddir", "-j", fmt.Sprint(xorgJobs(c))); err != nil {
			a.log.Err("ninja 失败：%v %s", err, strings.TrimSpace(out))
			return 1
		}
		if out, err := a.tryCmd(workDir, env, "ninja", "-C", "builddir", "install"); err != nil {
			a.log.Err("ninja install 失败：%v %s", err, strings.TrimSpace(out))
			return 1
		}
	} else {
		if _, err := os.Stat(filepath.Join(workDir, "configure")); err != nil {
			if out, err := a.tryCmd(workDir, env, "sh", "-c", "autoreconf -fiv"); err != nil {
				a.log.Err("autoreconf 失败：%v %s", err, strings.TrimSpace(out))
				return 1
			}
		}
		confArgs := []string{"--prefix=/usr", "--libdir=/usr/lib" + libSuffix(c),
			"--sysconfdir=/etc", "--localstatedir=/var", "--mandir=/usr/man"}
		if cat == "xserver" {
			confArgs = append(confArgs, "--enable-xwayland", "--disable-systemd", "--enable-install-setuid")
		}
		if out, err := a.tryCmd(workDir, env, "./configure", confArgs...); err != nil {
			a.log.Err("configure 失败：%v %s", err, strings.TrimSpace(out))
			return 1
		}
		if out, err := a.tryCmd(workDir, env, "make", "-j", fmt.Sprint(xorgJobs(c))); err != nil {
			a.log.Err("make 失败：%v %s", err, strings.TrimSpace(out))
			return 1
		}
		if out, err := a.tryCmd(workDir, env, "make", "install"); err != nil {
			a.log.Err("make install 失败：%v %s", err, strings.TrimSpace(out))
			return 1
		}
	}

	// 3) 收尾：去 .la、压 man
	filepath.Walk(pkgRoot, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if !info.IsDir() && strings.HasSuffix(p, ".la") {
			os.Remove(p)
		}
		return nil
	})
	if manDir := filepath.Join(pkgRoot, "usr", "man"); exists(manDir) {
		if out, err := a.tryCmd(manDir, nil, "sh", "-c", `find . -type f -name "*.[0-9]" -exec gzip -9 {} +`); err != nil {
			a.log.Warn("压缩 man 页失败（忽略）：%v %s", err, strings.TrimSpace(out))
		}
	}

	// 4) slack-desc
	descDir := filepath.Join(pkgRoot, "install")
	os.MkdirAll(descDir, 0o755)
	srcDesc := filepath.Join(pkgDir, "slack-desc")
	if exists(srcDesc) {
		if err := copyRecipeFile(srcDesc, filepath.Join(descDir, "slack-desc")); err != nil {
			a.log.Err("复制 slack-desc 失败：%v", err)
			return 1
		}
	} else {
		os.WriteFile(filepath.Join(descDir, "slack-desc"), []byte(xorgSlackDesc(r.PKGNAM, cat, ver)), 0o644)
	}
	if dj := filepath.Join(pkgDir, "doinst.sh"); exists(dj) {
		_ = copyRecipeFile(dj, filepath.Join(descDir, "doinst.sh"))
	}

	// 5) 打包
	out := fmt.Sprintf("%s-%s-%s-%s.txz", r.PKGNAM, ver, c.PkgArch, r.Build)
	outPath := filepath.Join(c.Out, out)
	os.MkdirAll(c.Out, 0o755)
	if rc := goMakepkgIn(pkgRoot, []string{"-l", "y", "-c", "n", outPath}); rc != 0 {
		a.log.Err("打包失败（makepkg 退出码 %d）", rc)
		return 1
	}
	a.log.Build("X.Org 项目产物：%s", outPath)
	return 0
}

func libSuffix(c *Config) string {
	if c.ArchOverride == "i686" {
		return ""
	}
	return "64"
}

func xorgJobs(c *Config) int {
	if c.Jobs > 0 {
		return c.Jobs
	}
	return 4
}

// xorgEnv：X.Org 项目统一环境（含 --buildllvm/--buildgcc 选定的编译器）
func xorgEnv(c *Config, r *SBRecipe, ver string) map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i > 0 {
			env[kv[:i]] = kv[i+1:]
		}
	}
	env["PKGNAM"] = r.PKGNAM
	env["VERSION"] = ver
	env["BUILD"] = r.Build
	env["ARCH"] = "loongarch64"
	env["PKGARCH"] = c.PkgArch
	env["LIBDIRSUFFIX"] = libSuffix(c)
	env["OUT"] = c.Out
	return env
}

// tryCmd：执行一条命令，返回合并输出
func (a *App) tryCmd(dir string, env map[string]string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = envList(env)
	} else {
		cmd.Env = os.Environ()
	}
	out, err := cmd.CombinedOutput()
	if a.log != nil {
		a.log.Build("执行：%s %s", name, strings.Join(args, " "))
	}
	return string(out), err
}
