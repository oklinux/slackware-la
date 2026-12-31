package main

// buildglibc.go — glibc.SlackBuild 的 Go 原生翻译。
// 对照脚本：SAB/buildllvm/slackbuild/glibc.SlackBuild
// 辅助文件：SAB/buildllvm/slackbuild/glibc/

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type glibcPlan struct {
	a          *App
	cfg        *Config
	r          *llvmPlan
	dry        bool
	arch       string
	archTriple string
	srcInput   string
	auxDir     string
	tarball    string
	xcryptTar  string
	version    string
	build      string
	libSuffix  string
	pkgArch    string
	jobs       int
	workDir    string
	srcRoot    string
	xcryptSrc  string
	incoming   string
	profile    string
	i18nDir    string
	solibs     string
	debugDir   string
}

func (p *glibcPlan) logf(f string, a ...any) {
	if p.r != nil {
		p.r.logf(f, a...)
	}
}

func (p *glibcPlan) prepare() error {
	if st, err := os.Stat(p.srcInput); err == nil && st.IsDir() {
		if exists(filepath.Join(p.srcInput, "configure")) && exists(filepath.Join(p.srcInput, "nscd", "nscd.conf")) {
			p.srcRoot = p.srcInput
			if p.version == "" {
				p.version = strings.TrimPrefix(filepath.Base(p.srcInput), "glibc-")
			}
		}
	}
	if p.version == "" {
		for _, pat := range []string{"glibc-*.tar.xz", "glibc-*.tar.lz", "glibc-*.tar.gz"} {
			ms, _ := filepath.Glob(filepath.Join(p.srcInput, pat))
			if len(ms) > 0 {
				sort.Strings(ms)
				p.tarball = ms[len(ms)-1]
				base := filepath.Base(p.tarball)
				base = strings.TrimPrefix(base, "glibc-")
				if i := strings.Index(base, ".tar"); i >= 0 {
					base = base[:i]
				}
				p.version = base
				break
			}
		}
	}
	if p.version == "" && p.dry {
		p.version = "2.44"
		p.tarball = filepath.Join(p.srcInput, "glibc-2.44.tar.xz")
	}
	if p.version == "" {
		return fmt.Errorf("找不到 glibc 源码包：%s/glibc-*.tar.*", p.srcInput)
	}
	ms, _ := filepath.Glob(filepath.Join(p.srcInput, "libxcrypt-*.tar.*"))
	if len(ms) > 0 {
		sort.Strings(ms)
		p.xcryptTar = ms[len(ms)-1]
	} else if !p.dry {
		return fmt.Errorf("找不到 libxcrypt 源码包：%s/libxcrypt-*.tar.*", p.srcInput)
	} else {
		p.xcryptTar = filepath.Join(p.srcInput, "libxcrypt-4.5.2.tar.lz")
	}
	return nil
}

func (p *glibcPlan) applyGzPatch(dir, patchPath string) error {
	if p.dry {
		fmt.Printf("(cd %s && gzip -dc %s | patch -p1 --batch)\n", dir, patchPath)
		return nil
	}
	if !exists(patchPath) {
		return fmt.Errorf("缺少补丁：%s", patchPath)
	}
	b, err := gunzipBytes(patchPath)
	if err != nil {
		return fmt.Errorf("解压补丁 %s 失败：%w", patchPath, err)
	}
	tmp, err := os.CreateTemp("", "glibc-patch-*.diff")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	tmp.Close()
	defer os.Remove(name)
	return p.r.run(dir, "patch", "-p1", "--batch", "-i", name)
}

func (p *glibcPlan) applyPatches() error {
	for _, n := range []string{
		"glibc.locale.no-archive.diff.gz",
		"glibc.ru_RU.CP1251.diff.gz",
		"glibc-2.32.en_US.no.am.pm.date.format.diff.gz",
	} {
		if err := p.applyGzPatch(p.srcRoot, filepath.Join(p.auxDir, n)); err != nil {
			return err
		}
	}
	ms, _ := filepath.Glob(filepath.Join(p.auxDir, "patches", "*.patch.gz"))
	sort.Strings(ms)
	for _, m := range ms {
		if err := p.applyGzPatch(p.srcRoot, m); err != nil {
			return err
		}
	}
	if p.dry && len(ms) == 0 {
		fmt.Printf("# for f in %s/patches/*.patch.gz; do zcat $f | patch -p1; done\n", p.auxDir)
	}
	return nil
}

func (p *glibcPlan) buildLibxcrypt(pkgDir string) error {
	if p.dry {
		fmt.Printf("libxcrypt: 解包 %s -> configure(compat/glibc) -> make -> DESTDIR=%s make install; configure(obsolete-api=no/glibc) -> make -> install; strip/move/symlink\n", p.xcryptTar, pkgDir)
		return nil
	}
	base := filepath.Base(p.xcryptTar)
	ver := strings.TrimPrefix(base, "libxcrypt-")
	if i := strings.Index(ver, ".tar"); i >= 0 {
		ver = ver[:i]
	}
	xcRoot := filepath.Join(p.workDir, "libxcrypt-"+ver)
	_ = os.RemoveAll(xcRoot)
	if err := p.r.run("", "tar", "xf", p.xcryptTar, "-C", p.workDir); err != nil {
		return err
	}
	if !exists(filepath.Join(xcRoot, "configure")) {
		if err := p.r.run(xcRoot, "autoreconf", "-vif"); err != nil {
			return err
		}
	}
	if err := llvmFixModes(xcRoot); err != nil {
		return err
	}
	env := []string{
		"CFLAGS=-O3 -Wno-error=discarded-qualifiers",
		"CXXFLAGS=-O3",
	}
	// SlackBuild 的 SLKCFLAGS=$OPTIMIZ；loongarch 为 -O3，x86_64 用 X86FLAGS64
	if p.arch == "x86_64" {
		env = []string{
			"CFLAGS=-O3 -march=x86-64 -mtune=generic -fPIC -Wno-error=discarded-qualifiers",
			"CXXFLAGS=-O3 -march=x86-64 -mtune=generic -fPIC",
		}
	} else if p.arch == "i686" {
		env = []string{
			"CFLAGS=-O3 -march=pentium4 -mtune=generic -mstackrealign -fno-omit-frame-pointer -mno-omit-leaf-frame-pointer -Wno-error=discarded-qualifiers",
			"CXXFLAGS=-O3 -march=pentium4 -mtune=generic -mstackrealign -fno-omit-frame-pointer -mno-omit-leaf-frame-pointer",
		}
	}
	for _, apiv := range []struct {
		dir string
		api string
	}{
		{"build-libxcrypt-compat", "glibc"},
		{"build-libxcrypt", "no"},
	} {
		bd := filepath.Join(xcRoot, apiv.dir)
		mkdirp(bd)
		args := []string{
			"../configure",
			"--prefix=/usr",
			"--libdir=/usr/lib" + p.libSuffix,
			"--mandir=/usr/man",
			"--enable-hashes=strong,glibc",
			"--enable-obsolete-api=" + apiv.api,
			"--disable-failure-tokens",
			"--build=" + p.archTriple,
		}
		if err := p.r.runEnv(bd, env, filepath.Join(xcRoot, "configure"), args[1:]...); err != nil {
			return err
		}
		if err := p.r.runEnv(bd, env, "make", "-j", strconv.Itoa(p.jobs)); err != nil {
			return err
		}
		if err := p.r.runEnv(bd, env, "make", "install", "DESTDIR="+pkgDir); err != nil {
			return err
		}
	}
	for _, pat := range []string{
		filepath.Join(pkgDir, "lib"+p.libSuffix, "libcrypt*.la"),
		filepath.Join(pkgDir, "usr", "lib"+p.libSuffix, "libcrypt*.la"),
	} {
		ms, _ := filepath.Glob(pat)
		for _, m := range ms {
			_ = os.Remove(m)
		}
	}
	for _, pat := range []string{
		filepath.Join(pkgDir, "lib"+p.libSuffix, "libcrypt*"),
		filepath.Join(pkgDir, "usr", "lib"+p.libSuffix, "libcrypt*"),
	} {
		ms, _ := filepath.Glob(pat)
		for _, m := range ms {
			if llvmIsELF(m) {
				_ = exec.Command("strip", "-g", m).Run()
			}
		}
	}
	libdir := filepath.Join(pkgDir, "usr", "lib"+p.libSuffix)
	so, _ := filepath.Glob(filepath.Join(libdir, "libcrypt*.so"))
	for _, f := range so {
		_ = os.Remove(f)
	}
	mv, _ := filepath.Glob(filepath.Join(libdir, "libcrypt*so*"))
	dest := filepath.Join(pkgDir, "lib"+p.libSuffix)
	mkdirp(dest)
	for _, f := range mv {
		_ = os.Rename(f, filepath.Join(dest, filepath.Base(f)))
	}
	for _, n := range []string{"libcrypt.so", "libxcrypt.so"} {
		ln := filepath.Join(libdir, n)
		_ = os.Remove(ln)
		_ = os.Symlink("../../lib"+p.libSuffix+"/libcrypt.so.2", ln)
	}
	docDir := filepath.Join(pkgDir, "usr", "doc", "libxcrypt-"+ver)
	mkdirp(docDir)
	ents, _ := os.ReadDir(xcRoot)
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasPrefix(n, "AUTHORS") || strings.HasPrefix(n, "ChangeLog") ||
			strings.HasPrefix(n, "COPYING") || strings.HasPrefix(n, "LICENSING") ||
			strings.HasPrefix(n, "NEWS") || strings.HasPrefix(n, "README") ||
			strings.HasPrefix(n, "THANKS") || strings.HasPrefix(n, "TODO") {
			if n == "ChangeLog" {
				_ = copyHeadLines(filepath.Join(xcRoot, n), filepath.Join(docDir, n), 1000)
			} else {
				_ = llvmCopyFile(filepath.Join(xcRoot, n), filepath.Join(docDir, n), 0o644)
			}
		}
	}
	return nil
}

func copyHeadLines(src, dst string, n int) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	sc := bufio.NewScanner(f)
	for i := 0; i < n && sc.Scan(); i++ {
		fmt.Fprintln(out, sc.Text())
	}
	return nil
}

func (p *glibcPlan) buildMain() error {
	if p.dry {
		fmt.Printf("glibc: 解包 %s -> patch -> configure(+locale) -> make/install -> libxcrypt -> split packages\n", p.tarball)
		return nil
	}
	_ = os.RemoveAll(p.workDir)
	mkdirp(p.workDir)
	if err := p.r.run("", "tar", "xf", p.tarball, "-C", p.workDir); err != nil {
		return err
	}
	if !exists(filepath.Join(p.srcRoot, "configure")) {
		p.srcRoot = filepath.Join(p.workDir, "glibc-"+p.version)
	}
	if !exists(filepath.Join(p.srcRoot, "configure")) {
		return fmt.Errorf("解包后找不到 glibc 源码目录：%s", p.srcRoot)
	}
	if err := p.applyPatches(); err != nil {
		return err
	}
	if err := llvmFixModes(p.srcRoot); err != nil {
		return err
	}
	// 清 CVS 目录
	_ = filepath.Walk(p.srcRoot, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.IsDir() && info.Name() == "CVS" {
			_ = os.RemoveAll(path)
			return filepath.SkipDir
		}
		return nil
	})
	incoming := p.incoming
	for _, d := range []string{
		filepath.Join(incoming, "lib"+p.libSuffix),
		filepath.Join(incoming, "sbin"),
		filepath.Join(incoming, "usr", "bin"),
		filepath.Join(incoming, "usr", "lib"+p.libSuffix),
		filepath.Join(incoming, "usr", "sbin"),
		filepath.Join(incoming, "usr", "include"),
		filepath.Join(incoming, "usr", "doc"),
		filepath.Join(incoming, "usr", "man"),
		filepath.Join(incoming, "usr", "share"),
		filepath.Join(incoming, "var", "db", "nscd"),
		filepath.Join(incoming, "var", "run", "nscd"),
		filepath.Join(incoming, "bin"),
	} {
		mkdirp(d)
	}
	bd := filepath.Join(p.srcRoot, "build-glibc-"+p.version)
	mkdirp(bd)
	opt := "-O3"
	if p.arch == "x86_64" {
		opt = "-O3 -march=x86-64 -mtune=generic -fPIC"
	} else if p.arch == "i686" {
		opt = "-O3 -march=pentium4 -mtune=generic -mstackrealign -fno-omit-frame-pointer -mno-omit-leaf-frame-pointer"
	}
	env := []string{"CFLAGS=-g " + opt, "CXXFLAGS=-g " + opt}
	target := p.arch
	switch p.arch {
	case "amd64":
		target = "x86_64"
	case "loongarch64":
		target = "loongarch64"
	}
	args := []string{
		"--prefix=/usr",
		"--libdir=/usr/lib" + p.libSuffix,
		"--enable-kernel=4.4",
		"--with-headers=/usr/include",
		"--enable-add-ons",
		"--enable-multi-arch",
		"--enable-profile",
		"--disable-multilib",
		"--infodir=/usr/info",
		"--mandir=/usr/man",
		"--with-tls",
		"--with-__thread",
		"--without-cvs",
		target + "-slackware-linux",
	}
	if err := p.r.runEnv(bd, env, filepath.Join(p.srcRoot, "configure"), args...); err != nil {
		return err
	}
	if err := p.r.runEnv(bd, env, "make", "-j", strconv.Itoa(p.jobs)); err != nil {
		return err
	}
	if err := p.r.runEnv(bd, env, "make", "-j", strconv.Itoa(p.jobs), "install", "install_root="+incoming); err != nil {
		return err
	}
	if err := p.r.runEnv(bd, env, "make", "-j", strconv.Itoa(p.jobs), "localedata/install-locales", "install_root="+incoming, "DESTDIR="+incoming); err != nil {
		return err
	}
	if err := p.buildLibxcrypt(incoming); err != nil {
		return err
	}
	// /bin/sln -> /sbin/sln
	mkdirp(filepath.Join(incoming, "bin"))
	ln := filepath.Join(incoming, "bin", "sln")
	_ = os.Remove(ln)
	_ = os.Symlink("/sbin/sln", ln)
	// debug 库
	dbg := filepath.Join(incoming, "usr", "lib"+p.libSuffix, "debug")
	mkdirp(dbg)
	for _, pat := range []string{
		filepath.Join(incoming, "lib"+p.libSuffix, "l*.so*"),
		filepath.Join(incoming, "usr", "lib"+p.libSuffix, "*.a"),
	} {
		ms, _ := filepath.Glob(pat)
		for _, m := range ms {
			_ = llvmCopyFile(m, filepath.Join(dbg, filepath.Base(m)), 0o755)
		}
	}
	if ents, err := os.ReadDir(dbg); err == nil {
		for _, e := range ents {
			if strings.Contains(e.Name(), "_p.") {
				_ = os.Remove(filepath.Join(dbg, e.Name()))
			}
		}
	}
	// strip -g lib*.a
	libGlob, _ := filepath.Glob(filepath.Join(incoming, "usr", "lib"+p.libSuffix, "lib*.a"))
	for _, f := range libGlob {
		_ = exec.Command("strip", "-g", f).Run()
	}
	_ = os.Remove(filepath.Join(incoming, "usr", "include", "rpcsvc", "rquota.h"))
	_ = os.Remove(filepath.Join(incoming, "usr", "include", "rpcsvc", "rquota.x"))
	// nscd.conf
	if b, err := os.ReadFile(filepath.Join(p.srcRoot, "nscd", "nscd.conf")); err == nil {
		mkdirp(filepath.Join(incoming, "etc"))
		_ = os.WriteFile(filepath.Join(incoming, "etc", "nscd.conf.new"), b, 0o644)
	}
	// docs
	docDir := filepath.Join(incoming, "usr", "doc", "glibc-"+p.version)
	mkdirp(docDir)
	for _, pat := range []string{"CONTRIBUTED-BY*", "COPYING*", "INSTALL*", "LICENSES*", "MAINTAINERS*", "NEWS*", "README*", "SECURITY*", "SHARED-FILES*"} {
		ms, _ := filepath.Glob(filepath.Join(p.srcRoot, pat))
		for _, m := range ms {
			st, err := os.Stat(m)
			if err != nil || st.IsDir() {
				continue
			}
			if filepath.Base(m) == "NEWS" {
				_ = copyHeadLines(m, filepath.Join(docDir, "NEWS"), 1000)
			} else {
				_ = llvmCopyFile(m, filepath.Join(docDir, filepath.Base(m)), st.Mode().Perm())
			}
		}
	}
	// strip binaries
	_ = filepath.Walk(incoming, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if llvmIsELF(path) {
			if strings.HasSuffix(path, ".a") {
				_ = exec.Command("strip", "-g", path).Run()
			} else {
				_ = exec.Command("strip", "--strip-debug", path).Run()
			}
		}
		return nil
	})
	// gzip man
	manDir := filepath.Join(incoming, "usr", "man")
	if exists(manDir) {
		_ = filepath.Walk(manDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info == nil {
				return nil
			}
			if info.Mode()&os.ModeSymlink != 0 {
				link, _ := os.Readlink(path)
				if !strings.HasSuffix(path, ".gz") {
					_ = os.Remove(path)
					_ = os.Symlink(link+".gz", path+".gz")
				}
				return nil
			}
			if info.IsDir() || strings.HasSuffix(path, ".gz") {
				return nil
			}
			_ = exec.Command("gzip", "-9", path).Run()
			return nil
		})
	}
	// info
	if infoDir := filepath.Join(incoming, "usr", "info"); exists(infoDir) {
		_ = os.Remove(filepath.Join(infoDir, "dir"))
		ents, _ := os.ReadDir(infoDir)
		for _, e := range ents {
			if !e.IsDir() {
				_ = exec.Command("gzip", "-9", filepath.Join(infoDir, e.Name())).Run()
			}
		}
	}
	_ = os.Remove(filepath.Join(incoming, "etc", "ld.so.cache"))
	_ = filepath.Walk(incoming, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".orig") {
			_ = os.Remove(path)
		}
		return nil
	})
	// 移动 lib<libSuffix>/*so* 到 incoming 子目录
	libRoot := filepath.Join(incoming, "lib"+p.libSuffix)
	incSub := filepath.Join(libRoot, "incoming")
	_ = os.Rename(incSub, filepath.Join(p.workDir, "incoming-old"))
	_ = os.RemoveAll(filepath.Join(p.workDir, "incoming-old"))
	mkdirp(incSub)
	ms, _ := filepath.Glob(filepath.Join(libRoot, "*so*"))
	for _, m := range ms {
		_ = os.Rename(m, filepath.Join(incSub, filepath.Base(m)))
	}
	inside, _ := os.ReadDir(incSub)
	for _, e := range inside {
		n := e.Name()
		if strings.HasPrefix(n, "libcrypt") || n == "libmemusage.so" || n == "libpcprofile.so" {
			_ = os.Rename(filepath.Join(incSub, n), filepath.Join(libRoot, n))
		}
	}
	return p.splitPackages()
}

func (p *glibcPlan) packDir(dir, name string, artifacts *[]string) error {
	out := filepath.Join(p.cfg.Out, fmt.Sprintf("%s-%s-%s-%s.txz", name, p.version, p.pkgArch, p.build))
	if p.dry {
		fmt.Printf("pack %s -> %s\n", dir, out)
		return nil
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
	if artifacts != nil {
		*artifacts = append(*artifacts, filepath.Base(out))
	}
	return nil
}

func (p *glibcPlan) writeDoinst(dst string, files ...string) error {
	var sb strings.Builder
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(p.auxDir, f))
		if err != nil {
			return err
		}
		sb.Write(b)
	}
	txt := strings.ReplaceAll(sb.String(), "@@LIBDIRSUFFIX@@", p.libSuffix)
	mkdirp(filepath.Dir(dst))
	return os.WriteFile(dst, []byte(txt), 0o644)
}

func (p *glibcPlan) splitPackages() error {
	var artifacts []string
	// profile
	prof := p.profile
	mkdirp(filepath.Join(prof, "usr", "lib"+p.libSuffix))
	ms, _ := filepath.Glob(filepath.Join(p.incoming, "usr", "lib"+p.libSuffix, "lib*_p.a"))
	for _, m := range ms {
		_ = os.Rename(m, filepath.Join(prof, "usr", "lib"+p.libSuffix, filepath.Base(m)))
	}
	pf, _ := filepath.Glob(filepath.Join(prof, "usr", "lib"+p.libSuffix, "*.a"))
	if len(pf) > 0 {
		_ = exec.Command("strip", append([]string{"-g"}, pf...)...).Run()
	}
	mkdirp(filepath.Join(prof, "install"))
	_ = llvmCopyFile(filepath.Join(p.auxDir, "slack-desc.glibc-profile"), filepath.Join(prof, "install", "slack-desc"), 0o644)
	if err := p.packDir(prof, "glibc-profile", &artifacts); err != nil {
		return err
	}

	// i18n
	i18n := p.i18nDir
	for _, sub := range []string{"usr/share/i18n", "usr/share/locale", "usr/lib" + p.libSuffix + "/locale"} {
		mkdirp(filepath.Join(i18n, sub))
	}
	moveGlob := func(srcPat, dstDir string) {
		ms, _ := filepath.Glob(srcPat)
		for _, m := range ms {
			_ = os.Rename(m, filepath.Join(dstDir, filepath.Base(m)))
		}
	}
	moveGlob(filepath.Join(p.incoming, "usr", "share", "i18n", "*"), filepath.Join(i18n, "usr", "share", "i18n"))
	moveGlob(filepath.Join(p.incoming, "usr", "share", "locale", "*"), filepath.Join(i18n, "usr", "share", "locale"))
	moveGlob(filepath.Join(p.incoming, "usr", "lib"+p.libSuffix, "locale", "*"), filepath.Join(i18n, "usr", "lib"+p.libSuffix, "locale"))
	// 留回 C/en_US/POSIX
	for _, pat := range []string{"C", "en_US*"} {
		ms, _ := filepath.Glob(filepath.Join(i18n, "usr", "lib"+p.libSuffix, "locale", pat))
		for _, m := range ms {
			_ = llvmCopyTree(m, filepath.Join(p.incoming, "usr", "lib"+p.libSuffix, "locale", filepath.Base(m)))
		}
	}
	mkdirp(filepath.Join(p.incoming, "usr", "share", "i18n", "locales"))
	for _, n := range []string{"C", "POSIX", "en_US"} {
		src := filepath.Join(i18n, "usr", "share", "i18n", "locales", n)
		if exists(src) {
			_ = llvmCopyFile(src, filepath.Join(p.incoming, "usr", "share", "i18n", "locales", n), 0o644)
		}
	}
	mkdirp(filepath.Join(i18n, "install"))
	_ = llvmCopyFile(filepath.Join(p.auxDir, "slack-desc.glibc-i18n"), filepath.Join(i18n, "install", "slack-desc"), 0o644)
	if err := p.packDir(i18n, "glibc-i18n", &artifacts); err != nil {
		return err
	}

	// aaa_glibc-solibs
	sol := p.solibs
	mkdirp(filepath.Join(sol, "lib"+p.libSuffix))
	ms, _ = filepath.Glob(filepath.Join(p.incoming, "lib"+p.libSuffix, "*"))
	for _, m := range ms {
		_ = llvmCopyTree(m, filepath.Join(sol, "lib"+p.libSuffix, filepath.Base(m)))
	}
	mkdirp(filepath.Join(sol, "usr"))
	if exists(filepath.Join(p.incoming, "usr", "bin")) {
		_ = llvmCopyTree(filepath.Join(p.incoming, "usr", "bin"), filepath.Join(sol, "usr", "bin"))
		lddSrc := filepath.Join(sol, "usr", "bin", "ldd")
		var lddData []byte
		var lddMode os.FileMode = 0o755
		if st, err := os.Lstat(lddSrc); err == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				if lk, e := os.Readlink(lddSrc); e == nil {
					lddData = []byte(lk)
					lddMode = os.ModeSymlink | 0o777
				}
			} else if b, e := os.ReadFile(lddSrc); e == nil {
				lddData = b
			}
		}
		_ = os.RemoveAll(filepath.Join(sol, "usr", "bin"))
		mkdirp(filepath.Join(sol, "usr", "bin"))
		if lddMode&os.ModeSymlink != 0 {
			_ = os.Symlink(string(lddData), lddSrc)
		} else if lddData != nil {
			_ = os.WriteFile(lddSrc, lddData, lddMode)
		}
		// gconv
		if exists(filepath.Join(p.incoming, "usr", "lib"+p.libSuffix, "gconv")) {
			_ = llvmCopyTree(filepath.Join(p.incoming, "usr", "lib"+p.libSuffix, "gconv"), filepath.Join(sol, "usr", "lib"+p.libSuffix, "gconv"))
		}
		mkdirp(filepath.Join(sol, "usr", "libexec"))
		if exists(filepath.Join(p.incoming, "usr", "libexec", "pt_chown")) {
			_ = llvmCopyTree(filepath.Join(p.incoming, "usr", "libexec", "pt_chown"), filepath.Join(sol, "usr", "libexec", "pt_chown"))
		}
		// sbin ldconfig
		if exists(filepath.Join(p.incoming, "sbin")) {
			_ = llvmCopyTree(filepath.Join(p.incoming, "sbin"), filepath.Join(sol, "sbin"))
			ldcSrc := filepath.Join(sol, "sbin", "ldconfig")
			var data []byte
			var mode os.FileMode = 0o755
			if st, err := os.Lstat(ldcSrc); err == nil {
				if st.Mode()&os.ModeSymlink != 0 {
					if lk, e := os.Readlink(ldcSrc); e == nil {
						data = []byte(lk)
						mode = os.ModeSymlink | 0o777
					}
				} else if b, e := os.ReadFile(ldcSrc); e == nil {
					data = b
				}
			}
			_ = os.RemoveAll(filepath.Join(sol, "sbin"))
			mkdirp(filepath.Join(sol, "sbin"))
			if mode&os.ModeSymlink != 0 {
				_ = os.Symlink(string(data), ldcSrc)
			} else if data != nil {
				_ = os.WriteFile(ldcSrc, data, mode)
			}
		}
	}
	mkdirp(filepath.Join(sol, "install"))
	_ = llvmCopyFile(filepath.Join(p.auxDir, "slack-desc.aaa_glibc-solibs"), filepath.Join(sol, "install", "slack-desc"), 0o644)
	if err := p.writeDoinst(filepath.Join(sol, "install", "doinst.sh"), "doinst.sh-glibc", "doinst.sh-deadcode"); err != nil {
		return err
	}
	if err := p.packDir(sol, "aaa_glibc-solibs", &artifacts); err != nil {
		return err
	}

	// 最终 glibc 包
	mkdirp(filepath.Join(p.incoming, "install"))
	_ = llvmCopyFile(filepath.Join(p.auxDir, "slack-desc.glibc"), filepath.Join(p.incoming, "install", "slack-desc"), 0o644)
	if err := p.writeDoinst(filepath.Join(p.incoming, "install", "doinst.sh"), "doinst.sh-glibc", "doinst.sh-nscd.conf", "doinst.sh-deadcode"); err != nil {
		return err
	}
	if err := p.packDir(p.incoming, "glibc", &artifacts); err != nil {
		return err
	}
	if p.a != nil {
		if p.a.st != nil {
			p.a.st.Set("glibc", "OK")
		}
		p.cfg.saveArtifacts("glibc", artifacts)
	}
	return nil
}

func (a *App) runBuildGlibc() int {
	c := a.cfg
	if c.LLVMSrcDir == "" {
		if err := a.updateBeforeBuild("glibc"); err != nil {
			a.log.Err("%v", err)
			a.log.Result("llvm", "FAIL", 1)
			return 1
		}
	}
	srcInput := c.LLVMSrcDir
	if srcInput == "" {
		srcInput = filepath.Join(c.Root, "work", "pkg", "glibc")
	}
	arch := llvmHostArch()
	libSuffix := ""
	if arch == "x86_64" {
		libSuffix = "64"
	}
	build := c.LLVMBuild
	if build == "" || build == "2" {
		build = "7"
	}
	jobs := c.LLVMJobs
	if jobs <= 0 {
		jobs = c.Jobs
	}
	if jobs <= 0 {
		jobs = 1
	}
	base := filepath.Join(c.Work, "buildllvm", "glibc")
	r := &llvmPlan{app: a, cfg: c, dry: c.LLVMDry}
	p := &glibcPlan{
		a:          a,
		cfg:        c,
		r:          r,
		dry:        c.LLVMDry,
		arch:       arch,
		archTriple: arch + "-slackware-linux",
		srcInput:   srcInput,
		auxDir:     filepath.Join(srcInput, "glibc"),
		build:      build,
		libSuffix:  libSuffix,
		pkgArch:    c.PkgArch,
		jobs:       jobs,
		workDir:    base,
		srcRoot:    filepath.Join(base, "glibc-"+c.LLVMVersion),
		incoming:   filepath.Join(base, "package-glibc-incoming-tree"),
		profile:    filepath.Join(base, "package-glibc-profile"),
		i18nDir:    filepath.Join(base, "package-glibc-i18n"),
		solibs:     filepath.Join(base, "package-aaa_glibc-solibs"),
		debugDir:   filepath.Join(base, "package-glibc-debug"),
	}
	if !exists(filepath.Join(p.auxDir, "slack-desc.glibc")) && exists(filepath.Join(srcInput, "slack-desc.glibc")) {
		p.auxDir = srcInput
	}
	if err := p.prepare(); err != nil {
		a.log.Err("%v", err)
		a.log.Result("glibc", "FAIL", 1)
		return 1
	}
	if p.srcRoot == "" || strings.HasSuffix(p.srcRoot, "glibc-") {
		p.srcRoot = filepath.Join(base, "glibc-"+p.version)
	}
	// 清空旧包目录
	for _, d := range []string{p.incoming, p.profile, p.i18nDir, p.solibs, p.debugDir} {
		if !c.LLVMDry {
			_ = os.RemoveAll(d)
			mkdirp(d)
		}
	}
	if err := p.buildMain(); err != nil {
		a.log.Err("glibc 构建失败：%v", err)
		a.log.Result("glibc", "FAIL", 1)
		return 1
	}
	a.log.Result("glibc", "OK", 0)
	return 0
}
