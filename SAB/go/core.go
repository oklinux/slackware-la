package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 版本分两段：Version 是里程碑，Revision 是修改次数，每次改代码 +1。
// 用户要求长期停在 0.x，不升 1.0。
const Version = "0.5"
const Revision = 124 // 每次改动代码 +1

// ---------- 配置 ----------

type Config struct {
	Root string

	PkgGroups    []string
	MaxPasses    int
	PkgTimeout   int // 秒，0 = 不限
	BootTimeout  int // 秒，bootstrap 阶段专用；0 = 沿用 PkgTimeout
	ArchOverride string
	PkgArch      string
	Jobs         int
	X11Stages    []string

	Src       string
	Out       string
	Work      string
	PatchDir  string
	RetrySkip bool // 重新判一遍已标 SKIP 的包（改过依赖识别后应当开）
	LogFile   string
	StateFile string
	ArtDir    string
	DepDB     string

	SyncOnly     bool
	ListOnly     bool
	Reset        bool
	OrderRun     bool   // --order：只重算依赖树
	DepRun       bool   // --deps：只导出依赖表
	NoLock       bool   // 跳过 flock，只读操作可用
	ShowDB       bool   // --db：打印统计
	ImportLegacy bool   // --import：把历史数据导进依赖库
	Bootstrap    bool   // --bootstrap：自举工具链并产出初始化镜像
	MkImage      bool   // --mkimage：从官方包仓库造 rootfs 并导入成镜像
	AMI          bool   // --AMI：造镜像 → 自举工具链 → 全量构建，一条命令跑完
	FullImage    bool   // --full：六组全量造镜像（rsync）
	Minimal      bool   // --minimal：只取白名单里的核心包
	ForceRebuild bool   // --force：--mkimage 时删旧 rootfs 重来
	PkgMirror    string // 官方二进制包仓库（造镜像用）

	OnlyGroup string
	OnlyPkg   string
	// AddPkgs：补编名单。只编这些包（连同它们缺的依赖），
	// 强制忽略已有的 OK/SKIP 状态，编完单轮退出。
	AddPkgs map[string]bool

	SkipPkgs map[string]bool

	StageBuild  bool
	DoInstall   bool
	WantInstall bool // 显式 --install：编完即装；不给就按需装
	DoChroot    bool
	DoDocker    bool
	// ChReboot：不用 docker，用 chroot 自建 rootfs 换根自举（思路来自 oktools/f21sys）
	ChReboot bool
	// Clean：安全删除 rootfs 与产物（先卸绑定再删，见 clean.go）
	Clean     bool
	CleanMode string // root / pkgs / all

	DockerImage string
	Proxy       string
	NoProxy     string
	DockerPriv  bool
	DoTC        bool

	Sysroot   string
	RsyncBase string

	// --kernel：下载陈华才 linux-loongson 内核，叠加旧世界补丁并打成 Slackware 包（见 kernel.go）
	KernelRun    bool
	KernelSrc    string // 已有源码树；为空则下载到 work/kernel/linux-next
	KernelConfig string // 自定义配置；为空用内置 config-loongarch64
	KernelURL    string // 源码归档地址，默认 gitiles loongarch-next.tar.gz
	KernelBuild  string // 包构建号，默认 1

	// --mkiso：从 SAI 源码与包仓库现场生成可引导安装 ISO（见 mkiso.go）
	MkISORun        bool
	ISOSaiSrc       string // SAI 源码目录，默认 <root>/SAI
	ISOSaiBin       string // 可选：指定本次编译出的 SAI 二进制；默认从源码编译
	ISOGo           string // 可选：go 可执行文件
	ISOInitrdScript string // 可选：initrd 脚本，默认 <sai-src>/build-initrd.sh
	ISOKernel       string // 可选：kernel-generic 包或 vmlinuz-<版本>
	ISORepo         string // 包仓库，默认 <root>/out/repo
	ISOOut          string // 输出 ISO，默认 <root>/out/sai-installer.iso
	ISOWork         string // 工作目录，默认 <root>/work/mkiso
	ISOKeep         bool   // 保留现场工作目录

	// --rustpkg：把官方预编译 rust 工具链打成 Slackware 包（见 rustpkg.go）
	RustRun     bool
	RustList    bool   // 只列组件与地址
	RustClean   bool   // 清缓存
	RustVersion string // 默认 1.99.0
	RustTriple  string // 默认 loongarch64-unknown-linux-gnu
	RustMirror  string // 默认 https://static.rust-lang.org/dist
	RustSrcDir  string // 本地已有 dist 目录，有就不下载
	RustCache   string // 默认 work/cache/rust
	RustWith    []string
	RustBuild   string // 包构建号，默认 1
	RustPkgName string // 默认 rust
	RustLibDir  string // lib 落到 usr/<libdir>，默认 lib64

	// --buildllvm：用 Go 原生构建 llvm 包（见 buildllvm.go）
	BuildLLVMRun  bool
	LLVMSrcDir    string   // llvmorg-*.tar.* 所在目录，或已解开的 llvm-project 源码目录
	LLVMVersion   string   // 默认从源码文件名解析
	LLVMBuild     string   // 包构建号，默认 2（与 llvm.SlackBuild 一致）
	LLVMJobs      int      // 并发数，默认 Jobs
	LLVMProjects  []string // 默认 clang;clang-tools-extra;flang;lld;lldb;llvm;mlir;polly
	LLVMRuntimes  []string // 默认 compiler-rt;openmp;libcxx;libcxxabi
	LLVMOut       string   // 可选输出 txz 路径
	LLVMKeep      bool     // 保留构建目录
	LLVMDry       bool     // 只打印构建步骤，不执行
	Update        bool     // --update：构建前先从官方 git/官方下载地址拉该包最新源码
	BuildTool     string   // 编译器：llvm（--buildllvm，CC=clang）或 gcc（--buildgcc，CC=gcc）
	LLVMNoPackage bool     // 只编译安装，不打成 txz
	LLVMClean     bool     // 清理 work/buildllvm 后退出
	LLVMPkg       string   // 组内单包：llvm|qt6|...（默认 llvm）

	// --newpkg：外部项目导入源码树并生成 SlackBuild（见 newpkg.go）
	NewPkgRun   bool
	NewPkgSrc   string
	NewPkgName  string
	NewPkgVer   string
	NewPkgGroup string
	NewBuildSys string
	NewWithSrc  []string
	NewDesc     string
	NewHomepage string
	NewDry      bool
	NewForce    bool
	// git 仓库导入（见 gitsrc.go）
	NewGitRef   string // tag / 分支 / 提交
	NewGitDepth string // 默认 1；0 = 全量
	NewGitSub   bool   // 连子模块一起导出

	// --makerepo：把 out/packages 做成可发布的 Slackware 仓库（见 makerepo.go）
	RepoRun    bool
	RepoOut    string // 默认 <root>/out/repo
	RepoSub    string // 组目录的上一层，默认 slackware64
	RepoCopy   bool   // 复制而不是硬链接
	RepoClean  bool   // 先清空目标目录
	RepoSign   string // gpg 用户；"1"/"auto" 用默认密钥
	RepoFilter string // 只收某个组
	RepoMap    string // 手工归属表：每行 "<包名> <组>"

	dockerImageSet bool // build.conf 是否显式指定了 DOCKER_IMAGE
}

// 与 compile.sh 的行为一致：KEY=VALUE，允许 # 注释、单双引号、${VAR:-default}
func loadBuildConf(path string, c *Config) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.Index(line, "=")
		if i <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:i])
		v := strings.TrimSpace(line[i+1:])
		// 去掉包裹引号
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		switch k {
		case "RSYNC_BASE":
			c.RsyncBase = v
		case "PKG_GROUPS":
			c.PkgGroups = strings.Fields(v)
		case "SYSROOT":
			c.Sysroot = v
		case "PKG_MIRROR":
			c.PkgMirror = v
		case "DOCKER_IMAGE":
			c.DockerImage = v
			c.dockerImageSet = true
		case "JOBS":
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				c.Jobs = n
			}
		case "PROXY":
			c.Proxy = v
		case "ARCH_OVERRIDE":
			c.ArchOverride = v
		case "PKG_ARCH":
			c.PkgArch = v
		case "RETRY_SKIP":
			c.RetrySkip = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
		case "PKG_TIMEOUT":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				c.PkgTimeout = n
			}
		case "BOOT_TIMEOUT":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				c.BootTimeout = n
			}
		case "RUST_VERSION":
			c.RustVersion = v
		case "RUST_TRIPLE":
			c.RustTriple = v
		case "RUST_MIRROR":
			c.RustMirror = v
		}
	}
}

func defaultConfig(root string) *Config {
	c := &Config{
		Root:         root,
		MaxPasses:    6,
		PkgTimeout:   1800,
		BootTimeout:  10800,
		ArchOverride: "loongarch64",
		PkgArch:      "loong64",
		Jobs:         runtime.NumCPU(),
		X11Stages:    strings.Fields("proto data util xcb lib app doc xserver driver font"),
		StageBuild:   true,
		DockerImage:  "sai-build:loong64",
		Proxy:        "http://47.236.139.20:9880",
		NoProxy:      "localhost,127.0.0.1,10.0.0.0/8,mirrors.nju.edu.cn,127.0.0.0/8",
		DockerPriv:   true,
		DoTC:         true,
		KernelURL:    "https://kernel.googlesource.com/pub/scm/linux/kernel/git/chenhuacai/linux-loongson/+archive/loongarch-next.tar.gz",
		KernelBuild:  "1",
		RustVersion:  "1.99.0",
		RustTriple:   "loongarch64-unknown-linux-gnu",
		RustMirror:   "https://static.rust-lang.org/dist",
		RustBuild:    "1",
		RustPkgName:  "rust",
		RustLibDir:   "lib64",
		LLVMBuild:    "2",
		AddPkgs:      map[string]bool{},
		SkipPkgs: map[string]bool{
			"aaa_libraries": true, "aaa_elflibs": true, "devs": true, "kernel-firmware": true,
		},
	}
	c.Src = filepath.Join(root, "upstream", "source")
	c.Out = filepath.Join(root, "out", "packages")
	c.Work = filepath.Join(root, "work")
	c.PatchDir = filepath.Join(root, "patch")
	c.LogFile = filepath.Join(root, "log", "compile.log")
	c.StateFile = filepath.Join(root, "out", ".state")
	c.ArtDir = filepath.Join(root, "out", ".artifacts")
	c.DepDB = filepath.Join(root, "out", "deps.db")
	loadBuildConf(filepath.Join(root, "build.conf"), c)
	if c.PkgMirror == "" {
		c.PkgMirror = "rsync://mirrors.nju.edu.cn/slackwareloong/slackwareloong64-current"
	}
	if len(c.PkgGroups) == 0 {
		c.PkgGroups = strings.Fields("a ap d e f k l n t tcl x xap")
	}
	// 自举产出的初始化镜像优先级高于内置默认值，低于 build.conf 显式配置
	if !c.dockerImageSet {
		if b, err := os.ReadFile(filepath.Join(root, "out", "bootstrap.image")); err == nil {
			if img := strings.TrimSpace(string(b)); img != "" {
				c.DockerImage = img
			}
		}
	}
	return c
}

// ---------- 日志 ----------

type Logger struct {
	mu   sync.Mutex
	path string
}

func newLogger(path string) *Logger {
	os.MkdirAll(filepath.Dir(path), 0o755)
	return &Logger{path: path}
}

func (l *Logger) write(level, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	line := fmt.Sprintf("%s [%-6s] %s\n", time.Now().Format("2006-01-02 15:04:05"), level, msg)
	l.mu.Lock()
	defer l.mu.Unlock()
	os.Stdout.WriteString(line)
	if f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		f.WriteString(line)
		f.Close()
	}
}

func (l *Logger) Info(f string, a ...any)  { l.write("info", f, a...) }
func (l *Logger) Warn(f string, a ...any)  { l.write("warn", f, a...) }
func (l *Logger) Err(f string, a ...any)   { l.write("ERR", f, a...) }
func (l *Logger) Pkg(f string, a ...any)   { l.write("pkg", f, a...) }
func (l *Logger) Sync(f string, a ...any)  { l.write("sync", f, a...) }
func (l *Logger) Skip(f string, a ...any)  { l.write("skip", f, a...) }
func (l *Logger) Tc(f string, a ...any)    { l.write("tc", f, a...) }
func (l *Logger) Hook(f string, a ...any)  { l.write("hook", f, a...) }
func (l *Logger) Pass(f string, a ...any)  { l.write("pass", f, a...) }
func (l *Logger) Build(f string, a ...any) { l.write("build", f, a...) }
func (l *Logger) Deps(f string, a ...any)  { l.write("deps", f, a...) }
func (l *Logger) Result(name, st string, rc int) {
	l.write("RESULT", "%s %s rc=%d", pad(name, 18), pad(st, 4), rc)
}

func pad(s string, n int) string {
	for len(s) < n {
		s += " "
	}
	return s
}

// ---------- 状态 ----------

type State struct {
	mu sync.Mutex
	m  map[string]string
	c  *Config
}

func loadState(c *Config) *State {
	s := &State{m: map[string]string{}, c: c}
	f, err := os.Open(c.StateFile)
	if err != nil {
		return s
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Fields(sc.Text())
		if len(p) >= 2 {
			s.m[p[0]] = p[1]
		}
	}
	return s
}

func (s *State) Get(pkg string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[pkg]
}

func (s *State) Set(pkg, v string) {
	s.mu.Lock()
	s.m[pkg] = v
	s.mu.Unlock()
	s.Save()
}

func (s *State) Snapshot() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.m))
	for k, v := range s.m {
		out[k] = v
	}
	return out
}

func (s *State) Save() {
	s.mu.Lock()
	keys := make([]string, 0, len(s.m))
	for k := range s.m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s %s\n", k, s.m[k])
	}
	s.mu.Unlock()
	os.MkdirAll(filepath.Dir(s.c.StateFile), 0o755)
	os.WriteFile(s.c.StateFile, []byte(b.String()), 0o644)
}

// ---------- 文件锁（flock）----------

func acquireLock(path string) (*os.File, bool) {
	os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, false
	}
	return f, true
}

// ---------- 命令执行 ----------

type Runner struct {
	cfg *Config
	log *Logger
	env []string
}

func (r *Runner) Run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if r.env != nil {
		cmd.Env = append(os.Environ(), r.env...)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// 把输出直接追加到日志文件
func (r *Runner) RunTo(file, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), r.env...)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.Stdout = f
	cmd.Stderr = f
	return cmd.Run()
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// 目录下的包目录（含 *.SlackBuild）
func listPkgDirs(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		// 上游把子包写成软链（l/libclc -> ../d/llvm、
		// d/libgccjit -> ../d/gcc），不跟进去就永远漏编。
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			continue
		}
		if hasSlackBuild(p) {
			out = append(out, p)
		}
	}
	return out
}

func hasSlackBuild(dir string) bool {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".SlackBuild") {
			return true
		}
	}
	return false
}

func findSlackBuild(dir string) string {
	// 优先认与目录同名的 SlackBuild：d/llvm 里躺着 llvm.SlackBuild 和
	// libclc.SlackBuild，按 libclc 这个入口编时必须拿后者。
	want := filepath.Base(filepath.Clean(dir)) + ".SlackBuild"
	if fi, err := os.Stat(filepath.Join(dir, want)); err == nil && !fi.IsDir() {
		return filepath.Join(dir, want)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".SlackBuild") {
			return filepath.Join(dir, e.Name())
		}
	}
	return ""
}

func mkdirp(p string) { os.MkdirAll(p, 0o755) }

func copyTree(src, dst string) error {
	// cp -a 语义：用系统 cp 保证权限/符号链接一致
	cmd := exec.Command("cp", "-a", src+"/.", dst)
	return cmd.Run()
}
