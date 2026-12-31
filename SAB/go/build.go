package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type App struct {
	cfg *Config
	log *Logger
	st  *State
	sbx *Sandbox
	db  *DepDB
	mu  sync.Mutex
}

type Pkg struct {
	Name  string
	Group string
	Dir   string
}

// ---------- 清单 ----------

func (a *App) scanPackages() []Pkg {
	var out []Pkg
	for _, g := range a.cfg.PkgGroups {
		dir := filepath.Join(a.cfg.Src, g)
		for _, d := range listPkgDirs(dir) {
			name := filepath.Base(d)
			if len(a.cfg.AddPkgs) > 0 {
				if !a.cfg.AddPkgs[name] {
					continue
				}
			} else if a.cfg.OnlyPkg != "" && name != a.cfg.OnlyPkg {
				continue
			}
			out = append(out, Pkg{Name: name, Group: g, Dir: d})
		}
	}
	return out
}

// ---------- 同步 ----------

func (a *App) syncTree() error {
	return a.syncGroups(a.cfg.PkgGroups)
}

// syncGroups 只同步指定的组：整树 rsync 一轮要四十多分钟，
// 缺一两个组时没必要陪跑全部。
func (a *App) syncGroups(groups []string) error {
	c := a.cfg
	if c.RsyncBase == "" {
		return fmt.Errorf("build.conf 里缺 RSYNC_BASE")
	}
	for _, g := range groups {
		a.log.Sync("%s <- %s/%s/", g, c.RsyncBase, g)
		tmp := filepath.Join(c.Root, "log", ".rsync."+g)
		cmd := exec.Command("rsync", "-a", "--delete", "--timeout=120",
			c.RsyncBase+"/"+g+"/", filepath.Join(c.Src, g)+"/")
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err == nil {
			cmd.Stdout = f
			cmd.Stderr = f
		}
		err = cmd.Run()
		if f != nil {
			f.Close()
		}
		body, _ := os.ReadFile(tmp)
		if err != nil {
			// 上游本来就没有这个组（k 被拆成 k612/k73）：跳过，不当中断
			if strings.Contains(string(body), "change_dir") && strings.Contains(string(body), "failed") {
				a.log.Warn("%s 在上游不存在，跳过", g)
				os.Remove(tmp)
				continue
			}
			appendFile(a.cfg.LogFile, string(body))
			os.Remove(tmp)
			return fmt.Errorf("同步失败：%s", g)
		}
		n := len(listPkgDirs(filepath.Join(c.Src, g)))
		a.log.Sync("%s ok %d 个包", g, n)
		appendFile(a.cfg.LogFile, string(body))
		os.Remove(tmp)
	}
	return nil
}

func appendFile(path, s string) {
	if s == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	f.WriteString(s)
	f.Close()
}

// ---------- 日志哨兵 ----------

// SlackBuild 常把子构建失败吞掉：rc=0 但日志里早就报了致命错误（x11 是典型）
func logHasFatal(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	s := string(b)
	for _, pat := range []string{
		"configure: error:",
		"configure.ac:",
		"No targets specified and no makefile found",
	} {
		if strings.Contains(s, pat) {
			if pat == "configure.ac:" {
				// 只认宏错误，避免 autoconf 的正常输出误判
				if strings.Contains(s, "undefined or overquoted macro") || strings.Contains(s, "possibly undefined macro") {
					return true
				}
				continue
			}
			return true
		}
	}
	// *** [xxx] Error N
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "*** [") && strings.Contains(line, "] Error ") {
			return true
		}
	}
	return false
}

// 数一下有几处子构建报错（多子包包体收下时要报给人看）
func countFatal(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	s := string(b)
	n := strings.Count(s, "configure: error:")
	n += strings.Count(s, "No targets specified and no makefile found")
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "*** [") && strings.Contains(t, "] Error ") {
			n++
		}
	}
	return n
}

// ---------- modularize 核对 ----------

func (a *App) modularMissing(pkg, dir string) bool {
	mod := filepath.Join(dir, "modularize")
	b, err := os.ReadFile(mod)
	if err != nil {
		return false
	}
	var miss []string
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		n++
		m, _ := filepath.Glob(filepath.Join(a.cfg.Out, name+"-[0-9]*.txz"))
		if len(m) == 0 {
			miss = append(miss, name)
		}
	}
	if len(miss) > 0 {
		out := filepath.Join(a.cfg.Root, "out", pkg+"-missing.txt")
		os.WriteFile(out, []byte(fmt.Sprintf("%s 共 %d 个子包，缺 %d 个: %s\n",
			pkg, n, len(miss), strings.Join(miss, " "))), 0o644)
		a.log.Warn("%s 缺子包产物，清单见 out/%s-missing.txt", pkg, pkg)
		return true
	}
	return false
}

// ---------- 编好一个装一个 ----------

// installPkgOne 装一个 txz 进构建根。
// glibc 主包例外：installpkg 是 shell 脚本，装 glibc 时 loader/libc 被替换，
// 脚本自己下一条命令就 exec 失败，装到一半退出——旧 loader 被删、新文件没落地，
// 构建根直接变成一句 /bin/sh 都跑不起来。所以 glibc 主包用容器内 tar 直接解，
// 解完用新 loader 验一次，失败立刻报出来。
// purgeStaleInRoot：装某个包之前，先清掉宿主灌进来的同名旧树。
// perl 是典型：宿主带进来 /usr/lib64/perl5 的 5.40 树和它的 CORE/libperl.so，
// 新 perl 5.44 装进去只覆盖了一部分，于是 texinfo 拿 5.44 的头去链 5.40 的库，
// 直接 undefined reference to `Perl_newSVsv_flags_NN'。
func (a *App) purgeStaleInRoot(name string) {
	root := a.cfg.Sysroot
	if root == "" || !strings.HasPrefix(name, "perl-") {
		return
	}
	for _, p := range []string{
		"usr/lib64/perl5", "usr/share/perl5", "usr/lib64/perl5/vendor_perl",
	} {
		d := filepath.Join(root, p)
		if isDir(d) {
			os.RemoveAll(d)
			a.log.Info("清掉宿主旧 perl 树：%s", p)
		}
	}
	for _, g := range []string{"lib64/libperl.so*", "usr/lib64/libperl.so*"} {
		m, _ := filepath.Glob(filepath.Join(root, g))
		for _, f := range m {
			os.Remove(f)
		}
	}
}

func (a *App) installPkgOne(one, logf string) error {
	c := a.cfg
	if c.DoChroot && c.Sysroot != "" {
		a.purgeStaleInRoot(one)
	}
	if isGlibcOptional(one) {
		a.log.Info("%s 自举用不到，跳过安装", one)
		return nil
	}
	if isGlibcCore(one) {
		if a.sbx.cid != "" {
			return a.installGlibcRaw(one, logf)
		}
		if c.DoChroot && c.Sysroot != "" {
			return a.installGlibcRawChroot(one, logf)
		}
		a.log.Warn("%s 既没容器也没 chroot 根，跳过", one)
		return nil
	}
	cmd := a.pkgInstallCmd(one)
	if cmd == nil {
		return nil
	}
	if err := runToLog(cmd, logf); err != nil {
		return err
	}
	// 包里的动态库刚落地，必须刷新构建根的 ld.so.cache；
	// 否则新装的库（如 vulkan-sdk 的 libglslang.so.16）找不到，后续配置/链接随机失败。
	if lc := a.ldconfigCmd(); lc != nil {
		return runToLog(lc, logf)
	}
	return nil
}

// ldconfigCmd 生成刷新构建根动态库缓存的命令。
func (a *App) ldconfigCmd() *exec.Cmd {
	c := a.cfg
	switch {
	case a.sbx.cid != "":
		return exec.Command("docker", "exec", a.sbx.cid, "/sbin/ldconfig")
	case c.DoChroot:
		return exec.Command("chroot", c.Sysroot, "/sbin/ldconfig")
	case c.Sysroot != "":
		return exec.Command("/sbin/ldconfig", "-r", c.Sysroot)
	}
	return nil
}

// pkgInstallCmd 生成安装/升级命令。
// 不能用 installpkg：Slackware 的 installpkg 遇到同名旧包会拒绝或跳过，
// 于是 needInstall 判定“版本不一致要装”后仍然装不进去，旧版本一直留在根里。
// upgradepkg --install-new 负责首次安装，--reinstall 允许同版本重装，
// 从而让按需安装真正把旧依赖升级到 out/packages 里的新产物。
func (a *App) pkgInstallCmd(one string) *exec.Cmd {
	c := a.cfg
	switch {
	case a.sbx.cid != "":
		if err := installRunner(c.Root); err != nil {
			a.log.Warn("%s：装包前把执行入口放进容器失败：%v", one, err)
			return nil
		}
		return exec.Command("docker", "exec", a.sbx.cid, "/__sai/bin/sab",
			"--upgradepkg", "/__sai/out/packages/"+one)
	case c.DoChroot:
		if err := installRunner(c.Sysroot); err != nil {
			a.log.Warn("%s：装包前把执行入口放进根失败：%v", one, err)
			return nil
		}
		return exec.Command("chroot", c.Sysroot, "/bin/sab",
			"--upgradepkg", "/__sai/out/packages/"+one)
	case c.Sysroot != "":
		exe, err := os.Executable()
		if err != nil {
			return nil
		}
		return exec.Command(exe, "--upgradepkg", "--root", c.Sysroot,
			filepath.Join(c.Out, one))
	}
	return nil
}

// isGlibcCore 判定是否需要走 raw 装的 glibc 包。
// 只认主包：aaa_glibc-solibs、glibc-i18n、glibc-profile 都不装——
// solibs 是给从旧 glibc 原地升级拆出来的 libcrypt，i18n/profile 自举用不到；
// zoneinfo 是纯数据，随便 installpkg。
// isGlibcOptional glibc-i18n 是语言数据、glibc-profile 是性能剖析库，自举不需要
func isGlibcOptional(one string) bool {
	n := strings.ToLower(one)
	return strings.HasPrefix(n, "glibc-i18n") || strings.HasPrefix(n, "glibc-profile")
}

func isGlibcCore(one string) bool {
	n := strings.ToLower(one)
	if strings.Contains(n, "zoneinfo") || strings.Contains(n, "solibs") ||
		strings.Contains(n, "i18n") || strings.Contains(n, "profile") {
		return false
	}
	return strings.HasPrefix(n, "glibc-")
}

func (a *App) installGlibcRaw(one, logf string) error {
	cid := a.sbx.cid
	// tar 进程起来时旧 loader 还在，解包只写文件，不触发 exec 自己
	cmd := exec.Command("docker", "exec", cid, "tar", "-xJf",
		"/__sai/out/packages/"+one, "-C", "/")
	if err := runToLog(cmd, logf); err != nil {
		return fmt.Errorf("解包 %s 失败：%v", one, err)
	}
	// 新 loader 是否真的能跑，跑一下才知道，别留个坏根继续往下走
	cmd = exec.Command("docker", "exec", cid, "/lib64/ld-linux-loongarch-lp64d.so.1",
		"--library-path", "/lib64:/usr/lib64", "/bin/true")
	if err := runToLog(cmd, logf); err != nil {
		return fmt.Errorf("新 loader 无法执行 /bin/true：%v", err)
	}
	// 收尾 ldconfig，用新 loader 显式带起
	exec.Command("docker", "exec", cid, "/lib64/ld-linux-loongarch-lp64d.so.1",
		"--library-path", "/lib64:/usr/lib64", "/sbin/ldconfig").Run()
	// raw 解包不写包记录，这里补一条，否则回读容器状态永远看不到这台 glibc
	base := strings.TrimSuffix(filepath.Base(one), ".txz")
	if err := a.writePkgRecordDocker(cid, base, logf); err != nil {
		return fmt.Errorf("写包记录 %s 失败：%v", base, err)
	}
	return nil
}

// installGlibcRawChroot：chroot 模式下的 glibc 换根。
// tar 进程在宿主跑（宿主 loader 还有效），只往 rootfs 写文件，不触发根内任何 exec，
// 写完再用根里自己的 loader 起 /bin/sh 验证——这就是换根。
func (a *App) installGlibcRawChroot(one, logf string) error {
	root := a.cfg.Sysroot
	cmd := exec.Command("tar", "-xJf", filepath.Join(a.cfg.Out, one), "-C", root)
	if err := runToLog(cmd, logf); err != nil {
		return fmt.Errorf("解包 %s 到 %s 失败：%v", one, root, err)
	}
	full := exec.Command("chroot", root, chrootLoader,
		"--library-path", "/lib64:/usr/lib64", "/bin/true")
	if err := runToLog(full, logf); err != nil {
		return fmt.Errorf("新 loader 无法执行 /bin/true：%v", err)
	}
	exec.Command("chroot", root, chrootLoader,
		"--library-path", "/lib64:/usr/lib64", "/sbin/ldconfig").Run()
	base := strings.TrimSuffix(filepath.Base(one), ".txz")
	pdir := filepath.Join(root, "var", "log", "packages")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(pdir, base), []byte("PACKAGE NAME:  "+base+"\n"), 0o644); err != nil {
		return fmt.Errorf("写包记录 %s 失败：%v", base, err)
	}
	return nil
}

func runToLog(cmd *exec.Cmd, logf string) error {
	f, err := os.OpenFile(logf, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.Stdout = f
	cmd.Stderr = f
	return cmd.Run()
}

func (a *App) listOut() []string {
	ents, err := os.ReadDir(a.cfg.Out)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".txz") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// 与已装集合做差集（Go 版用 map，天然没有 comm 的排序坑）
func (a *App) installNewArtifacts(logf string, installed map[string]bool) {
	for _, one := range a.listOut() {
		if installed[one] {
			continue
		}
		if basePkgSkip(one) {
			installed[one] = true
			continue
		}
		if err := a.installPkgOne(one, logf); err != nil {
			a.log.Err("installpkg 失败：%s", one)
			a.failInstall(one)
		}
		installed[one] = true
	}
}

func (a *App) failInstall(one string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(a.cfg.Work, ".install_fail"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		f.WriteString(one + "\n")
		f.Close()
	}
}

func (a *App) installFails() []string {
	b, err := os.ReadFile(filepath.Join(a.cfg.Work, ".install_fail"))
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// ---------- 单包构建 ----------

// applySBPatches 在解包目录里应用 patch/slackbuild/<包名>*.patch。
// 上游 SlackBuild 跟随上游刷新，直接改会被冲掉，所以修改一律走补丁。
func (a *App) applySBPatches(w, name string) error {
	if a.cfg.PatchDir == "" {
		return nil
	}
	// 名字前缀命中会连环误伤：glib 吃 glibc-*.patch，qt6 吃 qt6-webengine-*.patch。
	// 光靠 <包名>-* 也不够（qt6- 也是 qt6-webengine 的前缀），所以改成看补丁头里的
	// 目标文件名：必须正好是这个包的 <包名>.SlackBuild。
	all, _ := filepath.Glob(filepath.Join(a.cfg.PatchDir, "slackbuild", name+"*.patch"))
	files := []string{}
	for _, f := range all {
		base := filepath.Base(f)
		if base != name+".patch" && !strings.HasPrefix(base, name+"-") {
			continue
		}
		if targets, ok := slackBuildTargets(f); ok && len(targets) > 0 {
			hit := false
			for _, t := range targets {
				if t == name+".SlackBuild" {
					hit = true
					break
				}
			}
			if !hit {
				a.log.Info("跳过不属于本包的补丁：%s ← %s", name, base)
				continue
			}
		}
		files = append(files, f)
	}
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			continue
		}
		cmd := exec.Command("patch", "-p1", "--no-backup-if-mismatch", "-s", "-i", abs)
		cmd.Dir = w
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %v %s", filepath.Base(f), err, strings.TrimSpace(string(out)))
		}
		a.log.Info("SlackBuild 补丁已应用：%s ← %s", name, filepath.Base(f))
	}
	return nil
}

func (a *App) buildOne(p Pkg) int {
	c := a.cfg
	w := filepath.Join(c.Work, "pkg", p.Name)
	logf := filepath.Join(c.Root, "log", "pkg", p.Name+".log")

	os.RemoveAll(w)
	mkdirp(filepath.Join(c.Work, "pkg"))
	mkdirp(filepath.Join(c.Work, "tmp", p.Name))
	if err := copyTree(p.Dir, w); err != nil {
		a.log.Err("复制失败 %s", p.Name)
		return 1
	}
	a.sbx.fixTriplets(w)
	// 上一轮解压出来的源码树：tar 里的老 config.sub 在这里，第二轮才补得上
	tmpDir := filepath.Join(c.Work, "tmp", p.Name)
	if isDir(tmpDir) {
		a.sbx.fixTriplets(tmpDir)
	}
	// 第一轮靠监听：解压出 config.sub 的瞬间就换掉，不必等下一轮
	stopAux := make(chan struct{})
	go a.sbx.watchAux(tmpDir, stopAux)
	defer close(stopAux)

	sb := findSlackBuild(w)
	if sb == "" {
		a.log.Err("没有 SlackBuild：%s", p.Name)
		return 1
	}
	sbName := filepath.Base(sb)
	// 上游 SlackBuild 每次刷新都会被覆盖，改动一律走 patch/slackbuild/<包名>*.patch
	if err := a.applySBPatches(w, p.Name); err != nil {
		a.log.Err("SlackBuild 补丁应用失败：%s（%v）", p.Name, err)
		return 1
	}

	os.WriteFile(logf, []byte(fmt.Sprintf("=== %s  %s\n", p.Name, time.Now().Format("2006-01-02 15:04:05"))), 0o644)
	before := map[string]bool{}
	for _, n := range a.listOut() {
		before[n] = true
	}

	// 多产物包（x11）：按源码类别分阶段，每阶段装进容器再进下一阶段
	var stages []string
	if c.StageBuild && exists(filepath.Join(w, "modularize")) {
		stages = c.X11Stages
	}

	rc := 0
	switch {
	case c.DoDocker:
		a.sbx.prebuildHook(p.Name)
		if len(stages) > 0 {
			rc = a.buildStaged(p, w, sbName, logf, stages)
		} else {
			rc = a.buildOnceDocker(p, w, sbName, logf)
		}
	case c.DoChroot:
		rc = a.buildOnceChroot(p, w, sbName, logf)
	default:
		// 自举这条路不许退回宿主：宁可停，也不静默在本机编（f21sys 那样，内层没有第二条路）
		if c.Bootstrap {
			a.log.Err("自举期间禁止宿主构建（既没开 --docker 也没开 --chroot）：%s", p.Name)
			return 1
		}
		rc = a.buildOnceHost(p, w, sbName, logf)
	}

	// 超时：把容器里还在跑的编译进程清掉，避免污染下一个包
	if rc == 124 {
		if a.sbx.cid != "" {
			a.sbx.docker("exec", a.sbx.cid, "pkill", "-f", sbName)
		}
		a.log.Err("超时 %ds，已终止：%s", c.PkgTimeout, p.Name)
	}

	if rc == 0 && logHasFatal(logf) {
		// 一个 SlackBuild 里塞几十个子包的（x11 这类带 modularize 的），
		// 个别子包天生编不了（xf86-input-vmmouse 要 x86 的 ioperm）。
		// 脚本自己没停、包也产出来了，就只记警告，别把整包判死。
		if exists(filepath.Join(w, "modularize")) {
			n := countFatal(logf)
			a.log.Warn("%s 有 %d 处子构建报错，包体按已产出部分收下", p.Name, n)
		} else {
			a.log.Err("%s 返回 0 但日志有致命错误（子构建被吞）", p.Name)
			rc = 4
		}
	}

	if rc == 0 {
		if err := a.collectArtifacts(p, logf, before); err != nil {
			a.log.Err("编译通过但没产出包：%s", p.Name)
			rc = 3
		}
	}
	// 成功包也采构建期依赖，让依赖树越来越完整
	if rc == 0 {
		if deps := extractLinkLibs(p.Name, logf); len(deps) > 0 {
			a.db.AddDeps(deps)
		}
	}
	fmt.Fprintf(mustOpenAppend(logf), "=== end rc=%d\n", rc)
	if rc != 0 {
		a.recordMissing(p.Name, logf)
		tailLines(logf, 5)
	}
	return rc
}

func (a *App) collectArtifacts(p Pkg, logf string, before map[string]bool) error {
	c := a.cfg
	// 老式 SlackBuild 直接写 $TMP，不认 $OUTPUT：统一收编
	if m, _ := filepath.Glob(filepath.Join(c.Work, "tmp", p.Name, "*.txz")); len(m) > 0 {
		for _, f := range m {
			os.Rename(f, filepath.Join(c.Out, filepath.Base(f)))
		}
	}
	c.renamePkgArch(a.log)

	var produced []string
	for _, n := range a.listOut() {
		if !before[n] {
			produced = append(produced, n)
		}
	}
	if len(produced) == 0 {
		m, _ := filepath.Glob(filepath.Join(c.Out, p.Name+"-[0-9]*.txz"))
		for _, f := range m {
			produced = append(produced, filepath.Base(f))
		}
	}

	// 编译通过但没产出包：判失败，不能算 OK（跟装不装无关）
	if (c.Sysroot != "" || c.DoDocker) && len(produced) == 0 {
		return fmt.Errorf("no artifacts")
	}
	for _, one := range produced {
		if c.DoInstall && (c.Sysroot != "" || c.DoDocker) {
			if err := a.installPkgOne(one, logf); err != nil {
				a.log.Err("installpkg 失败：%s", one)
			}
		}
	}
	c.saveArtifacts(p.Name, produced)
	a.db.UpsertPackage(p.Name, p.Group, "OK", produced)
	if reqs := extractRequires(p.Name, filepath.Join(p.Dir, findSlackBuildName(p.Dir))); len(reqs) > 0 {
		a.db.AddDeps(reqs)
	}
	return nil
}

func findSlackBuildName(dir string) string {
	sb := findSlackBuild(dir)
	if sb == "" {
		return ""
	}
	return filepath.Base(sb)
}

// buildTmpEnv returns the temporary-directory environment for a package build.
// TMP points at SAB's per-package work directory, while TMPDIR/TEMP stay at /tmp:
// some build systems (notably dbus's meson.build) inspect TMPDIR/TEMP/TMP and bake
// the value into runtime configuration such as the session bus socket directory.
// Keeping TMPDIR=/tmp prevents ephemeral SAB work paths leaking into packages.
func buildTmpEnv(tmp string) []string {
	return []string{"TMP=" + tmp, "TMPDIR=/tmp", "TEMP=/tmp"}
}

// withoutTmpEnv strips inherited temporary-directory variables so explicit
// buildTmpEnv values are not shadowed by duplicate keys in host builds.
func withoutTmpEnv(env []string) []string {
	out := make([]string, 0, len(env)+3)
	for _, e := range env {
		if strings.HasPrefix(e, "TMP=") || strings.HasPrefix(e, "TMPDIR=") || strings.HasPrefix(e, "TEMP=") {
			continue
		}
		out = append(out, e)
	}
	return out
}

// 单次构建（docker）
func (a *App) buildOnceDocker(p Pkg, w, sbName, logf string) int {
	c := a.cfg
	if err := installRunner(c.Root); err != nil {
		a.log.Err("%s：把执行入口放进容器挂载目录失败：%v", p.Name, err)
		return 1
	}
	args := []string{"exec"}
	args = append(args, a.sbx.proxyArgs()...)
	args = append(args,
		"-e", "PKG_CONFIG_PATH=/usr/lib/pkgconfig:/usr/lib64/pkgconfig:/usr/share/pkgconfig")
	for _, kv := range buildTmpEnv("/__sai/work/tmp/" + p.Name) {
		args = append(args, "-e", kv)
	}
	args = append(args,
		"-e", "OUTPUT=/__sai/out/packages",
		"-e", "ARCH="+c.ArchOverride, "-e", "BUILD=1", "-e", "TAG=", "-e", "PKGTYPE=txz",
		"-e", fmt.Sprintf("MAKEFLAGS=-j%d", c.Jobs), "-e", fmt.Sprintf("NUMJOBS=-j%d", c.Jobs),
		a.sbx.cid, "/__sai/bin/sab", "--run-script",
		fmt.Sprintf("/__sai/work/pkg/%s/%s", p.Name, sbName))
	cmd := exec.Command("docker", args...)
	return a.runBuildCmd(cmd, logf, sbName)
}

// 单次构建（chroot）
func (a *App) buildOnceChroot(p Pkg, w, sbName, logf string) int {
	c := a.cfg
	// 构建根里的执行入口是 Go 解释器本身：先把它放进根，后面不 exec 任何 shell
	if err := installRunner(c.Sysroot); err != nil {
		a.log.Err("%s：放进构建根的执行入口失败：%v", p.Name, err)
		return 1
	}
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root", "TERM=dumb", "LANG=C",
		"PKG_CONFIG_PATH=/usr/lib/pkgconfig:/usr/lib64/pkgconfig:/usr/share/pkgconfig",
		"OUTPUT=/__sai/out/packages",
		"ARCH=" + c.ArchOverride, "BUILD=1", "TAG=", "PKGTYPE=txz",
		fmt.Sprintf("MAKEFLAGS=-j%d", c.Jobs),
	}
	env = append(env, buildTmpEnv("/__sai/work/tmp/"+p.Name)...)
	if c.Proxy != "" {
		env = append(env, "http_proxy="+c.Proxy, "https_proxy="+c.Proxy,
			"HTTP_PROXY="+c.Proxy, "HTTPS_PROXY="+c.Proxy, "no_proxy="+c.NoProxy)
	}
	// 从零自举时 rootfs 里还没有 texinfo：makeinfo 是 perl 脚本、perl 又没有 libperl.so，
	// bfd 的 doc/bfd.info 会 Error 127。这类"前期包"直接让 MAKEINFO=true，
	// make 把 info 当成已生成，跳过文档不跳二进制。
	if noMakeinfo(p.Name) {
		env = append(env, "MAKEINFO=true")
	}
	args := append([]string{"env", "-i"}, env...)
	args = append(args, "chroot", c.Sysroot, "/bin/sab", "--run-script",
		fmt.Sprintf("/__sai/work/pkg/%s/%s", p.Name, sbName))
	cmd := exec.Command(args[0], args[1:]...)
	return a.runBuildCmd(cmd, logf, sbName)
}

// noMakeinfo：链前期、rootfs 里还没有可用 texinfo/perl 的包，屏蔽 makeinfo
func noMakeinfo(name string) bool {
	switch name {
	case "binutils":
		return true
	}
	return false
}

// 单次构建（宿主，仅流程验证）
func (a *App) buildOnceHost(p Pkg, w, sbName, logf string) int {
	c := a.cfg
	exe, err := os.Executable()
	if err != nil {
		a.log.Err("%s：取不到自身路径：%v", p.Name, err)
		return 1
	}
	cmd := exec.Command(exe, "--run-script", sbName)
	cmd.Dir = w
	cmd.Env = append(withoutTmpEnv(os.Environ()), buildTmpEnv(filepath.Join(c.Work, "tmp", p.Name))...)
	cmd.Env = append(cmd.Env,
		"OUTPUT="+c.Out,
		"ARCH="+c.ArchOverride, "BUILD=1", "TAG=", "PKGTYPE=txz",
		fmt.Sprintf("MAKEFLAGS=-j%d", c.Jobs))
	if c.Proxy != "" {
		cmd.Env = append(cmd.Env, "http_proxy="+c.Proxy, "https_proxy="+c.Proxy,
			"HTTP_PROXY="+c.Proxy, "HTTPS_PROXY="+c.Proxy, "no_proxy="+c.NoProxy)
	}
	return a.runBuildCmd(cmd, logf, sbName)
}

// 分阶段：每阶段单独起进程，编好一个装一个
func (a *App) buildStaged(p Pkg, w, sbName, logf string, stages []string) int {
	c := a.cfg
	a.sbx.seedAclocalM4()

	installed := map[string]bool{}
	for _, one := range a.sbx.installedBase() {
		installed[one] = true
	}
	// 当前 OUT 里已有但未装的包也纳入，避免重复 installpkg
	os.Remove(filepath.Join(c.Work, ".install_fail"))

	rc := 0
	for _, st := range stages {
		a.log.Pkg("%s 分阶段 %s", p.Name, st)
		args := []string{"exec"}
		args = append(args, a.sbx.proxyArgs()...)
		args = append(args,
			"-e", fmt.Sprintf("NUMJOBS=-j%d", c.Jobs),
			"-e", "PKG_CONFIG_PATH=/usr/lib/pkgconfig:/usr/lib64/pkgconfig:/usr/share/pkgconfig")
		for _, kv := range buildTmpEnv("/__sai/work/tmp/" + p.Name) {
			args = append(args, "-e", kv)
		}
		args = append(args,
			"-e", "OUTPUT=/__sai/out/packages",
			"-e", "ARCH="+c.ArchOverride, "-e", "BUILD=1", "-e", "TAG=", "-e", "PKGTYPE=txz",
			"-e", fmt.Sprintf("MAKEFLAGS=-j%d", c.Jobs),
			a.sbx.cid, "/__sai/bin/sab", "--run-script",
			fmt.Sprintf("/__sai/work/pkg/%s/%s", p.Name, sbName), st)
		cmd := exec.Command("docker", args...)
		f, err := os.OpenFile(logf, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return 1
		}
		cmd.Stdout = f
		cmd.Stderr = f
		if err := cmd.Start(); err != nil {
			f.Close()
			a.log.Err("%s 阶段 %s 启动失败：%v", p.Name, st, err)
			return 1
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()

		// 多阶段包（x11）下一阶段要拿上一阶段的库，按阶段装是编译前提，不跟 --install 走
		rc = a.waitWithInstall(done, logf, installed, true)
		f.Close()

		// 阶段产物从 TMP 收编
		if m, _ := filepath.Glob(filepath.Join(c.Work, "tmp", p.Name, "*.txz")); len(m) > 0 {
			for _, x := range m {
				os.Rename(x, filepath.Join(c.Out, filepath.Base(x)))
			}
		}
		a.installNewArtifacts(logf, installed)
		if fails := a.installFails(); len(fails) > 0 {
			a.log.Err("%s 阶段 %s 装包失败：%s", p.Name, st, strings.Join(headN(fails, 3), " "))
			return 5
		}
		if rc != 0 {
			return rc
		}
	}
	return rc
}

func (a *App) waitWithInstall(done chan error, logf string, installed map[string]bool, doInstall bool) int {
	if !doInstall {
		return exitCode(<-done)
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			a.installNewArtifacts(logf, installed)
			return exitCode(err)
		case <-tick.C:
			a.installNewArtifacts(logf, installed)
		}
	}
}

// 单次构建统一入口：带超时、带日志
func (a *App) runBuildCmd(cmd *exec.Cmd, logf, sbName string) int {
	c := a.cfg
	f, err := os.OpenFile(logf, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return 1
	}
	defer f.Close()
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		return 1
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	if c.PkgTimeout <= 0 {
		return exitCode(<-done)
	}
	select {
	case err := <-done:
		return exitCode(err)
	case <-time.After(time.Duration(c.PkgTimeout) * time.Second):
		cmd.Process.Kill()
		<-done
		return 124
	}
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return 1
}

// ---------- 依赖记录 ----------

func (a *App) recordMissing(pkg, logf string) {
	deps := extractMissing(pkg, logf)
	if len(deps) == 0 {
		return
	}
	if err := a.db.AddDeps(deps); err != nil {
		a.log.Warn("写依赖库失败：%v", err)
		return
	}
	a.db.UpsertPackage(pkg, "", "FAIL", nil)
}

func headN(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func tailLines(path string, n int) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for _, l := range lines {
		fmt.Fprintln(os.Stderr, "    "+l)
	}
}

func mustOpenAppend(path string) *os.File {
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	return f
}

func run(name string, args ...string) error {
	return exec.Command(name, args...).Run()
}

// ---------- 构建顺序 ----------

// 依赖树覆盖足够时按树走，否则回落到组序；不分 a/ap/d/… 组只是最终形态
func (a *App) orderForBuild(pkgs []Pkg) []Pkg {
	byName := map[string]Pkg{}
	for _, p := range pkgs {
		byName[p.Name] = p
	}
	order, err := a.db.OrderFromDB()
	if err == nil && len(order) > 0 {
		resolved, total := a.db.Coverage()
		withDeps := a.db.PackagesWithDeps()
		// 有依赖信息的包占到待编包 30% 以上，就按树走
		if len(pkgs) > 0 && float64(withDeps)/float64(len(pkgs)) >= 0.30 {
			a.log.Build("依赖树可用：%d/%d 个包有已解析依赖（边 %d/%d）", withDeps, len(pkgs), resolved, total)
			var out []Pkg
			used := map[string]bool{}
			for _, n := range order {
				if p, ok := byName[n]; ok && !used[n] {
					out = append(out, p)
					used[n] = true
				}
			}
			// 树里没有的新包补在后面
			for _, p := range pkgs {
				if !used[p.Name] {
					out = append(out, p)
				}
			}
			a.log.Build("按依赖树排序：%d 个包（依赖边解析率 %.0f%%）", len(out), 100*float64(resolved)/float64(total))
			return out
		}
		a.log.Build("依赖数据不足（%d/%d），本轮按组序，结束后重建依赖树", resolved, total)
	}
	return pkgs
}

// 每轮结束重算依赖树
func (a *App) rebuildOrder() {
	resolved, total, err := a.db.Resolve()
	if err != nil {
		a.log.Warn("依赖解析失败：%v", err)
		return
	}
	order, cycle, err := a.db.RebuildOrder()
	if err != nil {
		a.log.Warn("依赖排序失败：%v", err)
		return
	}
	a.log.Deps("依赖树：%d 条边，已解析 %d/%d，排序 %d 个包，成环 %d 个",
		total, resolved, total, len(order), cycle)
	a.db.ExportTSV(filepath.Join(a.cfg.Root, "out", "deps.tsv"))
}

// ---------- 自举：本机工具链 → 镜像 → 容器内重编工具链 → 初始化镜像 ----------

// sbOutNames 解析 SlackBuild 里 makepkg 写出的包名（$TMP/<名>-…），
// 得到"这个 SlackBuild 到底产哪些包"。不能再按前缀猜：
// l/glibc 的产物是 glibc / glibc-profile / glibc-i18n / aaa_glibc-solibs，
// 而 a/glibc-zoneinfo 是完全独立的另一个包，前缀撞车会把它当成 glibc。
func sbOutNames(dir string) []string {
	sb := findSlackBuild(dir)
	if sb == "" {
		return nil
	}
	b, err := os.ReadFile(sb)
	if err != nil {
		return nil
	}
	re := regexp.MustCompile(`\$\{?TMP\}?/([A-Za-z0-9_+][A-Za-z0-9_+.-]*)-`)
	seen := map[string]bool{}
	var names []string
	for _, m := range re.FindAllStringSubmatch(string(b), -1) {
		n := m[1]
		if seen[n] {
			continue
		}
		seen[n] = true
		names = append(names, n)
	}
	return names
}

// hitOutNames 判断文件名是否属于该包目录声明的产出名。
// 产出名后面必须紧跟版本号（数字开头）：glibc-2.44-… 算 glibc 的，
// glibc-zoneinfo-… 下一段是字母，属于另一个独立包。
// 解析不出产出名时才退回旧的前缀逻辑。
func hitOutNames(file string, name, dir string, names []string) bool {
	if len(names) == 0 {
		return strings.HasPrefix(file, name+"-")
	}
	for _, n := range names {
		if !strings.HasPrefix(file, n+"-") {
			continue
		}
		rest := file[len(n)+1:]
		if rest != "" && rest[0] >= '0' && rest[0] <= '9' {
			return true
		}
	}
	return false
}

// pkgArtifact 在 out/packages 里找某包的产物文件名，没有返回空
func (a *App) pkgArtifact(name, dir string) string {
	names := sbOutNames(dir)
	for _, f := range a.listOut() {
		if strings.HasSuffix(f, ".txz") && hitOutNames(f, name, dir, names) {
			return f
		}
	}
	return ""
}

// installedInSandbox 判断容器（或 chroot）里是否已装过这个包（读真实状态，不信自己记的）。
// glibc 例外：一个 SlackBuild 出四个包（aaa_glibc-solibs/glibc/glibc-i18n/glibc-profile），
// 只带 solibs 不算装了 glibc——运行时 loader 还是旧的。这里只认主包 glibc-<版本>。
func (a *App) installedInSandbox(name, dir string) bool {
	inst := a.sbx.installedBase()
	if name == "glibc" {
		for _, p := range inst {
			if strings.HasPrefix(p, "glibc-") && len(p) > 6 && p[6] >= '0' && p[6] <= '9' {
				return true
			}
		}
		return false
	}
	names := sbOutNames(dir)
	for _, p := range inst {
		if hitOutNames(p, name, dir, names) {
			return true
		}
	}
	return false
}

// needInstall：产物版本和根里装的不一致就要装（旧版本挡住新版本是最常见的坑）。
// 只按 "包名-版本-架构-构建号.txz" 拆，前缀必须是完整名字，避免 glibc / glibc-zoneinfo 这类误判。
// outFilesForDir：直接按包目录名扫 out/packages。
// sbOutNames 靠正则扒 SlackBuild 里的 ${TMP}/name-，写法一变就扒空，
// 于是"产物明明在、却当作没有"；这里以文件名为准，不再猜。
func (a *App) outFilesForDir(dir string) []string {
	base := filepath.Base(filepath.Clean(dir))
	ents, err := os.ReadDir(a.cfg.Out)
	if err != nil {
		return nil
	}
	var hit []string
	for _, e := range ents {
		n := e.Name()
		if !strings.HasSuffix(n, ".txz") {
			continue
		}
		parts := strings.Split(strings.TrimSuffix(n, ".txz"), "-")
		if len(parts) < 4 {
			continue
		}
		name := strings.Join(parts[:len(parts)-3], "-")
		if name == base || strings.HasPrefix(name, base) {
			hit = append(hit, n)
		}
	}
	sort.Strings(hit)
	return hit
}

func (a *App) needInstall(dir string) bool {
	inst := a.sbx.installedBase()
	list := a.outForPkg(dir)
	if len(list) == 0 {
		list = a.outFilesForDir(dir)
	}
	for _, one := range list {
		base := strings.TrimSuffix(one, ".txz")
		parts := strings.Split(base, "-")
		if len(parts) < 4 {
			continue
		}
		name := strings.Join(parts[:len(parts)-3], "-")
		ver := parts[len(parts)-3]
		prefix := name + "-" + ver + "-"
		found := false
		for _, p := range inst {
			if strings.HasPrefix(p, prefix) {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}

// outForPkg 列出某个 SlackBuild 在 out/packages 里的全部产物，按安装顺序排：
// aaa_glibc-solibs 最先（此时 loader 还是旧的，installpkg 还能跑），
// 主包装完 loader 才换新；glibc-i18n/glibc-profile 自举用不到，不进列表。
func (a *App) outForPkg(dir string) []string {
	names := sbOutNames(dir)
	rank := func(one string) int {
		n := strings.ToLower(one)
		if strings.HasPrefix(n, "aaa_") {
			return 0
		}
		if strings.Contains(n, "i18n") || strings.Contains(n, "profile") {
			return 9
		}
		return 1
	}
	var out []string
	for _, one := range a.listOut() {
		hit := false
		for _, n := range names {
			if one == n || strings.HasPrefix(one, n+"-") {
				hit = true
				break
			}
		}
		if hit && rank(one) < 9 {
			out = append(out, one)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	return out
}

func (a *App) findPkg(name string) (Pkg, bool) {
	for _, g := range a.cfg.PkgGroups {
		d := filepath.Join(a.cfg.Src, g, name)
		if isDir(d) && hasSlackBuild(d) {
			return Pkg{Name: name, Group: g, Dir: d}, true
		}
	}
	// 组没列全时全树找一次
	for _, g := range []string{"d", "a", "l"} {
		d := filepath.Join(a.cfg.Src, g, name)
		if isDir(d) && hasSlackBuild(d) {
			return Pkg{Name: name, Group: g, Dir: d}, true
		}
	}
	return Pkg{}, false
}

// 自举链：binutils → gcc → glibc → gcc（第二遍让 gcc 链到新 glibc）
// bootstrapChain 是自举阶段的构建顺序。顺序不按 a/d/l 分组排，按"谁先能编出来"排：
//
//	第一段 工具链：binutils → gcc(1) → m4 → perl → autoconf → automake
//	        → bison → lzip → glibc → gcc(2) → texinfo
//
// 第二遍 gcc 必须真的重编，它是唯一被允许重复的项：第一遍链的是宿主 glibc，
// 第二遍才链到刚编出来的新 glibc。
//
// 这一段原来只有 binutils/gcc/glibc，缺的全在 glibc 身上撞出来：
//
//	  m4         bison 与 autoconf 的运行时都调它
//	  perl       autoconf/automake/texinfo 全是 perl 脚本；原来 perl 排在第 5 步
//	             之后的 python3 前置段，glibc 走 libxcrypt 的 autogen.sh 时
//	             根本没有 autoreconf，直接 "command not found"
//	  autoconf   glibc 自带的 libxcrypt 要 autoreconf 生成 configure
//	  automake   autoreconf 调它
//	  libtool    glibc 自带的 libxcrypt 走 autoreconf，缺 libtoolize 直接
//	             "failed to run libtoolize: No such file or directory"
//	  gettext    gcc/glibc 的 po 处理要 msgfmt/msgmerge
//	  bison      glibc 2.44 的 intl/plural.c 靠它生成，缺 /usr/share/bison 数据
//	             就报 "m4sugar.m4: cannot open"
//	  lzip       glibc 的 aaa_glibc-solibs / glibc-i18n 产物是 .tar.lz，makepkg
//	             直接 exec lzip，缺了就 "tar (child): lzip: Cannot exec"
//	  texinfo    makeinfo/texi2any 生成 info 用，texi2any 是 perl 脚本，故在 perl 后
//
//		第二段 python3 的前置链：
//		  zlib
//		  bzip2 xz     python3 的 bz2 / lzma 模块
//		  expat        python3.SlackBuild 第 105 行 --with-system-expat 写死
//		  gdbm         第 104 行 --with-dbmliborder=gdbm:ndbm
//		  ncurses readline
//		  libffi       ctypes
//		  openssl      _ssl
//		  tcl          sqlite 的 sqlite-check-tcl 要 tclsh8.6，宿主根本没有
//		  sqlite       第 106 行 --enable-loadable-sqlite-extensions
//		  python3      带 --enable-optimizations，三轮 PGO，这一段最慢
//
//		第三段 构建系统：meson。upstream/source/d/meson 里就是 1.12.1.tar.lz，
//		编完直接顶掉宿主那个 1.6.0，"meson < 1.11" 的闸自然就满足了。
//		（setuptools 源码树里没有，不在链里；python3 自带的 ensurepip 够用）
var bootstrapChain = []string{
	"isl", "binutils", "gcc", "m4",
	// expat / openssl 必须在 perl 前面：perl 的 SlackBuild 会顺手编 XML-Parser 与
	// Net-SSLeay，前者要 expat.h，后者链接要 -lssl -lcrypto，排在 perl 后面就直接
	// "cannot find -lssl"。openssl 这遍链的是宿主 glibc，装完 glibc 会强制重编一次。
	"expat", "openssl",
	"perl", "autoconf", "automake", "libtool", "gettext",
	"bison", "lzip", "texinfo", "glibc", "gcc",
	"zlib", "bzip2", "xz",
	"gdbm", "ncurses", "readline", "libffi", "openssl",
	"tcl", "icu4c", // sqlite 的 --enable-icu 要 unicode/utypes.h，链里补源码
	"sqlite", "python3",
	"python-setuptools", // meson 的 setup.py 要 setuptools
	"meson",
}

func (a *App) bootstrap() int {
	c := a.cfg
	// 自举必须在容器内进行：编译在容器里、installpkg 也装进同一个容器。
	// 之前 --bootstrap 只置了 Bootstrap，没置 DoDocker，buildOne 落到 buildOnceHost，
	// 编译在宿主跑、补装却装进容器，两边分家（2026-12-08 sqlite 找不到 tclsh 就是这事）。
	if !c.DoChroot {
		c.DoDocker, c.DoInstall = true, true
	}
	// 自举链里的 gcc/glibc 是完整 bootstrap，远超普通包的 1800s，单独放宽
	if c.BootTimeout > 0 {
		old := c.PkgTimeout
		c.PkgTimeout = c.BootTimeout
		defer func() { c.PkgTimeout = old }()
		a.log.Info("自举阶段单包超时 %ds（普通构建 %ds）", c.PkgTimeout, old)
	}
	a.log.Build("SAB 自举开始：本机工具链 → seed 镜像 → 容器内重编工具链 → 初始化镜像")
	a.log.Info("依赖库：%s（在宿主 out/ 下，与容器生命周期无关，删容器/镜像都不影响）", c.DepDB)
	if st, err := os.Stat(c.DepDB); err == nil {
		a.log.Info("依赖库现有 %.1f MB，继续沿用", float64(st.Size())/1048576)
	} else {
		a.log.Warn("依赖库还不存在，跑 --deps 或 --import 建")
	}

	if err := a.sbx.dockerPrepare(); err != nil {
		a.log.Err("%v", err)
		return 1
	}
	// 失败时保留容器：清掉就没现场可查了
	keep := false
	defer func() {
		if !keep {
			a.sbx.dockerRelease()
		}
	}()

	// 失败现场：容器状态、已装包、关键文件、磁盘
	failDump := func(reason string) {
		keep = true
		f := filepath.Join(c.Root, "log", "bootstrap-fail-"+time.Now().Format("20060102-150405")+".txt")
		var b strings.Builder
		fmt.Fprintf(&b, "原因：%s\n容器：%s（已保留，排查完手动 docker rm -f %s）\n\n",
			reason, a.sbx.cid, a.sbx.cid)
		for _, cmd := range [][]string{
			{"ps", "-a"},
			{"exec", a.sbx.cid, "sh", "-c",
				"ls /var/log/packages | wc -l; ls -l /usr/bin/gcc /usr/bin/ld /usr/bin/tclsh8.6 2>&1; df -h / /tmp 2>&1"},
		} {
			out, _ := a.sbx.docker(cmd...)
			fmt.Fprintf(&b, "$ docker %s\n%s\n", strings.Join(cmd, " "), strings.TrimSpace(out))
		}
		os.WriteFile(f, []byte(b.String()), 0o644)
		a.log.Warn("失败现场已写入 %s，容器保留（翻完再删）", f)
	}

	// seedCutoff：第二次 gcc 的下标。链前半段可以补宿主物，之后不行。
	seedCutoff := len(bootstrapChain)
	gccSeen := 0
	for i, n := range bootstrapChain {
		if n == "gcc" {
			gccSeen++
			if gccSeen == 2 {
				seedCutoff = i
			}
		}
	}

	a.sbx.toolchainUpgrade()

	// 1. 把当前容器（来自本机 rootfs）固化成 seed 镜像
	seed := "sab-seed:" + c.PkgArch
	if _, err := a.sbx.docker("image", "inspect", seed); err != nil {
		out, err := a.sbx.docker("commit", a.sbx.cid, seed)
		if err != nil {
			a.log.Err("seed 镜像创建失败：%s", strings.TrimSpace(out))
			failDump("seed 镜像创建失败")
			return 1
		}
		a.log.Info("seed 镜像：%s（当前容器来自本机 rootfs）", seed)
	} else {
		a.log.Info("seed 镜像已存在：%s", seed)
	}

	// 已落进容器的产物：容器被重建后要重放，否则补装的东西跟着旧容器一起没
	var landed []string
	replay := func() {
		logf := filepath.Join(c.Root, "log", "pkg", "bootstrap-install.log")
		for _, one := range landed {
			if err := a.installPkgOne(one, logf); err != nil {
				a.log.Warn("重放补装 %s 失败：%v", one, err)
			}
		}
	}
	// ensureSandbox：构建前确认容器真的在跑（读真实状态，不信自己记的 cid）
	ensureSandbox := func(step string) bool {
		if a.sbx.cid == "" {
			return true
		}
		out, err := a.sbx.docker("inspect", "-f", "{{.State.Running}}", a.sbx.cid)
		if err == nil && strings.TrimSpace(out) == "true" {
			return true
		}
		a.log.Warn("%s：容器 %s 不在运行，重建并重放已装 %d 个产物", step, a.sbx.cid, len(landed))
		if err := a.sbx.dockerPrepare(); err != nil {
			a.log.Err("容器重建失败：%v", err)
			return false
		}
		replay()
		return true
	}

	// ensurePython：glibc 2.44 的 configure 把 python 列为必需程序，而链里 python3 排在第 17 步，
	// 顺序上互为前置。这里只借一个"能跑脚本"的 python3 进容器，不参与工具链自举。
	ensurePython := func() bool {
		if a.sbx.cid == "" {
			return true
		}
		if out, _ := a.sbx.execSh("python3 -V 2>&1"); strings.Contains(out, "Python 3.") {
			return true
		}
		logf := filepath.Join(c.Root, "log", "pkg", "bootstrap-install.log")
		var cands []string
		for _, f := range a.listOut() {
			if strings.HasPrefix(f, "python3-") && strings.HasSuffix(f, ".txz") {
				cands = append(cands, f)
			}
		}
		if len(cands) == 0 {
			a.log.Err("容器里没有 python3，out/packages 里也没有现成的 python3 包")
			return false
		}
		for _, one := range cands {
			a.log.Info("glibc 需要 python：先补装 %s（只用于跑 configure 脚本）", one)
			if err := a.installPkgOne(one, logf); err != nil {
				a.log.Warn("补装 %s 失败：%v", one, err)
				continue
			}
			landed = append(landed, one)
		}
		// python3 起不来时多半缺运行时库，把几个已知依赖一并补上再验
		if out, _ := a.sbx.execSh("python3 -V 2>&1"); !strings.Contains(out, "Python 3.") {
			for _, dep := range []string{"expat", "libffi", "zlib", "openssl", "bzip2", "xz"} {
				p, ok := a.findPkg(dep)
				if !ok || a.installedInSandbox(dep, p.Dir) {
					continue
				}
				if art := a.pkgArtifact(dep, p.Dir); art != "" {
					a.log.Info("python3 缺库，顺带补装 %s", art)
					if err := a.installPkgOne(art, logf); err == nil {
						landed = append(landed, art)
					}
				}
			}
		}
		out, _ := a.sbx.execSh("python3 -V 2>&1")
		if !strings.Contains(out, "Python 3.") {
			a.log.Err("补了 python3 仍起不来：%s", strings.TrimSpace(out))
			return false
		}
		a.log.Info("容器内 python3：%s", strings.TrimSpace(out))
		return true
	}

	// 2. 容器内按链重编工具链，每步装进容器供下一步使用。
	//    已经编过且产物还在 out/packages 的，不再重编，只补装进新容器。
	seen := map[string]int{}
	for i, name := range bootstrapChain {
		seen[name]++
		p, ok := a.findPkg(name)
		if !ok {
			a.log.Warn("源码树里没有 %s（第 %d 次），跳过", name, seen[name])
			continue
		}
		if !ensureSandbox(name) {
			failDump("容器不可用（" + name + "）")
			return 1
		}
		if name == "glibc" && !ensurePython() {
			failDump("glibc 前预置 python3 失败")
			return 1
		}
		// 重复项（gcc 两遍）不能吃上一次的产物：第二遍必须链新 glibc 重编
		if seen[name] > 1 || mustRebuildInChain(name) {
			a.log.Build("[%d/%d] %s 第 %d 次，强制重编（不吃上一遍的产物）", i+1, len(bootstrapChain), name, seen[name])
			if rc := a.buildOne(p); rc != 0 {
				a.log.Err("自举失败于 %s（第 %d 次，rc=%d）", name, seen[name], rc)
				failDump(fmt.Sprintf("%s 第 %d 次构建失败", name, seen[name]))
				return rc
			}
			a.st.Set(name, "OK")
			a.st.Save()
			continue
		}
		if art := a.pkgArtifact(name, p.Dir); art != "" {
			a.log.Skip("[%d/%d] %s 已有产物 %s，不重编", i+1, len(bootstrapChain), name, art)
			if !a.installedInSandbox(name, p.Dir) {
				logf := filepath.Join(c.Root, "log", "pkg", "bootstrap-install.log")
				list := a.outForPkg(p.Dir)
				if len(list) == 0 {
					list = []string{art}
				}
				a.log.Info("容器里没有 %s，补装 %d 个包", name, len(list))
				for _, one := range list {
					if err := a.installPkgOne(one, logf); err != nil {
						a.log.Err("补装 %s 失败：%v", one, err)
						failDump("补装失败：" + one)
						return 1
					}
					landed = append(landed, one)
				}
				// 装完回读容器真实状态，别带着"我以为装了"继续往下走
				if !a.installedInSandbox(name, p.Dir) {
					a.log.Err("补装 %s 后容器里仍看不到该包（/var/log/packages 无记录）", name)
					failDump("补装后回读不到：" + name)
					return 1
				}
			} else {
				a.log.Info("容器里已装 %s", name)
			}
			a.st.Set(name, "OK")
			a.st.Save()
			continue
		}
		a.log.Build("[%d/%d] 容器内编译工具链：%s/%s", i+1, len(bootstrapChain), p.Group, name)
		// glibc 与 gcc（第二遍）编出来后，容器必须自给自足：
		// 此后不再从宿主注入任何二进制或库，缺什么就用链里的源码编。
		if i <= seedCutoff {
			if err := a.seedHostHeaders(); err != nil {
				a.log.Err("补内核头失败：%v", err)
				failDump("补内核头失败")
				return 1
			}
			if err := a.seedHostData(); err != nil {
				a.log.Err("补工具数据失败：%v", err)
				failDump("补工具数据失败")
				return 1
			}
			if err := a.seedHostBins(); err != nil {
				a.log.Err("补 lzip 失败：%v", err)
				failDump("补 lzip 失败")
				return 1
			}
		} else if i == seedCutoff+1 {
			a.log.Info("glibc 与 gcc 已编出，此后容器自给自足：不再注入宿主二进制/库，缺的依赖走源码链")
		}
		rc := a.buildOne(p)
		if rc != 0 {
			a.log.Err("工具链自举失败于 %s（rc=%d），见 log/pkg/%s.log", name, rc, name)
			failDump(fmt.Sprintf("%s 构建失败 rc=%d", name, rc))
			return rc
		}
		a.st.Set(name, "OK")
		a.st.Save()
		a.log.Info("%s 完成并记入状态（产物留存在 out/packages，删容器也不用重编）", name)
	}

	// 3. 校验新工具链可用
	gccv := firstLine(a.sbx.execOut("gcc", "--version"))
	ldv := firstLine(a.sbx.execOut("ld", "--version"))
	a.log.Info("容器内 gcc：%s", gccv)
	a.log.Info("容器内 ld ：%s", ldv)
	if gccv == "" || ldv == "" {
		a.log.Err("新工具链不可用，放弃产出镜像")
		failDump("容器内 gcc/ld 不可用")
		return 1
	}

	// 4. 固化成最终初始化镜像
	final := "sab-toolchain:" + time.Now().Format("20060102-1504")
	if out, err := a.sbx.docker("commit", a.sbx.cid, final); err != nil {
		a.log.Err("最终镜像 commit 失败：%s", strings.TrimSpace(out))
		return 1
	}
	imgFile := filepath.Join(c.Root, "out", "bootstrap.image")
	os.WriteFile(imgFile, []byte(final+"\n"), 0o644)
	a.log.Build("初始化镜像就绪：%s（已写入 out/bootstrap.image）", final)
	a.log.Build("用法：在 build.conf 里设 DOCKER_IMAGE=%s，或 ./sab --docker 时自动读取", final)
	return 0
}

// copyHostDirs 把宿主上的若干目录（相对 / 的路径）整棵灌进容器。
// 两条命令用管道直连，docker 一侧死掉时 tar 会卡在写端不放，所以整个灌入
// 带 5 分钟超时；超时或失败都杀掉两端，绝不允许挂死。
func (a *App) copyHostDirs(dirs []string, what string) error {
	if len(dirs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tarArgs := append([]string{"-cf", "-", "-C", "/"}, dirs...)
	tar := exec.CommandContext(ctx, "tar", tarArgs...)
	untar := exec.CommandContext(ctx, "docker", "exec", "-i", a.sbx.cid, "tar", "-xf", "-", "-C", "/")
	pipe, err := tar.StdoutPipe()
	if err != nil {
		return err
	}
	untar.Stdin = pipe
	var errBuf strings.Builder
	untar.Stderr = &errBuf
	if err := untar.Start(); err != nil {
		return fmt.Errorf("启动 docker exec 失败：%v", err)
	}
	if err := tar.Run(); err != nil {
		if untar.Process != nil {
			untar.Process.Kill()
		}
		untar.Wait()
		return fmt.Errorf("灌入%s失败（%v），容器可能已退出", what, err)
	}
	if err := untar.Wait(); err != nil {
		return fmt.Errorf("灌入%s失败：%v %s", what, err, strings.TrimSpace(errBuf.String()))
	}
	a.log.Info("已从宿主补齐%s：%s", what, strings.Join(dirs, " "))
	return nil
}

// seedHostHeaders 容器 rootfs 没带内核头（缺 /usr/include/asm），
// glibc/gcc 编译会死在 <asm/errno.h>。容器与宿主同架构同版本，直接从宿主灌过去。
func (a *App) seedHostHeaders() error {
	if a.sbx.cid == "" {
		return nil
	}
	if out, _ := a.sbx.execSh("test -f /usr/include/asm/errno.h && echo yes"); strings.Contains(out, "yes") {
		return nil
	}
	var dirs []string
	for _, d := range []string{"usr/include/asm", "usr/include/asm-generic", "usr/include/linux"} {
		if exists(filepath.Join("/", d)) {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		return fmt.Errorf("宿主也没有 /usr/include/asm，无法补内核头")
	}
	if err := a.copyHostDirs(dirs, "内核头"); err != nil {
		return err
	}
	if out, _ := a.sbx.execSh("test -f /usr/include/asm/errno.h && echo yes"); !strings.Contains(out, "yes") {
		return fmt.Errorf("补完后仍缺 /usr/include/asm/errno.h")
	}
	return nil
}

// seedHostData 镜像只打进了工具二进制，bison/texinfo 这类工具的数据文件没带：
// 缺 /usr/share/bison/m4sugar 时 glibc 的 intl/plural.c 生成直接失败。同样从宿主灌。
func (a *App) seedHostData() error {
	if a.sbx.cid == "" {
		return nil
	}
	type probe struct{ test, dir string }
	probes := []probe{
		{"test -f /usr/share/bison/m4sugar/m4sugar.m4 && echo yes", "usr/share/bison"},
		{"test -d /usr/share/texinfo && echo yes", "usr/share/texinfo"},
	}
	var dirs []string
	for _, p := range probes {
		if out, _ := a.sbx.execSh(p.test); strings.Contains(out, "yes") {
			continue
		}
		if exists(filepath.Join("/", p.dir)) {
			dirs = append(dirs, p.dir)
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	return a.copyHostDirs(dirs, "工具数据")
}

// seedHostBins 镜像只带了工具链二进制，没带 lzip：
// glibc 的 solibs/i18n 产物是 .tar.lz，SlackBuild 打包阶段直接 exec lzip，
// 缺了就是 "tar (child): lzip: Cannot exec"，编译白跑。lzip 依赖容器里已有的
// libstdc++，只补二进制即可。
func (a *App) seedHostBins() error {
	if a.sbx.cid == "" {
		return nil
	}
	if out, _ := a.sbx.execSh("test -x /usr/bin/lzip && echo yes"); strings.Contains(out, "yes") {
		return nil
	}
	if !exists("/usr/bin/lzip") {
		return fmt.Errorf("宿主也没有 /usr/bin/lzip")
	}
	return a.copyHostDirs([]string{"usr/bin/lzip"}, "lzip")
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// ---------- 多轮 ----------

// ---------- 失败先找依赖 ----------

// logfFor 构建日志路径（与 buildOne 用的一致）
func (a *App) logfFor(name string) string {
	return filepath.Join(a.cfg.Root, "log", "pkg", name+".log")
}

// depTargets 从失败日志里抽出缺的依赖名（不解析成包），用于日志和判定
func (a *App) depTargets(name string) []string {
	deps := extractMissing(name, a.logfFor(name))
	seen := map[string]bool{}
	var out []string
	for _, d := range deps {
		if baseSoname(d.Target) || seen[d.Target] {
			continue
		}
		seen[d.Target] = true
		out = append(out, d.Target)
	}
	sort.Strings(out)
	return out
}

// missingProviders 从失败日志里抽缺失依赖，解析成本地包名。
// 只读日志、不猜：日志里没有依赖类报错就返回空。
func (a *App) missingProviders(name string) []string {
	deps := extractMissing(name, a.logfFor(name))
	if len(deps) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range deps {
		if baseSoname(d.Target) {
			continue
		}
		prov, err := a.db.ProviderFor(d.Target, name)
		if err != nil || prov == "" || seen[prov] {
			continue
		}
		seen[prov] = true
		out = append(out, prov)
	}
	sort.Strings(out)
	return out
}

// buildDepsFirst 把失败包缺的依赖先编出来，编成装好再由调用方重试。
// depth 最多往下四层，够走完整的库依赖链，又能防止互相指着转圈。
func (a *App) buildDepsFirst(p Pkg, depth int, seen map[string]bool) (got int) {
	if depth > 4 {
		return 0
	}
	for _, dep := range a.missingProviders(p.Name) {
		if seen[dep] {
			continue
		}
		seen[dep] = true
		dp, ok := a.findPkg(dep)
		if !ok {
			a.log.Warn("%s 缺 %s，但源码树里没有这个包", p.Name, dep)
			continue
		}
		if a.st.Get(dep) == "SKIP" && !a.cfg.RetrySkip {
			// 依赖本身已经判过"上游不支持"：别再每轮拉起来重编一次
			a.log.Warn("%s 依赖 %s，而 %s 已记跳过", p.Name, dep, dep)
			continue
		}
		if !(a.st.Get(dep) == "OK" && a.cfg.artifactsOK(dep)) {
			a.log.Info("%s 缺 %s，先编 %s/%s", p.Name, dep, dp.Group, dp.Name)
			rc := a.buildOne(dp)
			if rc != 0 {
				a.buildDepsFirst(dp, depth+1, seen)
				rc = a.buildOne(dp)
			}
			if rc != 0 {
				a.st.Set(dep, "FAIL")
				a.log.Warn("依赖 %s 编不动，%s 留给下一轮", dep, p.Name)
				continue
			}
			a.st.Set(dep, "OK")
		}
		// 编出来不等于根里能用：这一步才是"需要时才装"
		if !a.ensureInstalled(dep) {
			a.log.Warn("%s 有产物但装不进根，%s 留给下一轮", dep, p.Name)
			continue
		}
		got++
	}
	return got
}

// ensureInstalled 按需安装：全量编译默认编完不装，
// 只有别的包缺它、要重试时，才把它的产物装进构建根。
// 返回 true 表示根里已经能看到这个包（本来就在，或刚装进去）。
func (a *App) ensureInstalled(name string) bool {
	c := a.cfg
	if c.Sysroot == "" && !c.DoDocker {
		return false
	}
	p, ok := a.findPkg(name)
	if !ok {
		return false
	}
	if a.installedInSandbox(name, p.Dir) && !a.needInstall(p.Dir) {
		return true
	}
	list := a.outForPkg(p.Dir)
	if len(list) == 0 {
		list = a.outFilesForDir(p.Dir)
	}
	if len(list) == 0 {
		return false
	}
	logf := filepath.Join(c.Root, "log", "pkg", "install-ondemand.log")
	a.log.Info("按需安装 %s（%d 个包）", name, len(list))
	for _, one := range list {
		if err := a.installPkgOne(one, logf); err != nil {
			a.log.Warn("按需安装 %s 失败：%v", one, err)
			return false
		}
	}
	if name == "glibc" && c.DoChroot {
		if err := a.chrootRevalidate(); err != nil {
			a.log.Warn("按需装 glibc 后换根校验失败：%v", err)
			return false
		}
	}
	return a.installedInSandbox(name, p.Dir)
}

// recordSkip 非依赖类失败：记一笔就跳过，不再占后面的重试轮次
func (a *App) recordSkip(p Pkg, rc int) {
	f := filepath.Join(a.cfg.Root, "out", "SKIPPED.txt")
	fh := mustOpenAppend(f)
	fmt.Fprintf(fh, "%s\t%s\trc=%d\tlog/pkg/%s.log\n", p.Group, p.Name, rc, p.Name)
	fh.Close()
}

func (a *App) buildAll() int {
	c := a.cfg
	// 全量编译默认编完不装：后序包真正缺某个库或工具时，再按需把它装进根里。
	// 只有显式 --install 才回到"编完即装"。
	if !c.WantInstall {
		c.DoInstall = false
	}
	a.sbx.ensureAuxTar()
	a.sbx.ensureGccTriple()
	maxPass := c.MaxPasses
	if len(c.AddPkgs) > 0 {
		maxPass = 1
		known := map[string]bool{}
		for _, p := range a.scanPackages() {
			known[p.Name] = true
		}
		for n := range c.AddPkgs {
			if !known[n] {
				a.log.Err("补编名单里的 %s 在源码树里找不到，跳过", n)
				delete(c.AddPkgs, n)
			}
		}
		if len(c.AddPkgs) == 0 {
			a.log.Err("补编名单全部无效")
			return 2
		}
		a.log.Build("补编模式：%d 个包，单轮，并发 -j%d（安装：%s）", len(c.AddPkgs), c.Jobs, map[bool]string{true: "编完即装", false: "按需安装"}[c.DoInstall])
	} else {
		a.log.Build("开始编译，最多 %d 轮，并发 -j%d（安装：%s）", c.MaxPasses, c.Jobs, map[bool]string{true: "编完即装", false: "按需安装"}[c.DoInstall])
	}

	pass := 0
	for pass < maxPass {
		pass++
		progress := 0
		newOK := 0
		newFail := 0

		pkgs := a.scanPackages()
		ordered := a.orderForBuild(pkgs)
		for _, p := range ordered {
			forced := c.AddPkgs[p.Name]
			prevSt := a.st.Get(p.Name)
			if forced {
				// 补编不看旧状态：状态是 OK 也重编，是 SKIP 也重判
				a.log.Build("补编 %s/%s（原状态 %s）", p.Group, p.Name, prevSt)
			} else {
				if a.st.Get(p.Name) == "OK" && c.artifactsOK(p.Name) {
					continue
				}
				if a.st.Get(p.Name) == "OK" {
					a.log.Warn("%s 状态 OK 但产物不完整，重编", p.Name)
				}
				if c.SkipPkgs[p.Name] {
					a.st.Set(p.Name, "SKIP")
					a.log.Skip("%s", p.Name)
					continue
				}
				if a.st.Get(p.Name) == "SKIP" && !c.RetrySkip {
					continue // 非依赖错误已经记过，后面几轮不再重试
				}
			}
			rc := a.buildOne(p)
			if rc != 0 {
				if got := a.buildDepsFirst(p, 1, map[string]bool{p.Name: true}); got > 0 {
					a.log.Info("%s 补编了 %d 个依赖，重试一次", p.Name, got)
					rc = a.buildOne(p)
				}
			}
			if rc == 0 {
				a.st.Set(p.Name, "OK")
				progress++
				newOK++
				a.log.Pkg("%s/%s OK", p.Group, p.Name)
			} else {
				a.st.Set(p.Name, "FAIL")
				newFail++
				a.modularMissing(p.Name, p.Dir)
				a.log.Pkg("%s/%s FAIL rc=%d  见 log/pkg/%s.log", p.Group, p.Name, rc, p.Name)
				if forced {
					// 补编失败不污染盘面：状态还原成原样，日志和 FAILED.txt 里能看到
					a.st.Set(p.Name, prevSt)
					a.log.Warn("%s 补编失败 rc=%d，状态还原为 %s", p.Name, rc, prevSt)
					continue
				}
				if deps := a.depTargets(p.Name); len(deps) > 0 && len(a.missingProviders(p.Name)) == 0 {
					a.recordSkip(p, rc)
					a.st.Set(p.Name, "SKIP")
					a.log.Skip("%s 缺依赖 %s，但源码树里没有对应包，记录后跳过", p.Name, strings.Join(deps, " "))
				} else if deps := a.missingProviders(p.Name); len(deps) > 0 {
					// 依赖类报错不跳过：先把已有的产物装进根，等下一轮再试
					for _, d := range deps {
						a.ensureInstalled(d)
					}
					a.log.Warn("%s 仍缺依赖：%s，留给下一轮", p.Name, strings.Join(deps, " "))
				} else {
					a.recordSkip(p, rc)
					a.st.Set(p.Name, "SKIP")
					a.log.Skip("%s 不是依赖问题，记录后跳过", p.Name)
				}
			}
		}
		a.st.Save()
		a.rebuildOrder()
		a.log.Pass("第 %d 轮：新增成功 %d，仍失败 %d", pass, newOK, newFail)
		st := "OK"
		if newFail > 0 {
			st = "PART"
		}
		a.log.Result(fmt.Sprintf("pass-%d", pass), st, 0)
		if progress == 0 {
			break
		}
	}

	if len(c.AddPkgs) > 0 {
		var okList, badList []string
		for n := range c.AddPkgs {
			if a.st.Get(n) == "OK" && c.artifactsOK(n) {
				okList = append(okList, n)
			} else {
				badList = append(badList, n)
			}
		}
		sort.Strings(okList)
		sort.Strings(badList)
		a.log.Build("补编结果：成功 %d（%s）失败 %d（%s）", len(okList), strings.Join(okList, " "), len(badList), strings.Join(badList, " "))
	}

	// 汇总
	if len(c.AddPkgs) > 0 {
		// 补编只关心名单里这几个包，全局盘面另算
		bad := 0
		for n := range c.AddPkgs {
			if !(a.st.Get(n) == "OK" && c.artifactsOK(n)) {
				bad++
			}
		}
		rc := 0
		if bad > 0 {
			rc = 20
		}
		a.log.Build("结束，退出码 %d", rc)
		return rc
	}

	st := a.st.Snapshot()
	total, okn, failn := 0, 0, 0
	for _, v := range st {
		total++
		if v == "OK" {
			okn++
		} else {
			failn++
		}
	}
	skipn := 0
	for _, v := range st {
		if v == "SKIP" {
			skipn++
		}
	}
	a.log.Build("结果：共 %d，成功 %d，失败 %d，其中非依赖错误跳过 %d", total, okn, failn, skipn)
	if skipn > 0 {
		a.log.Info("跳过的包清单：out/SKIPPED.txt")
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# %s  成功 %d / 共 %d\n", time.Now().Format("2006-01-02 15:04:05"), okn, total)
	var fails []string
	for p, v := range st {
		if v != "OK" {
			fails = append(fails, fmt.Sprintf("%s  log/pkg/%s.log", p, p))
		}
	}
	sort.Strings(fails)
	b.WriteString(strings.Join(fails, "\n") + "\n")
	os.WriteFile(filepath.Join(c.Root, "out", "FAILED.txt"), []byte(b.String()), 0o644)
	a.log.Info("out/FAILED.txt")

	rc := 0
	if failn > 0 {
		rc = 20
	}
	a.log.Build("结束，退出码 %d", rc)
	return rc
}

// ---------- 自检 ----------

// comm 差集逻辑在 bash 版栽过：两侧排序不一致会让差集静默为空。
// Go 版用 map，这条自检保留，防止以后又退回文件差集时踩同一个坑。
func selftest() int {
	out := map[string]bool{
		"aaa_base-15.0-noarch-1.txz": true,
		"b-1.txz":                    true,
		"c-1.txz":                    true,
	}
	installed := map[string]bool{
		"aaa_base-15.0-noarch-1.txz": true,
		"b-1.txz":                    true,
	}
	var newPkgs []string
	for name := range out {
		if installed[name] || basePkgSkip(name) {
			continue
		}
		newPkgs = append(newPkgs, name)
	}
	if len(newPkgs) != 1 || newPkgs[0] != "c-1.txz" {
		fmt.Fprintf(os.Stderr, "SELFTEST FAIL: 期望 1 个 c-1.txz，实际 %v\n", newPkgs)
		return 1
	}
	// 版本比较自检
	cases := []struct {
		a, b string
		want bool
	}{
		{"2.90.2", "2.88", true}, {"2.82.2", "2.88", false},
		{"1.10", "1.9", true}, {"1.6.0", "1.11", false}, {"78", "78", true},
	}
	for _, c := range cases {
		if verGE(c.a, c.b) != c.want {
			fmt.Fprintf(os.Stderr, "SELFTEST FAIL: verGE(%s,%s) != %v\n", c.a, c.b, c.want)
			return 1
		}
	}
	fmt.Println("SELFTEST OK")
	return 0
}

var _ = strconv.Itoa

// slackBuildTargets 从补丁头里抽出被改的目标文件名（a/xxx.SlackBuild 的 basename）。
// 抽不到就返回 ok=false，交给调用方按名字前缀处理。
func slackBuildTargets(path string) ([]string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	out := []string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "--- ") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
		if i := strings.IndexAny(rest, "\t "); i > 0 {
			rest = rest[:i]
		}
		rest = strings.TrimPrefix(strings.TrimPrefix(rest, "a/"), "./")
		if rest == "" || rest == "/dev/null" {
			continue
		}
		out = append(out, filepath.Base(rest))
	}
	return out, len(out) > 0
}
