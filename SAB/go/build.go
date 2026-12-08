package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type App struct {
	cfg  *Config
	log  *Logger
	st   *State
	sbx  *Sandbox
	db   *DepDB
	mu   sync.Mutex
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
			if a.cfg.OnlyPkg != "" && name != a.cfg.OnlyPkg {
				continue
			}
			out = append(out, Pkg{Name: name, Group: g, Dir: d})
		}
	}
	return out
}

// ---------- 同步 ----------

func (a *App) syncTree() error {
	c := a.cfg
	if c.RsyncBase == "" {
		return fmt.Errorf("build.conf 里缺 RSYNC_BASE")
	}
	for _, g := range c.PkgGroups {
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

func (a *App) installPkgOne(one, logf string) error {
	c := a.cfg
	switch {
	case a.sbx.cid != "":
		cmd := exec.Command("docker", "exec", a.sbx.cid, "/sbin/installpkg", "--terse",
			"/__sai/out/packages/"+one)
		return runToLog(cmd, logf)
	case c.DoChroot:
		cmd := exec.Command("chroot", c.Sysroot, "/sbin/installpkg", "--terse",
			"/__sai/out/packages/"+one)
		return runToLog(cmd, logf)
	case c.Sysroot != "":
		cmd := exec.Command("installpkg", "--root", c.Sysroot, "--terse",
			filepath.Join(c.Out, one))
		return runToLog(cmd, logf)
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
	if isDir(filepath.Join(c.Work, "tmp", p.Name)) {
		a.sbx.fixTriplets(filepath.Join(c.Work, "tmp", p.Name))
	}

	sb := findSlackBuild(w)
	if sb == "" {
		a.log.Err("没有 SlackBuild：%s", p.Name)
		return 1
	}
	sbName := filepath.Base(sb)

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
		a.log.Err("%s 返回 0 但日志有致命错误（子构建被吞）", p.Name)
		rc = 4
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

	// 编译通过但没产出包：判失败，不能算 OK
	if c.DoInstall && (c.Sysroot != "" || c.DoDocker) && len(produced) == 0 {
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

// 单次构建（docker）
func (a *App) buildOnceDocker(p Pkg, w, sbName, logf string) int {
	c := a.cfg
	args := []string{"exec"}
	args = append(args, a.sbx.proxyArgs()...)
	args = append(args,
		"-e", "PKG_CONFIG_PATH=/usr/lib/pkgconfig:/usr/lib64/pkgconfig:/usr/share/pkgconfig",
		"-e", "TMP=/__sai/work/tmp/"+p.Name,
		"-e", "OUTPUT=/__sai/out/packages",
		"-e", "ARCH="+c.ArchOverride, "-e", "BUILD=1", "-e", "TAG=", "-e", "PKGTYPE=txz",
		"-e", fmt.Sprintf("MAKEFLAGS=-j%d", c.Jobs), "-e", fmt.Sprintf("NUMJOBS=-j%d", c.Jobs),
		a.sbx.cid, "/bin/bash", "-c",
		fmt.Sprintf("cd '/__sai/work/pkg/%s' && exec bash '%s'", p.Name, sbName))
	cmd := exec.Command("docker", args...)
	return a.runBuildCmd(cmd, logf, sbName)
}

// 单次构建（chroot）
func (a *App) buildOnceChroot(p Pkg, w, sbName, logf string) int {
	c := a.cfg
	inner := fmt.Sprintf("cd '/__sai/work/pkg/%s' && exec bash '%s'", p.Name, sbName)
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root", "TERM=dumb", "LANG=C",
		"PKG_CONFIG_PATH=/usr/lib/pkgconfig:/usr/lib64/pkgconfig:/usr/share/pkgconfig",
		"TMP=/__sai/work/tmp/" + p.Name,
		"OUTPUT=/__sai/out/packages",
		"ARCH=" + c.ArchOverride, "BUILD=1", "TAG=", "PKGTYPE=txz",
		fmt.Sprintf("MAKEFLAGS=-j%d", c.Jobs),
	}
	if c.Proxy != "" {
		env = append(env, "http_proxy="+c.Proxy, "https_proxy="+c.Proxy,
			"HTTP_PROXY="+c.Proxy, "HTTPS_PROXY="+c.Proxy, "no_proxy="+c.NoProxy)
	}
	args := append([]string{"env", "-i"}, env...)
	args = append(args, "chroot", c.Sysroot, "/bin/bash", "-c", inner)
	cmd := exec.Command(args[0], args[1:]...)
	return a.runBuildCmd(cmd, logf, sbName)
}

// 单次构建（宿主，仅流程验证）
func (a *App) buildOnceHost(p Pkg, w, sbName, logf string) int {
	c := a.cfg
	cmd := exec.Command("bash", sbName)
	cmd.Dir = w
	cmd.Env = append(os.Environ(),
		"TMP="+filepath.Join(c.Work, "tmp", p.Name),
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
			"-e", "PKG_CONFIG_PATH=/usr/lib/pkgconfig:/usr/lib64/pkgconfig:/usr/share/pkgconfig",
			"-e", "TMP=/__sai/work/tmp/"+p.Name,
			"-e", "OUTPUT=/__sai/out/packages",
			"-e", "ARCH="+c.ArchOverride, "-e", "BUILD=1", "-e", "TAG=", "-e", "PKGTYPE=txz",
			"-e", fmt.Sprintf("MAKEFLAGS=-j%d", c.Jobs),
			a.sbx.cid, "/bin/bash", "-c",
			fmt.Sprintf("cd '/__sai/work/pkg/%s' && bash '%s' '%s'", p.Name, sbName, st))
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

		rc = a.waitWithInstall(done, logf, installed, c.DoInstall)
		f.Close()

		// 阶段产物从 TMP 收编
		if m, _ := filepath.Glob(filepath.Join(c.Work, "tmp", p.Name, "*.txz")); len(m) > 0 {
			for _, x := range m {
				os.Rename(x, filepath.Join(c.Out, filepath.Base(x)))
			}
		}
		if c.DoInstall {
			a.installNewArtifacts(logf, installed)
		}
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

// pkgArtifact 在 out/packages 里找某包的产物文件名，没有返回空
func (a *App) pkgArtifact(name string) string {
	for _, f := range a.listOut() {
		if strings.HasPrefix(f, name+"-") && strings.HasSuffix(f, ".txz") {
			return f
		}
	}
	return ""
}

// installedInSandbox 判断容器（或 chroot）里是否已装过这个包
func (a *App) installedInSandbox(name string) bool {
	for _, p := range a.sbx.installedBase() {
		if strings.HasPrefix(p, name+"-") {
			return true
		}
	}
	return false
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
//	第一段 工具链：binutils → gcc(1) → glibc → gcc(2)
//
// 第二遍 gcc 必须真的重编，它是唯一被允许重复的项：第一遍链的是宿主 glibc，
// 第二遍才链到刚编出来的新 glibc。
//
//	第二段 python3 的前置链，全部来自 upstream/source，零下载：
//	  perl         automake/autoconf 与 openssl 的 Configure 都靠它
//	  zlib
//	  bzip2 xz     python3 的 bz2 / lzma 模块
//	  expat        python3.SlackBuild 第 105 行 --with-system-expat 写死
//	  gdbm         第 104 行 --with-dbmliborder=gdbm:ndbm
//	  ncurses readline
//	  libffi       ctypes
//	  openssl      _ssl
//	  tcl          sqlite 的 sqlite-check-tcl 要 tclsh8.6，宿主根本没有
//	  sqlite       第 106 行 --enable-loadable-sqlite-extensions
//	  python3      带 --enable-optimizations，三轮 PGO，这一段最慢
//
//	第三段 构建系统：meson。upstream/source/d/meson 里就是 1.12.1.tar.lz，
//	编完直接顶掉宿主那个 1.6.0，"meson < 1.11" 的闸自然就满足了。
//	（setuptools 源码树里没有，不在链里；python3 自带的 ensurepip 够用）
var bootstrapChain = []string{
	"binutils", "gcc", "glibc", "gcc",
	"perl", "zlib", "bzip2", "xz",
	"expat", "gdbm", "ncurses", "readline", "libffi", "openssl",
	"tcl", "sqlite", "python3",
	"meson",
}

func (a *App) bootstrap() int {
	c := a.cfg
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
	defer a.sbx.dockerRelease()
	a.sbx.toolchainUpgrade()

	// 1. 把当前容器（来自本机 rootfs）固化成 seed 镜像
	seed := "sab-seed:" + c.PkgArch
	if _, err := a.sbx.docker("image", "inspect", seed); err != nil {
		out, err := a.sbx.docker("commit", a.sbx.cid, seed)
		if err != nil {
			a.log.Err("seed 镜像创建失败：%s", strings.TrimSpace(out))
			return 1
		}
		a.log.Info("seed 镜像：%s（当前容器来自本机 rootfs）", seed)
	} else {
		a.log.Info("seed 镜像已存在：%s", seed)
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
		// 重复项（gcc 两遍）不能吃上一次的产物：第二遍必须链新 glibc 重编
		if seen[name] > 1 {
			a.log.Build("[%d/%d] %s 第 %d 次，强制重编（不吃上一遍的产物）", i+1, len(bootstrapChain), name, seen[name])
			if rc := a.buildOne(p); rc != 0 {
				a.log.Err("自举失败于 %s（第 %d 次，rc=%d）", name, seen[name], rc)
				return rc
			}
			a.st.Set(name, "OK")
			a.st.Save()
			continue
		}
		if art := a.pkgArtifact(name); art != "" {
			a.log.Skip("[%d/%d] %s 已有产物 %s，不重编", i+1, len(bootstrapChain), name, art)
			if !a.installedInSandbox(name) {
				a.log.Info("容器里没有 %s，补装", art)
				logf := filepath.Join(c.Root, "log", "pkg", "bootstrap-install.log")
				if err := a.installPkgOne(art, logf); err != nil {
					a.log.Warn("补装 %s 失败：%v", art, err)
				}
			} else {
				a.log.Info("容器里已装 %s", name)
			}
			a.st.Set(name, "OK")
			a.st.Save()
			continue
		}
		a.log.Build("[%d/%d] 容器内编译工具链：%s/%s", i+1, len(bootstrapChain), p.Group, name)
		rc := a.buildOne(p)
		if rc != 0 {
			a.log.Err("工具链自举失败于 %s（rc=%d），见 log/pkg/%s.log", name, rc, name)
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

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// ---------- 多轮 ----------

func (a *App) buildAll() int {
	c := a.cfg
	a.log.Build("开始编译，最多 %d 轮，并发 -j%d", c.MaxPasses, c.Jobs)

	pass := 0
	for pass < c.MaxPasses {
		pass++
		progress := 0
		newOK := 0
		newFail := 0

		pkgs := a.scanPackages()
		ordered := a.orderForBuild(pkgs)
		for _, p := range ordered {
			if a.st.Get(p.Name) == "OK" && c.artifactsOK(p.Name) {
				continue
			}
			if a.st.Get(p.Name) == "OK" {
				a.log.Warn("%s 状态 OK 但产物不完整，重编", p.Name)
			}
			if c.SkipPkgs[p.Name] {
				a.st.Set(p.Name, "SKIP")
				a.log.Skip(p.Name)
				continue
			}
			rc := a.buildOne(p)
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

	// 汇总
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
	a.log.Build("结果：共 %d，成功 %d，失败 %d", total, okn, failn)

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
