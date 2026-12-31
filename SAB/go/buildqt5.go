package main

// buildqt5.go — qt5.SlackBuild 的 Go 原生翻译。
// 对照脚本：SAB/buildllvm/slackbuild/qt5.SlackBuild
// 辅助文件：SAB/buildllvm/slackbuild/qt5/{patches,profile.d,slack-desc,doinst.sh.gz}

import (
	"compress/gzip"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type qt5Plan struct {
	a          *App
	cfg        *Config
	r          *llvmPlan
	dry        bool
	arch       string
	srcInput   string
	auxDir     string
	tarball    string
	version    string
	pkgver     string
	build      string
	tag        string
	libSuffix  string
	pkgArch    string
	jobs       int
	workDir    string
	srcRoot    string
	pkgDir     string
	cflags     string
	ldflags    string
	pulseaudio bool
}

func qt5TarVersion(name string) string {
	base := filepath.Base(name)
	base = strings.TrimPrefix(base, "qt-everywhere-src-")
	if i := strings.Index(base, ".tar"); i >= 0 {
		base = base[:i]
	}
	return base
}

func (p *qt5Plan) prepare() error {
	if st, err := os.Stat(p.srcInput); err == nil && st.IsDir() {
		if exists(filepath.Join(p.srcInput, "qtbase", "CMakeLists.txt")) ||
			exists(filepath.Join(p.srcInput, "qtbase", "qtbase.pro")) {
			p.srcRoot = p.srcInput
			if p.version == "" {
				p.version = strings.TrimPrefix(filepath.Base(p.srcInput), "qt-everywhere-src-")
			}
		}
	}
	if p.srcRoot == "" {
		matches, _ := filepath.Glob(filepath.Join(p.srcInput, "qt-everywhere-src-*.tar.*"))
		if len(matches) == 0 {
			if p.dry {
				p.version = "5.15.19_20260520_aa749695"
				p.tarball = filepath.Join(p.srcInput, "qt-everywhere-src-"+p.version+".tar.lz")
			} else {
				return fmt.Errorf("找不到 qt5 源码：%s 下没有 qt-everywhere-src-*.tar.*", p.srcInput)
			}
		} else {
			sort.Strings(matches)
			p.tarball = matches[len(matches)-1]
			p.version = qt5TarVersion(p.tarball)
		}
	}
	if p.version == "" {
		return fmt.Errorf("无法确定 qt5 版本")
	}
	p.pkgver = strings.ReplaceAll(p.version, "_", "-")
	return nil
}

func gunzipBytes(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	var out strings.Builder
	buf := make([]byte, 32*1024)
	for {
		n, e := zr.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if e != nil {
			break
		}
	}
	return []byte(out.String()), nil
}

func (p *qt5Plan) applyOnePatch(relDir, patchFile string, gz bool) error {
	dir := filepath.Join(p.srcRoot, relDir)
	if !p.dry && !exists(dir) {
		return fmt.Errorf("补丁目录不存在：%s", dir)
	}
	src := filepath.Join(p.auxDir, "patches", patchFile)
	if !exists(src) && !p.dry {
		return fmt.Errorf("缺少补丁：%s", src)
	}
	if p.dry {
		fmt.Printf("(cd %s && patch -p1 --batch -i %s)\n", dir, src)
		return nil
	}
	patchPath := src
	if gz {
		b, err := gunzipBytes(src)
		if err != nil {
			return fmt.Errorf("解压补丁 %s 失败：%w", src, err)
		}
		tmp, err := os.CreateTemp("", "qt5-patch-*.diff")
		if err != nil {
			return err
		}
		patchPath = tmp.Name()
		tmp.Close()
		defer os.Remove(patchPath)
		if err := os.WriteFile(patchPath, b, 0o644); err != nil {
			return err
		}
	}
	return p.r.run(dir, "patch", "-p1", "--batch", "-i", patchPath)
}

func (p *qt5Plan) applyPatches() error {
	type pt struct {
		dir  string
		file string
		gz   bool
	}
	list := []pt{
		{"", "qt5.mysql.h.diff.gz", true},
		{"qtbase", "qt5-qtbase-gcc11.patch.gz", true},
		{"qtwebsockets", "qt5-qtwebsockets-gcc11.patch.gz", true},
		{"qtwebengine", "qt5-qtwebengine-gcc11.patch.gz", true},
		{"qtwebengine/src/3rdparty", "qt5-webengine-gcc12.patch.gz", true},
		{"qtwebengine", "qt5-webengine-gcc-15.patch.gz", true},
		{"qtwebengine/src/3rdparty", "qt5-webengine-ffmpeg5.patch.gz", true},
		{"qtwebengine/src/3rdparty/chromium", "qt5-webengine-ffmpeg7.patch.gz", true},
		{"qtwebengine/src/3rdparty/chromium", "qt5-webengine-ffmpeg9.patch.gz", true},
		{"qtwebengine/src/3rdparty", "qt5-webengine-icu-75.patch.gz", true},
		{"", "qtwebengine.ninja1.12.patch.gz", true},
		{"qttools", "0001-Link-against-libclang-cpp.so-instead-of-the-clang-co.patch.gz", true},
		{"qtwebengine/src/3rdparty", "0007-qt5-webengine-glibc-2.43-SYS_SECCOMP-as-enum.patch", false},
		{"qtbase", "qt5.qtbase_cmake_isystem_includes.patch.gz", true},
	}
	for _, one := range list {
		if err := p.applyOnePatch(one.dir, one.file, one.gz); err != nil {
			return err
		}
	}
	return nil
}

func (p *qt5Plan) configureArgs() []string {
	args := []string{
		"-v",
		"-skip", "qtscript",
		"-confirm-license",
		"-opensource",
		"-prefix", "/usr",
		"-libdir", "/usr/lib" + p.libSuffix,
		"-bindir", "/usr/lib" + p.libSuffix + "/qt5/bin",
		"-sysconfdir", "/etc/xdg",
		"-headerdir", "/usr/include/qt5",
		"-datadir", "/usr/share/qt5",
		"-archdatadir", "/usr/lib" + p.libSuffix + "/qt5",
		"-docdir", "/usr/doc/qt5-" + p.pkgver,
		"-examplesdir", "/usr/doc/qt5-" + p.pkgver + "/examples",
		"-system-libpng",
		"-system-libjpeg",
		"-system-sqlite",
		"-system-zlib",
		"-plugin-sql-mysql",
		"-plugin-sql-sqlite",
		"-accessibility",
		"-alsa",
		"-dbus",
		"-glib",
		"-icu",
		"-opengl",
		"-openssl-linked",
		"-optimized-qmake",
		"-qpa", "xcb;wayland",
		"-qt-harfbuzz",
		"-verbose",
		"-xcb",
		"-egl",
		"-eglfs",
		"-nomake", "examples",
		"-nomake", "tests",
		"-no-mimetype-database",
		"-no-separate-debug-info",
		"-no-strip",
		"-no-use-gold-linker",
		"-proprietary-codecs",
		"-webengine-proprietary-codecs",
		"-webengine-ffmpeg",
	}
	if !p.pulseaudio {
		args = append(args, "-no-pulseaudio", "-no-webengine-pulseaudio")
	}
	if strings.Contains(p.arch, "i686") || p.arch == "x86_64" {
		args = append(args, "-reduce-relocations")
	}
	args = append(args, "-no-pch")
	return args
}

func qt5FixFiles(p *qt5Plan) error {
	// .la 删除
	laGlob, _ := filepath.Glob(filepath.Join(p.pkgDir, "usr", "lib"+p.libSuffix, "*.la"))
	for _, f := range laGlob {
		_ = os.Remove(f)
	}
	// Qt5WebEngineCore.pc 修正
	pc := filepath.Join(p.pkgDir, "usr", "lib"+p.libSuffix, "pkgconfig", "Qt5WebEngineCore.pc")
	if b, err := os.ReadFile(pc); err == nil {
		re := regexp.MustCompile(`-Wl,--start-group.* -Wl,--end-group`)
		txt := re.ReplaceAllString(string(b), "")
		txt = strings.ReplaceAll(txt, "-L"+filepath.Join(p.srcRoot, "qtwebengine", "src", "core", "api", "Release"), "")
		_ = os.WriteFile(pc, []byte(txt), 0o644)
	}
	// pri 修正
	pri := filepath.Join(p.pkgDir, "usr", "lib"+p.libSuffix, "qt5", "mkspecs", "modules", "qt_lib_bootstrap_private.pri")
	if b, err := os.ReadFile(pri); err == nil {
		txt := strings.ReplaceAll(string(b), filepath.Join(p.srcRoot, "qtbase"), "/usr/lib"+p.libSuffix+"/qt5")
		_ = os.WriteFile(pri, []byte(txt), 0o644)
	}
	// /usr/bin/<tool>-qt5
	qtBinDir := filepath.Join(p.pkgDir, "usr", "lib"+p.libSuffix, "qt5", "bin")
	if ents, err := os.ReadDir(qtBinDir); err == nil {
		usrBin := filepath.Join(p.pkgDir, "usr", "bin")
		mkdirp(usrBin)
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			target := "../lib" + p.libSuffix + "/qt5/bin/" + e.Name()
			ln := filepath.Join(usrBin, e.Name()+"-qt5")
			_ = os.Remove(ln)
			if err := os.Symlink(target, ln); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *qt5Plan) installPost() error {
	if p.dry {
		fmt.Println("qt5 post-install: strip/patchelf/.la/.pc/.prl/.pri/usr/bin 链接/profile.d/图标/desktop/文档/install 元数据")
		return nil
	}
	qt6StripAndRPath(p.pkgDir)
	qt6FixPRL(p.pkgDir)
	if err := qt5FixFiles(p); err != nil {
		return err
	}
	// profile.d
	profDst := filepath.Join(p.pkgDir, "etc", "profile.d")
	mkdirp(profDst)
	for _, n := range []string{"qt_5.sh", "qt_5.csh"} {
		b, err := os.ReadFile(filepath.Join(p.auxDir, "profile.d", n))
		if err != nil {
			return err
		}
		txt := strings.ReplaceAll(string(b), "@LIBDIRSUFFIX@", p.libSuffix)
		if err := os.WriteFile(filepath.Join(profDst, n), []byte(txt), 0o755); err != nil {
			return err
		}
	}
	// 图标
	icons := filepath.Join(p.pkgDir, "usr", "share", "icons", "hicolor")
	logo := filepath.Join(p.srcRoot, "qtdoc", "doc", "src", "images", "qt-logo.png")
	if exists(logo) {
		_ = p.r.run("", "convert", logo, "-resize", "48x48", filepath.Join(icons, "48x48", "apps", "qt5-logo.png"))
	}
	for _, ic := range [][2]string{
		{"qttools/src/assistant/assistant/images/assistant.png", "32x32/apps/qt5-assistant.png"},
		{"qttools/src/assistant/assistant/images/assistant-128.png", "128x128/apps/qt5-assistant.png"},
		{"qttools/src/designer/src/designer/images/designer.png", "128x128/apps/qt5-designer.png"},
		{"qttools/src/qdbus/qdbusviewer/images/qdbusviewer.png", "32x32/apps/qt5-qdbusviewer.png"},
		{"qttools/src/qdbus/qdbusviewer/images/qdbusviewer-128.png", "128x128/apps/qt5-qdbusviewer.png"},
	} {
		src := filepath.Join(p.srcRoot, ic[0])
		if exists(src) {
			_ = llvmCopyFile(src, filepath.Join(icons, ic[1]), 0o644)
		}
	}
	linguistGlob, _ := filepath.Glob(filepath.Join(p.srcRoot, "qttools", "src", "linguist", "linguist", "images", "icons", "linguist-*-32.png"))
	for _, ic := range linguistGlob {
		parts := strings.Split(filepath.Base(ic), "-")
		if len(parts) < 2 {
			continue
		}
		size := parts[1]
		_ = llvmCopyFile(ic, filepath.Join(icons, size+"x"+size, "apps", "qt5-linguist.png"), 0o644)
	}
	// desktop
	appsDir := filepath.Join(p.pkgDir, "usr", "share", "applications")
	mkdirp(appsDir)
	desktops := map[string]string{
		"qt5-designer.desktop": `[Desktop Entry]
Name=Qt5 Designer
GenericName=Interface Designer
Comment=Design GUIs for Qt5 applications
Exec=designer-qt5
Icon=qt5-designer
MimeType=application/x-designer;
Terminal=false
Encoding=UTF-8
Type=Application
Categories=Qt;Development;
`,
		"qt5-assistant.desktop": `[Desktop Entry]
Name=Qt5 Assistant 
Comment=Shows Qt5 documentation and examples
Exec=assistant-qt5
Icon=qt5-assistant
Terminal=false
Encoding=UTF-8
Type=Application
Categories=Qt;Development;Documentation;
`,
		"qt5-linguist.desktop": `[Desktop Entry]
Name=Qt5 Linguist 
Comment=Add translations to Qt5 applications
Exec=linguist-qt5
Icon=qt5-linguist
MimeType=text/vnd.trolltech.linguist;application/x-linguist;
Terminal=false
Encoding=UTF-8
Type=Application
Categories=Qt;Development;
`,
		"qt5-qdbusviewer.desktop": `[Desktop Entry]
Name=Qt5 QDbusViewer 
GenericName=Qt5 D-Bus Debugger
Comment=Debug D-Bus applications
Exec=qdbusviewer-qt5
Icon=qt5-qdbusviewer
Terminal=false
Encoding=UTF-8
Type=Application
Categories=Qt;Development;Debugger;
`,
	}
	for n, txt := range desktops {
		_ = os.WriteFile(filepath.Join(appsDir, n), []byte(txt), 0o644)
	}
	// 文档
	docDir := filepath.Join(p.pkgDir, "usr", "doc", "qt5-"+p.pkgver)
	mkdirp(docDir)
	readme := filepath.Join(p.srcRoot, "README")
	if exists(readme) {
		_ = llvmCopyFile(readme, filepath.Join(docDir, "README"), 0o644)
	}
	for _, pat := range []string{"header*", "LGPL_EXCEPTION.txt", "LICENSE*"} {
		ms, _ := filepath.Glob(filepath.Join(p.srcRoot, "qtbase", pat))
		for _, m := range ms {
			if st, err := os.Stat(m); err == nil && !st.IsDir() {
				_ = llvmCopyFile(m, filepath.Join(docDir, filepath.Base(m)), st.Mode().Perm())
			}
		}
	}
	html := filepath.Join(p.pkgDir, "usr", "lib"+p.libSuffix, "qt5", "doc", "html")
	if exists(html) {
		_ = os.Remove(filepath.Join(docDir, "html"))
		_ = os.Symlink("/usr/lib"+p.libSuffix+"/qt5/doc/html", filepath.Join(docDir, "html"))
	}
	// install 元数据
	inst := filepath.Join(p.pkgDir, "install")
	mkdirp(inst)
	sd := filepath.Join(p.auxDir, "slack-desc")
	if !exists(sd) {
		return fmt.Errorf("缺少 %s", sd)
	}
	_ = llvmCopyFile(sd, filepath.Join(inst, "slack-desc"), 0o644)
	doinstGz := filepath.Join(p.auxDir, "doinst.sh.gz")
	if !exists(doinstGz) {
		return fmt.Errorf("缺少 %s", doinstGz)
	}
	b, err := gunzipBytes(doinstGz)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(inst, "doinst.sh"), b, 0o644); err != nil {
		return err
	}
	return nil
}

func (p *qt5Plan) pack() error {
	out := p.cfg.LLVMOut
	if out == "" {
		out = filepath.Join(p.cfg.Out, fmt.Sprintf("qt5-%s-%s-%s%s.txz", p.pkgver, p.pkgArch, p.build, p.tag))
	}
	if p.dry {
		fmt.Printf("tar -C %s --transform=%q -cJf %s .\n", p.pkgDir, "s,^\\./,,", out)
		return nil
	}
	mkdirp(filepath.Dir(out))
	tmp := out + ".part"
	_ = os.Remove(tmp)
	if err := p.r.run("", "tar", "-C", p.pkgDir, "--transform=s,^\\./,,", "-cJf", tmp, "."); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, out); err != nil {
		return err
	}
	p.r.logf("产物：%s", out)
	if p.a != nil {
		if p.a.st != nil {
			p.a.st.Set("qt5", "OK")
		}
		p.cfg.saveArtifacts("qt5", []string{filepath.Base(out)})
	}
	return nil
}

func (p *qt5Plan) buildPlan() error {
	if !p.cfg.LLVMKeep {
		if p.dry {
			fmt.Printf("rm -rf %s %s\n", p.workDir, p.pkgDir)
		} else {
			_ = os.RemoveAll(p.workDir)
		}
	}
	if p.srcRoot == "" {
		p.srcRoot = filepath.Join(p.workDir, "qt-everywhere-src-"+p.version)
		if !p.dry {
			mkdirp(p.workDir)
			if err := p.r.run("", "tar", "xf", p.tarball, "-C", p.workDir); err != nil {
				return err
			}
			if !exists(filepath.Join(p.srcRoot, "qtbase")) {
				ents, _ := os.ReadDir(p.workDir)
				for _, e := range ents {
					if e.IsDir() && exists(filepath.Join(p.workDir, e.Name(), "qtbase")) {
						p.srcRoot = filepath.Join(p.workDir, e.Name())
						break
					}
				}
			}
			if err := llvmFixModes(p.srcRoot); err != nil {
				return err
			}
		} else {
			fmt.Printf("tar xf %s -C %s\n", p.tarball, p.workDir)
		}
	}
	if err := p.applyPatches(); err != nil {
		return err
	}
	if !p.dry {
		if err := qt6AppendMakeVar(filepath.Join(p.srcRoot, "qtbase", "mkspecs", "common", "gcc-base.conf"), "QMAKE_CFLAGS_RELEASE", " "+p.cflags); err != nil {
			return err
		}
		if err := qt6AppendMakeVar(filepath.Join(p.srcRoot, "qtbase", "mkspecs", "common", "g++-unix.conf"), "QMAKE_LFLAGS_RELEASE", " "+p.ldflags); err != nil {
			return err
		}
	}
	env := []string{
		"CFLAGS=" + p.cflags,
		"CXXFLAGS=" + p.cflags,
		"OPENSOURCE_CXXFLAGS=" + p.cflags,
		"QTDIR=" + p.srcRoot,
		"LD_LIBRARY_PATH=" + filepath.Join(p.srcRoot, "qtbase", "lib") + ":" + filepath.Join(p.srcRoot, "qttools", "lib") + ":" + os.Getenv("LD_LIBRARY_PATH"),
		"QT_PLUGIN_PATH=" + filepath.Join(p.srcRoot, "qtbase", "plugins"),
	}
	if err := p.r.runEnv(p.srcRoot, env, filepath.Join(p.srcRoot, "configure"), p.configureArgs()...); err != nil {
		return err
	}
	if err := p.r.runEnv(p.srcRoot, env, "make", "-j", strconv.Itoa(p.jobs)); err != nil {
		return err
	}
	if p.dry {
		fmt.Printf("(cd %s && make install INSTALL_ROOT=%s)\n", p.srcRoot, p.pkgDir)
	} else {
		if err := p.r.runEnv(p.srcRoot, env, "make", "install", "INSTALL_ROOT="+p.pkgDir); err != nil {
			return err
		}
	}
	if err := p.installPost(); err != nil {
		return err
	}
	if p.cfg.LLVMNoPackage {
		return nil
	}
	return p.pack()
}

func (a *App) runBuildQt5() int {
	c := a.cfg
	if c.LLVMSrcDir == "" {
		if err := a.updateBeforeBuild("qt5"); err != nil {
			a.log.Err("%v", err)
			a.log.Result("llvm", "FAIL", 1)
			return 1
		}
	}
	srcInput := c.LLVMSrcDir
	if srcInput == "" {
		srcInput = filepath.Join(c.Root, "work", "pkg", "qt5")
	}
	arch := llvmHostArch()
	libSuffix := ""
	ldflags := ""
	cflags := "-O2"
	switch arch {
	case "x86_64":
		cflags = "-O2 -march=x86-64 -mtune=generic -fPIC"
		ldflags = "-L/usr/lib64"
		libSuffix = "64"
	case "i686":
		cflags = "-O2 -march=pentium4 -mtune=generic"
	}
	build := c.LLVMBuild
	if build == "" || build == "2" {
		// qt5.SlackBuild 默认 BUILD=8
		build = "8"
	}
	jobs := c.LLVMJobs
	if jobs <= 0 {
		jobs = c.Jobs
	}
	if jobs <= 0 {
		jobs = 1
	}
	pulse := true
	tag := ""
	if !c.LLVMDry && exec.Command("pkg-config", "--exists", "libpulse").Run() != nil {
		pulse = false
		tag = "_alsa"
	}
	base := filepath.Join(c.Work, "buildllvm")
	r := &llvmPlan{app: a, cfg: c, dry: c.LLVMDry}
	p := &qt5Plan{
		a:          a,
		cfg:        c,
		r:          r,
		dry:        c.LLVMDry,
		arch:       arch,
		srcInput:   srcInput,
		auxDir:     filepath.Join(srcInput, "qt5"),
		build:      build,
		tag:        tag,
		libSuffix:  libSuffix,
		pkgArch:    c.PkgArch,
		jobs:       jobs,
		cflags:     cflags,
		ldflags:    ldflags,
		pulseaudio: pulse,
		workDir:    filepath.Join(base, "qt5-build"),
		pkgDir:     filepath.Join(base, "qt5-pkg"),
	}
	if !exists(filepath.Join(p.auxDir, "slack-desc")) && exists(filepath.Join(srcInput, "slack-desc")) {
		p.auxDir = srcInput
	}
	if err := p.prepare(); err != nil {
		a.log.Err("%v", err)
		a.log.Result("qt5", "FAIL", 1)
		return 1
	}
	if err := p.buildPlan(); err != nil {
		a.log.Err("Qt5 构建失败：%v", err)
		a.log.Result("qt5", "FAIL", 1)
		return 1
	}
	a.log.Result("qt5", "OK", 0)
	return 0
}
