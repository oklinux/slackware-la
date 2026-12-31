package main

// buildllvm.go — llvm.SlackBuild 的 Go 原生翻译。
//
// 原脚本：SAB/buildllvm/slackbuild/llvm.SlackBuild（已从 JK3 的
// work/pkg/llvm/llvm.SlackBuild 清理出来作为对照）。
// 只依赖常规构建工具（cmake/ninja/clang/tar/patch/strip/gzip/tar），
// 不再调用 bash SlackBuild，也不依赖 makepkg。
//
// 用法：
//   ./sab --buildllvm [--llvm-src DIR] [--llvm-jobs N] [--llvm-dry]
//
// 默认从 <root>/work/pkg/llvm/llvmorg-*.tar.* 取源码，产物写到
// <root>/out/packages/llvm-<ver>-<arch>-<build>.txz。

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

var llvmDefaultProjects = []string{
	"clang", "clang-tools-extra", "flang", "lld", "lldb",
	"llvm", "mlir", "polly",
}
var llvmDefaultRuntimes = []string{
	"compiler-rt", "openmp", "libcxx", "libcxxabi",
}

func splitLLVMList(s string) []string {
	var out []string
	for _, one := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t'
	}) {
		if one != "" {
			out = append(out, one)
		}
	}
	return out
}

type llvmPlan struct {
	app        *App
	cfg        *Config
	dry        bool
	srcInput   string
	tarball    string
	version    string
	buildNum   string
	arch       string // 主机架构，用于 llvm bin 前缀与 gcc 安装目录
	archTriple string
	pkgArch    string
	libSuffix  string
	jobs       int
	projects   []string
	runtimes   []string

	workDir     string
	unpackDir   string
	srcRoot     string
	buildDir    string
	pkgDir      string
	slackDesc   string
	patchDir    string
	sourceGiven bool
}

func (p *llvmPlan) logf(format string, a ...any) {
	if p.app != nil && p.app.log != nil {
		p.app.log.Build(format, a...)
	} else {
		fmt.Printf(format+"\n", a...)
	}
}

func (p *llvmPlan) cmdLine(dir, name string, args []string, env []string) string {
	var sb strings.Builder
	if len(env) > 0 {
		sb.WriteString(strings.Join(env, " "))
		sb.WriteString(" ")
	}
	if dir != "" {
		sb.WriteString("(cd " + dir + " && ")
	}
	sb.WriteString(name)
	for _, a := range args {
		sb.WriteString(" ")
		if strings.ContainsAny(a, " \t;\"'$") {
			sb.WriteString(strconv.Quote(a))
		} else {
			sb.WriteString(a)
		}
	}
	if dir != "" {
		sb.WriteString(")")
	}
	return sb.String()
}

func (p *llvmPlan) runEnv(dir string, env []string, name string, args ...string) error {
	line := p.cmdLine(dir, name, args, env)
	if p.dry {
		fmt.Println(line)
		return nil
	}
	p.logf("%s", line)
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", line, err)
	}
	return nil
}

func (p *llvmPlan) run(dir, name string, args ...string) error {
	return p.runEnv(dir, nil, name, args...)
}

func (p *llvmPlan) output(dir string, name string, args ...string) (string, error) {
	if p.dry {
		fmt.Println(p.cmdLine(dir, name, args, nil))
		return "", fmt.Errorf("dry-run")
	}
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func llvmHostArch() string {
	switch runtime.GOARCH {
	case "loong64":
		return "loongarch64"
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "i586"
	}
	out, err := exec.Command("uname", "-m").Output()
	if err == nil && strings.TrimSpace(string(out)) != "" {
		return strings.TrimSpace(string(out))
	}
	return runtime.GOARCH
}

// llvmSlackwareTriple 对应 SlackBuild 里硬编码的 $ARCH-slackware-linux。
func llvmSlackwareTriple(arch string) string {
	if arch == "loongarch64" {
		return "loongarch64-slackware-linux"
	}
	if arch == "x86_64" {
		return "x86_64-slackware-linux"
	}
	return arch + "-slackware-linux"
}

// llvmGCCInstallDir 替换 SlackBuild 里写死的 gcc 14.2.0 路径：
// 在现场取 /usr/lib/gcc/<triple>/ 下版本号最大的目录。
func llvmGCCInstallDir(arch string) string {
	triple := llvmSlackwareTriple(arch)
	root := filepath.Join("/usr/lib/gcc", triple)
	ents, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	var vers []string
	for _, e := range ents {
		if e.IsDir() && e.Name() != "include" && e.Name() != "include-fixed" {
			vers = append(vers, e.Name())
		}
	}
	if len(vers) == 0 {
		return ""
	}
	sort.Slice(vers, func(i, j int) bool {
		return llvmVerLess(vers[i], vers[j])
	})
	return filepath.Join(root, vers[len(vers)-1])
}

func llvmVerLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return a < b
}

func llvmTarVersion(name string) string {
	base := filepath.Base(name)
	base = strings.TrimPrefix(base, "llvmorg-")
	if i := strings.Index(base, ".tar"); i >= 0 {
		base = base[:i]
	}
	return base
}

func llvmTarGlob(dir, version string) string {
	if version != "" {
		return filepath.Join(dir, "llvmorg-"+version+".tar.*")
	}
	return filepath.Join(dir, "llvmorg-*.tar.*")
}

func (p *llvmPlan) prepareSource() error {
	// 1. 直接给已解开的源码目录：含 llvm/CMakeLists.txt 或以 llvm/ 为根
	if st, err := os.Stat(p.srcInput); err == nil && st.IsDir() {
		if exists(filepath.Join(p.srcInput, "llvm", "CMakeLists.txt")) {
			p.srcRoot = p.srcInput
			p.sourceGiven = true
			return nil
		}
		// 也允许直接指向源码树本身（CMakeLists.txt 在顶层）
		if exists(filepath.Join(p.srcInput, "CMakeLists.txt")) &&
			exists(filepath.Join(p.srcInput, "llvm", "CMakeLists.txt")) {
			p.srcRoot = p.srcInput
			p.sourceGiven = true
			return nil
		}
	}

	// 2. 从目录里找 tarball
	dir := p.srcInput
	matches, _ := filepath.Glob(llvmTarGlob(dir, p.version))
	if len(matches) == 0 {
		// 兼容 llvmorg-*.tar.lz 等
		matches, _ = filepath.Glob(filepath.Join(dir, "llvmorg-*.tar.*"))
	}
	if len(matches) == 0 {
		if p.dry {
			v := p.version
			if v == "" {
				v = "23.1.7"
			}
			p.version = v
			p.tarball = filepath.Join(dir, "llvmorg-"+v+".tar.lz")
			return nil
		}
		return fmt.Errorf("找不到 llvm 源码：%s 下没有 llvmorg-*.tar.*，也没有 llvm/CMakeLists.txt", dir)
	}
	sort.Strings(matches)
	p.tarball = matches[len(matches)-1]
	if p.version == "" {
		p.version = llvmTarVersion(p.tarball)
	}
	if p.version == "" {
		return fmt.Errorf("无法从 %s 解析 LLVM 版本，请加 --llvm-version", p.tarball)
	}
	return nil
}

func (p *llvmPlan) resolveSrcRoot() error {
	if p.sourceGiven {
		return nil
	}
	cands := []string{
		filepath.Join(p.unpackDir, "llvm-project-llvmorg-"+p.version),
		filepath.Join(p.unpackDir, "llvm-project-"+p.version),
		filepath.Join(p.unpackDir, "llvmorg-"+p.version),
	}
	for _, c := range cands {
		if exists(filepath.Join(c, "llvm", "CMakeLists.txt")) {
			p.srcRoot = c
			return nil
		}
	}
	// 兜底：找 unpackDir 下一层含 llvm/CMakeLists.txt 的目录
	ents, _ := os.ReadDir(p.unpackDir)
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		c := filepath.Join(p.unpackDir, e.Name())
		if exists(filepath.Join(c, "llvm", "CMakeLists.txt")) {
			p.srcRoot = c
			return nil
		}
	}
	return fmt.Errorf("解包后在 %s 找不到 llvm/CMakeLists.txt", p.unpackDir)
}

// llvmFixModes 对应 SlackBuild 的 find ... chmod：
// 目录统一 0755；可执行文件 0755；普通文件 0644。
func llvmFixModes(root string) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.IsDir() {
			return os.Chmod(path, 0o755)
		}
		if info.Mode()&0o111 != 0 {
			return os.Chmod(path, 0o755)
		}
		return os.Chmod(path, 0o644)
	})
}

func llvmIsELF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [4]byte
	if _, err := f.Read(hdr[:]); err != nil {
		return false
	}
	return string(hdr[:]) == "\x7fELF"
}

func (p *llvmPlan) applyPatch() error {
	patchGz := filepath.Join(p.srcInput, "clang.toolchains.32-bit.triple.diff.gz")
	if !exists(patchGz) && p.patchDir != "" {
		patchGz = filepath.Join(p.patchDir, "clang.toolchains.32-bit.triple.diff.gz")
	}
	if !exists(patchGz) {
		if p.dry {
			p.logf("跳过补丁（%s 不存在）", patchGz)
			return nil
		}
		return fmt.Errorf("缺少补丁文件：%s", patchGz)
	}
	if p.dry {
		fmt.Printf("(cd %s && gzip -dc %s | patch -p2)\n", p.srcRoot, patchGz)
		return nil
	}
	out, err := exec.Command("gzip", "-dc", patchGz).Output()
	if err != nil {
		return fmt.Errorf("解压补丁失败：%w", err)
	}
	tmp, err := os.CreateTemp("", "llvm-patch-*.diff")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	return p.run(p.srcRoot, "patch", "-p2", "--batch", "-i", tmpName)
}

func (p *llvmPlan) cmakeArgs() []string {
	proj := strings.Join(p.projects, ";")
	rt := strings.Join(p.runtimes, ";")
	major := strings.SplitN(p.version, ".", 2)[0]
	gccDir := llvmGCCInstallDir(p.arch)
	ignore := "-Wno-unknown-warning-option -Wno-gnu-line-marker -Wno-gnu-anonymous-struct -Wno-gnu-include-next"
	cflags := "-O2"
	if p.arch == "x86_64" {
		cflags += " -march=x86-64 -mtune=generic -fPIC"
	} else if p.arch == "i586" {
		cflags += " -march=i586 -mtune=i686"
	} else if p.arch == "i686" {
		cflags += " -march=pentium4 -mtune=generic"
	}
	cflags += " " + ignore
	// SlackBuild 原来把 gcc 安装目录写死成 loongarch64-slackware-linux/14.2.0，
	// 这里按现场 /usr/lib/gcc/<triple>/ 的最新版本目录自动取，找不到就不加。
	if gccDir != "" {
		cflags += " --gcc-install-dir=" + gccDir
	}
	args := []string{
		"-GNinja",
		"-DCMAKE_C_COMPILER=clang",
		"-DCMAKE_CXX_COMPILER=clang++",
		"-DCMAKE_C_FLAGS:STRING=" + cflags,
		"-DCMAKE_CXX_FLAGS:STRING=" + cflags,
		"-DCMAKE_INSTALL_PREFIX=/usr",
		"-DLLVM_LIBDIR_SUFFIX=" + p.libSuffix,
		"-DCMAKE_BUILD_TYPE=Release",
		"-DLLVM_BUILD_LLVM_DYLIB=ON",
		"-DLLVM_LINK_LLVM_DYLIB=ON",
		"-DCLANG_LINK_CLANG_DYLIB=ON",
		"-DLLVM_USE_LINKER=lld",
		"-DLLVM_ENABLE_PROJECTS=" + proj,
		"-DLLVM_ENABLE_RUNTIMES=" + rt,
		"-DLLVM_ENABLE_RTTI=ON",
		"-DTreeSitter_BINARY=TreeSitter_BINARY-NOTFOUND",
		"-DLLVM_ENABLE_FFI=ON",
		"-DLLVM_ENABLE_ZLIB=ON",
		"-DLLVM_ENABLE_ZSTD=ON",
		"-DLLVM_USE_STATIC_ZSTD=ON",
		"-DCMAKE_DISABLE_PRECOMPILE_HEADERS=ON",
		"-DLLVM_ENABLE_ASSERTIONS=OFF",
		"-DLLVM_ENABLE_PER_TARGET_RUNTIME_DIR=OFF",
		"-DLLVM_INSTALL_UTILS=ON",
		"-DLLVM_BINUTILS_INCDIR=/usr/include",
		"-DCLANG_RESOURCE_DIR=../lib" + p.libSuffix + "/clang/" + major,
		"-DLLVM_TARGETS_TO_BUILD=host;AMDGPU;BPF;WebAssembly;NVPTX",
		"-DLLVM_INCLUDE_BENCHMARKS=OFF",
		"-DCOMPILER_RT_BUILD_LIBFUZZER=OFF",
		"-DCLANG_DEFAULT_PIE_ON_LINUX=ON",
		"-DLIBCXX_LIBDIR_SUFFIX=" + p.libSuffix,
		"-DLIBCXXABI_LIBDIR_SUFFIX=" + p.libSuffix,
		"-DLIBCXX_INCLUDE_BENCHMARKS=OFF",
		"-DLIBCXX_ENABLE_ABI_LINKER_SCRIPT=ON",
		"-DLIBCXXABI_USE_LLVM_UNWINDER=OFF",
		"../llvm",
	}
	return args
}

func llvmPython3() string {
	out, err := exec.Command("python3", "-c", "import sys; print(sys.executable)").Output()
	if err == nil && strings.TrimSpace(string(out)) != "" {
		return strings.TrimSpace(string(out))
	}
	return "/usr/bin/python3"
}

func (p *llvmPlan) createSymlink(target, link string) error {
	if p.dry {
		fmt.Printf("ln -sf %s %s\n", target, link)
		return nil
	}
	mkdirp(filepath.Dir(link))
	os.Remove(link)
	return os.Symlink(target, link)
}

func (p *llvmPlan) installPost() error {
	if p.dry {
		fmt.Println("post-install: symlink clang/clang++, analyzer, python bindings, 删 python2, 移 man, strip, gzip man, 拷 docs")
		return nil
	}
	// clang 交叉名软链
	binDir := filepath.Join(p.pkgDir, "usr", "bin")
	for _, name := range []string{"clang", "clang++"} {
		src := filepath.Join(binDir, name)
		if exists(src) {
			if err := p.createSymlink(name, filepath.Join(binDir, p.archTriple+"-"+name)); err != nil {
				return err
			}
		}
	}
	// clang static analyzer 软链（SlackBuild 用绝对 /usr/libexec 目标）
	if exists(filepath.Join(p.pkgDir, "usr", "libexec", "ccc-analyzer")) {
		_ = p.createSymlink("/usr/libexec/ccc-analyzer", filepath.Join(binDir, "ccc-analyzer"))
		_ = p.createSymlink("/usr/libexec/c++-analyzer", filepath.Join(binDir, "c++-analyzer"))
	}
	// lit-cpuid
	if !exists(filepath.Join(binDir, "lit-cpuid")) {
		if exists(filepath.Join(p.buildDir, "bin", "lit-cpuid")) {
			_ = llvmCopyFile(filepath.Join(p.buildDir, "bin", "lit-cpuid"), filepath.Join(binDir, "lit-cpuid"), 0o755)
		}
	}
	// 删 libgomp.so（SlackBuild 避免带 runtime 重复）
	_ = os.Remove(filepath.Join(p.pkgDir, "usr", "lib"+p.libSuffix, "libgomp.so"))

	// Python bindings
	if siteRel, err := p.pythonSiteRel(); err == nil && siteRel != "" {
		bindSrc := filepath.Join(p.srcRoot, "clang", "bindings", "python", "clang")
		bindDst := filepath.Join(p.pkgDir, "usr", siteRel, "clang")
		if exists(bindSrc) {
			if err := llvmCopyTree(bindSrc, bindDst); err != nil {
				p.logf("python bindings 复制失败：%v", err)
			}
		}
		// compileall
		_ = p.run("", "python3", "-m", "compileall", "-q", filepath.Join(p.pkgDir, "usr", siteRel))
	}
	_ = p.run("", "python3", "-m", "compileall", "-q", filepath.Join(p.pkgDir, "usr", "share"))
	// 删 python2 目录
	_ = filepath.Walk(p.pkgDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.IsDir() && info.Name() == "python2" {
			_ = os.RemoveAll(path)
			return filepath.SkipDir
		}
		return nil
	})
	// man: share/man -> man；strip；gzip
	manOld := filepath.Join(p.pkgDir, "usr", "share", "man")
	manNew := filepath.Join(p.pkgDir, "usr", "man")
	if exists(manOld) {
		_ = os.RemoveAll(manNew)
		if err := os.Rename(manOld, manNew); err != nil {
			return err
		}
	}
	// strip
	_ = filepath.Walk(p.pkgDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if llvmIsELF(path) {
			_ = exec.Command("strip", "--strip-unneeded", path).Run()
		}
		return nil
	})
	// gzip 所有 man 文件，保留软链
	if exists(manNew) {
		_ = filepath.Walk(manNew, func(path string, info os.FileInfo, err error) error {
			if err != nil || info == nil {
				return nil
			}
			if info.Mode()&os.ModeSymlink != 0 {
				link, e := os.Readlink(path)
				if e == nil && !strings.HasSuffix(path, ".gz") {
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
	// docs
	docDir := filepath.Join(p.pkgDir, "usr", "doc", "llvm-"+p.version)
	if err := copyLLVMDocs(p.srcRoot, docDir); err != nil {
		p.logf("docs 复制失败：%v", err)
	}
	// slack-desc
	if p.slackDesc == "" || !exists(p.slackDesc) {
		return fmt.Errorf("缺少 slack-desc：%s", p.slackDesc)
	}
	installDir := filepath.Join(p.pkgDir, "install")
	mkdirp(installDir)
	if err := llvmCopyFile(p.slackDesc, filepath.Join(installDir, "slack-desc"), 0o644); err != nil {
		return err
	}
	return nil
}

func (p *llvmPlan) pythonSiteRel() (string, error) {
	if p.dry {
		return "", fmt.Errorf("dry-run")
	}
	out, err := exec.Command("python3", "-c", "import sys; print(f'{sys.version_info.major}.{sys.version_info.minor}')").Output()
	if err != nil {
		return "", err
	}
	pyver := strings.TrimSpace(string(out))
	if pyver == "" {
		return "", fmt.Errorf("无法识别 python 版本")
	}
	return "usr/lib" + p.libSuffix + "/python" + pyver + "/site-packages", nil
}

func llvmCopyFile(src, dst string, mode os.FileMode) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dst, b, mode); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

func llvmCopyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			_ = os.Remove(target)
			return os.Symlink(link, target)
		}
		return llvmCopyFile(path, target, info.Mode().Perm())
	})
}

func copyLLVMDocs(src, dst string) error {
	ents, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	mkdirp(dst)
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		n := strings.ToLower(e.Name())
		if !strings.HasPrefix(n, "readme") && !strings.HasSuffix(n, ".txt") &&
			!strings.HasSuffix(n, ".md") && !strings.HasSuffix(n, ".rst") {
			continue
		}
		_ = llvmCopyFile(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), 0o644)
	}
	return nil
}

func (p *llvmPlan) buildLLVM() error {
	// 清理
	if !p.cfg.LLVMKeep {
		if !p.dry {
			_ = os.RemoveAll(p.buildDir)
			_ = os.RemoveAll(p.pkgDir)
		} else {
			fmt.Printf("rm -rf %s %s\n", p.buildDir, p.pkgDir)
		}
	}
	if !p.sourceGiven {
		if !p.dry {
			mkdirp(p.unpackDir)
			if err := p.run("", "tar", "xf", p.tarball, "-C", p.unpackDir); err != nil {
				return err
			}
			if err := p.resolveSrcRoot(); err != nil {
				return err
			}
		} else {
			p.srcRoot = filepath.Join(p.unpackDir, "llvm-project-llvmorg-"+p.version)
			fmt.Printf("tar xf %s -C %s\n", p.tarball, p.unpackDir)
		}
	}
	if p.srcRoot == "" {
		return fmt.Errorf("未找到 llvm 源码树")
	}
	if !p.dry {
		if err := llvmFixModes(p.srcRoot); err != nil {
			return err
		}
	}
	if err := p.applyPatch(); err != nil {
		return err
	}
	if !p.dry {
		mkdirp(p.buildDir)
	} else {
		fmt.Printf("mkdir -p %s\n", p.buildDir)
	}
	if err := p.run(p.buildDir, "cmake", p.cmakeArgs()...); err != nil {
		return err
	}
	if err := p.run(p.buildDir, "ninja", "-j", strconv.Itoa(p.jobs)); err != nil {
		return err
	}
	if p.dry {
		fmt.Printf("DESTDIR=%s ninja -j%d install\n", p.pkgDir, p.jobs)
	} else {
		if err := p.runEnv(p.buildDir, []string{"DESTDIR=" + p.pkgDir}, "ninja", "-j", strconv.Itoa(p.jobs), "install"); err != nil {
			return err
		}
	}
	if err := p.installPost(); err != nil {
		return err
	}
	if p.cfg.LLVMNoPackage {
		p.logf("--llvm-no-package：安装到 %s，未打 txz", p.pkgDir)
		return nil
	}
	return p.pack()
}

func (p *llvmPlan) pack() error {
	out := p.cfg.LLVMOut
	if out == "" {
		out = filepath.Join(p.cfg.Out, fmt.Sprintf("llvm-%s-%s-%s.txz", p.version, p.pkgArch, p.buildNum))
	}
	if p.dry {
		fmt.Printf("tar -C %s --transform=%q -cJf %s .\n", p.pkgDir, "s,^\\./,,", out)
		return nil
	}
	mkdirp(filepath.Dir(out))
	tmp := out + ".part"
	_ = os.Remove(tmp)
	if err := p.run("", "tar", "-C", p.pkgDir, "--transform=s,^\\./,,", "-cJf", tmp, "."); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, out); err != nil {
		return err
	}
	p.logf("产物：%s", out)
	if p.app != nil {
		if p.app.st != nil {
			p.app.st.Set("llvm", "OK")
		}
		p.cfg.saveArtifacts("llvm", []string{filepath.Base(out)})
	}
	return nil
}

func (a *App) runBuildLLVM() int {
	c := a.cfg
	// 整组入口：不指定 --llvm-pkg 时按依赖顺序构建清理出来的整组包
	if c.LLVMPkg == "" || c.LLVMPkg == "all" {
		order := []string{"glibc", "gcc", "llvm", "x11", "qt5", "qt6"}
		for _, pkg := range order {
			c.LLVMPkg = pkg
			a.syncBuildEnvFor(pkg)
			a.log.Build("--buildllvm 整组：开始 %s", pkg)
			if rc := a.runBuildLLVM(); rc != 0 {
				c.LLVMPkg = ""
				return rc
			}
		}
		c.LLVMPkg = ""
		a.log.Result("buildllvm", "OK", 0)
		return 0
	}
	// rust 与内核不走配方：各自有专用实现，避免两套逻辑抢同一批产物
	switch {
	case c.LLVMPkg == "rust" || c.LLVMPkg == "cargo":
		a.log.Err("rust / cargo 由专用路径出包，不用配方：./sab --rustpkg（官方工具链，含 rustc + cargo）")
		a.log.Result("buildllvm", "FAIL", 2)
		return 2
	case c.LLVMPkg == "kernel" || strings.HasPrefix(c.LLVMPkg, "kernel-") || c.LLVMPkg == "linux":
		a.log.Err("内核包由专用路径出包，不用配方：./sab --kernel（kernel-generic / kernel-modules / kernel-source / kernel-headers）")
		a.log.Result("buildllvm", "FAIL", 2)
		return 2
	}
	a.syncBuildEnvFor(c.LLVMPkg)
	if c.LLVMPkg == "qt6" {
		return a.runBuildQt6()
	}
	if c.LLVMPkg == "qt5" {
		return a.runBuildQt5()
	}
	if c.LLVMPkg == "glibc" {
		return a.runBuildGlibc()
	}
	if c.LLVMPkg == "gcc" {
		return a.runBuildGcc()
	}
	if c.LLVMPkg == "x11" {
		return a.runBuildX11()
	}
	if c.LLVMPkg == "xorg" {
		// 整组：按 proto → util → xcb → lib → data → font → app → driver → xserver → doc 逐个项目编
		names := xorgBuildOrder()
		fail := []string{}
		for i, n := range names {
			c.LLVMPkg = n
			a.applyBuildTool()
			a.log.Build("xorg 整组 %d/%d：%s", i+1, len(names), n)
			if rc := a.runBuildXorg(); rc != 0 {
				fail = append(fail, n)
			}
		}
		c.LLVMPkg = ""
		if len(fail) > 0 {
			a.log.Err("xorg 整组：失败 %d 个：%s", len(fail), strings.Join(fail, " "))
			a.log.Result("xorg", "FAIL", 1)
			return 1
		}
		a.log.Result("xorg", "OK", 0)
		return 0
	}
	if c.LLVMPkg != "llvm" {
		if _, ok := SBRecipes[c.LLVMPkg]; ok {
			return a.runBuildRecipe()
		}
		a.log.Err("--llvm-pkg 不认识 %q（可用 all、llvm、qt6、qt5、glibc、gcc、x11 或 sb_recipes_gen.go 里的任一配方名）", c.LLVMPkg)
		a.log.Result("llvm", "FAIL", 2)
		return 2
	}
	base := filepath.Join(c.Work, "buildllvm")
	if c.LLVMClean {
		if err := os.RemoveAll(base); err != nil {
			a.log.Err("清理 %s 失败：%v", base, err)
			return 1
		}
		a.log.Info("已清理 %s", base)
		return 0
	}
	// --update：llvm 自己的源码也从官方源拉最新（写进 work/pkg/llvm，正是默认源码目录）
	if c.Update && c.LLVMSrcDir == "" {
		if r, ok := SBRecipes["llvm"]; ok {
			if got, err := a.updateRecipeSource(&r); err != nil {
				a.log.Err("--update 取 llvm 源码失败：%v", err)
				return 1
			} else if got != "" {
				a.log.Info("--update：llvm 源码就绪 %s", got)
			}
		}
	}
	srcInput := c.LLVMSrcDir
	if srcInput == "" {
		srcInput = filepath.Join(c.Root, "work", "pkg", "llvm")
	}
	jobs := c.LLVMJobs
	if jobs <= 0 {
		jobs = c.Jobs
	}
	if jobs <= 0 {
		jobs = runtime.NumCPU()
	}
	arch := llvmHostArch()
	libSuffix := ""
	if arch == "x86_64" {
		libSuffix = "64"
	}
	build := c.LLVMBuild
	if build == "" {
		build = "2"
	}
	projects := c.LLVMProjects
	if len(projects) == 0 {
		projects = llvmDefaultProjects
	}
	runtimes := c.LLVMRuntimes
	if len(runtimes) == 0 {
		runtimes = llvmDefaultRuntimes
	}
	slackDesc := filepath.Join(srcInput, "slack-desc")
	p := &llvmPlan{
		app:        a,
		cfg:        c,
		dry:        c.LLVMDry,
		srcInput:   srcInput,
		version:    c.LLVMVersion,
		buildNum:   build,
		arch:       arch,
		archTriple: llvmSlackwareTriple(arch),
		pkgArch:    c.PkgArch,
		libSuffix:  libSuffix,
		jobs:       jobs,
		projects:   projects,
		runtimes:   runtimes,
		workDir:    base,
		unpackDir:  filepath.Join(base, "source"),
		buildDir:   filepath.Join(base, "build"),
		pkgDir:     filepath.Join(base, "pkg"),
		slackDesc:  slackDesc,
		patchDir:   filepath.Join(c.Root, "work", "pkg", "llvm"),
	}
	if err := p.prepareSource(); err != nil {
		a.log.Err("%v", err)
		a.log.Result("llvm", "FAIL", 1)
		return 1
	}
	// 如果源码目录给了但没有 slack-desc，尝试 work/pkg/llvm/slack-desc
	if !exists(p.slackDesc) {
		alt := filepath.Join(c.Root, "work", "pkg", "llvm", "slack-desc")
		if exists(alt) {
			p.slackDesc = alt
		}
	}
	if err := p.buildLLVM(); err != nil {
		a.log.Err("LLVM 构建失败：%v", err)
		a.log.Result("llvm", "FAIL", 1)
		return 1
	}
	a.log.Result("llvm", "OK", 0)
	return 0
}
