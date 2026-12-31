package main

// buildrecipe.go — 全量编译与工具链编译的唯一实现：Go 配方。
//
// 配方定义在 sb_recipes_gen.go（1150 条，由 buildllvm/sb2go 从 SlackBuild 解析出
// 参数、变量、补丁清单后生成，我们的补丁修正已折进配方参数）。构建时不再读任何
// SlackBuild 脚本、不再 exec /bin/bash：按配方的 configure/cmake/meson/qmake 参数、
// make 命令和变量表直接跑，打包走 Go 版 makepkg。
//
// 同一个函数同时服务三条路：
//   ./sab                        全量编译（buildOne → sab --run-recipe）
//   ./sab --buildllvm|--buildgcc 工具链编译（同样落到配方）
//   ./sab --run-recipe <名字>    容器/构建根内的执行入口（由上面两条调用）

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ---------- 入口 ----------

func (a *App) runBuildRecipe() int {
	c := a.cfg
	name := c.LLVMPkg
	r, ok := SBRecipes[name]
	if !ok {
		a.log.Err("--run-recipe %q 没有对应的 Go 配方（配方表见 sb_recipes_gen.go）", name)
		a.log.Result("recipe", "FAIL", 2)
		return 2
	}
	if r.Tool == "xorg" {
		return a.runBuildXorg()
	}
	pkgDir := filepath.Join(c.Root, "work", "pkg", r.Dir)
	if !isDir(pkgDir) {
		pkgDir = filepath.Join(c.Root, "work", "pkg", name)
	}
	env := recipeEnv(a, &r)
	if c.LLVMDry {
		fmt.Printf("== Go 配方：%s（源码目录 %s）==\n", r.Name, pkgDir)
		fmt.Printf("PKGNAM=%s VERSION=%s BUILD=%s 工具=%s 源码=%s\n",
			r.PKGNAM, expandRecipeVars(r.VersionExpr, env), expandRecipeVars(r.Build, env), r.Tool, r.SourceHint)
		printRecipeArgs("configure", r.ConfigureArgs)
		printRecipeArgs("cmake", r.CMakeArgs)
		printRecipeArgs("meson", r.MesonArgs)
		printRecipeArgs("qmake", r.QMakeArgs)
		for _, m := range r.MakeCmds {
			fmt.Printf("命令: %v\n", m)
		}
		if len(r.Patches) > 0 {
			fmt.Printf("补丁: %v\n", r.Patches)
		}
		if u := unresolvedVars(&r, env); len(u) > 0 {
			fmt.Printf("待推导变量（运行时算）: %s\n", strings.Join(u, " "))
		}
		return 0
	}

	// 1) 源码：优先 --update 拉来的最新源码，其次配方指的 tarball
	_ = os.MkdirAll(pkgDir, 0755)
	tarball, updated, rc := a.recipeSource(&r, pkgDir, env)
	if rc != 0 {
		return rc
	}
	if tarball == "" && r.Git == "" {
		a.log.Err("%s：在 %s 找不到源码 tarball（配方要 %q），配方也没给 git", name, pkgDir, r.SourceHint)
		a.log.Result("recipe", "FAIL", 1)
		return 1
	}

	// 2) 解包
	buildRoot := filepath.Join(c.Work, "buildllvm", "recipes", r.Name)
	srcRoot := filepath.Join(buildRoot, "src")
	_ = os.RemoveAll(buildRoot)
	if err := os.MkdirAll(srcRoot, 0755); err != nil {
		a.log.Err("创建构建目录失败：%v", err)
		return 1
	}
	workDir := ""
	if tarball != "" {
		if err := a.execIn(srcRoot, env, "tar", "-xf", tarball); err != nil {
			a.log.Err("解包 %s 失败：%v", tarball, err)
			a.log.Result("recipe", "FAIL", 1)
			return 1
		}
		workDir = firstDir(srcRoot)
	} else {
		a.log.Build("%s：没有源码 tarball，按配方 git 拉取 %s", name, r.Git)
		if err := a.execIn(srcRoot, env, "git", "clone", "--depth", "1", r.Git, "repo"); err != nil {
			a.log.Err("git clone %s 失败：%v", r.Git, err)
			a.log.Result("recipe", "FAIL", 1)
			return 1
		}
		workDir = filepath.Join(srcRoot, "repo")
		updated = ""
	}
	if workDir == "" {
		a.log.Err("%s：解包后找不到源码目录", name)
		return 1
	}

	// 3) 补丁（配方里列的，全部从包目录取）
	if len(r.Patches) > 0 {
		if err := a.applyRecipePatches(&r, pkgDir, workDir, env); err != nil {
			a.log.Err("打补丁失败：%v", err)
			a.log.Result("recipe", "FAIL", 1)
			return 1
		}
	}

	if r.InSrcRoot {
		workDir = srcRoot
	}

	// 4) 打包根
	pkgRoot := filepath.Join(buildRoot, "pkg")
	if err := os.MkdirAll(pkgRoot, 0755); err != nil {
		return 1
	}
	env["PKG"] = pkgRoot
	env["PKG1"] = pkgRoot
	env["DESTDIR"] = pkgRoot

	// 5) 配置 → 编译 → 安装，一条命令一条命令走，失败即停
	if rc := a.runRecipeSteps(&r, workDir, pkgRoot, env); rc != 0 {
		a.log.Result("recipe", "FAIL", rc)
		return rc
	}

	// 6) 包的说明文件与安装脚本
	if err := a.stageRecipeMeta(&r, pkgDir, pkgRoot); err != nil {
		a.log.Err("%v", err)
		a.log.Result("recipe", "FAIL", 1)
		return 1
	}

	// 7) 打包
	version := expandRecipeVars(r.VersionExpr, env)
	if updated != "" {
		// --update 换了源码，版本跟着新 tarball 走
		if v := versionFromTarball(updated, r.PKGNAM); v != "" && v != version {
			a.log.Build("--update：%s 版本 %s -> %s（按新源码）", name, version, v)
			version = v
		}
	}
	if version == "" || strings.ContainsAny(version, "$`") {
		a.log.Err("%s：版本号求不出来（%q），配方里的 VERSION 需要靠变量推导", name, version)
		a.log.Result("recipe", "FAIL", 1)
		return 1
	}
	out := fmt.Sprintf("%s-%s-%s-%s.txz", r.PKGNAM, version, c.PkgArch, expandRecipeVars(r.Build, env))
	outPath := filepath.Join(c.Out, out)
	if err := os.MkdirAll(c.Out, 0755); err != nil {
		return 1
	}
	if rc := goMakepkgIn(pkgRoot, []string{"-l", "y", "-c", "n", outPath}); rc != 0 {
		a.log.Err("打包失败（makepkg 退出码 %d）", rc)
		a.log.Result("recipe", "FAIL", 1)
		return 1
	}
	a.log.Build("配方产物：%s", outPath)
	a.log.Result("recipe", "OK", 0)
	return 0
}

// ---------- 源码 ----------

func (a *App) recipeSource(r *SBRecipe, pkgDir string, env map[string]string) (string, string, int) {
	if a.cfg.Update {
		got, err := a.updateRecipeSource(r)
		if err != nil {
			a.log.Err("--update 取源失败：%v", err)
			return "", "", 1
		}
		return got, got, 0
	}
	hint := expandRecipeVars(r.SourceHint, env)
	if hint != "" && !strings.ContainsAny(hint, "*?$`") {
		p := filepath.Join(pkgDir, hint)
		if exists(p) {
			return p, "", 0
		}
	}
	// 源码名带通配（glibc-$CVSVER.tar.?z）或推导不出来时，按包名挑最新的 tarball
	m, _ := filepath.Glob(filepath.Join(pkgDir, "*.tar.*"))
	pick := ""
	for _, p := range m {
		base := filepath.Base(p)
		if strings.Contains(base, "patch") || strings.Contains(base, "diff") {
			continue
		}
		if !strings.HasPrefix(r.Name, r.PKGNAM) && !strings.HasPrefix(base, r.PKGNAM) && !strings.Contains(base, r.Name) {
			continue
		}
		if pick == "" || base > filepath.Base(pick) {
			pick = p
		}
	}
	if pick == "" && len(m) == 1 {
		pick = m[0]
	}
	return pick, "", 0
}

func firstDir(root string) string {
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join(root, e.Name())
		}
	}
	return ""
}

// applyRecipePatches：把配方里列的补丁按顺序打进源码树。
// .gz 补丁在 Go 里解压后再喂给 patch，不经过 shell 管道。
func (a *App) applyRecipePatches(r *SBRecipe, pkgDir, workDir string, env map[string]string) error {
	for _, pat := range r.Patches {
		if strings.ContainsAny(pat, "*?") {
			m, _ := filepath.Glob(filepath.Join(pkgDir, pat))
			sort.Strings(m)
			for _, one := range m {
				if err := a.applyOnePatch(one, workDir, env); err != nil {
					return err
				}
			}
			continue
		}
		p := filepath.Join(pkgDir, pat)
		if !exists(p) {
			a.log.Warn("%s：补丁不存在，跳过：%s", r.Name, pat)
			continue
		}
		if err := a.applyOnePatch(p, workDir, env); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) applyOnePatch(p, workDir string, env map[string]string) error {
	src := p
	tmp := ""
	if strings.HasSuffix(p, ".gz") {
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		zr, err := gzip.NewReader(in)
		if err != nil {
			return err
		}
		defer zr.Close()
		f, err := os.CreateTemp("", "sabpatch-*")
		if err != nil {
			return err
		}
		tmp = f.Name()
		defer os.Remove(tmp)
		if _, err := io.Copy(f, zr); err != nil {
			f.Close()
			return err
		}
		f.Close()
		src = tmp
	}
	a.log.Build("打补丁：%s", filepath.Base(p))
	cmd := exec.Command("patch", "-p1", "-N", "-i", src)
	cmd.Dir = workDir
	cmd.Env = envList(env)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// 已经打过的补丁（-N 回退）不算错，其余算错
		msg := string(out)
		if strings.Contains(msg, "Reversed") || strings.Contains(msg, "previously applied") ||
			strings.Contains(msg, "Skipping patch") {
			a.log.Warn("补丁已存在，跳过：%s", filepath.Base(p))
			return nil
		}
		return fmt.Errorf("%s: %v: %s", filepath.Base(p), err, strings.TrimSpace(msg))
	}
	return nil
}

// ---------- 构建步骤 ----------

func (a *App) runRecipeSteps(r *SBRecipe, workDir, pkgRoot string, env map[string]string) int {
	jobs := strconv.Itoa(a.cfg.Jobs)
	for _, args := range r.ConfigureArgs {
		cfgArgs := expandRecipeArgs(args, env)
		if err := a.execIn(workDir, env, "./configure", cfgArgs...); err != nil {
			a.log.Err("configure 失败：%v", err)
			return 1
		}
	}
	for _, args := range r.CMakeArgs {
		cfgArgs := expandRecipeArgs(args, env)
		if err := a.execIn(workDir, env, "cmake", cfgArgs...); err != nil {
			a.log.Err("cmake 失败：%v", err)
			return 1
		}
	}
	for _, args := range r.MesonArgs {
		cfgArgs := expandRecipeArgs(args, env)
		if err := a.execIn(workDir, env, "meson", cfgArgs...); err != nil {
			a.log.Err("meson 失败：%v", err)
			return 1
		}
	}
	for _, args := range r.QMakeArgs {
		cfgArgs := expandRecipeArgs(args, env)
		if err := a.execIn(workDir, env, "qmake", cfgArgs...); err != nil {
			a.log.Err("qmake 失败：%v", err)
			return 1
		}
	}
	if len(r.MakeCmds) > 0 {
		for _, m := range r.MakeCmds {
			if len(m) == 0 {
				continue
			}
			args := expandRecipeArgs(m[1:], env)
			if err := a.execIn(workDir, env, m[0], args...); err != nil {
				a.log.Err("命令 %v 失败：%v", m, err)
				return 1
			}
		}
		return 0
	}
	// 脚本里没有显式 make 的（纯 cmake/meson 工程）：按工具惯例构建并安装
	switch r.Tool {
	case "cmake":
		buildDir := "build-" + r.PKGNAM
		if err := a.execIn(workDir, env, "cmake", "--build", buildDir, "-j", jobs); err != nil {
			a.log.Err("cmake --build 失败：%v", err)
			return 1
		}
		if err := a.execWithDestdir(workDir, env, pkgRoot, "cmake", "--install", buildDir, "--prefix", "/usr"); err != nil {
			a.log.Err("cmake --install 失败：%v", err)
			return 1
		}
	case "meson":
		if err := a.execIn(workDir, env, "ninja", "-C", "build", "-j", jobs); err != nil {
			a.log.Err("ninja 失败：%v", err)
			return 1
		}
		if err := a.execWithDestdir(workDir, env, pkgRoot, "ninja", "-C", "build", "install"); err != nil {
			a.log.Err("ninja install 失败：%v", err)
			return 1
		}
	default:
		if err := a.execIn(workDir, env, "make", "-j", jobs); err != nil {
			a.log.Err("make 失败：%v", err)
			return 1
		}
		if err := a.execWithDestdir(workDir, env, pkgRoot, "make", "install"); err != nil {
			a.log.Err("make install 失败：%v", err)
			return 1
		}
	}
	return 0
}

func (a *App) execWithDestdir(dir string, env map[string]string, destdir, name string, args ...string) error {
	e := map[string]string{}
	for k, v := range env {
		e[k] = v
	}
	e["DESTDIR"] = destdir
	return a.execIn(dir, e, name, args...)
}

// stageRecipeMeta：放 slack-desc 与 doinst.sh；没有 slack-desc 不伪造包
func (a *App) stageRecipeMeta(r *SBRecipe, pkgDir, pkgRoot string) error {
	if err := os.MkdirAll(filepath.Join(pkgRoot, "install"), 0755); err != nil {
		return err
	}
	desc := filepath.Join(pkgDir, "slack-desc")
	switch {
	case exists(desc):
		if err := copyRecipeFile(desc, filepath.Join(pkgRoot, "install", "slack-desc")); err != nil {
			return err
		}
	case r.SlackDesc != "":
		// 自己的项目（go/ok-de/okuikit）没有上游 slack-desc，配方里自带一份
		if err := os.WriteFile(filepath.Join(pkgRoot, "install", "slack-desc"), []byte(r.SlackDesc), 0644); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%s：缺少 slack-desc（%s），配方不伪造包", r.Name, desc)
	}
	doinst := filepath.Join(pkgDir, "doinst.sh")
	if exists(doinst) {
		if err := copyRecipeFile(doinst, filepath.Join(pkgRoot, "install", "doinst.sh")); err != nil {
			return err
		}
	}
	// 配方自带文件：pkgconfig、doinst.sh 这类包内固定内容，按相对 $PKG 的路径写入
	for rel, content := range r.Files {
		if filepath.IsAbs(rel) || strings.Contains(rel, "..") {
			return fmt.Errorf("%s：配方里的包内路径不合法：%q", r.Name, rel)
		}
		dst := filepath.Join(pkgRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, []byte(content), 0644); err != nil {
			return err
		}
	}
	return nil
}

// ---------- 环境与变量 ----------

// recipeEnv：进程环境 + 配方变量表 + 运行时推导出来的量。
// SlackBuild 里靠 $(...) 算出来的（VERSION/SRCVER/PKGVER/NUMJOBS 等）在这里按规则推，
// 推不出来的不猜，留在 unresolvedVars 里报出来。
func recipeEnv(a *App, r *SBRecipe) map[string]string {
	c := a.cfg
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i > 0 {
			env[kv[:i]] = kv[i+1:]
		}
	}
	for k, v := range r.Vars {
		if env[k] == "" {
			env[k] = v
		}
	}
	if env["PATH"] == "" {
		env["PATH"] = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	env["CWD"] = filepath.Join(c.Root, "work", "pkg", r.Dir)
	env["PKGNAM"] = r.PKGNAM
	env["ARCH"] = c.ArchOverride
	env["PKGARCH"] = c.PkgArch
	env["LIBDIRSUFFIX"] = "64"
	env["OUT"] = c.Out
	env["OUTPUT"] = c.Out
	env["TMP"] = filepath.Join(c.Work, "tmp", r.Name)
	env["TAG"] = ""
	env["PKGTYPE"] = "txz"
	env["JOBS"] = strconv.Itoa(c.Jobs)
	env["NUMJOBS"] = " -j" + strconv.Itoa(c.Jobs) + " "
	env["MAKEFLAGS"] = "-j" + strconv.Itoa(c.Jobs)
	if env["BUILD"] == "" {
		env["BUILD"] = r.Build
	}
	// Slackware 的通用编译参数：-O2 + 架构
	if env["SLKCFLAGS"] == "" {
		env["SLKCFLAGS"] = "-O2 -fPIC" + marchFlag(c.ArchOverride)
	}
	if env["SLKLDFLAGS"] == "" {
		env["SLKLDFLAGS"] = "-L/usr/lib64"
	}
	if env["SLKLDCFLAGS"] == "" {
		env["SLKLDCFLAGS"] = "-fPIC"
	}
	// 配方也吃用户选的编译器（--buildgcc / --buildllvm）
	switch c.BuildTool {
	case "llvm":
		env["CC"], env["CXX"] = "clang", "clang++"
	case "gcc":
		env["CC"], env["CXX"] = "gcc", "g++"
	default:
		if env["CC"] == "" {
			env["CC"], env["CXX"] = "gcc", "g++"
		}
	}
	if env["LANGS"] == "" {
		env["LANGS"] = "c,c++,objc,fortran,go,ada"
	}

	// VERSION：先按配方表达式在已有变量上求，求不出来再从包目录的 tarball 名推
	version := expandRecipeVars(r.VersionExpr, env)
	if version == "" || strings.ContainsAny(version, "$`") {
		pkgDir := filepath.Join(c.Root, "work", "pkg", r.Dir)
		if m, _ := filepath.Glob(filepath.Join(pkgDir, "*.tar.*")); len(m) > 0 {
			sort.Strings(m)
			if v := versionFromTarball(m[len(m)-1], r.PKGNAM); v != "" {
				version = v
			}
		}
	}
	if version == "" || strings.ContainsAny(version, "$`") {
		version = r.Name
	}
	env["VERSION"] = version
	env["PKGVER"] = strings.ReplaceAll(version, "-", "_")
	env["PKGSRC"] = version
	if i := strings.Index(version, "-"); i > 0 {
		env["PKGSRC"] = version[:i]
	}
	if env["SRCVER"] == "" {
		env["SRCVER"] = version
	}
	env["PKG"] = filepath.Join(c.Work, "buildllvm", "recipes", r.Name, "pkg")
	return env
}

func marchFlag(arch string) string {
	switch arch {
	case "loongarch64":
		return " -march=loongarch64"
	case "x86_64":
		return " -march=x86-64"
	}
	return ""
}

// unresolvedVars：展开后还剩下的 $VAR，多半是要靠脚本逻辑算的量，报出来让人知道
func unresolvedVars(r *SBRecipe, env map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	check := func(raw string) {
		s := expandRecipeVars(raw, env)
		for _, m := range recipeVarRE.FindAllStringSubmatch(s, -1) {
			name := m[1]
			if name == "" {
				name = m[2]
			}
			if name != "" && !seen[name] {
				seen[name] = true
				out = append(out, "$"+name)
			}
		}
	}
	for _, g := range r.ConfigureArgs {
		for _, s := range g {
			check(s)
		}
	}
	for _, g := range [][][]string{r.CMakeArgs, r.MesonArgs, r.QMakeArgs, r.MakeCmds} {
		for _, args := range g {
			for _, s := range args {
				check(s)
			}
		}
	}
	sort.Strings(out)
	return out
}

func printRecipeArgs(tool string, groups [][]string) {
	for _, g := range groups {
		fmt.Printf("%s %v\n", tool, g)
	}
}

// versionFromTarball：从 <包名>-<版本>.tar.* 里取版本
func versionFromTarball(p, pkgname string) string {
	base := filepath.Base(p)
	base = strings.TrimPrefix(base, pkgname+"-")
	if i := strings.Index(base, ".tar"); i > 0 {
		base = base[:i]
	}
	if strings.Contains(base, "$") || base == "" || base == filepath.Base(p) {
		return ""
	}
	return base
}

var recipeVarRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

func expandRecipeVars(s string, env map[string]string) string {
	if s == "" {
		return ""
	}
	for {
		i := strings.Index(s, "${")
		if i < 0 {
			break
		}
		j := strings.IndexByte(s[i:], '}')
		if j < 0 {
			break
		}
		j += i
		inner := s[i+2 : j]
		name, def := inner, ""
		if k := strings.Index(inner, ":-"); k >= 0 {
			name, def = inner[:k], expandRecipeVars(inner[k+2:], env)
		} else if k := strings.Index(inner, "-"); k >= 0 {
			name, def = inner[:k], inner[k+1:]
		}
		val := def
		if v, ok := env[name]; ok && v != "" {
			val = v
		}
		s = s[:i] + val + s[j+1:]
	}
	return recipeVarRE.ReplaceAllStringFunc(s, func(m string) string {
		sm := recipeVarRE.FindStringSubmatch(m)
		for _, k := range sm[1:] {
			if k != "" {
				if v, ok := env[k]; ok {
					return v
				}
				return m
			}
		}
		return m
	})
}

func expandRecipeArgs(args []string, env map[string]string) []string {
	out := make([]string, 0, len(args))
	for _, x := range args {
		out = append(out, expandRecipeVars(x, env))
	}
	return out
}

func (a *App) execIn(dir string, env map[string]string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = envList(env)
	if a.log != nil {
		a.log.Build("执行：%s %s", name, strings.Join(args, " "))
	}
	return cmd.Run()
}

func envList(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

func copyRecipeFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(in, out)
	return err
}

// containsShellSubst：表达式里是否还有要 shell 现算的部分（$() 或反引号）
func containsShellSubst(s string) bool {
	return strings.Contains(s, "$(") || strings.Contains(s, "`")
}
