package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ---------- git 仓库 → Slackware 源码包 ----------
//
// --newpkg 除了吃 tar/目录，还能吃 git 仓库：clone（默认 --depth 1）→ 检出
// 指定 ref → 去掉 .git → 打成 <仓库名>-<版本>.tar.xz → 再走常规导入流程。
//
// 为什么不直接 git archive 远程仓库：archive 只对本地仓库有效，而且不带子模块。
// 所以统一先 clone；没子模块时用 git archive 打（干净、不带 .git），
// 开了 --git-submodules 才整树复制并剥掉所有 .git（子模块的 .git 是文件）。

var (
	shaRe  = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	tagRe  = regexp.MustCompile(`^v?([0-9][0-9A-Za-z._+-]*)$`)
	descRe = regexp.MustCompile(`^v?([0-9][^-]*)-([0-9]+)-g([0-9a-f]+)`)
)

func isGitSpec(raw string) bool {
	s := strings.TrimSuffix(strings.TrimSpace(raw), "/")
	if strings.HasPrefix(s, "git@") || strings.HasPrefix(s, "git://") ||
		strings.HasPrefix(s, "ssh://") || strings.HasPrefix(s, "git+") {
		return true
	}
	if strings.HasSuffix(s, ".git") {
		return true
	}
	if !strings.Contains(s, "://") {
		if abs, err := filepath.Abs(s); err == nil {
			if exists(filepath.Join(abs, ".git")) {
				return true
			}
		}
	}
	return false
}

// cJSON 这类仓库名要保留大小写；只把路径里的非法字符换掉
func gitRepoName(raw string) string {
	s := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(raw), "/"), ".git")
	if i := strings.LastIndexAny(s, ":/\\"); i >= 0 {
		s = s[i+1:]
	}
	return sanitizePkgName(s)
}

func (a *App) gitEnv() []string {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_LFS_SKIP_SMUDGE=1")
	if a.cfg.Proxy != "" {
		env = append(env, "http_proxy="+a.cfg.Proxy, "https_proxy="+a.cfg.Proxy,
			"HTTP_PROXY="+a.cfg.Proxy, "HTTPS_PROXY="+a.cfg.Proxy, "no_proxy="+a.cfg.NoProxy)
	}
	return env
}

func (a *App) gitRun(dir string, args ...string) error {
	full := args
	full = append([]string{"-c", "protocol.file.allow=always"}, full...)
	if dir != "" {
		full = append([]string{"-C", dir}, full...)
	}
	cmd := exec.Command("git", full...)
	cmd.Env = a.gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s：%s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return nil
}

func (a *App) gitOut(dir string, args ...string) (string, error) {
	full := args
	full = append([]string{"-c", "protocol.file.allow=always"}, full...)
	if dir != "" {
		full = append([]string{"-C", dir}, full...)
	}
	cmd := exec.Command("git", full...)
	cmd.Env = a.gitEnv()
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func (a *App) exportGit(raw string) (string, error) {
	c := a.cfg
	name := gitRepoName(raw)
	if name == "" {
		return "", fmt.Errorf("推不出仓库名：%s", raw)
	}
	ref := strings.TrimSpace(c.NewGitRef)
	depth := strings.TrimSpace(c.NewGitDepth)
	if depth == "" {
		depth = "1"
	}
	dir := filepath.Join(c.Work, "cache", "git", name)
	local := !strings.Contains(raw, "://") && !strings.HasPrefix(raw, "git@")

	if c.NewForce {
		os.RemoveAll(dir)
	}

	if local && !isDir(dir) && isDir(raw) {
		// 本地仓库直接拿来用，不复制
		dir = raw
		a.log.Info("git：用本地仓库 %s", dir)
	} else if !isDir(dir) {
		mkdirp(filepath.Dir(dir))
		args := []string{"clone"}
		if depth != "0" {
			args = append(args, "--depth", depth)
		}
		if ref != "" && !shaRe.MatchString(ref) {
			args = append(args, "--branch", ref)
		}
		args = append(args, raw, dir)
		a.log.Info("git：clone %s（depth=%s ref=%s）", raw, depth, firstNonEmpty(ref, "HEAD"))
		if err := a.gitRun("", args...); err != nil {
			a.log.Warn("浅克隆失败，退回全量：%v", err)
			os.RemoveAll(dir)
			if err := a.gitRun("", "clone", raw, dir); err != nil {
				return "", err
			}
		}
	} else {
		a.log.Info("git：复用已有克隆 %s（--force 会重克隆）", dir)
		if !local {
			fa := []string{"fetch", "--tags", "--prune"}
			if depth != "0" {
				fa = append(fa, "--depth", depth)
			}
			fa = append(fa, "origin")
			if err := a.gitRun(dir, fa...); err != nil {
				a.log.Warn("fetch 失败，按本地内容继续：%v", err)
			}
		}
	}

	// ref 是裸 sha 时 clone --branch 用不了，单独取
	if ref != "" && shaRe.MatchString(ref) {
		if err := a.gitRun(dir, "fetch", "--depth", "1", "origin", ref); err != nil {
			a.gitRun(dir, "fetch", "origin")
		}
		if err := a.gitRun(dir, "checkout", ref); err != nil {
			return "", err
		}
	} else if ref != "" {
		if err := a.gitRun(dir, "checkout", ref); err != nil {
			return "", err
		}
	}

	if c.NewGitSub {
		a.log.Info("git：拉子模块（--recursive）")
		if err := a.gitRun(dir, "submodule", "update", "--init", "--recursive"); err != nil {
			return "", err
		}
	}

	ver := a.gitVersion(dir, ref)
	top := fmt.Sprintf("%s-%s", name, ver)
	outDir := filepath.Join(c.Work, "cache", "import")
	mkdirp(outDir)
	out := filepath.Join(outDir, top+".tar.xz")
	os.Remove(out)
	if err := a.packGitTree(dir, out, top); err != nil {
		return "", err
	}
	if fi, err := os.Stat(out); err == nil {
		a.log.Info("git：导出 %s（%d 字节）", out, fi.Size())
	}
	return out, nil
}

// 版本优先级：--pkgver > ref 本身就是版本号 > git describe 的 tag > 日期_短 sha
func (a *App) gitVersion(dir, ref string) string {
	if v := strings.TrimSpace(a.cfg.NewPkgVer); v != "" {
		return v
	}
	if m := tagRe.FindStringSubmatch(ref); m != nil {
		return m[1]
	}
	if d, err := a.gitOut(dir, "describe", "--tags", "--always"); err == nil && d != "" {
		if m := descRe.FindStringSubmatch(d); m != nil {
			// 在 tag 之后还有提交：<tag>_git<日期>，别写成 1.2.3-5-gabc 那种
			return fmt.Sprintf("%s_git%s", m[1], time.Now().Format("20060102"))
		}
		if m := tagRe.FindStringSubmatch(d); m != nil {
			return m[1]
		}
	}
	sha, _ := a.gitOut(dir, "rev-parse", "--short=8", "HEAD")
	if sha == "" {
		sha = "00000000"
	}
	return time.Now().Format("20060102") + "_" + sha
}

func (a *App) packGitTree(dir, out, top string) error {
	if !a.cfg.NewGitSub {
		// 干净导出：git archive 天然不含 .git
		tmp := out + ".tar"
		defer os.Remove(tmp)
		if err := a.gitRun(dir, "archive", "--format=tar", "--prefix="+top+"/", "-o", tmp, "HEAD"); err != nil {
			return err
		}
		return xzFile(tmp, out)
	}
	// 带子模块：整树复制后剥 .git（子模块的 .git 是指向 gitdir 的文件）
	work := filepath.Join(a.cfg.Work, "cache", "import", "tree-"+top)
	os.RemoveAll(work)
	defer os.RemoveAll(work)
	dst := filepath.Join(work, top)
	mkdirp(dst)
	if err := exec.Command("cp", "-a", dir+"/.", dst).Run(); err != nil {
		return err
	}
	_ = filepath.WalkDir(dst, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Name() == ".git" {
			os.RemoveAll(p)
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	cmd := exec.Command("tar", "-C", work, "-I", "xz -T0 -6", "-cf", out, top)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func xzFile(tarPath, out string) error {
	cmd := exec.Command("xz", "-T0", "-6", "-c", tarPath)
	f, err := os.Create(out + ".part")
	if err != nil {
		return err
	}
	cmd.Stdout = f
	cmd.Stderr = os.Stderr
	err = cmd.Run()
	f.Close()
	if err != nil {
		os.Remove(out + ".part")
		return err
	}
	return os.Rename(out+".part", out)
}
