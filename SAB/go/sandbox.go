package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------- 沙箱 ----------

type Sandbox struct {
	cfg *Config
	log *Logger
	cid string // docker 容器名/ID；chroot 模式为空
	mnt string // chroot 挂载点
}

func newSandbox(c *Config, l *Logger) *Sandbox { return &Sandbox{cfg: c, log: l} }

func (s *Sandbox) proxyArgs() []string {
	if s.cfg.Proxy == "" {
		return nil
	}
	p := s.cfg.Proxy
	return []string{
		"-e", "http_proxy=" + p, "-e", "https_proxy=" + p,
		"-e", "HTTP_PROXY=" + p, "-e", "HTTPS_PROXY=" + p,
		"-e", "no_proxy=" + s.cfg.NoProxy,
	}
}

func (s *Sandbox) docker(args ...string) (string, error) {
	out, err := s.dockerRaw(args...)
	// loongarch 上 dockerd 24.0.9 会因 SIGBUS 直接 panic，表现为连不上 socket。
	// 这种不是命令本身的问题，重启一次 daemon 再重试。
	if err != nil && (strings.Contains(out, "Cannot connect to the Docker daemon") ||
		strings.Contains(out, "connection refused") ||
		strings.Contains(out, "invalid character") || // daemon 半死时会回非 JSON
		strings.Contains(out, "unexpected EOF")) {
		s.log.Warn("docker daemon 不可用，重启后重试")
		exec.Command("/etc/rc.d/rc.docker", "start").Run()
		s.waitDocker(60)
		out, err = s.dockerRaw(args...)
	}
	return out, err
}

// waitDocker 轮询到 daemon 真正可用为止，最多等 sec 秒
func (s *Sandbox) waitDocker(sec int) bool {
	for i := 0; i < sec/2; i++ {
		if _, err := s.dockerRaw("info"); err == nil {
			return true
		}
		time.Sleep(2 * time.Second)
	}
	return false
}

func (s *Sandbox) dockerRaw(args ...string) (string, error) {
	cmd := exec.Command("docker", args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// ---------- chroot ----------

func (s *Sandbox) chrootPrepare() error {
	c := s.cfg
	if c.Sysroot == "" {
		return fmt.Errorf("--chroot 需要设置 SYSROOT")
	}
	if !exists(filepath.Join(c.Sysroot, "bin", "bash")) {
		return fmt.Errorf("SYSROOT 不像可用系统：%s（缺 /bin/bash）", c.Sysroot)
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("--chroot 需要 root")
	}
	mnt := filepath.Join(c.Sysroot, "__sai")
	mkdirp(mnt)
	if err := run("mount", "--bind", c.Root, mnt); err != nil {
		return fmt.Errorf("bind 失败: %w", err)
	}
	for _, m := range []string{"proc", "sys", "dev", "dev/pts"} {
		target := filepath.Join(c.Sysroot, m)
		mkdirp(target)
		run("mount", "--bind", "/"+m, target) // 失败不致命
	}
	mkdirp(filepath.Join(c.Sysroot, "var", "log", "packages"))
	mkdirp(filepath.Join(c.Sysroot, "tmp"))
	if p := filepath.Join(c.Root, "files", "sandbox", "patch"); exists(p) {
		mkdirp(filepath.Join(c.Sysroot, "usr", "local", "bin"))
		run("install", "-m755", p, filepath.Join(c.Sysroot, "usr", "local", "bin", "patch"))
	}
	os.Chmod(filepath.Join(c.Sysroot, "tmp"), 0o1777)
	s.mnt = mnt
	s.log.Info("沙箱就绪：%s（源码树挂在 /__sai）", c.Sysroot)
	return nil
}

func (s *Sandbox) chrootRelease() {
	if s.mnt == "" {
		return
	}
	for _, m := range []string{"dev/pts", "dev", "sys", "proc", "__sai"} {
		run("umount", filepath.Join(s.cfg.Sysroot, m))
	}
}

// ---------- docker ----------

func (s *Sandbox) dockerPrepare() error {
	c := s.cfg
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("没有 docker 命令")
	}
	if _, err := s.docker("image", "inspect", c.DockerImage); err != nil {
		return fmt.Errorf("镜像不存在：%s（先 docker import 一个 loong64 rootfs）", c.DockerImage)
	}
	priv := []string{"--cap-add", "SYS_ADMIN", "--security-opt", "seccomp=unconfined"}
	if c.DockerPriv {
		priv = []string{"--privileged"}
	}

	name := "sai-build-run"
	// dead 容器直接删
	if out, err := s.docker("inspect", "-f", "{{.State.Status}}", name); err == nil {
		if strings.TrimSpace(out) == "dead" {
			s.docker("rm", "-f", name)
		}
	}
	// 旧容器没开 privileged：先把已装依赖 commit 成镜像，再重建，避免丢 500+ 个包
	if c.DockerPriv {
		if out, err := s.docker("inspect", "-f", "{{.HostConfig.Privileged}}", name); err == nil {
			if strings.TrimSpace(out) != "true" {
				snap := c.DockerImage + "-dep"
				s.log.Warn("已有容器未开 privileged，先 commit 保存已装依赖再重建")
				if _, err := s.docker("commit", name, snap); err == nil {
					c.DockerImage = snap
					s.log.Info("依赖快照：%s", snap)
				} else {
					s.log.Warn("commit 失败，仍按原镜像重建（已装依赖会丢）")
				}
				s.docker("rm", "-f", name)
			}
		}
	}
	if _, err := s.docker("inspect", name); err == nil {
		s.docker("start", name)
		s.cid = name
	} else {
		args := []string{"run", "-d", "--name", name}
		args = append(args, priv...)
		args = append(args, s.proxyArgs()...)
		args = append(args, "-v", c.Root+":/__sai", "-w", "/__sai",
			"--entrypoint", "/bin/sleep", c.DockerImage, "infinity")
		out, err := s.docker(args...)
		if err != nil {
			return fmt.Errorf("容器启动失败：%s", strings.TrimSpace(out))
		}
		s.cid = strings.TrimSpace(out)
	}
	if s.cid == "" {
		return fmt.Errorf("容器启动失败")
	}

	// 种子 rootfs 的 CA 目录缺 c_rehash 散列链接，curl/git 一律 SSL 报错
	if n := s.countLines("/etc/ssl/certs"); exists("/etc/ssl/certs") && n < 10 {
		if s.tarCerts() == nil {
			s.log.Info("已从宿主补齐容器 CA 证书（rootfs 缺散列链接）")
		}
	}
	// 种子里 emacs 缺 X 库，gettext 编 po-mode.elc 时 Error 127：改名让它"不存在"
	s.execSh(`for f in /usr/bin/emacs-[0-9]*; do case "$f" in *.off) ;; *) [ -e "$f" ] && mv -f "$f" "$f.off";; esac; done`)
	// 包里自带的 config.sub 补丁与 sai triplet 冲突，用降级版 patch 兜住
	if p := filepath.Join(c.Root, "files", "sandbox", "patch"); exists(p) {
		s.docker("cp", p, s.cid+":/usr/local/bin/patch")
		s.execSh("chmod 755 /usr/local/bin/patch")
	}
	// git:// 不走 HTTP 代理，统一改写
	s.execSh(`git config --global url."https://".insteadOf git://`)
	if c.Proxy != "" {
		s.log.Info("出网代理：%s", c.Proxy)
	}
	s.log.Info("docker 沙箱就绪：%s（%s，源码树挂在 /__sai）", s.cid, c.DockerImage)
	return nil
}

func (s *Sandbox) countLines(dir string) int {
	out, err := s.docker("exec", s.cid, "ls", dir)
	if err != nil {
		return 0
	}
	return len(strings.Fields(out))
}

func (s *Sandbox) tarCerts() error {
	tarCmd := exec.Command("tar", "-C", "/etc/ssl", "-cf", "-", "certs")
	pipe, err := tarCmd.StdoutPipe()
	if err != nil {
		return err
	}
	dst := exec.Command("docker", "exec", "-i", s.cid, "tar", "-C", "/etc/ssl", "-xf", "-")
	dst.Stdin = pipe
	if err := tarCmd.Start(); err != nil {
		return err
	}
	err = dst.Run()
	tarCmd.Wait()
	return err
}

func (s *Sandbox) dockerRelease() {
	if s.cid != "" {
		s.docker("stop", s.cid)
	}
}

func (s *Sandbox) execSh(script string) (string, error) {
	return s.docker("exec", s.cid, "/bin/bash", "-c", script)
}

// ---------- 工具链修补 ----------

// 自然版本比较：1.10 > 1.9，2.90.2 >= 2.88
func verGE(a, b string) bool {
	pa := strings.FieldsFunc(a, func(r rune) bool { return r == '.' || r == '-' || r == '_' })
	pb := strings.FieldsFunc(b, func(r rune) bool { return r == '.' || r == '-' || r == '_' })
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x > y
		}
	}
	return true
}

func (s *Sandbox) toolchainUpgrade() {
	c := s.cfg
	if s.cid == "" {
		return
	}
	if !c.DoTC {
		s.log.Info("跳过工具链修补（--no-tc）")
		return
	}
	tcLog := filepath.Join(c.Root, "log", "toolchain.log")
	mkdirp(filepath.Dir(tcLog))

	// setuptools：PEP 639 要 77+，但不能上 82（已移除 pkg_resources）
	v := strings.TrimSpace(s.execOut("python3", "-c", "import setuptools;print(setuptools.__version__)"))
	if v == "" || !verGE(v, "78") || verGE(v, "82") {
		s.log.Tc("setuptools %s 不在 78~81 区间（>=82 已移除 pkg_resources，老 setup.py 会挂）", orNone(v))
		if err := s.execTo(tcLog, "python3", "-m", "pip", "install", "-q", "-U",
			"--break-system-packages", "--timeout", "10", "--retries", "0",
			"pip", "setuptools>=78,<82", "wheel"); err != nil {
			s.log.Warn("setuptools 升级失败，见 %s", tcLog)
		}
	} else {
		s.log.Tc("setuptools %s 已够", v)
	}

	// meson：fontconfig 2.18 要求 >= 1.11
	v = strings.TrimSpace(s.execOut("meson", "--version"))
	if v == "" || !verGE(v, "1.11") {
		s.log.Tc("meson %s < 1.11，升级", orNone(v))
		if err := s.execTo(tcLog, "python3", "-m", "pip", "install", "-q", "-U",
			"--break-system-packages", "--timeout", "10", "--retries", "0",
			"meson>=1.11"); err != nil {
			s.log.Warn("meson 升级失败，见 %s", tcLog)
		}
		s.execSh(`grep -q "/usr/local/bin" /etc/profile || echo "export PATH=/usr/local/bin:\$PATH" >> /etc/profile`)
	} else {
		s.log.Tc("meson %s 已够", v)
	}

	// cargo：edition2024 要 1.85+，loongarch64 是 tier2，rustup 可装
	v = ""
	if out := strings.TrimSpace(s.execOut("cargo", "--version")); out != "" {
		if f := strings.Fields(out); len(f) >= 2 {
			v = f[1]
		}
	}
	if v == "" || !verGE(v, "1.85") {
		s.log.Tc("cargo %s < 1.85，用 rustup 装 stable", orNone(v))
		args := []string{}
		args = append(args, s.proxyArgs()...)
		args = append(args, "exec", s.cid, "sh", "-c",
			`curl --proto "=https" --tlsv1.2 -sSf https://sh.rustup.rs | sh -s -- -y --profile minimal --default-toolchain stable`)
		cmd := exec.Command("docker", args...)
		f, _ := os.OpenFile(tcLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		cmd.Stdout = f
		cmd.Stderr = f
		err := cmd.Run()
		if f != nil {
			f.Close()
		}
		if err == nil {
			s.execSh(`for b in cargo rustc rustup; do [ -x /root/.cargo/bin/$b ] && ln -sf /root/.cargo/bin/$b /usr/local/bin/$b; done`)
			nv := strings.TrimSpace(s.execOut("cargo", "--version"))
			s.log.Tc("cargo %s 就位", nv)
		} else {
			s.log.Warn("cargo 升级失败（rustup 或代理不可达），edition2024 的包会继续失败")
		}
	} else {
		s.log.Tc("cargo %s 已够", v)
	}
}

func orNone(v string) string {
	if v == "" {
		return "无"
	}
	return v
}

func (s *Sandbox) execOut(name string, args ...string) string {
	full := append([]string{"exec", s.cid, name}, args...)
	out, _ := s.docker(full...)
	return out
}

func (s *Sandbox) execTo(logf, name string, args ...string) error {
	full := append([]string{"exec", s.cid, name}, args...)
	cmd := exec.Command("docker", full...)
	f, err := os.OpenFile(logf, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.Stdout = f
	cmd.Stderr = f
	return cmd.Run()
}

// ---------- 单包预构建修补 ----------

func (s *Sandbox) prebuildHook(pkg string) {
	switch pkg {
	case "protobuf":
		// 容器里装着 protobuf 28.3 的头和 .so，自编译时模板签名对不上
		s.execSh(`
for d in /usr/include/google /usr/local/include/google; do
    [ -d "$d" ] && [ ! -d "$d.off" ] && mv "$d" "$d.off"
done
for f in /usr/lib*/libprotobuf*.so* /usr/lib*/libprotoc*.so*; do
    [ -e "$f" ] && [ ! -e "$f.off" ] && mv "$f" "$f.off"
done; true`)
		s.log.Hook("protobuf：已屏蔽容器内既有 protobuf 头/库，避免自编译时版本串味")
	}
}

// ---------- aclocal 预置 ----------

// xtrans 的 configure.ac 要 XTRANS_CONNECTION_FLAGS，宏在 xtrans.m4 里；
// 不种进 /usr/share/aclocal，libX11 那条链第一环就断，257 个子包全缺
func (s *Sandbox) seedAclocalM4() {
	if s.cid == "" {
		return
	}
	out, _ := s.execSh(`
mkdir -p /usr/share/aclocal
for t in /__sai/upstream/source/x/x11/src/lib/xtrans-*.tar.*; do
    [ -e "$t" ] || continue
    case "$t" in
        *.xz) tar -xJf "$t" --wildcards -O "xtrans-*/xtrans.m4" >/usr/share/aclocal/xtrans.m4 2>/dev/null ;;
        *.gz) tar -xzf "$t" --wildcards -O "xtrans-*/xtrans.m4" >/usr/share/aclocal/xtrans.m4 2>/dev/null ;;
    esac
done
if [ -s /usr/share/aclocal/xtrans.m4 ]; then echo SEEDED; else echo MISSING; fi`)
	if strings.Contains(out, "SEEDED") {
		s.log.Pkg("aclocal 已种入 xtrans.m4")
	} else {
		s.log.Warn("aclocal 未找到 xtrans.m4（xtrans 可能仍会失败）")
	}
}

// ---------- triplet 修补 ----------

// 系统里最新那份 config.sub（认得 loongarch64-slackware-linux 才算数）
func (s *Sandbox) bestConfigSub() string {
	c := s.cfg
	subs := []string{}
	if c.Sysroot != "" {
		if m, _ := filepath.Glob(filepath.Join(c.Sysroot, "usr/share/automake-*/config.sub")); len(m) > 0 {
			sort.Sort(natural(m))
			subs = append(subs, m[len(m)-1])
		}
	}
	if m, _ := filepath.Glob("/usr/share/automake-*/config.sub"); len(m) > 0 {
		sort.Sort(natural(m))
		subs = append(subs, m[len(m)-1])
	}
	if len(subs) == 0 {
		return ""
	}
	sub := subs[0]
	probe, err := exec.Command(sub, "loongarch64-slackware-linux").Output()
	if err != nil || !strings.Contains(string(probe), "loongarch64") {
		return ""
	}
	return sub
}

// 旧包的 config.sub 不认 loongarch64，用系统较新的版本覆盖
func (s *Sandbox) fixTriplets(w string) {
	sub := s.bestConfigSub()
	if sub == "" {
		return
	}
	guess := strings.Replace(sub, "config.sub", "config.guess", 1)
	if !exists(guess) {
		guess = ""
	}
	filepath.Walk(w, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		base := filepath.Base(p)
		if base == "config.sub" {
			copyFile(sub, p)
			os.Chmod(p, 0o755)
		} else if base == "config.guess" && guess != "" {
			copyFile(guess, p)
			os.Chmod(p, 0o755)
		} else if base == "configure" {
			d := filepath.Dir(p)
			if !exists(filepath.Join(d, "config.sub")) {
				copyFile(sub, filepath.Join(d, "config.sub"))
			}
		}
		return nil
	})
}

// 编译期间盯住解压出来的老 config.sub。
// tarball 里带的是十几年前的版本，不认 loongarch64-slackware-linux，
// configure 一碰就 “config.sub ... failed”。以前只能靠第二轮补，
// 这里改成源码树一落地就替换，第一轮就能过。
func (s *Sandbox) watchAux(dir string, stop <-chan struct{}) {
	sub := s.bestConfigSub()
	if sub == "" {
		return
	}
	guess := strings.Replace(sub, "config.sub", "config.guess", 1)
	if !exists(guess) {
		guess = ""
	}
	// 同一个路径换了内容（tarball 重新解压）要再检查一次，所以按 mtime+size 记
	seen := map[string]string{}
	tick := time.NewTicker(700 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
				if err != nil || info == nil || info.IsDir() || !info.Mode().IsRegular() {
					return nil
				}
				if filepath.Base(p) != "config.sub" {
					return nil
				}
				key := fmt.Sprintf("%d/%d", info.Size(), info.ModTime().UnixNano())
				if seen[p] == key {
					return nil
				}
				seen[p] = key
				if out, err := exec.Command("sh", p, "loongarch64-slackware-linux").Output(); err == nil && strings.Contains(string(out), "loongarch64") {
					return nil
				}
				copyFile(sub, p)
				os.Chmod(p, 0o755)
				if guess != "" {
					g := filepath.Join(filepath.Dir(p), "config.guess")
					if exists(g) {
						copyFile(guess, g)
						os.Chmod(g, 0o755)
					}
				}
				if s.log != nil {
					s.log.Pkg("补 config.sub：%s", strings.TrimPrefix(p, dir+"/"))
				}
				return nil
			})
		}
	}
}

// 把 tar 包一层放进 /usr/local/bin：解压完立刻修老 config.sub。
// 只靠轮询盯源码树有竞态（configure 可能先跑），tar 钩子是确定性的。
const auxTarScript = `#!/bin/sh
# SAB 补丁钩子：tar 解压完立刻修 config.sub / config.guess。
# 老 tarball 里带的是十几年前的 config.sub，不认 loongarch64-slackware-linux，
# configure 一碰就报 "config.sub loongarch64-slackware-linux failed"。
REAL=/bin/tar
SUB=${SAI_AUX_SUB:-}
GUESS=${SAI_AUX_GUESS:-}
if [ -z "$SUB" ] || [ ! -f "$SUB" ]; then
  SUB=$(ls -1 /usr/share/automake-*/config.sub 2>/dev/null | sort -V | tail -1)
fi
if [ -z "$GUESS" ] || [ ! -f "$GUESS" ]; then
  GUESS=$(ls -1 /usr/share/automake-*/config.guess 2>/dev/null | sort -V | tail -1)
fi

extract=no
case "$1" in
  *x*) extract=yes ;;
esac
for a in "$@"; do
  case "$a" in
    --extract|--get) extract=yes; break ;;
    --*) : ;;
    -*x*) extract=yes; break ;;
  esac
done

"$REAL" "$@"
rc=$?

if [ "$rc" = 0 ] && [ "$extract" = yes ] && [ -n "$SUB" ] && [ -f "$SUB" ]; then
  case "$PWD" in
    /tmp/*|*/tmp/*)
      find "$PWD" -name config.sub -type f 2>/dev/null | while read -r f; do
        if sh "$f" loongarch64-slackware-linux 2>/dev/null | grep -q loongarch64; then
          continue
        fi
        cp "$SUB" "$f" && chmod 755 "$f"
        if [ -n "$GUESS" ] && [ -f "$GUESS" ]; then
          cp "$GUESS" "$(dirname "$f")/config.guess" 2>/dev/null
        fi
        echo "[sab] 补 config.sub：$f"
      done
      ;;
  esac
fi
exit $rc
`

// 每次开跑写一遍（幂等），根里没有就放进去
func (s *Sandbox) ensureAuxTar() {
	c := s.cfg
	if c.Sysroot == "" {
		return
	}
	d := filepath.Join(c.Sysroot, "usr/local/bin")
	mkdirp(d)
	p := filepath.Join(d, "tar")
	if b, err := os.ReadFile(p); err == nil {
		if strings.Contains(string(b), "SAB 补丁钩子") {
			return
		}
	}
	if err := os.WriteFile(p, []byte(auxTarScript), 0o755); err != nil {
		s.log.Warn("tar 钩子写入失败：%v", err)
		return
	}
	os.Chmod(p, 0o755)
	s.log.Pkg("已放入 tar 钩子：%s", p)
}

// clang 按 loongarch64-unknown-linux-gnu 找 gcc 运行时，而 Slackware 的目录是
// loongarch64-slackware-linux，差一个 vendor 段，链接 crtbeginS.o / -lgcc 就都找不到。
func (s *Sandbox) ensureGccTriple() {
	c := s.cfg
	if c.Sysroot == "" {
		return
	}
	gcc := filepath.Join(c.Sysroot, "usr/lib64/gcc")
	if m, _ := filepath.Glob(filepath.Join(gcc, "loongarch64-slackware-linux")); len(m) == 0 {
		return
	}
	link := filepath.Join(gcc, "loongarch64-unknown-linux-gnu")
	if exists(link) {
		return
	}
	if err := os.Symlink("loongarch64-slackware-linux", link); err == nil {
		s.log.Pkg("gcc 三元组软链已补：%s", link)
	}
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o755)
}

// 自然排序（1.10 在 1.9 之后）
type natural []string

func (n natural) Len() int      { return len(n) }
func (n natural) Swap(i, j int) { n[i], n[j] = n[j], n[i] }
func (n natural) Less(i, j int) bool {
	return !verGE(filepath.Base(n[i]), filepath.Base(n[j]))
}

// ---------- 产物 ----------

func (c *Config) renamePkgArch(log *Logger) {
	files, _ := filepath.Glob(filepath.Join(c.Out, "*-"+c.ArchOverride+"-*.txz"))
	for _, f := range files {
		nf := strings.Replace(f, "-"+c.ArchOverride+"-", "-"+c.PkgArch+"-", 1)
		os.Rename(f, nf)
	}
	if len(files) > 0 {
		log.Pkg("包名架构后缀统一为 %s（%d 个）", c.PkgArch, len(files))
	}
}

// 产物清单：out/.artifacts/<pkg> 记录上一次成功产出的文件名
func (c *Config) artifactsOK(pkg string) bool {
	f := filepath.Join(c.ArtDir, pkg)
	b, err := os.ReadFile(f)
	if err != nil || len(strings.TrimSpace(string(b))) == 0 {
		// 没有清单（历史状态）：用包名前缀近似
		m, _ := filepath.Glob(filepath.Join(c.Out, pkg+"-[0-9]*.txz"))
		return len(m) > 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !exists(filepath.Join(c.Out, line)) {
			return false
		}
	}
	return true
}

func (c *Config) saveArtifacts(pkg string, names []string) {
	if len(names) == 0 {
		return
	}
	mkdirp(c.ArtDir)
	os.WriteFile(filepath.Join(c.ArtDir, pkg), []byte(strings.Join(names, "\n")+"\n"), 0o644)
}

// ---------- 已装包 ----------

func (s *Sandbox) installedBase() []string {
	var out string
	switch {
	case s.cid != "":
		out, _ = s.docker("exec", s.cid, "ls", "/var/log/packages")
	case s.cfg.Sysroot != "":
		// 新版 pkgtools 把库放在 var/lib/pkgtools/packages，var/log/packages 只是个软链，
		// 有的根里软链没建、有的指向空目录——两边都试，取条目多的那份。
		best := []os.DirEntry(nil)
		for _, rel := range []string{"var/lib/pkgtools/packages", "var/log/packages"} {
			if ents, err := os.ReadDir(filepath.Join(s.cfg.Sysroot, rel)); err == nil && len(ents) > len(best) {
				best = ents
			}
		}
		ents := best
		var b strings.Builder
		for _, e := range ents {
			b.WriteString(e.Name() + "\n")
		}
		out = b.String()
	}
	var list []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l != "" {
			list = append(list, l+".txz")
		}
	}
	sort.Strings(list)
	return list
}

// 基础包不许覆盖：glibc/gcc 是被反复踩过的坑
func basePkgSkip(name string) bool {
	base := strings.SplitN(name, "-", 2)[0]
	switch base {
	case "glibc", "gcc", "binutils", "make", "bash", "sysvinit", "elogind":
		return true
	}
	return strings.HasPrefix(name, "aaa_") || strings.HasPrefix(name, "kernel-") || strings.HasPrefix(name, "linux-")
}
