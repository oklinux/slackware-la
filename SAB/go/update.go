package main

// update.go —— --update：按配方的官方源（git / 官方下载地址）拉该包的最新源码
//
//	./sab --buildllvm <包名> --update
//	./sab --buildgcc  <包名> --update
//
// 取源顺序：
//  1. 配方有 Git：git ls-remote 看标签，能对上配方版本就用该标签，否则用默认分支最新提交；
//     再 git archive 成 <包名>-<版本>.tar.gz 放进 work/pkg/<目录>，与原 SlackBuild 的源码名对齐。
//  2. 配方没有 Git 但有 Download：地址是文件就直接下；是目录就列出目录挑最新匹配的 tarball。
//  3. 两者都没有：明确报错，不猜地址、不编 URL。

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var reTarName = regexp.MustCompile(`\.(tar\.(gz|xz|bz2|lz|lzma|zst)|tgz|tbz2?|txz|zip)$`)

// tagVersion：把 git 标签换成能进文件名的版本号
// （gcc 的标签是 releases/gcc-15.2.0，kde 的常见 v24.08.0，都不适合直接当文件名）
func tagVersion(tag string) string {
	v := strings.TrimSpace(tag)
	for _, pre := range []string{"releases/gcc-", "releases/", "refs/tags/"} {
		v = strings.TrimPrefix(v, pre)
	}
	v = strings.TrimPrefix(v, "v")
	v = strings.ReplaceAll(v, "/", "-")
	if v == "" {
		return ""
	}
	for _, c := range v {
		if !(c == '.' || c == '-' || c == '_' || c == '+' || c == '~' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return ""
		}
	}
	return v
}

// updateBeforeBuild：--buildllvm/--buildgcc 的专用计划（gcc、glibc、qt5、qt6、x11）在开编前
// 也按同一套官方源规则拉最新源码，写进各自默认的源码目录。
func (a *App) updateBeforeBuild(name string) error {
	if !a.cfg.Update {
		return nil
	}
	r, ok := SBRecipes[name]
	if !ok {
		return fmt.Errorf("配方表里没有 %s，无法按官方源拉最新源码", name)
	}
	if r.Git == "" && r.Download == "" {
		a.log.Warn("--update：%s 的配方没有官方 git 也没有官方下载地址，沿用现有源码目录", name)
		return nil
	}
	got, err := a.updateRecipeSource(&r)
	if err != nil {
		return err
	}
	a.log.Info("--update：%s 源码就绪 %s", name, got)
	return nil
}

// verParts：把 1.2.3 / v1.2 / 1.2-rc1 之类拆成可比较的数字段
func verParts(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	v = strings.TrimPrefix(v, "V")
	var out []int
	for _, seg := range regexp.MustCompile(`[0-9]+`).FindAllString(v, -1) {
		n, _ := strconv.Atoi(seg)
		out = append(out, n)
	}
	return out
}

func verCmp(a, b string) int {
	x, y := verParts(a), verParts(b)
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] != y[i] {
			if x[i] < y[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(x) < len(y):
		return -1
	case len(x) > len(y):
		return 1
	}
	return 0
}

// looksPrerelease：rc/alpha/beta/pre 之类的标签排在正式版之后
func looksPrerelease(tag string) bool {
	l := strings.ToLower(tag)
	for _, k := range []string{"rc", "alpha", "beta", "-pre", "preview", "dev", "snapshot"} {
		if strings.Contains(l, k) {
			return true
		}
	}
	return false
}

func runOut(dir string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// gitTags：仓库全部标签（去掉 ^{} 重复项）
func gitTags(gitURL string) []string {
	out, err := runOut("", "git", "ls-remote", "--tags", "--refs", gitURL)
	if err != nil {
		return nil
	}
	var tags []string
	for _, line := range strings.Split(out, "\n") {
		fd := strings.Fields(line)
		if len(fd) != 2 {
			continue
		}
		tags = append(tags, strings.TrimPrefix(fd[1], "refs/tags/"))
	}
	sort.Strings(tags)
	return tags
}

// httpGet：下载到文件，带 UA 与重试
func httpGetFile(url, dest string) error {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", "sab/1.0 (slackware-la build tooling)")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * 400 * time.Millisecond)
			continue
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			if resp.StatusCode == 429 || resp.StatusCode >= 500 {
				time.Sleep(time.Duration(attempt+1) * 900 * time.Millisecond)
				continue
			}
			return lastErr
		}
		f, err := os.Create(dest)
		if err != nil {
			resp.Body.Close()
			return err
		}
		_, cerr := io.Copy(f, resp.Body)
		resp.Body.Close()
		f.Close()
		if cerr != nil {
			lastErr = cerr
			continue
		}
		return nil
	}
	return lastErr
}

func httpGetText(url string) (string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "sab/1.0 (slackware-la build tooling)")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

// pickNewestArchive：从目录页面里挑最新的 tarball
func pickNewestArchive(page, pkg, dlURL string) string {
	var best string
	var bestVer string
	for {
		i := strings.Index(page, `href="`)
		if i < 0 {
			break
		}
		page = page[i+6:]
		j := strings.Index(page, `"`)
		if j < 0 {
			break
		}
		h := page[:j]
		page = page[j+1:]
		if strings.HasPrefix(h, "http") || strings.HasPrefix(h, "?") || strings.HasSuffix(h, "/") {
			continue
		}
		if !reTarName.MatchString(h) {
			continue
		}
		low := strings.ToLower(h)
		if pkg != "" && !strings.Contains(low, strings.ToLower(pkg)) {
			// 目录里混着别的包时，退一步：名字里带 pkg 前缀也认
			if !strings.HasPrefix(low, strings.ToLower(pkg)) {
				continue
			}
		}
		if looksPrerelease(h) {
			continue
		}
		v := regexp.MustCompile(`[0-9]+(?:\.[0-9]+)+`).FindString(h)
		if v == "" {
			v = h
		}
		if best == "" || verCmp(v, bestVer) > 0 {
			best, bestVer = h, v
		}
	}
	if best == "" {
		return ""
	}
	return strings.TrimRight(dlURL, "/") + "/" + best
}

// updateRecipeSource：把该配方的最新源码放进 work/pkg/<目录>
func (a *App) updateRecipeSource(r *SBRecipe) (string, error) {
	pkgDir := filepath.Join(a.cfg.Root, "work", "pkg", r.Dir)
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		return "", err
	}
	ver := ""
	if !containsShellSubst(r.VersionExpr) {
		ver = strings.TrimSpace(r.VersionExpr)
		if i := strings.Index(ver, ":-"); i >= 0 {
			ver = strings.TrimSuffix(strings.TrimPrefix(ver, "${VERSION"), "}")
		}
		ver = strings.Trim(ver, `"'`)
	}

	// 1) 官方 git
	if r.Git != "" {
		if _, err := exec.LookPath("git"); err != nil {
			return "", fmt.Errorf("要拉官方 git 但本机没有 git：%s", r.Git)
		}
		a.log.Info("--update：%s 从官方 git 拉取 %s", r.Name, r.Git)
		tags := gitTags(r.Git)
		ref := ""
		if ver != "" {
			for _, t := range tags {
				if verCmp(t, ver) == 0 {
					ref = t
					break
				}
			}
		}
		if ref == "" && len(tags) > 0 {
			// 配方版本对不上标签时，取最新正式版标签
			for _, t := range tags {
				if looksPrerelease(t) {
					continue
				}
				if ref == "" || verCmp(t, ref) > 0 {
					ref = t
				}
			}
		}
		cloneDir := filepath.Join(a.cfg.Work, "buildllvm", "recipes", r.Name, "git")
		os.RemoveAll(cloneDir)
		args := []string{"clone", "--depth", "1"}
		if ref != "" {
			args = append(args, "--branch", ref)
		}
		args = append(args, r.Git, cloneDir)
		if out, err := runOut("", "git", args...); err != nil {
			return "", fmt.Errorf("git clone 失败：%v %s", err, strings.TrimSpace(out))
		}
		if ref != "" {
			if tv := tagVersion(ref); tv != "" {
				// 标签本身带包名前缀（glibc-2.41、xz-5.8）时去掉，免得包名重复
				tv = strings.TrimPrefix(tv, r.PKGNAM+"-")
				if tv != "" {
					ver = tv
				}
			}
		}
		if ver == "" {
			ver = time.Now().Format("20060102")
		}
		name := fmt.Sprintf("%s-%s.tar.gz", r.PKGNAM, ver)
		dest := filepath.Join(pkgDir, name)
		prefix := fmt.Sprintf("%s-%s", r.PKGNAM, ver)
		out, err := runOut(cloneDir, "git", "archive", "--format=tar.gz", "--prefix="+prefix+"/", "-o", dest, "HEAD")
		if err != nil {
			return "", fmt.Errorf("git archive 失败：%v %s", err, strings.TrimSpace(out))
		}
		a.log.Info("--update：已生成源码 %s（%s）", dest, refOrHead(ref))
		return dest, nil
	}

	// 2) 官方下载地址
	if r.Download != "" {
		a.log.Info("--update：%s 从官方下载地址取最新源码 %s", r.Name, r.Download)
		target := r.Download
		if !reTarName.MatchString(target) {
			page, err := httpGetText(strings.TrimRight(target, "/") + "/")
			if err != nil {
				return "", fmt.Errorf("列目录失败：%v", err)
			}
			u := pickNewestArchive(page, r.PKGNAM, target)
			if u == "" {
				return "", fmt.Errorf("目录 %s 里没找到 %s 的 tarball", target, r.PKGNAM)
			}
			target = u
		}
		dest := filepath.Join(pkgDir, path.Base(target))
		if err := httpGetFile(target, dest); err != nil {
			return "", fmt.Errorf("下载失败：%v", err)
		}
		if fi, err := os.Stat(dest); err != nil || fi.Size() == 0 {
			return "", fmt.Errorf("下载下来是空文件：%s", dest)
		}
		a.log.Info("--update：已下载 %s", dest)
		return dest, nil
	}

	return "", fmt.Errorf("%s 没有官方 git 也没有官方下载地址，--update 无法取源（不猜地址）", r.Name)
}

func refOrHead(ref string) string {
	if ref == "" {
		return "默认分支 HEAD"
	}
	return ref
}

// syncBuildEnvFor：个别包自身就是用某个编译器做的，不能被选择覆盖。
// gcc 要用 gcc 编、glibc 要用 gcc 编（clang 目前编不动），其余包按用户选的编译器走。
func (a *App) syncBuildEnvFor(pkg string) {
	switch pkg {
	case "gcc", "glibc":
		if a.cfg.BuildTool == "llvm" {
			a.log.Warn("%s 必须用 gcc 编（clang 编不了），本包改用 CC=gcc CXX=g++", pkg)
		}
		os.Setenv("CC", "gcc")
		os.Setenv("CXX", "g++")
	case "llvm":
		os.Setenv("CC", "clang")
		os.Setenv("CXX", "clang++")
	default:
		// 其余包沿用 main 里按 --buildllvm/--buildgcc 设好的编译器
	}
}

// applyBuildTool：按 --buildllvm / --buildgcc 选定编译器，导出到本进程环境。
// 各构建计划都以 append(os.Environ(), ...) 组环境，所以这里设一次就全程生效，
// 配方里的配置/编译/安装命令同样继承。
func (a *App) applyBuildTool() {
	switch a.cfg.BuildTool {
	case "llvm":
		os.Setenv("CC", "clang")
		os.Setenv("CXX", "clang++")
		a.log.Build("编译器：llvm（CC=clang CXX=clang++）")
	case "gcc":
		os.Setenv("CC", "gcc")
		os.Setenv("CXX", "g++")
		a.log.Build("编译器：gcc（CC=gcc CXX=g++）")
	default:
		return
	}
	cc, cxx := os.Getenv("CC"), os.Getenv("CXX")
	for _, bin := range []string{cc, cxx} {
		if _, err := exec.LookPath(bin); err != nil {
			a.log.Warn("选择的编译器 %s 不在 PATH 上，构建会在用到它时报错", bin)
		}
	}
}
