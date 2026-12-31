package main

// buildgcc.go — gcc.SlackBuild 的 Go 原生翻译。
// 对照脚本：SAB/buildllvm/slackbuild/gcc.SlackBuild
// 辅助文件：SAB/buildllvm/slackbuild/gcc/{patches,c89.sh,c99.sh,slack-desc.*}

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type gccPlan struct {
	a         *App
	cfg       *Config
	r         *llvmPlan
	dry       bool
	arch      string
	target    string
	libSuffix string
	libArch   string
	pkgArch   string
	srcInput  string
	auxDir    string
	tarball   string
	srcVer    string
	version   string
	build     string
	langs     string
	multilib  string
	jobs      int
	workDir   string
	srcRoot   string
	buildDir  string
	pkg1      string
	pkg2      string
	pkg3      string
	pkg4      string
	pkg6      string
	pkg11     string
	pkg12     string
	pkg13     string
	codes     map[string]string // 包名 -> 描述文件
	docsRoot  string
}

func (p *gccPlan) logf(f string, a ...any) { p.r.logf(f, a...) }

func (p *gccPlan) prepare() error {
	if st, err := os.Stat(p.srcInput); err == nil && st.IsDir() {
		if exists(filepath.Join(p.srcInput, "configure")) && exists(filepath.Join(p.srcInput, "gcc")) {
			p.srcRoot = p.srcInput
			if p.srcVer == "" {
				p.srcVer = strings.TrimPrefix(filepath.Base(p.srcInput), "gcc-")
			}
		}
	}
	if p.srcVer == "" {
		ms, _ := filepath.Glob(filepath.Join(p.srcInput, "gcc-*.tar.?z*"))
		if len(ms) > 0 {
			sort.Strings(ms)
			p.tarball = ms[len(ms)-1]
			base := filepath.Base(p.tarball)
			base = strings.TrimPrefix(base, "gcc-")
			if i := strings.Index(base, ".tar"); i >= 0 {
				base = base[:i]
			}
			p.srcVer = base
		} else if p.dry {
			p.srcVer = "16.2.0"
			p.tarball = filepath.Join(p.srcInput, "gcc-16.2.0.tar.xz")
		} else {
			return fmt.Errorf("找不到 gcc 源码包：%s/gcc-*.tar.*", p.srcInput)
		}
	}
	if p.version == "" {
		p.version = strings.SplitN(p.srcVer, "_", 2)[0]
	}
	return nil
}

func (p *gccPlan) mkPkgDirs() {
	dirs := []string{p.pkg1, p.pkg2, p.pkg3, p.pkg4, p.pkg6, p.pkg11, p.pkg12, p.pkg13}
	for _, d := range dirs {
		_ = os.RemoveAll(d)
		mkdirp(filepath.Join(d, "usr", "doc", "gcc-"+p.version))
		mkdirp(filepath.Join(d, "install"))
	}
	for pkg, desc := range p.codes {
		_ = llvmCopyFile(filepath.Join(p.auxDir, desc), filepath.Join(p.installDirFor(pkg), "install", "slack-desc"), 0o644)
	}
}

func (p *gccPlan) installDirFor(pkg string) string {
	switch pkg {
	case "gcc":
		return p.pkg1
	case "gcc-g++":
		return p.pkg2
	case "gcc-gfortran":
		return p.pkg3
	case "gcc-gnat":
		return p.pkg4
	case "gcc-objc":
		return p.pkg6
	case "gcc-gm2":
		return p.pkg11
	case "gcc-rust":
		return p.pkg12
	case "gcc-gcobol":
		return p.pkg13
	}
	return ""
}

func (p *gccPlan) applyPatches() error {
	var list []string
	for _, pat := range []string{"*.patch", "*.diff", "*.patch.gz", "*.diff.gz"} {
		ms, _ := filepath.Glob(filepath.Join(p.auxDir, "patches", pat))
		sort.Strings(ms)
		list = append(list, ms...)
	}
	for _, f := range list {
		if strings.HasSuffix(f, ".gz") {
			if err := p.r.run(p.srcRoot, "patch", "-p1", "--batch", "--backup", "--suffix=.orig", "-i", f); err != nil {
				return err
			}
		} else {
			if err := p.r.run(p.srcRoot, "patch", "-p1", "--batch", "--backup", "--suffix=.orig", "-i", f); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *gccPlan) copyDocs() {
	// 顶层文档
	dst := filepath.Join(p.pkg1, "usr", "doc", "gcc-"+p.version)
	mkdirp(dst)
	for _, pat := range []string{"COPYING*", "ChangeLog*", "FAQ*", "INSTALL", "LAST_UPDATED*", "MAINTAINERS*", "NEWS*", "README*", "SECURITY*", "*.html"} {
		ms, _ := filepath.Glob(filepath.Join(p.srcRoot, pat))
		for _, m := range ms {
			st, err := os.Stat(m)
			if err != nil || st.IsDir() {
				continue
			}
			if filepath.Base(m) == "ChangeLog" {
				_ = copyHeadLines(m, filepath.Join(dst, "ChangeLog"), 1000)
			} else if filepath.Base(m) == "NEWS" {
				_ = copyHeadLines(m, filepath.Join(dst, "NEWS"), 1500)
			} else {
				_ = llvmCopyFile(m, filepath.Join(dst, filepath.Base(m)), st.Mode().Perm())
			}
		}
	}
	copySub := func(pkgDir, rel string, pats []string, heads map[string]int) {
		src := filepath.Join(p.srcRoot, rel)
		if !exists(src) {
			return
		}
		dst := filepath.Join(pkgDir, "usr", "doc", "gcc-"+p.version, rel)
		mkdirp(dst)
		for _, pat := range pats {
			ms, _ := filepath.Glob(filepath.Join(src, pat))
			for _, m := range ms {
				st, err := os.Stat(m)
				if err != nil || st.IsDir() {
					continue
				}
				bn := filepath.Base(m)
				if n, ok := heads[bn]; ok {
					_ = copyHeadLines(m, filepath.Join(dst, bn), n)
				} else {
					_ = llvmCopyFile(m, filepath.Join(dst, bn), st.Mode().Perm())
				}
			}
		}
	}
	copySub(p.pkg1, "gcc", []string{"ABOUT*", "COPYING*", "DATESTAMP", "DEV-PHASE", "LANG*", "ONEWS", "README*", "SERVICE"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg3, "gcc/fortran", []string{"ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg4, "gcc/ada", []string{"ChangeLog.tree-ssa", "ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg6, "gcc/objc", []string{"README*", "ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg6, "gcc/objcp", []string{"README*", "ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg11, "gcc/m2", []string{"COPYING*", "NEWS*", "README*", "ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg12, "gcc/rust", []string{"CONTRIBUTING*", "COPYING*", "NEWS*", "README*", "ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg13, "gcc/cobol", []string{"ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg3, "libgfortran", []string{"ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg4, "libada", []string{"ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg1, "libgomp", []string{"ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg6, "libobjc", []string{"README*", "THREADS*", "ChangeLog"}, map[string]int{"ChangeLog": 1000})
	copySub(p.pkg2, "libstdc++-v3", []string{"README*", "doc/html/faq.html", "ChangeLog"}, map[string]int{"ChangeLog": 1000})
}

func (p *gccPlan) symlink(target, link string) {
	mkdirp(filepath.Dir(link))
	_ = os.Remove(link)
	_ = os.Symlink(target, link)
}

func moveGlob(dstDir, srcPattern string) {
	ms, _ := filepath.Glob(srcPattern)
	mkdirp(dstDir)
	for _, m := range ms {
		_ = os.Rename(m, filepath.Join(dstDir, filepath.Base(m)))
	}
}

func (p *gccPlan) installTree() error {
	pkg1 := p.pkg1
	// gdb pretty printers
	gd := filepath.Join(pkg1, "usr", "share", "gdb", "auto-load", "usr", "lib"+p.libSuffix)
	mkdirp(gd)
	moveGlob(gd, filepath.Join(pkg1, "usr", "lib"+p.libSuffix, "*-gdb.py"))
	// specs 兜底
	specs := filepath.Join(pkg1, "usr", "lib"+p.libSuffix, "gcc", p.target, p.version, "specs")
	if !exists(specs) {
		_ = llvmCopyFile(filepath.Join(p.buildDir, "stage1-gcc", "specs"), specs, 0o644)
	}
	if p.arch == "x86_64" && p.multilib == "--disable-multilib" && exists(specs) {
		if b, err := os.ReadFile(specs); err == nil {
			txt := strings.ReplaceAll(string(b), ";.:../lib !m64 m32;", ";32:../lib !m64 m32;")
			_ = os.WriteFile(specs, []byte(txt), 0o644)
		}
	}
	_ = os.Chmod(filepath.Join(pkg1, "usr", "lib"+p.libSuffix, "libgcc_s.so.1"), 0o755)
	// info gzip
	infoDir := filepath.Join(pkg1, "usr", "info")
	if exists(infoDir) {
		_ = os.Remove(filepath.Join(infoDir, "dir"))
		if ents, err := os.ReadDir(infoDir); err == nil {
			for _, e := range ents {
				if !e.IsDir() && !strings.HasSuffix(e.Name(), ".gz") {
					_ = exec.Command("gzip", "-9", filepath.Join(infoDir, e.Name())).Run()
				}
			}
		}
	}
	// /lib/cpp
	mkdirp(filepath.Join(pkg1, "lib"))
	p.symlink("/usr/bin/cpp", filepath.Join(pkg1, "lib", "cpp"))
	// usr/bin 重命名和链接
	bin := filepath.Join(pkg1, "usr", "bin")
	for _, mv := range [][2]string{
		{"g++", "g++-gcc-" + p.version},
		{"gcc", "gcc-" + p.version},
		{p.target + "-gfortran", "gfortran-gcc-" + p.version},
	} {
		old := filepath.Join(bin, mv[0])
		if exists(old) {
			_ = os.Rename(old, filepath.Join(bin, mv[1]))
		}
	}
	links := map[string]string{
		"g++":                               "g++-gcc-" + p.version,
		"gcc":                               "gcc-" + p.version,
		"c++":                               "g++",
		"cc":                                "gcc",
		p.target + "-cc":                    "gcc-" + p.version,
		p.target + "-gcc":                   "gcc-" + p.version,
		p.target + "-gcc-" + p.version:      "gcc-" + p.version,
		p.target + "-gcc-ar":                "gcc-ar",
		p.target + "-gcc-nm":                "gcc-nm",
		p.target + "-gcc-ranlib":            "gcc-ranlib",
		p.target + "-c++":                   "g++-gcc-" + p.version,
		p.target + "-g++":                   "g++-gcc-" + p.version,
		"gfortran":                          "gfortran-gcc-" + p.version,
		p.target + "-gfortran":              "gfortran-gcc-" + p.version,
		p.target + "-gfortran-" + p.version: "gfortran-gcc-" + p.version,
		p.target + "-g95":                   "gfortran-gcc-" + p.version,
		"g95":                               "gfortran",
		"f95":                               "gfortran",
		p.target + "-g77":                   "gfortran-gcc-" + p.version,
		"g77":                               "gfortran",
		"f77":                               "gfortran",
	}
	for link, target := range links {
		p.symlink(target, filepath.Join(bin, link))
	}
	for _, n := range []string{"c89.sh", "c99.sh"} {
		out := strings.TrimSuffix(n, ".sh")
		_ = llvmCopyFile(filepath.Join(p.auxDir, n), filepath.Join(bin, out), 0o755)
	}
	// man
	manDir := filepath.Join(pkg1, "usr", "man")
	if exists(manDir) {
		_ = filepath.Walk(manDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info == nil || info.IsDir() || strings.HasSuffix(path, ".gz") || info.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			_ = exec.Command("gzip", "-9", path).Run()
			return nil
		})
		man1 := filepath.Join(manDir, "man1")
		p.symlink("g++.1.gz", filepath.Join(man1, "c++.1.gz"))
		p.symlink("gcc.1.gz", filepath.Join(man1, "cc.1.gz"))
	}
	return nil
}

func (p *gccPlan) stripTree(pkgDir string) {
	_ = filepath.Walk(pkgDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if !llvmIsELF(path) {
			return nil
		}
		_ = exec.Command("strip", "--strip-unneeded", path).Run()
		if out, e := exec.Command("patchelf", "--print-rpath", path).Output(); e == nil && strings.TrimSpace(string(out)) != "" {
			_ = exec.Command("patchelf", "--remove-rpath", path).Run()
		}
		return nil
	})
	for _, pat := range []string{
		filepath.Join(pkgDir, "usr", "lib"+p.libSuffix, "lib*so*"),
	} {
		ms, _ := filepath.Glob(pat)
		for _, m := range ms {
			if info, err := os.Lstat(m); err == nil && info.Mode()&os.ModeSymlink == 0 {
				_ = exec.Command("strip", "--strip-unneeded", m).Run()
				_ = exec.Command("patchelf", "--remove-rpath", m).Run()
			}
		}
	}
	// 删除 .la
	_ = filepath.Walk(pkgDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".la") {
			_ = os.Remove(path)
		}
		return nil
	})
}

func (p *gccPlan) splitPackages() error {
	p1 := p.pkg1
	libs := "usr/lib" + p.libSuffix
	gccDir := filepath.Join("usr", "lib"+p.libSuffix, "gcc", p.target, p.version)
	libexecGcc := filepath.Join("usr", "libexec", "gcc", p.target, p.version)
	// g++ 包
	mv := func(dstPkg, relPattern string) {
		moveGlob(filepath.Join(dstPkg, filepath.Dir(relPattern)), filepath.Join(p1, relPattern))
	}
	_ = mv
	// 用统一函数：把 pkg1 下匹配的文件移到目标包同相对目录
	moveTo := func(pkgDir, relDir, pattern string) {
		dstDir := filepath.Join(pkgDir, relDir)
		moveGlob(dstDir, filepath.Join(p1, relDir, pattern))
	}
	// gcc-g++
	moveTo(p.pkg2, "usr/bin", "*++*")
	moveTo(p.pkg2, "usr/include", "c++")
	moveTo(p.pkg2, libexecGcc, "cc1plus")
	moveTo(p.pkg2, "usr/man/man1", "*++*")
	moveTo(p.pkg2, "usr/share", "gdb")
	moveTo(p.pkg2, filepath.Join("usr", "share", "gcc-"+p.version, "python"), "libstdcxx")
	moveTo(p.pkg2, libs, "*++*")
	if exists(filepath.Join(p.pkg2, "usr", "include", "c++", p.version, "i686-slackware-linux")) &&
		!exists(filepath.Join(p.pkg2, "usr", "include", "c++", p.version, "i586-slackware-linux")) {
		p.symlink("i686-slackware-linux", filepath.Join(p.pkg2, "usr", "include", "c++", p.version, "i586-slackware-linux"))
	}
	// gcc-gfortran
	moveTo(p.pkg3, "usr/bin", "*gfortran*")
	moveTo(p.pkg3, "usr/bin", "*95*")
	moveTo(p.pkg3, "usr/bin", "*77*")
	if exists(filepath.Join(p.pkg3, "usr", "bin")) {
		p.symlink("gfortran-gcc-"+p.version, filepath.Join(p.pkg3, "usr", "bin", "fortran"))
	}
	moveTo(p.pkg3, "usr/info", "gfortran*")
	moveTo(p.pkg3, libexecGcc, "f951")
	moveTo(p.pkg3, libexecGcc, "libgfortran*")
	moveTo(p.pkg3, "usr/man/man1", "gfortran*")
	moveTo(p.pkg3, libs, "libgfortran*")
	moveTo(p.pkg3, gccDir, "finclude")
	moveTo(p.pkg3, gccDir, "libgfortran*")
	// gcc-gnat
	moveTo(p.pkg4, "usr/bin", "gnat*")
	moveTo(p.pkg4, "usr/bin", "gpr*")
	moveTo(p.pkg4, "usr/info", "gnat*")
	moveTo(p.pkg4, libexecGcc, "gnat1")
	moveTo(p.pkg4, gccDir, "adainclude")
	moveTo(p.pkg4, gccDir, "adalib")
	// gcc-objc
	moveTo(p.pkg6, libexecGcc, "cc1obj")
	moveTo(p.pkg6, libexecGcc, "cc1objplus")
	moveTo(p.pkg6, filepath.Join(gccDir, "include"), "objc")
	moveTo(p.pkg6, filepath.Join(gccDir, "include"), "cc1objplus")
	_ = os.Remove(filepath.Join(p1, libs, "libobjc.a"))
	moveTo(p.pkg6, libs, "libobjc*")
	// gcc-gm2
	moveTo(p.pkg11, "usr/bin", "gm2")
	moveTo(p.pkg11, "usr/bin", "*-gm2")
	moveTo(p.pkg11, libexecGcc, "cc1gm2")
	moveTo(p.pkg11, "usr/man/man1", "gm2.1.gz")
	moveTo(p.pkg11, filepath.Join(gccDir, "plugin"), "m2*")
	moveTo(p.pkg11, gccDir, "m2")
	moveTo(p.pkg11, libs, "libm2*")
	if ms, _ := filepath.Glob(filepath.Join(p.pkg11, libs, "libm2*.so")); len(ms) > 0 {
		for _, m := range ms {
			_ = os.Remove(filepath.Join(p.pkg11, libs, strings.TrimSuffix(filepath.Base(m), ".so")+".a"))
		}
	}
	// gcc-rust
	moveTo(p.pkg12, "usr/bin", "gccrs")
	moveTo(p.pkg12, "usr/bin", "*-gccrs")
	moveTo(p.pkg12, libexecGcc, "crab1")
	// gcc-cobol
	if strings.Contains(p.langs, "cobol") {
		moveTo(p.pkg13, "usr/bin", "*gcobc")
		moveTo(p.pkg13, "usr/bin", "*gcobol")
		moveTo(p.pkg13, libs, "libgcobol*")
		moveTo(p.pkg13, libexecGcc, "cobol1")
		moveTo(p.pkg13, "usr/man/man1", "gcobol.1.gz")
		moveTo(p.pkg13, "usr/man/man3", "gcobol-io.3.gz")
		moveTo(p.pkg13, "usr/share", "gcobol")
	}
	return nil
}

func (p *gccPlan) packAll() error {
	var artifacts []string
	order := []string{"gcc", "gcc-g++", "gcc-gfortran", "gcc-gnat", "gcc-objc", "gcc-gm2", "gcc-rust"}
	if strings.Contains(p.langs, "cobol") {
		order = append(order, "gcc-gcobol")
	}
	for _, name := range order {
		dir := p.installDirFor(name)
		out := filepath.Join(p.cfg.Out, fmt.Sprintf("%s-%s-%s-%s.txz", name, p.version, p.pkgArch, p.build))
		if p.dry {
			fmt.Printf("pack %s -> %s\n", dir, out)
			artifacts = append(artifacts, filepath.Base(out))
			continue
		}
		mkdirp(p.cfg.Out)
		tmp := out + ".part"
		_ = os.Remove(tmp)
		if err := p.r.run("", "tar", "-C", dir, "--transform=s,^\\./,,", "-cJf", tmp, "."); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, out); err != nil {
			return err
		}
		p.logf("产物：%s", out)
		artifacts = append(artifacts, filepath.Base(out))
	}
	if p.a != nil {
		if p.a.st != nil {
			p.a.st.Set("gcc", "OK")
		}
		p.cfg.saveArtifacts("gcc", artifacts)
	}
	return nil
}

func (p *gccPlan) buildPlan() error {
	if p.dry {
		fmt.Printf("gcc: 解包 %s -> patch -> configure(langs=%s, multilib=%s) -> bootstrap/install -> split -> pack\n", p.tarball, p.langs, p.multilib)
		return nil
	}
	if p.srcRoot == "" {
		p.srcRoot = filepath.Join(p.workDir, "gcc-"+p.srcVer)
	}
	if p.tarball != "" && !exists(filepath.Join(p.srcRoot, "configure")) {
		mkdirp(p.workDir)
		if err := p.r.run("", "tar", "xf", p.tarball, "-C", p.workDir); err != nil {
			return err
		}
	}
	if !exists(filepath.Join(p.srcRoot, "configure")) {
		return fmt.Errorf("gcc 源码目录不存在：%s", p.srcRoot)
	}
	if err := p.applyPatches(); err != nil {
		return err
	}
	if err := llvmFixModes(p.srcRoot); err != nil {
		return err
	}
	p.mkPkgDirs()
	p.copyDocs()
	p.buildDir = filepath.Join(p.srcRoot, "gcc.build.lnx")
	_ = os.RemoveAll(p.buildDir)
	mkdirp(p.buildDir)
	cflags := "-O2"
	libArch := p.arch
	if p.arch == "x86_64" {
		cflags = "-O2 -march=x86-64 -mtune=generic -fPIC"
		libArch = "amd64"
	} else if p.arch == "i686" {
		cflags = "-O2 -march=pentium4 -mtune=generic"
		libArch = "i386"
	}
	archOpt := "--with-arch=" + p.arch
	if p.arch == "x86_64" {
		archOpt = "--with-arch=x86-64"
	}
	args := []string{
		"--prefix=/usr",
		"--libdir=/usr/lib" + p.libSuffix,
		"--mandir=/usr/man",
		"--infodir=/usr/info",
		"--enable-shared",
		"--enable-bootstrap",
		"--enable-languages=" + p.langs,
		"--enable-threads=posix",
		"--enable-checking=release",
		"--with-system-zlib",
		"--enable-libstdcxx-dual-abi",
		"--with-default-libstdcxx-abi=new",
		"--disable-libstdcxx-pch",
		"--disable-libunwind-exceptions",
		"--enable-__cxa_atexit",
		"--disable-libssp",
		"--enable-gnu-indirect-function",
		"--enable-gnu-unique-object",
		"--enable-plugin",
		"--enable-lto",
		"--disable-install-libiberty",
		"--disable-werror",
		"--with-gnu-ld",
		"--with-isl",
		"--verbose",
		"--with-arch-directory=" + libArch,
		"--disable-gtktest",
		"--enable-clocale=gnu",
		archOpt,
		p.multilib,
		"--target=" + p.target,
		"--build=" + p.target,
		"--host=" + p.target,
	}
	env := []string{"CFLAGS=" + cflags, "CXXFLAGS=" + cflags}
	if err := p.r.runEnv(p.buildDir, env, filepath.Join(p.srcRoot, "configure"), args...); err != nil {
		return err
	}
	if err := p.r.runEnv(p.buildDir, env, "make", "-j", strconv.Itoa(p.jobs), "bootstrap"); err != nil {
		return err
	}
	gccSub := filepath.Join(p.buildDir, "gcc")
	if err := p.r.runEnv(gccSub, env, "make", "-j", strconv.Itoa(p.jobs), "gnatlib", "GNATLIBCFLAGS="+cflags); err != nil {
		return err
	}
	if err := p.r.runEnv(gccSub, env, "make", "-j", strconv.Itoa(p.jobs), "gnattools"); err != nil {
		return err
	}
	if err := p.r.runEnv(p.buildDir, env, "make", "info"); err != nil {
		return err
	}
	if err := p.r.runEnv(p.buildDir, env, "make", "install", "DESTDIR="+p.pkg1); err != nil {
		return err
	}
	_ = p.r.runEnv(p.buildDir, env, "make", "-i", "install-info", "DESTDIR="+p.pkg1)
	if err := p.installTree(); err != nil {
		return err
	}
	p.stripTree(p.pkg1)
	if err := p.splitPackages(); err != nil {
		return err
	}
	return p.packAll()
}

func (a *App) runBuildGcc() int {
	c := a.cfg
	if c.LLVMSrcDir == "" {
		if err := a.updateBeforeBuild("gcc"); err != nil {
			a.log.Err("%v", err)
			a.log.Result("llvm", "FAIL", 1)
			return 1
		}
	}
	srcInput := c.LLVMSrcDir
	if srcInput == "" {
		srcInput = filepath.Join(c.Root, "work", "pkg", "gcc")
	}
	arch := llvmHostArch()
	libSuffix := ""
	if arch == "x86_64" {
		libSuffix = "64"
	}
	target := arch + "-slackware-linux"
	libArch := arch
	if arch == "x86_64" {
		libArch = "amd64"
	} else if arch == "i686" {
		libArch = "i386"
	}
	multilib := "--enable-multilib"
	if arch == "x86_64" && !exists("/lib/ld-linux.so.2") {
		multilib = "--disable-multilib"
	}
	langs := "ada,c,c++,fortran,lto,m2,objc,obj-c++,rust"
	if arch == "x86_64" || arch == "aarch64" {
		langs += ",cobol"
	}
	build := c.LLVMBuild
	if build == "" || build == "2" {
		build = "2"
	}
	jobs := c.LLVMJobs
	if jobs <= 0 {
		jobs = c.Jobs
	}
	if jobs <= 0 {
		jobs = 1
	}
	base := filepath.Join(c.Work, "buildllvm", "gcc")
	r := &llvmPlan{app: a, cfg: c, dry: c.LLVMDry}
	p := &gccPlan{
		a:         a,
		cfg:       c,
		r:         r,
		dry:       c.LLVMDry,
		arch:      arch,
		target:    target,
		libSuffix: libSuffix,
		libArch:   libArch,
		pkgArch:   c.PkgArch,
		srcInput:  srcInput,
		auxDir:    filepath.Join(srcInput, "gcc"),
		version:   c.LLVMVersion,
		build:     build,
		langs:     langs,
		multilib:  multilib,
		jobs:      jobs,
		workDir:   base,
		pkg1:      filepath.Join(base, "package-gcc"),
		pkg2:      filepath.Join(base, "package-gcc-g++"),
		pkg3:      filepath.Join(base, "package-gcc-gfortran"),
		pkg4:      filepath.Join(base, "package-gcc-gnat"),
		pkg6:      filepath.Join(base, "package-gcc-objc"),
		pkg11:     filepath.Join(base, "package-gcc-gm2"),
		pkg12:     filepath.Join(base, "package-gcc-rust"),
		pkg13:     filepath.Join(base, "package-gcc-gcobol"),
		codes: map[string]string{
			"gcc":          "slack-desc.gcc",
			"gcc-g++":      "slack-desc.gcc-g++",
			"gcc-gfortran": "slack-desc.gcc-gfortran",
			"gcc-gnat":     "slack-desc.gcc-gnat",
			"gcc-objc":     "slack-desc.gcc-objc",
			"gcc-gm2":      "slack-desc.gcc-gm2",
			"gcc-rust":     "slack-desc.gcc-rust",
			"gcc-gcobol":   "slack-desc.gcc-gcobol",
		},
		docsRoot: "",
	}
	if !exists(filepath.Join(p.auxDir, "slack-desc.gcc")) && exists(filepath.Join(srcInput, "slack-desc.gcc")) {
		p.auxDir = srcInput
	}
	if err := p.prepare(); err != nil {
		a.log.Err("%v", err)
		a.log.Result("gcc", "FAIL", 1)
		return 1
	}
	if p.version == "" {
		p.version = strings.SplitN(p.srcVer, "_", 2)[0]
	}
	if p.srcRoot == "" {
		p.srcRoot = filepath.Join(base, "gcc-"+p.srcVer)
	}
	if err := p.buildPlan(); err != nil {
		a.log.Err("GCC 构建失败：%v", err)
		a.log.Result("gcc", "FAIL", 1)
		return 1
	}
	a.log.Result("gcc", "OK", 0)
	return 0
}
