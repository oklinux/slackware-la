package main

// buildrecipe.go — 全量 SlackBuild 生成的 Go 配方执行入口。
// 1151 个唯一包的定义在 sb_recipes_gen.go（由 buildllvm/sb2go_converter.py 生成，
// 生成前会按 patches/slackbuild 下的补丁核对/套用我们的 SlackBuild 修正）。
// 这里不调用 bash SlackBuild：按配方里的工具类型、参数和命令直接执行。

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

func (a *App) runBuildRecipe() int {
	c := a.cfg
	name := c.LLVMPkg
	r, ok := SBRecipes[name]
	if !ok {
		a.log.Err("--llvm-pkg %q 没有对应的 Go 配方", name)
		a.log.Result("llvm", "FAIL", 2)
		return 2
	}
	if r.Tool == "xorg" {
		return a.runBuildXorg()
	}
	pkgDir := filepath.Join(c.Root, "work", "pkg", r.Dir)
	if c.LLVMDry {
		fmt.Printf("== Go 配方：%s（目录 work/pkg/%s）==\n", r.Name, r.Dir)
		fmt.Printf("PKGNAM=%s VERSION=%s BUILD=%s 工具=%s 源码=%s\n", r.PKGNAM, r.VersionExpr, r.Build, r.Tool, r.SourceHint)
		printRecipeArgs("configure", r.ConfigureArgs)
		printRecipeArgs("cmake", r.CMakeArgs)
		printRecipeArgs("meson", r.MesonArgs)
		printRecipeArgs("qmake", r.QMakeArgs)
		for _, m := range r.MakeCmds {
			fmt.Printf("make: %v\n", m)
		}
		for _, p := range r.SlackBuildPatches {
			fmt.Printf("SlackBuild 补丁（已在原脚本/参数上核对）: %s\n", p)
		}
		return 0
	}
	env := recipeEnv(a, &r)
	// 解析源码目录
	srcHint := expandRecipeVars(r.SourceHint, env)
	if containsShellSubst(r.VersionExpr) || containsShellSubst(r.SourceHint) {
		a.log.Err("%s：配方里的 VERSION/源码名仍含 shell 命令替换，无法直接求值：%q", name, r.VersionExpr)
		a.log.Result("llvm", "FAIL", 1)
		return 1
	}
	var tarball string
	updated := ""
	// --update：先从官方 git / 官方下载地址拉最新源码，再按配方编译
	if c.Update {
		got, err := a.updateRecipeSource(&r)
		if err != nil {
			a.log.Err("--update 取源失败：%v", err)
			a.log.Result("llvm", "FAIL", 1)
			return 1
		}
		tarball, updated = got, got
	}
	if tarball == "" && srcHint != "" && !strings.ContainsAny(srcHint, "*?") {
		tarball = filepath.Join(pkgDir, srcHint)
	}
	if tarball == "" {
		m, _ := filepath.Glob(filepath.Join(pkgDir, "*.tar.*"))
		if len(m) > 0 {
			tarball = m[0]
		}
	}
	buildRoot := filepath.Join(c.Work, "buildllvm", "recipes", r.Name)
	srcRoot := filepath.Join(buildRoot, "src")
	if err := os.MkdirAll(srcRoot, 0755); err != nil {
		a.log.Err("创建构建目录失败：%v", err)
		return 1
	}
	workDir := ""
	if _, err := os.Stat(tarball); err == nil {
		if err := a.execIn(srcRoot, env, "tar", "-xf", tarball); err != nil {
			a.log.Err("解包 %s 失败：%v", tarball, err)
			return 1
		}
		entries, _ := os.ReadDir(srcRoot)
		for _, e := range entries {
			if e.IsDir() {
				workDir = filepath.Join(srcRoot, e.Name())
				break
			}
		}
	}
	if workDir == "" {
		a.log.Err("%s：在 %s 找不到可解包的源码 tarball（需要 %q）", name, pkgDir, srcHint)
		return 1
	}
	pkgRoot := filepath.Join(buildRoot, "pkg")
	_ = os.RemoveAll(pkgRoot)
	_ = os.MkdirAll(pkgRoot, 0755)
	env["PKG"] = pkgRoot
	env["DESTDIR"] = pkgRoot
	for _, args := range r.ConfigureArgs {
		cmd := append([]string{"./configure"}, args...)
		if err := a.execIn(workDir, env, cmd[0], cmd[1:]...); err != nil {
			a.log.Err("configure 失败：%v", err)
			return 1
		}
	}
	for _, args := range r.CMakeArgs {
		cmd := append([]string{"cmake"}, args...)
		if err := a.execIn(workDir, env, cmd[0], cmd[1:]...); err != nil {
			a.log.Err("cmake 失败：%v", err)
			return 1
		}
	}
	for _, args := range r.MesonArgs {
		cmd := append([]string{"meson"}, args...)
		if err := a.execIn(workDir, env, cmd[0], cmd[1:]...); err != nil {
			a.log.Err("meson 失败：%v", err)
			return 1
		}
	}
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
	// 打包为 Slackware txz（需要 slack-desc；没有则报错，不伪造包）
	desc := filepath.Join(pkgDir, "slack-desc")
	if _, err := os.Stat(desc); err != nil {
		a.log.Err("%s：缺少 slack-desc（%s），配方无法生成标准 Slackware 包", name, desc)
		return 1
	}
	if err := os.MkdirAll(filepath.Join(pkgRoot, "install"), 0755); err != nil {
		return 1
	}
	if err := copyRecipeFile(desc, filepath.Join(pkgRoot, "install", "slack-desc")); err != nil {
		return 1
	}
	doinst := filepath.Join(pkgDir, "doinst.sh")
	if _, err := os.Stat(doinst); err == nil {
		_ = copyRecipeFile(doinst, filepath.Join(pkgRoot, "install", "doinst.sh"))
	}
	version := expandRecipeVars(r.VersionExpr, env)
	// --update 换了源码，版本以新 tarball 名为准，免得包名还挂着旧版本
	if updated != "" {
		if v := versionFromTarball(updated, r.PKGNAM); v != "" {
			if v != version {
				a.log.Build("--update：%s 版本 %s -> %s（按新源码）", name, version, v)
			}
			version = v
		}
	}
	build := expandRecipeVars(r.Build, env)
	out := fmt.Sprintf("%s-%s-%s-%s.txz", r.PKGNAM, version, c.PkgArch, build)
	outPath := filepath.Join(c.Out, out)
	if err := os.MkdirAll(c.Out, 0755); err != nil {
		return 1
	}
	// 打包走 Go 版 makepkg（-l y 处理符号链接、doinst.sh 合并），不再用外部 tar 手搓
	if rc := goMakepkgIn(pkgRoot, []string{"-l", "y", "-c", "n", outPath}); rc != 0 {
		a.log.Err("打包失败（makepkg 退出码 %d）", rc)
		return 1
	}
	a.log.Build("配方产物：%s", outPath)
	return 0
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

func printRecipeArgs(tool string, groups [][]string) {
	for _, g := range groups {
		fmt.Printf("%s %v\n", tool, g)
	}
}

func containsShellSubst(s string) bool {
	return strings.Contains(s, "$(") || strings.Contains(s, "`")
}

func recipeEnv(a *App, r *SBRecipe) map[string]string {
	c := a.cfg
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i > 0 {
			env[kv[:i]] = kv[i+1:]
		}
	}
	env["CWD"] = filepath.Join(c.Root, "work", "pkg", r.Dir)
	env["PKGNAM"] = r.PKGNAM
	env["VERSION"] = expandRecipeVars(r.VersionExpr, env)
	env["BUILD"] = expandRecipeVars(r.Build, env)
	env["ARCH"] = "loongarch64"
	env["PKGARCH"] = c.PkgArch
	env["LIBDIRSUFFIX"] = "64"
	env["OUT"] = c.Out
	return env
}

var recipeVarRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

func expandRecipeVars(s string, env map[string]string) string {
	if s == "" {
		return ""
	}
	// ${VERSION:-默认值} 在源码名/版本表达式中常见，简单取默认值分支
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
		val := ""
		name := inner
		if k := strings.Index(inner, ":-"); k >= 0 {
			name = inner[:k]
			val = inner[k+2:]
			val = expandRecipeVars(val, env)
		} else if k := strings.Index(inner, "-"); k >= 0 {
			name = inner[:k]
			val = inner[k+1:]
		} else if k := strings.Index(inner, ":="); k >= 0 {
			name = inner[:k]
			val = inner[k+2:]
		}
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
	_, err = io.Copy(out, in)
	return err
}
