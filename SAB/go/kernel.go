package main

import (
	"bufio"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

//go:generate sh -c "rm -rf kerneldata/oldworld && mkdir -p kerneldata/oldworld && cp ../../patches/linux/*.patch kerneldata/oldworld/"
//go:embed kerneldata/oldworld/*.patch kerneldata/config-loongarch64
var kernelAssets embed.FS

// ---------- --kernel：linux-loongson + 旧世界补丁 → Slackware 标准包 ----------
//
// 源码默认从陈华才 linux-loongson 的 loongarch-next 分支拉 gitiles archive；
// 每次先查上游最新提交，与 work/kernel/linux-next.rev 比对，有更新就重下归档并刷新源码树，
// 离线检查失败时沿用已有源码树；--kernel-src 指定源码树时跳过更新检查。
// 叠加 AOSC 旧世界补丁（0368/0375/0376）及内建适配补丁 0377 后编译，
// 产出 kernel-generic-<ver>-<arch>-<build>.txz：
//   /boot/vmlinuz-<ver> + vmlinuz / vmlinuz-generic 软链（旧世界 syscall 内建）
//   /boot/System.map-<ver>、/boot/config-<ver> 及对应软链
//   /lib/modules/<ver>/ 完整模块树
//   install/slack-desc、install/doinst.sh
// 打完自动放进 out/repo（可用 --makerepo 单独刷新）。
//
// 用法：
//   ./sab --kernel
//   ./sab --kernel --kernel-src /path/to/linux-next
//   ./sab --kernel --kernel-config /path/to/config --kernel-build 2

const kernelDefaultURL = "https://kernel.googlesource.com/pub/scm/linux/kernel/git/chenhuacai/linux-loongson/+archive/loongarch-next.tar.gz"

func (a *App) runKernel() int {
	c := a.cfg
	jobs := c.Jobs
	if jobs <= 0 {
		jobs = runtime.NumCPU()
	}
	a.log.Info("kernel：准备 linux-loongson 源码（loongarch-next）")
	src, err := a.ensureKernelSource()
	if err != nil {
		a.log.Err("kernel：%v", err)
		return 1
	}
	a.log.Info("kernel：源码树 %s", src)

	if err := a.applyKernelPatches(src); err != nil {
		a.log.Err("kernel：%v", err)
		return 1
	}
	if err := a.prepareKernelConfig(src); err != nil {
		a.log.Err("kernel：%v", err)
		return 1
	}
	version, release, err := kernelMakeVersion(src)
	if err != nil {
		a.log.Err("kernel：%v", err)
		return 1
	}
	a.log.Info("kernel：版本 %s（内核 release：%s）", version, release)

	if err := a.runMakeInKernel(src, jobs, nil, ""); err != nil {
		a.log.Err("kernel：make 失败：%v", err)
		return 1
	}
	if err := a.runMakeInKernel(src, jobs, nil, "modules"); err != nil {
		a.log.Err("kernel：make modules 失败：%v", err)
		return 1
	}

	stage := filepath.Join(c.Work, "kernel", "package-kernel-generic")
	os.RemoveAll(stage)
	mkdirp(stage)
	if err := a.runMakeInKernel(src, jobs, []string{"INSTALL_MOD_PATH=" + stage, "INSTALL_MOD_STRIP=1"}, "modules_install"); err != nil {
		a.log.Err("kernel：安装模块失败：%v", err)
		return 1
	}
	modDir := filepath.Join(stage, "lib", "modules", release)
	for _, sl := range []string{"build", "source"} {
		os.Remove(filepath.Join(modDir, sl))
	}
	if _, err := os.Stat(filepath.Join(modDir, "modules.dep")); err != nil {
		if dep, lookErr := exec.LookPath("depmod"); lookErr == nil {
			cmd := exec.Command(dep, "-b", stage, "-a", release)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				a.log.Warn("kernel：depmod 失败：%v", err)
			}
		} else {
			a.log.Warn("kernel：找不到 depmod，modules.dep 可能缺失")
		}
	}

	img := ""
	for _, cand := range []string{
		"arch/loongarch/boot/vmlinuz.efi",
		"arch/loongarch/boot/vmlinuz",
		"arch/loongarch/boot/Image",
	} {
		if fi, err := os.Stat(filepath.Join(src, cand)); err == nil && fi.Size() > 0 {
			img = filepath.Join(src, cand)
			break
		}
	}
	if img == "" {
		a.log.Err("kernel：源码树里找不到可启动内核镜像（vmlinuz.efi / vmlinuz / Image）")
		return 1
	}
	bootDir := filepath.Join(stage, "boot")
	mkdirp(bootDir)
	arch := c.PkgArch
	if arch == "" {
		arch = "loong64"
	}
	imgName := "vmlinuz-generic-" + release
	cfgName := "config-" + release + "." + arch
	if err := copyFileMode(img, filepath.Join(bootDir, imgName), 0o755); err != nil {
		a.log.Err("kernel：复制内核镜像失败：%v", err)
		return 1
	}
	if err := copyFileMode(filepath.Join(src, "System.map"), filepath.Join(bootDir, "System.map-"+release), 0o644); err != nil {
		a.log.Err("kernel：复制 System.map 失败：%v", err)
		return 1
	}
	if err := copyFileMode(filepath.Join(src, ".config"), filepath.Join(bootDir, cfgName), 0o644); err != nil {
		a.log.Err("kernel：复制 config 失败：%v", err)
		return 1
	}

	inst := filepath.Join(stage, "install")
	mkdirp(inst)
	desc := `# HOW TO EDIT THIS FILE:
# The "handy ruler" below makes it easier to edit a package description. Line
# up the first '|' above the ':' following the base package name, and the '|'
# on the right side marks the last column you can put a character in. You must
# make exactly 11 lines for the formatting to be correct. It's also
# customary to leave one space after the ':'.

              |-----handy-ruler------------------------------------------------------|
kernel-generic: kernel-generic (Linux kernel + modules from linux-loongson)
kernel-generic:
kernel-generic: Linux kernel built from Chen Huacai's linux-loongson
kernel-generic: loongarch-next branch with AOSC oldworld firmware patches
kernel-generic: (0368/0375/0376 + 0377) and built-in oldworld syscalls.
kernel-generic:
kernel-generic: This package includes the kernel image, config, System.map and
kernel-generic: the complete loadable module tree.
kernel-generic:
kernel-generic:
kernel-generic:
`
	if err := os.WriteFile(filepath.Join(inst, "slack-desc"), []byte(desc), 0o644); err != nil {
		a.log.Err("kernel：写 slack-desc 失败：%v", err)
		return 1
	}
	doinst := fmt.Sprintf(`( cd boot ; rm -rf System.map )
( cd boot ; ln -sf System.map-%s System.map )
( cd boot ; rm -rf config )
( cd boot ; ln -sf %s config )
( cd boot ; rm -rf vmlinuz )
( cd boot ; ln -sf %s vmlinuz )
( cd boot ; rm -rf vmlinuz-generic )
( cd boot ; ln -sf %s vmlinuz-generic )
( cd lib/modules/%s ; rm -rf build )
( cd lib/modules/%s ; ln -sf /usr/src/linux-%s build )
`, release, cfgName, imgName, imgName, release, release, release)
	if err := os.WriteFile(filepath.Join(inst, "doinst.sh"), []byte(doinst), 0o644); err != nil {
		a.log.Err("kernel：写 doinst.sh 失败：%v", err)
		return 1
	}

	pkgVer := strings.ReplaceAll(release, "-", "_")
	build := c.KernelBuild
	if build == "" {
		build = "1"
	}
	base := fmt.Sprintf("kernel-generic-%s-%s-%s.txz", pkgVer, arch, build)
	mkdirp(c.Out)
	out := filepath.Join(c.Out, base)
	part := out + ".part"
	os.Remove(part)
	if err := tarKernelPkg(stage, part); err != nil {
		a.log.Err("kernel：打包失败：%v", err)
		return 1
	}
	if err := os.Rename(part, out); err != nil {
		a.log.Err("kernel：落盘失败：%v", err)
		return 1
	}
	if fi, err := os.Stat(out); err == nil {
		a.log.Info("kernel：产出 %s（%d 字节）", out, fi.Size())
	}
	a.st.Set("kernel-generic", "OK")
	if removed := a.pruneOldKernelPackages(base); len(removed) > 0 {
		a.log.Info("kernel：清理旧内核包 %s（保留 6.6 系列）", strings.Join(removed, ", "))
	}
	c.saveArtifacts("kernel-generic", []string{base})

	a.log.Info("kernel：刷新包仓库")
	if rc := a.runMakeRepo(); rc != 0 {
		return rc
	}
	a.log.Result("kernel", "OK", 0)
	return 0
}

func (a *App) ensureKernelSource() (string, error) {
	c := a.cfg
	if c.KernelSrc != "" {
		src, err := filepath.Abs(c.KernelSrc)
		if err != nil {
			return "", err
		}
		if !kernelSourceReady(src) {
			return "", fmt.Errorf("%s 不是可用的内核源码树", src)
		}
		return src, nil
	}
	dir := filepath.Join(c.Work, "kernel")
	mkdirp(dir)
	src := filepath.Join(dir, "linux-next")
	archive := filepath.Join(dir, "linux-next.tar.gz")
	revFile := filepath.Join(dir, "linux-next.rev")
	url := c.KernelURL
	if url == "" {
		url = kernelDefaultURL
	}
	oldRev := ""
	if b, err := os.ReadFile(revFile); err == nil {
		oldRev = strings.TrimSpace(string(b))
	}

	latest, checkErr := a.kernelUpstreamCommit(url)
	if checkErr != nil {
		a.log.Warn("kernel：检查上游更新失败（%v），沿用已有缓存", checkErr)
		if kernelSourceReady(src) {
			a.log.Info("kernel：沿用已有源码树 %s", src)
			return src, nil
		}
	} else if kernelSourceReady(src) && oldRev == latest {
		a.log.Info("kernel：命中已有源码树 %s（上游 %s）", src, shortRev(latest))
		return src, nil
	} else if oldRev == "" {
		a.log.Pkg("kernel：上游最新 %s，刷新源码树", shortRev(latest))
	} else if oldRev != latest {
		a.log.Pkg("kernel：上游更新 %s -> %s，刷新源码树", shortRev(oldRev), shortRev(latest))
	}

	part := archive + ".part"
	needDownload := true
	if latest != "" && oldRev == latest && kernelArchiveOK(archive) {
		a.log.Info("kernel：命中源码缓存 %s（上游 %s）", archive, shortRev(latest))
		needDownload = false
	}
	if needDownload {
		_ = os.Remove(part)
		a.log.Pkg("kernel：下载 %s", url)
		cmd := exec.Command("curl", "-fL", "--retry", "5", "--retry-delay", "3",
			"--connect-timeout", "20", "--speed-limit", "1024", "--speed-time", "120",
			"-o", part, url)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Env = a.kernelCurlEnv()
		if err := cmd.Run(); err != nil {
			_ = os.Remove(part)
			return "", fmt.Errorf("下载内核源码失败：%w", err)
		}
		if !kernelArchiveOK(part) {
			_ = os.Remove(part)
			return "", fmt.Errorf("下载完成但归档校验失败：%s", part)
		}
		if err := os.Rename(part, archive); err != nil {
			return "", err
		}
	} else if !kernelArchiveOK(archive) {
		return "", fmt.Errorf("源码缓存损坏：%s", archive)
	}

	tmp := filepath.Join(dir, ".linux-next.extract")
	os.RemoveAll(tmp)
	mkdirp(tmp)
	a.log.Pkg("kernel：解压源码")
	cmd := exec.Command("tar", "--touch", "-xzf", archive, "-C", tmp)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		os.RemoveAll(tmp)
		return "", fmt.Errorf("解压源码失败：%w", err)
	}
	if !kernelSourceReady(tmp) {
		os.RemoveAll(tmp)
		return "", fmt.Errorf("解压后的目录不是内核源码树")
	}
	os.RemoveAll(src)
	if err := os.Rename(tmp, src); err != nil {
		return "", err
	}
	if latest != "" {
		if err := os.WriteFile(revFile, []byte(latest+"\n"), 0o644); err != nil {
			return "", err
		}
	}
	return src, nil
}

func shortRev(rev string) string {
	if len(rev) > 10 {
		return rev[:10]
	}
	return rev
}

func (a *App) kernelCurlEnv() []string {
	env := os.Environ()
	if a.cfg.Proxy != "" {
		env = append(env, "http_proxy="+a.cfg.Proxy, "https_proxy="+a.cfg.Proxy)
	}
	return env
}

func deriveKernelLogURL(archiveURL string) string {
	const marker = "/+archive/"
	i := strings.Index(archiveURL, marker)
	if i < 0 {
		return ""
	}
	base := archiveURL[:i]
	ref := archiveURL[i+len(marker):]
	for _, suffix := range []string{".tar.gz", ".tar.xz", ".tar"} {
		ref = strings.TrimSuffix(ref, suffix)
	}
	ref = strings.TrimSuffix(ref, "/")
	if ref == "" {
		return ""
	}
	return base + "/+log/" + ref + "?format=JSON&n=1"
}

func (a *App) kernelUpstreamCommit(archiveURL string) (string, error) {
	api := deriveKernelLogURL(archiveURL)
	if api == "" {
		return "", fmt.Errorf("无法从地址推导上游提交接口：%s", archiveURL)
	}
	cmd := exec.Command("curl", "-fsSL", "--retry", "3", "--retry-delay", "2",
		"--connect-timeout", "10", "--max-time", "25", api)
	cmd.Env = a.kernelCurlEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	body := string(out)
	if i := strings.Index(body, "{"); i >= 0 {
		body = body[i:]
	}
	var info struct {
		Log []struct {
			Commit string `json:"commit"`
		} `json:"log"`
	}
	if err := json.Unmarshal([]byte(body), &info); err != nil {
		return "", err
	}
	if len(info.Log) == 0 || info.Log[0].Commit == "" {
		return "", fmt.Errorf("上游提交接口没有返回 commit")
	}
	return info.Log[0].Commit, nil
}

func kernelPkgVersion(name string) string {
	const prefix = "kernel-generic-"
	base := filepath.Base(name)
	if !strings.HasPrefix(base, prefix) || !strings.HasSuffix(base, ".txz") {
		return ""
	}
	rest := strings.TrimSuffix(strings.TrimPrefix(base, prefix), ".txz")
	i := strings.LastIndex(rest, "-")
	if i < 0 {
		return ""
	}
	rest = rest[:i]
	i = strings.LastIndex(rest, "-")
	if i < 0 {
		return ""
	}
	return rest[:i]
}

func keepLegacyKernelSeries(ver string) bool {
	return ver == "6.6" || strings.HasPrefix(ver, "6.6.") || strings.HasPrefix(ver, "6.6_")
}

func (a *App) pruneOldKernelPackages(current string) []string {
	c := a.cfg
	repoOut := c.RepoOut
	if repoOut == "" {
		repoOut = filepath.Join(c.Root, "out", "repo")
	}
	sub := c.RepoSub
	if sub == "" {
		sub = "slackware64"
	}
	var removed []string
	for _, dir := range []string{c.Out, filepath.Join(repoOut, sub, "a")} {
		files, _ := filepath.Glob(filepath.Join(dir, "kernel-generic-*.txz"))
		for _, f := range files {
			base := filepath.Base(f)
			if base == current {
				continue
			}
			ver := kernelPkgVersion(base)
			if ver == "" || keepLegacyKernelSeries(ver) {
				continue
			}
			if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
				a.log.Warn("kernel：删除旧包失败 %s：%v", f, err)
				continue
			}
			removed = append(removed, base)
		}
	}
	sort.Strings(removed)
	seen := map[string]bool{}
	uniq := removed[:0]
	for _, n := range removed {
		if !seen[n] {
			seen[n] = true
			uniq = append(uniq, n)
		}
	}
	return uniq
}

func kernelSourceReady(dir string) bool {
	if fi, err := os.Stat(filepath.Join(dir, "Makefile")); err != nil || fi.IsDir() {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "arch", "loongarch"))
	return err == nil
}

func kernelArchiveOK(file string) bool {
	fi, err := os.Stat(file)
	if err != nil || fi.Size() < 1<<20 {
		return false
	}
	cmd := exec.Command("tar", "-tzf", file)
	cmd.Stdout, cmd.Stderr = nil, nil
	return cmd.Run() == nil
}

func (a *App) applyKernelPatches(src string) error {
	patDir := filepath.Join(a.cfg.Work, "kernel", "patches")
	os.RemoveAll(patDir)
	mkdirp(patDir)
	names, err := fs.Glob(kernelAssets, "kerneldata/oldworld/*.patch")
	if err != nil {
		return err
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		data, err := kernelAssets.ReadFile(name)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\n", filepath.Base(name))
		h.Write(data)
	}
	stamp := filepath.Join(src, ".sab-oldworld-patches")
	want := fmt.Sprintf("%x", h.Sum(nil))
	if b, err := os.ReadFile(stamp); err == nil && strings.TrimSpace(string(b)) == want {
		a.log.Info("kernel：旧世界补丁集已应用，跳过")
		return nil
	}
	for _, name := range names {
		data, err := kernelAssets.ReadFile(name)
		if err != nil {
			return err
		}
		p := filepath.Join(patDir, filepath.Base(name))
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return err
		}
		if exec.Command("patch", "-p1", "-R", "--dry-run", "-s", "-d", src, "-i", p).Run() == nil {
			a.log.Info("kernel：补丁已应用，跳过 %s", filepath.Base(p))
			continue
		}
		if err := exec.Command("patch", "-p1", "--dry-run", "-s", "-d", src, "-i", p).Run(); err != nil {
			return fmt.Errorf("补丁无法应用到源码树：%s", filepath.Base(p))
		}
		a.log.Pkg("kernel：应用补丁 %s", filepath.Base(p))
		cmd := exec.Command("patch", "-p1", "--no-backup-if-mismatch", "-d", src, "-i", p)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("应用补丁失败：%s：%w", filepath.Base(p), err)
		}
	}
	if err := os.WriteFile(stamp, []byte(want+"\n"), 0o644); err != nil {
		return err
	}
	return nil
}

func (a *App) prepareKernelConfig(src string) error {
	c := a.cfg
	var data []byte
	var err error
	if c.KernelConfig != "" {
		data, err = os.ReadFile(c.KernelConfig)
		if err != nil {
			return fmt.Errorf("读取自定义配置失败：%w", err)
		}
	} else {
		data, err = kernelAssets.ReadFile("kerneldata/config-loongarch64")
		if err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(src, ".config"), data, 0o644); err != nil {
		return err
	}
	if err := a.runMakeInKernel(src, 0, nil, "olddefconfig"); err != nil {
		return err
	}
	scriptsConfig := filepath.Join(src, "scripts", "config")
	if fi, err := os.Stat(scriptsConfig); err == nil && !fi.IsDir() {
		cmd := exec.Command(scriptsConfig, "--enable", "LOONGARCH_OW_SYSCALL")
		cmd.Dir = src
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("开启 LOONGARCH_OW_SYSCALL 失败：%w", err)
		}
		if err := a.runMakeInKernel(src, 0, nil, "olddefconfig"); err != nil {
			return err
		}
	}
	cfg, err := os.ReadFile(filepath.Join(src, ".config"))
	if err != nil {
		return err
	}
	if !strings.Contains(string(cfg), "CONFIG_LOONGARCH_OW_SYSCALL=y") {
		return fmt.Errorf("配置未启用 CONFIG_LOONGARCH_OW_SYSCALL=y")
	}
	return nil
}

func kernelMakeVersion(src string) (version, release string, err error) {
	f, err := os.Open(filepath.Join(src, "Makefile"))
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	vals := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "VERSION =") || strings.HasPrefix(line, "PATCHLEVEL =") ||
			strings.HasPrefix(line, "SUBLEVEL =") || strings.HasPrefix(line, "EXTRAVERSION =") {
			parts := strings.SplitN(line, "=", 2)
			if len(parts) == 2 {
				vals[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
			}
		}
	}
	if vals["VERSION"] == "" {
		return "", "", fmt.Errorf("Makefile 里读不到 VERSION")
	}
	version = vals["VERSION"] + "." + vals["PATCHLEVEL"] + "." + vals["SUBLEVEL"] + vals["EXTRAVERSION"]
	local := ""
	if cfg, err := os.ReadFile(filepath.Join(src, ".config")); err == nil {
		for _, line := range strings.Split(string(cfg), "\n") {
			if strings.HasPrefix(line, "CONFIG_LOCALVERSION=") {
				local = strings.Trim(strings.TrimPrefix(line, "CONFIG_LOCALVERSION="), "\"")
				break
			}
		}
	}
	return version, version + local, nil
}

func (a *App) runMakeInKernel(src string, jobs int, extraEnv []string, target string) error {
	args := []string{"-C", src}
	if jobs > 0 {
		args = append(args, fmt.Sprintf("-j%d", jobs))
	}
	if target != "" {
		args = append(args, target)
	}
	cmd := exec.Command("make", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), extraEnv...)
	return cmd.Run()
}

func tarKernelPkg(stage, out string) error {
	args := []string{"--format=gnu", "-C", stage, "-I", "xz -T0 -6", "-cf", out, "."}
	if os.Geteuid() == 0 {
		args = append([]string{"--owner=0", "--group=0", "--numeric-owner"}, args...)
	}
	cmd := exec.Command("tar", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func copyFileMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := out.ReadFrom(in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}
