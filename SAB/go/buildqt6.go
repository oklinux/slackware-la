package main

// buildqt6.go — qt6.SlackBuild 的 Go 原生翻译。
// 对照脚本：SAB/buildllvm/slackbuild/qt6.SlackBuild
// 辅助文件：SAB/buildllvm/slackbuild/qt6/{patches,profile.d,slack-desc,doinst.sh}

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type qt6Plan struct {
	a    *App
	cfg  *Config
	r    *llvmPlan // 复用命令执行/日志/dry-run
	dry  bool
	arch string

	srcInput   string
	auxDir     string
	tarball    string
	version    string // 6.12.1_20261117_88bc9efb
	pkgver     string // 6.12.1-20261117-88bc9efb
	build      string
	tag        string
	libSuffix  string
	pkgArch    string
	jobs       int
	webTar     string
	workDir    string
	srcRoot    string
	buildDir   string
	pkgDir     string
	cflags     string
	ldflags    string
	pulseaudio string
}

func qt6TarVersion(name string) string {
	base := filepath.Base(name)
	base = strings.TrimPrefix(base, "qt-everywhere-src-")
	if i := strings.Index(base, ".tar"); i >= 0 {
		base = base[:i]
	}
	return base
}

func (p *qt6Plan) prepare() error {
	if st, err := os.Stat(p.srcInput); err == nil && st.IsDir() {
		// 1) 已解开的 qt 源码目录
		if exists(filepath.Join(p.srcInput, "qtbase", "CMakeLists.txt")) {
			p.srcRoot = p.srcInput
			if p.version == "" {
				p.version = filepath.Base(p.srcInput)
				p.version = strings.TrimPrefix(p.version, "qt-everywhere-src-")
			}
		}
	}
	if p.srcRoot == "" {
		matches, _ := filepath.Glob(filepath.Join(p.srcInput, "qt-everywhere-src-*.tar.*"))
		if len(matches) == 0 {
			if p.dry {
				p.version = "6.12.1_20261117_88bc9efb"
				p.tarball = filepath.Join(p.srcInput, "qt-everywhere-src-"+p.version+".tar.lz")
			} else {
				return fmt.Errorf("找不到 qt6 源码：%s 下没有 qt-everywhere-src-*.tar.*，也没有 qtbase/CMakeLists.txt", p.srcInput)
			}
		} else {
			sort.Strings(matches)
			p.tarball = matches[len(matches)-1]
			p.version = qt6TarVersion(p.tarball)
		}
	}
	if p.version == "" {
		return fmt.Errorf("无法确定 qt6 版本")
	}
	p.pkgver = strings.ReplaceAll(p.version, "_", "-")
	return nil
}

func (p *qt6Plan) findWebEngineTar() {
	base := filepath.Dir(p.srcInput)
	matches, _ := filepath.Glob(filepath.Join(base, "qt6-webengine", "qtwebengine-everywhere-src-*.tar.*"))
	if len(matches) == 0 {
		matches, _ = filepath.Glob(filepath.Join(base, "qtwebengine-everywhere-src-*.tar.*"))
	}
	if len(matches) > 0 {
		sort.Strings(matches)
		p.webTar = matches[len(matches)-1]
	}
}

func qt6AppendMakeVar(path, key, suffix string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n")
	changed := false
	for i, line := range lines {
		if strings.HasPrefix(line, key) {
			lines[i] = line + suffix
			changed = true
		}
	}
	if !changed {
		return fmt.Errorf("%s 中未找到 %s", path, key)
	}
	st, _ := os.Stat(path)
	mode := os.FileMode(0o644)
	if st != nil {
		mode = st.Mode().Perm()
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")), mode)
}

func (p *qt6Plan) preConfigure() error {
	// 补丁：mysql header 路径
	patch := filepath.Join(p.auxDir, "patches", "qt5.mysql.h.diff")
	if !exists(patch) && !p.dry {
		return fmt.Errorf("缺少补丁：%s", patch)
	}
	if err := p.r.run(p.srcRoot, "patch", "-p1", "--batch", "-i", patch); err != nil {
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
	return nil
}

func (p *qt6Plan) cmakeArgs() []string {
	linker := ""
	if p.arch != "i686" {
		linker = "-DFEATURE_use_mold_linker=ON"
	}
	args := []string{
		"-S", p.srcRoot,
		"-B", p.buildDir,
		"-G", "Ninja",
		"-Wno-dev",
		"-DCMAKE_BUILD_TYPE=Release",
		"-DCMAKE_C_FLAGS:STRING=" + p.cflags,
		"-DCMAKE_C_FLAGS_RELEASE:STRING=" + p.cflags,
		"-DCMAKE_CXX_FLAGS:STRING=" + p.cflags,
		"-DCMAKE_CXX_FLAGS_RELEASE:STRING=" + p.cflags,
		"-DCMAKE_INSTALL_PREFIX=/usr",
		"-DBUILD_qtquick3dphysics:BOOL=OFF",
		"-DINSTALL_BINDIR=/usr/lib" + p.libSuffix + "/qt6/bin",
		"-DINSTALL_PUBLICBINDIR=/usr/bin",
		"-DINSTALL_LIBDIR=/usr/lib" + p.libSuffix,
		"-DINSTALL_LIBEXECDIR=/usr/lib" + p.libSuffix + "/qt6/bin",
		"-DINSTALL_ARCHDATADIR=/usr/lib" + p.libSuffix + "/qt6",
		"-DINSTALL_DATADIR=/usr/share/qt6",
		"-DINSTALL_INCLUDEDIR=/usr/include/qt6",
		"-DINSTALL_MKSPECSDIR=lib" + p.libSuffix + "/qt6/mkspecs",
		"-DINSTALL_DOCDIR=/usr/doc/qt6-" + p.pkgver,
		"-DINSTALL_EXAMPLESDIR=/usr/doc/qt6-" + p.pkgver + "/examples",
		"-DFEATURE_libproxy=ON",
		"-DFEATURE_no_direct_extern_access=ON",
		"-DFEATURE_openssl_linked=ON",
		"-DFEATURE_pulseaudio=" + p.pulseaudio,
		"-DFEATURE_system_sqlite=ON",
		"-DFEATURE_system_xcb_xinput=ON",
		"-DFEATURE_quick3dxr_openxr:BOOL=OFF",
		"-DFEATURE_system_openxr:BOOL=OFF",
		"-DQT_GENERATE_SBOM=OFF",
		"-DBUILD_qtwebengine=OFF",
		"-DQT_BUILD_EXAMPLES=OFF",
	}
	if linker != "" {
		args = append(args, linker)
	}
	return args
}

func qt6StripAndRPath(pkgDir string) {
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
}

func qt6FixPRL(pkgDir string) {
	root := filepath.Join(pkgDir, "usr")
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || !strings.HasSuffix(path, ".prl") {
			return nil
		}
		b, e := os.ReadFile(path)
		if e != nil {
			return nil
		}
		var out []string
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "QMAKE_PRL_BUILD_DIR") {
				continue
			}
			if strings.HasPrefix(line, "QMAKE_PRL_LIBS =") {
				line = "QMAKE_PRL_LIBS ="
			}
			out = append(out, line)
		}
		_ = os.WriteFile(path, []byte(strings.Join(out, "\n")), info.Mode().Perm())
		return nil
	})
}

func (p *qt6Plan) installPost() error {
	if p.dry {
		fmt.Println("qt6 post-install: strip/patchelf/.prl/usr/bin 链接/profile.d/图标/desktop/文档/install 元数据")
		return nil
	}
	qt6StripAndRPath(p.pkgDir)
	qt6FixPRL(p.pkgDir)

	// user_facing_tool_links.txt 生成的 /usr/bin 链接
	mkdirp(filepath.Join(p.pkgDir, "usr", "bin"))
	linkSet := map[string]string{}
	_ = filepath.Walk(p.buildDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.IsDir() {
			rel, _ := filepath.Rel(p.buildDir, path)
			if rel != "." && strings.Count(rel, string(os.PathSeparator)) >= 2 {
				return filepath.SkipDir
			}
			return nil
		}
		if info.Name() != "user_facing_tool_links.txt" {
			return nil
		}
		b, e := os.ReadFile(path)
		if e != nil {
			return nil
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(strings.TrimSpace(line))
			if len(f) >= 2 {
				linkSet[f[1]] = f[0]
			}
		}
		return nil
	})
	for link, target := range linkSet {
		ln := filepath.Join(p.pkgDir, "usr", link)
		mkdirp(filepath.Dir(ln))
		_ = os.Remove(ln)
		if err := os.Symlink(target, ln); err != nil {
			return err
		}
	}
	binDir := filepath.Join(p.pkgDir, "usr", "bin")
	for link, target := range map[string]string{
		"lrelease-pro-qt6": "../lib" + p.libSuffix + "/qt6/bin/lrelease-pro",
		"lrelease-qt6":     "../lib" + p.libSuffix + "/qt6/bin/lrelease",
		"lupdate-pro-qt6":  "../lib" + p.libSuffix + "/qt6/bin/lupdate-pro",
		"lupdate-qt6":      "../lib" + p.libSuffix + "/qt6/bin/lupdate",
	} {
		_ = os.Remove(filepath.Join(binDir, link))
		_ = os.Symlink(target, filepath.Join(binDir, link))
	}

	// profile.d
	profDst := filepath.Join(p.pkgDir, "etc", "profile.d")
	mkdirp(profDst)
	for _, n := range []string{"qt6.sh", "qt6.csh"} {
		src := filepath.Join(p.auxDir, "profile.d", n)
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		txt := strings.ReplaceAll(string(b), "@LIBDIRSUFFIX@", p.libSuffix)
		dst := filepath.Join(profDst, n)
		if err := os.WriteFile(dst, []byte(txt), 0o755); err != nil {
			return err
		}
	}

	// 图标
	icons := filepath.Join(p.pkgDir, "usr", "share", "icons", "hicolor")
	mkdirp(filepath.Join(icons, "48x48", "apps"))
	mkdirp(filepath.Join(icons, "128x128", "apps"))
	logo := filepath.Join(p.srcRoot, "qtdoc", "doc", "src", "images", "qt-logo.png")
	if exists(logo) {
		_ = p.r.run("", "convert", logo, "-resize", "48x48", filepath.Join(icons, "48x48", "apps", "qt6-logo.png"))
		_ = p.r.run("", "convert", logo, "-resize", "128x128", filepath.Join(icons, "128x128", "apps", "qt6-logo.png"))
	}
	type iconCopy struct {
		src string
		dst string
	}
	for _, ic := range []iconCopy{
		{"qttools/src/assistant/assistant/images/assistant.png", "32x32/apps/qt6-assistant.png"},
		{"qttools/src/assistant/assistant/images/assistant-128.png", "128x128/apps/qt6-assistant.png"},
		{"qttools/src/designer/src/designer/images/designer.png", "128x128/apps/qt6-designer.png"},
		{"qttools/src/qdbus/qdbusviewer/images/qdbusviewer.png", "32x32/apps/qt6-qdbusviewer.png"},
		{"qttools/src/qdbus/qdbusviewer/images/qdbusviewer-128.png", "128x128/apps/qt6-qdbusviewer.png"},
	} {
		src := filepath.Join(p.srcRoot, ic.src)
		dst := filepath.Join(icons, ic.dst)
		if exists(src) {
			_ = llvmCopyFile(src, dst, 0o644)
		}
	}
	linguistGlob, _ := filepath.Glob(filepath.Join(p.srcRoot, "qttools", "src", "linguist", "linguist", "images", "icons", "linguist-*-32.png"))
	for _, ic := range linguistGlob {
		bn := filepath.Base(ic)
		parts := strings.Split(bn, "-")
		if len(parts) < 2 {
			continue
		}
		size := parts[1]
		_ = llvmCopyFile(ic, filepath.Join(icons, size+"x"+size, "apps", "qt6-linguist.png"), 0o644)
	}

	// .desktop
	appsDir := filepath.Join(p.pkgDir, "usr", "share", "applications")
	mkdirp(appsDir)
	desktops := map[string]string{
		"qt6-designer.desktop": `[Desktop Entry]
Name=Qt6 Designer
GenericName=Interface Designer
Comment=Design GUIs for Qt6 applications
Exec=designer6
Icon=qt6-designer
MimeType=application/x-designer;
Terminal=false
Encoding=UTF-8
Type=Application
Categories=Qt;Development;
`,
		"qt6-assistant.desktop": `[Desktop Entry]
Name=Qt6 Assistant 
Comment=Shows Qt6 documentation and examples
Exec=assistant6
Icon=qt6-assistant
Terminal=false
Encoding=UTF-8
Type=Application
Categories=Qt;Development;Documentation;
`,
		"qt6-linguist.desktop": `[Desktop Entry]
Name=Qt6 Linguist 
Comment=Add translations to Qt6 applications
Exec=linguist6
Icon=qt6-linguist
MimeType=text/vnd.trolltech.linguist;application/x-linguist;
Terminal=false
Encoding=UTF-8
Type=Application
Categories=Qt;Development;
`,
		"qt6-qdbusviewer.desktop": `[Desktop Entry]
Name=Qt6 QDbusViewer 
GenericName=Qt6 D-Bus Debugger
Comment=Debug D-Bus applications
Exec=qdbusviewer6
Icon=qt6-qdbusviewer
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
	docDir := filepath.Join(p.pkgDir, "usr", "doc", "qt6-"+p.pkgver)
	mkdirp(docDir)
	ents, _ := os.ReadDir(p.srcRoot)
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if !strings.HasPrefix(n, "README") && !strings.HasPrefix(n, "LICENSE.") {
			continue
		}
		_ = llvmCopyFile(filepath.Join(p.srcRoot, n), filepath.Join(docDir, n), 0o644)
	}
	// 前两层 LICENSES 目录
	for _, pattern := range []string{
		filepath.Join(p.srcRoot, "LICENSES"),
		filepath.Join(p.srcRoot, "*", "LICENSES"),
	} {
		ms, _ := filepath.Glob(pattern)
		for _, m := range ms {
			if st, err := os.Stat(m); err == nil && st.IsDir() {
				rel, _ := filepath.Rel(p.srcRoot, m)
				_ = llvmCopyTree(m, filepath.Join(docDir, rel))
			}
		}
	}
	html := filepath.Join(p.pkgDir, "usr", "lib"+p.libSuffix, "qt6", "doc", "html")
	if exists(html) {
		_ = os.Remove(filepath.Join(docDir, "html"))
		_ = os.Symlink("/usr/lib"+p.libSuffix+"/qt6/doc/html", filepath.Join(docDir, "html"))
	}

	// install 元数据
	inst := filepath.Join(p.pkgDir, "install")
	mkdirp(inst)
	for _, pair := range [][2]string{
		{filepath.Join(p.auxDir, "slack-desc"), filepath.Join(inst, "slack-desc")},
		{filepath.Join(p.auxDir, "doinst.sh"), filepath.Join(inst, "doinst.sh")},
	} {
		if !exists(pair[0]) {
			return fmt.Errorf("缺少 %s", pair[0])
		}
		_ = llvmCopyFile(pair[0], pair[1], 0o644)
	}
	return nil
}

func (p *qt6Plan) pack() error {
	out := p.cfg.LLVMOut
	if out == "" {
		out = filepath.Join(p.cfg.Out, fmt.Sprintf("qt6-%s-%s-%s%s.txz", p.pkgver, p.pkgArch, p.build, p.tag))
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
			p.a.st.Set("qt6", "OK")
		}
		p.cfg.saveArtifacts("qt6", []string{filepath.Base(out)})
	}
	return nil
}

func (p *qt6Plan) buildPlan() error {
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
				// 兜底找一层目录
				ents, _ := os.ReadDir(p.workDir)
				for _, e := range ents {
					if e.IsDir() && exists(filepath.Join(p.workDir, e.Name(), "qtbase")) {
						p.srcRoot = filepath.Join(p.workDir, e.Name())
						break
					}
				}
			}
		} else {
			fmt.Printf("tar xf %s -C %s\n", p.tarball, p.workDir)
		}
	}
	// 解 qtwebengine 源码到 qtwebengine/
	if p.dry {
		fmt.Printf("tar xf %s -C %s && mv qtwebengine-everywhere-src-* %s/qtwebengine\n", p.webTar, p.srcRoot, p.srcRoot)
	} else {
		p.findWebEngineTar()
		if p.webTar == "" {
			return fmt.Errorf("缺少 qtwebengine 源码包（qt6-webengine/qtwebengine-everywhere-src-*.tar.*）")
		}
		if err := p.r.run("", "tar", "xf", p.webTar, "-C", p.srcRoot); err != nil {
			return err
		}
		ents, _ := os.ReadDir(p.srcRoot)
		for _, e := range ents {
			if e.IsDir() && strings.HasPrefix(e.Name(), "qtwebengine-everywhere-src-") {
				_ = os.RemoveAll(filepath.Join(p.srcRoot, "qtwebengine"))
				if err := os.Rename(filepath.Join(p.srcRoot, e.Name()), filepath.Join(p.srcRoot, "qtwebengine")); err != nil {
					return err
				}
				break
			}
		}
		if !exists(filepath.Join(p.srcRoot, "qtwebengine")) {
			return fmt.Errorf("qtwebengine 源码目录不存在")
		}
		if err := llvmFixModes(p.srcRoot); err != nil {
			return err
		}
	}
	if err := p.preConfigure(); err != nil {
		return err
	}
	env := []string{
		"CFLAGS=" + p.cflags,
		"CXXFLAGS=" + p.cflags,
		"OPENSOURCE_CXXFLAGS=" + p.cflags,
		"QTDIR=" + p.srcRoot,
		"LD_LIBRARY_PATH=" + filepath.Join(p.srcRoot, "qtbase", "lib") + ":" + filepath.Join(p.srcRoot, "qttools", "lib") + os.Getenv("LD_LIBRARY_PATH"),
		"QT_PLUGIN_PATH=" + filepath.Join(p.srcRoot, "qtbase", "plugins"),
	}
	if err := p.r.runEnv("", env, "cmake", p.cmakeArgs()...); err != nil {
		return err
	}
	ninjaJobs := strconv.Itoa(p.jobs + 1)
	if err := p.r.runEnv("", env, "cmake", "--build", p.buildDir, "--parallel", ninjaJobs); err != nil {
		return err
	}
	if p.dry {
		fmt.Printf("DESTDIR=%s cmake --install %s\n", p.pkgDir, p.buildDir)
	} else {
		if err := p.r.runEnv("", append(env, "DESTDIR="+p.pkgDir), "cmake", "--install", p.buildDir); err != nil {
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

func (a *App) runBuildQt6() int {
	c := a.cfg
	if c.LLVMSrcDir == "" {
		if err := a.updateBeforeBuild("qt6"); err != nil {
			a.log.Err("%v", err)
			a.log.Result("llvm", "FAIL", 1)
			return 1
		}
	}
	srcInput := c.LLVMSrcDir
	if srcInput == "" {
		srcInput = filepath.Join(c.Root, "work", "pkg", "qt6")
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
		// qt6.SlackBuild 默认 BUILD=2；没显式给 --llvm-build 时沿用
		build = "2"
	}
	jobs := c.LLVMJobs
	if jobs <= 0 {
		jobs = c.Jobs
	}
	if jobs <= 0 {
		jobs = 1
	}
	pulse := "ON"
	tag := ""
	if !c.LLVMDry && exec.Command("pkg-config", "--exists", "libpulse").Run() != nil {
		pulse = "OFF"
		tag = "_alsa"
	}
	base := filepath.Join(c.Work, "buildllvm")
	r := &llvmPlan{app: a, cfg: c, dry: c.LLVMDry}
	p := &qt6Plan{
		a:          a,
		cfg:        c,
		r:          r,
		dry:        c.LLVMDry,
		arch:       arch,
		srcInput:   srcInput,
		auxDir:     filepath.Join(srcInput, "qt6"),
		build:      build,
		tag:        tag,
		libSuffix:  libSuffix,
		pkgArch:    c.PkgArch,
		jobs:       jobs,
		cflags:     cflags,
		ldflags:    ldflags,
		pulseaudio: pulse,
		workDir:    filepath.Join(base, "qt6-build"),
		buildDir:   filepath.Join(base, "qt6-build", "build-qt6"),
		pkgDir:     filepath.Join(base, "qt6-pkg"),
	}
	// 如果 work/pkg/qt6 里没有 qt6/ 子目录，直接以 srcInput 作为辅助目录
	if !exists(filepath.Join(p.auxDir, "slack-desc")) && exists(filepath.Join(srcInput, "slack-desc")) {
		p.auxDir = srcInput
	}
	if err := p.prepare(); err != nil {
		a.log.Err("%v", err)
		a.log.Result("qt6", "FAIL", 1)
		return 1
	}
	// 辅助目录在明确 srcInput 时优先 srcInput/qt6；否则 srcInput 本身
	if err := p.buildPlan(); err != nil {
		a.log.Err("Qt6 构建失败：%v", err)
		a.log.Result("qt6", "FAIL", 1)
		return 1
	}
	a.log.Result("qt6", "OK", 0)
	return 0
}
