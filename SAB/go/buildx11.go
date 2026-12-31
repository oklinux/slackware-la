package main

// buildx11.go — x11.SlackBuild 的 Go 翻译。
// 对照脚本：SAB/buildllvm/slackbuild/x11.SlackBuild
// 辅助目录：SAB/buildllvm/slackbuild/x11aux（从 JK3 work/pkg/x11 清理，不含 src 源码包）
//
// 说明：x11 是 9 个源码子目录、数百个 X11 源码包的组构建脚本。
// 这里把它的循环、解包、默认 configure/make、文档、strip、打包全部改为 Go；
// 仅当某个包子目录存在自定义 configure/make/patch/post-install/makepkg 脚本时，
// 才用 bash 原样加载该包的自定义片段（这些不是 SlackBuild 本体）。

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

var x11Stages = []string{"proto", "data", "util", "xcb", "lib", "app", "doc", "xserver", "driver", "font"}

type x11Plan struct {
	a         *App
	cfg       *Config
	r         *llvmPlan
	dry       bool
	arch      string
	triple    string
	libSuffix string
	pkgArch   string
	version   string
	build     string
	jobs      int
	auxDir    string
	srcBase   string
	workDir   string
	outDir    string
	cflags    string
	modular   map[string]bool
	noarch    map[string]bool
	blacklist map[string]bool
	upgrade   string
}

func (p *x11Plan) logf(f string, a ...any) { p.r.logf(f, a...) }

func readWordSet(path string) map[string]bool {
	m := map[string]bool{}
	b, err := os.ReadFile(path)
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m[line] = true
	}
	return m
}

func x11PkgNameVersion(filename string) (string, string) {
	base := filename
	if i := strings.Index(base, ".tar"); i >= 0 {
		base = base[:i]
	}
	i := strings.LastIndex(base, "-")
	if i <= 0 {
		return base, ""
	}
	return base[:i], base[i+1:]
}

func (p *x11Plan) baseEnv(pkgName, ver, pkgDir string) []string {
	return []string{
		"CWD=" + p.auxDir,
		"TMP=" + p.workDir,
		"SLACK_X_BUILD_DIR=" + p.workDir,
		"ARCH=" + p.arch,
		"PKGARCH=" + p.pkgArch,
		"LIBDIRSUFFIX=" + p.libSuffix,
		"SLKCFLAGS=" + p.cflags,
		"NUMJOBS=-j" + strconv.Itoa(p.jobs+1),
		"NINJAJOBS=" + strconv.Itoa(p.jobs+1),
		"PKG=" + pkgDir,
		"PKGNAME=" + pkgName,
		"MODULAR_PACKAGE_VERSION=" + ver,
		"MODBUILD=" + p.build,
		"BUILD=" + p.build,
		"VERSION=" + p.version,
		"UPGRADE_PACKAGES=no",
	}
}

func (p *x11Plan) sourceScript(dir, script string, env []string, extra ...string) error {
	if p.dry {
		fmt.Printf("(cd %s && . %s) %s\n", dir, script, strings.Join(extra, " "))
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("取不到自身路径：%w", err)
	}
	args := append([]string{"--run-call", script}, extra...)
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("source %s: %w", script, err)
	}
	return nil
}

func (p *x11Plan) defaultConfigure(srcDir string, env []string, pkgName, ver, pkgDir string) error {
	conf := filepath.Join(srcDir, "configure")
	if !exists(conf) {
		conf = filepath.Join(srcDir, "autogen.sh")
	}
	args := []string{
		"--prefix=/usr",
		"--libdir=/usr/lib" + p.libSuffix,
		"--sysconfdir=/etc",
		"--localstatedir=/var",
		"--infodir=/usr/info",
		"--mandir=/usr/man",
		"--docdir=/usr/doc/" + pkgName + "-" + ver,
		"--with-udev-rules-dir=/lib/udev/rules.d",
		"--disable-static",
		"--enable-year2038",
		"--build=" + p.triple,
	}
	return p.r.runEnv(srcDir, env, conf, args...)
}

func (p *x11Plan) processManInfoDocs(pkgDir string) {
	// man 压缩
	manDir := filepath.Join(pkgDir, "usr", "man")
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
	infoDir := filepath.Join(pkgDir, "usr", "info")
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
	// usr/share/doc -> usr/doc
	sd := filepath.Join(pkgDir, "usr", "share", "doc")
	if exists(sd) {
		mkdirp(filepath.Join(pkgDir, "usr", "doc"))
		if ents, err := os.ReadDir(sd); err == nil {
			for _, e := range ents {
				_ = os.Rename(filepath.Join(sd, e.Name()), filepath.Join(pkgDir, "usr", "doc", e.Name()))
			}
			_ = os.Remove(sd)
		}
	}
}

func (p *x11Plan) stripPkg(pkgDir string) {
	_ = filepath.Walk(pkgDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if strings.HasSuffix(path, ".la") {
			_ = os.Remove(path)
			return nil
		}
		if llvmIsELF(path) {
			_ = exec.Command("strip", "--strip-unneeded", path).Run()
		}
		return nil
	})
	for _, pat := range []string{
		filepath.Join(pkgDir, "lib"+p.libSuffix, "*.la"),
		filepath.Join(pkgDir, "usr", "lib"+p.libSuffix, "*.la"),
	} {
		ms, _ := filepath.Glob(pat)
		for _, m := range ms {
			_ = os.Remove(m)
		}
	}
}

func (p *x11Plan) addDoinst(pkgDir, pkgName string) {
	src := filepath.Join(p.auxDir, "doinst.sh", pkgName)
	b, err := os.ReadFile(src)
	if err != nil {
		return
	}
	txt := strings.ReplaceAll(string(b), "usr/lib", "usr/lib"+p.libSuffix)
	txt = strings.ReplaceAll(txt, "usr/lib64exec", "usr/libexec")
	mkdirp(filepath.Join(pkgDir, "install"))
	f, _ := os.OpenFile(filepath.Join(pkgDir, "install", "doinst.sh"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if f != nil {
		_, _ = f.WriteString(txt)
		f.Close()
	}
}

func (p *x11Plan) packDir(dir, name, ver string, build string) (string, error) {
	if p.dry {
		out := filepath.Join(p.outDir, fmt.Sprintf("%s-%s-%s-%s.txz", name, ver, p.pkgArch, build))
		fmt.Printf("pack %s -> %s\n", dir, out)
		return out, nil
	}
	out := filepath.Join(p.outDir, fmt.Sprintf("%s-%s-%s-%s.txz", name, ver, p.pkgArch, build))
	mkdirp(p.outDir)
	tmp := out + ".part"
	_ = os.Remove(tmp)
	if err := p.r.run("", "tar", "-C", dir, "--transform=s,^\\./,,", "-cJf", tmp, "."); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, out); err != nil {
		return "", err
	}
	p.r.logf("产物：%s", out)
	return out, nil
}

func (p *x11Plan) buildOne(stage, tarball string, pkgName, ver string) error {
	modular := p.modular[pkgName] || pkgName == "xorg-server"
	stagePkg := filepath.Join(p.workDir, "package-"+stage)
	pkgDir := stagePkg
	if modular {
		pkgDir = filepath.Join(p.workDir, "package-"+pkgName)
	}
	_ = os.RemoveAll(pkgDir)
	mkdirp(pkgDir)
	// 解包
	if !p.dry {
		if err := p.r.run("", "tar", "xf", tarball, "-C", p.workDir); err != nil {
			return err
		}
	} else {
		fmt.Printf("tar xf %s -C %s\n", tarball, p.workDir)
	}
	base := filepath.Base(tarball)
	if i := strings.Index(base, ".tar"); i >= 0 {
		base = base[:i]
	}
	srcDir := filepath.Join(p.workDir, base)
	if p.dry {
		srcDir = filepath.Join(p.workDir, base)
	}
	env := p.baseEnv(pkgName, ver, pkgDir)
	// patch 片段
	patchScript := filepath.Join(p.auxDir, "patch", pkgName+".patch")
	if exists(patchScript) {
		if err := p.sourceScript(srcDir, patchScript, env); err != nil {
			return err
		}
	}
	if !p.dry {
		_ = llvmFixModes(srcDir)
	}
	// configure
	cfgScript := filepath.Join(p.auxDir, "configure", pkgName)
	if exists(cfgScript) {
		if err := p.sourceScript(srcDir, cfgScript, env); err != nil {
			return err
		}
	} else {
		if err := p.defaultConfigure(srcDir, env, pkgName, ver, pkgDir); err != nil {
			return err
		}
	}
	// make
	makeScript := filepath.Join(p.auxDir, "make", pkgName)
	if exists(makeScript) {
		if err := p.sourceScript(srcDir, makeScript, env); err != nil {
			return err
		}
	} else {
		if err := p.r.runEnv(srcDir, env, "make", "-j", strconv.Itoa(p.jobs+1)); err != nil {
			return err
		}
		if err := p.r.runEnv(srcDir, env, "make", "install", "DESTDIR="+pkgDir); err != nil {
			return err
		}
	}
	// docs
	docDir := filepath.Join(pkgDir, "usr", "doc", pkgName+"-"+ver)
	if exists(srcDir) {
		mkdirp(docDir)
		for _, pat := range []string{"AUTHORS*", "COPYING*", "INSTALL*", "README*", "NEWS*", "TODO*"} {
			ms, _ := filepath.Glob(filepath.Join(srcDir, pat))
			for _, m := range ms {
				if st, err := os.Stat(m); err == nil && !st.IsDir() {
					_ = llvmCopyFile(m, filepath.Join(docDir, filepath.Base(m)), st.Mode().Perm())
				}
			}
		}
		if exists(filepath.Join(srcDir, "ChangeLog")) {
			_ = copyHeadLines(filepath.Join(srcDir, "ChangeLog"), filepath.Join(docDir, "ChangeLog"), 1000)
		}
		if ents, err := os.ReadDir(docDir); err == nil {
			for _, e := range ents {
				pth := filepath.Join(docDir, e.Name())
				if st, err := os.Stat(pth); err == nil && st.Size() == 0 {
					_ = os.Remove(pth)
				}
			}
		}
	}
	if !p.dry {
		p.stripPkg(pkgDir)
	}
	// post-install
	piScript := filepath.Join(p.auxDir, "post-install", pkgName+".post-install")
	if exists(piScript) {
		if err := p.sourceScript(pkgDir, piScript, env); err != nil {
			return err
		}
	}
	p.addDoinst(pkgDir, pkgName)

	if modular {
		modBuild := p.build
		if b, err := os.ReadFile(filepath.Join(p.auxDir, "build", pkgName)); err == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				modBuild = s
			}
		}
		if p.dry {
			p.processManInfoDocs(pkgDir)
		} else {
			p.processManInfoDocs(pkgDir)
			mkdirp(filepath.Join(pkgDir, "install"))
			sd := filepath.Join(p.auxDir, "slack-desc", pkgName)
			if exists(sd) {
				_ = llvmCopyFile(sd, filepath.Join(pkgDir, "install", "slack-desc"), 0o644)
			} else {
				_ = os.WriteFile(filepath.Join(pkgDir, "install", "slack-desc-missing"), nil, 0o644)
			}
		}
		mkScript := filepath.Join(p.auxDir, "makepkg", pkgName)
		if exists(mkScript) {
			modEnv := append(env, "BUILD="+modBuild)
			if err := p.sourceScript(pkgDir, mkScript, modEnv); err != nil {
				return err
			}
		} else {
			if _, err := p.packDir(pkgDir, pkgName, ver, modBuild); err != nil {
				return err
			}
		}
	} else {
		// 非模块化：内容累加到 package-<stage>
		if pkgDir != stagePkg && !p.dry {
			_ = llvmCopyTree(pkgDir, stagePkg)
		}
	}
	return nil
}

func (p *x11Plan) finishStage(stage string) error {
	stagePkg := filepath.Join(p.workDir, "package-"+stage)
	if !exists(filepath.Join(stagePkg, "etc")) && !exists(filepath.Join(stagePkg, "usr")) {
		return nil
	}
	if p.dry {
		fmt.Printf("pack x11-%s -> %s\n", stage, filepath.Join(p.outDir, fmt.Sprintf("x11-%s-%s-%s-%s.txz", stage, p.version, p.pkgArch, p.build)))
		return nil
	}
	p.processManInfoDocs(stagePkg)
	mkdirp(filepath.Join(stagePkg, "install"))
	sd := filepath.Join(p.auxDir, "slack-desc", "x11-"+stage)
	if exists(sd) {
		_ = llvmCopyFile(sd, filepath.Join(stagePkg, "install", "slack-desc"), 0o644)
	} else {
		_ = os.WriteFile(filepath.Join(stagePkg, "install", "slack-desc-missing"), nil, 0o644)
	}
	if ds := filepath.Join(p.auxDir, "doinst.sh", "x11-"+stage); exists(ds) {
		b, _ := os.ReadFile(ds)
		txt := strings.ReplaceAll(string(b), "usr/lib", "usr/lib"+p.libSuffix)
		txt = strings.ReplaceAll(txt, "usr/lib64exec", "usr/libexec")
		_ = os.WriteFile(filepath.Join(stagePkg, "install", "doinst.sh"), []byte(txt), 0o644)
	}
	pi := filepath.Join(p.auxDir, "post-install", "x11-"+stage+".post-install")
	if exists(pi) {
		if err := p.sourceScript(stagePkg, pi, p.baseEnv("x11-"+stage, p.version, stagePkg)); err != nil {
			return err
		}
	}
	_, err := p.packDir(stagePkg, "x11-"+stage, p.version, p.build)
	return err
}

func (p *x11Plan) buildAll() error {
	var artifacts []string
	for _, stage := range x11Stages {
		srcDir := filepath.Join(p.srcBase, stage)
		if !exists(srcDir) {
			if p.dry {
				fmt.Printf("stage %s: (源码目录不存在，跳过)\n", stage)
				continue
			}
			continue
		}
		ents, _ := os.ReadDir(srcDir)
		var tars []string
		for _, e := range ents {
			if !e.IsDir() && strings.Contains(e.Name(), ".tar.") {
				tars = append(tars, e.Name())
			}
		}
		sort.Strings(tars)
		if len(tars) == 0 {
			continue
		}
		_ = os.RemoveAll(filepath.Join(p.workDir, "package-"+stage))
		for _, tn := range tars {
			pkgName, ver := x11PkgNameVersion(tn)
			if p.blacklist[pkgName] {
				continue
			}
			p.logf("x11/%s: %s", stage, pkgName)
			if err := p.buildOne(stage, filepath.Join(srcDir, tn), pkgName, ver); err != nil {
				p.r.logf("x11/%s 构建失败：%v", pkgName, err)
				return err
			}
		}
		if err := p.finishStage(stage); err != nil {
			return err
		}
	}
	// 自定义 makepkg 可能把 txz 写到 workDir，搬到 out
	if !p.dry {
		ms, _ := filepath.Glob(filepath.Join(p.workDir, "*.txz"))
		for _, m := range ms {
			dst := filepath.Join(p.outDir, filepath.Base(m))
			mkdirp(p.outDir)
			_ = os.Rename(m, dst)
			artifacts = append(artifacts, filepath.Base(dst))
		}
	}
	if p.a != nil {
		if p.a.st != nil {
			p.a.st.Set("x11", "OK")
		}
		p.cfg.saveArtifacts("x11", artifacts)
	}
	return nil
}

func (a *App) runBuildX11() int {
	c := a.cfg
	aux := filepath.Join(c.Root, "work", "pkg", "x11")
	if c.LLVMSrcDir != "" {
		aux = c.LLVMSrcDir
	}
	if !exists(filepath.Join(aux, "x11.SlackBuild")) && exists(filepath.Join(aux, "x11aux", "modularize")) {
		aux = filepath.Join(aux, "x11aux")
	}
	arch := llvmHostArch()
	libSuffix := ""
	if arch == "x86_64" {
		libSuffix = "64"
	}
	cflags := "-O2 -fPIC -fcommon -Wno-error=incompatible-pointer-types"
	if arch == "x86_64" {
		cflags = "-O2 -march=x86-64 -mtune=generic -fPIC -Wno-error=incompatible-pointer-types"
	} else if arch == "i686" {
		cflags = "-O2 -march=pentium4 -mtune=generic -mstackrealign -fcommon -Wno-error=incompatible-pointer-types"
	}
	build := c.LLVMBuild
	if build == "" || build == "2" {
		build = "1"
	}
	jobs := c.LLVMJobs
	if jobs <= 0 {
		jobs = c.Jobs
	}
	if jobs <= 0 {
		jobs = 1
	}
	base := filepath.Join(c.Work, "buildllvm", "x11")
	r := &llvmPlan{app: a, cfg: c, dry: c.LLVMDry}
	p := &x11Plan{
		a:         a,
		cfg:       c,
		r:         r,
		dry:       c.LLVMDry,
		arch:      arch,
		triple:    arch + "-slackware-linux",
		libSuffix: libSuffix,
		pkgArch:   c.PkgArch,
		version:   c.LLVMVersion,
		build:     build,
		jobs:      jobs,
		auxDir:    aux,
		srcBase:   filepath.Join(aux, "src"),
		workDir:   base,
		outDir:    c.Out,
		cflags:    cflags,
		modular:   readWordSet(filepath.Join(aux, "modularize")),
		noarch:    readWordSet(filepath.Join(aux, "noarch")),
		blacklist: readWordSet(filepath.Join(aux, "package-blacklist")),
		upgrade:   "no",
	}
	if p.version == "" {
		p.version = "7.5"
	}
	if !c.LLVMDry {
		if !exists(filepath.Join(p.auxDir, "modularize")) {
			a.log.Err("x11 辅助目录不完整：%s（缺 modularize/configure/make 等）", p.auxDir)
			a.log.Result("x11", "FAIL", 1)
			return 1
		}
		if err := os.MkdirAll(p.workDir, 0o755); err != nil {
			a.log.Err("创建 x11 工作目录失败：%v", err)
			a.log.Result("x11", "FAIL", 1)
			return 1
		}
		if !exists(p.srcBase) {
			a.log.Err("x11 源码目录不存在：%s", p.srcBase)
			a.log.Result("x11", "FAIL", 1)
			return 1
		}
	}
	if err := p.buildAll(); err != nil {
		a.log.Err("X11 构建失败：%v", err)
		a.log.Result("x11", "FAIL", 1)
		return 1
	}
	a.log.Result("x11", "OK", 0)
	return 0
}
