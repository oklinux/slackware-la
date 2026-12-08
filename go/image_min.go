package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------- 最小镜像：只取能跑 configure/make/gcc 的那批包 ----------
//
// 全量六组是 2.1G 包、解出 14G，做实验太重。这条路径只按白名单
// 取三四十个包，下载量 100~150M，解开 400~600M，够起容器跑 configure。

var minimalPkgs = []string{
	// a: 基础用户态
	"aaa_base", "bash", "coreutils", "tar", "gzip", "xz", "bzip2", "zstd",
	"sed", "grep", "gawk", "findutils", "diffutils", "patch", "file",
	"util-linux", "pkgtools", "shadow", "e2fsprogs", "sysklogd", "procps",
	// l: 运行库
	"glibc", "zlib", "ncurses", "readline", "gmp", "mpfr", "mpc", "isl",
	"libxcrypt", "attr", "acl", "elfutils",
	// d: 编译工具
	"binutils", "gcc", "gcc-g++", "make", "m4", "bison", "flex",
	"pkg-config", "autoconf", "automake",
}

type httpSrc struct {
	base string // http://host/slackwareloong/slackwareloong64-current/slackware64
}

func (h httpSrc) list(group string) ([]string, error) {
	url := fmt.Sprintf("%s/%s/", strings.TrimRight(h.base, "/"), group)
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, tok := range strings.Split(string(body), `"`) {
		tok = path.Base(tok)
		if strings.HasSuffix(tok, ".txz") && !strings.Contains(tok, "/") {
			out = append(out, tok)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (h httpSrc) fetch(group, file, dstDir string, client *http.Client) error {
	url := fmt.Sprintf("%s/%s/%s", strings.TrimRight(h.base, "/"), group, file)
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	tmp := path.Join(dstDir, file+".part")
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, resp.Body)
	f.Close()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if n < 1024 {
		os.Remove(tmp)
		return fmt.Errorf("文件过小（%d 字节）", n)
	}
	return os.Rename(tmp, path.Join(dstDir, file))
}

// 白名单里每个名字在目录列表中找形如 name-1.2.3-xxx-1.txz 的文件，取版本最高那个
func pickVersion(files []string, name string) string {
	var best string
	for _, f := range files {
		if f == name+".txz" || strings.HasPrefix(f, name+"-") {
			if !strings.HasPrefix(f, name+"-") {
				continue
			}
			// 排除前缀相同但其实是别的包，如 gcc 与 gcc-g++
			rest := strings.TrimPrefix(f, name+"-")
			if rest != "" && rest[0] >= 'a' && rest[0] <= 'z' && rest[0] != 'v' {
				// name 后面紧跟字母，说明是另一个包名
				continue
			}
			if best == "" || f > best {
				best = f
			}
		}
	}
	return best
}

func (a *App) mkMinImage() int {
	c := a.cfg
	src := httpSrc{base: c.PkgMirror}
	dl := path.Join(c.Root, "rootfs-pkgs")
	rootfs := path.Join(c.Root, "rootfs")
	a.log.Build("SAB 造最小镜像：白名单 %d 个包", len(minimalPkgs))

	if c.ForceRebuild {
		a.log.Info("强制重建：删旧 rootfs 与包缓存")
		os.RemoveAll(rootfs)
		os.RemoveAll(dl)
	}
	for _, d := range []string{dl, path.Join(rootfs, "var", "log", "packages"),
		path.Join(rootfs, "var", "log", "scripts"), path.Join(rootfs, "tmp")} {
		os.MkdirAll(d, 0o755)
	}

	// 1. 拿目录列表（按组各一次）
	groups := map[string][]string{}
	for _, g := range []string{"a", "l", "d"} {
		files, err := src.list(g)
		if err != nil {
			a.log.Err("列目录失败 %s/%s：%v", c.PkgMirror, g, err)
			return 1
		}
		groups[g] = files
		a.log.Sync("组 %s 目录内 %d 个包", g, len(files))
	}

	// 2. 白名单匹配 + 下载
	type job struct{ g, f string }
	var jobs []job
	seen := map[string]bool{}
	for _, name := range minimalPkgs {
		hit := ""
		g := ""
		for _, cand := range []string{"a", "l", "d"} {
			if f := pickVersion(groups[cand], name); f != "" {
				hit, g = f, cand
				break
			}
		}
		if hit == "" {
			a.log.Warn("源里找不到 %s，跳过", name)
			continue
		}
		if seen[hit] {
			continue
		}
		seen[hit] = true
		jobs = append(jobs, job{g, hit})
	}
	a.log.Info("命中 %d 个包，开始下载", len(jobs))

	client := &http.Client{Timeout: 300 * time.Second}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	var mu sync.Mutex
	okN, failN := 0, 0
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()
			gd := path.Join(dl, j.g)
			mu.Lock()
			os.MkdirAll(gd, 0o755)
			mu.Unlock()
			if exists(path.Join(gd, j.f)) {
				mu.Lock()
				okN++
				mu.Unlock()
				return
			}
			if err := src.fetch(j.g, j.f, gd, client); err != nil {
				a.log.Warn("下载失败 %s：%v", j.f, err)
				mu.Lock()
				failN++
				mu.Unlock()
				return
			}
			mu.Lock()
			okN++
			mu.Unlock()
		}(j)
	}
	wg.Wait()
	a.log.Info("下载完成：成功 %d，失败 %d", okN, failN)
	if failN > 0 {
		a.log.Warn("有包没下全，解出来的 rootfs 可能缺东西")
	}

	return a.unpackAndImport(dl, rootfs, true)
}

// 共用尾部：解包 → 修补 → import → 自检
func (a *App) unpackAndImport(dl, rootfs string, minimal bool) int {
	c := a.cfg
	unpacked := 0
	for _, g := range []string{"a", "ap", "d", "e", "l", "n"} {
		gd := path.Join(dl, g)
		ents, err := os.ReadDir(gd)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".txz") {
				continue
			}
			pkg := path.Join(gd, e.Name())
			cmd := execCommand("tar", "-xJf", pkg, "-C", rootfs,
				"--exclude=./install", "--exclude=./install/*",
				"--exclude=install", "--exclude=install/*")
			if out, err := cmd.CombinedOutput(); err != nil {
				a.log.Warn("解包失败 %s：%s", e.Name(), firstLine(string(out)))
				continue
			}
			name := strings.TrimSuffix(e.Name(), ".txz")
			os.WriteFile(path.Join(rootfs, "var", "log", "packages", name), []byte(""), 0o644)
			unpacked++
		}
	}
	got := countFiles(path.Join(rootfs, "var", "log", "packages"), "")
	a.log.Info("已登记 %d 个包（解包 %d）", got, unpacked)
	if got < 10 {
		a.log.Err("解包数量异常（%d），放弃", got)
		return 1
	}

	if !exists(path.Join(rootfs, "bin", "bash")) {
		a.log.Err("rootfs 里没有 /bin/bash")
		return 1
	}
	if !exists(path.Join(rootfs, "bin", "sh")) {
		if err := os.Symlink("bash", path.Join(rootfs, "bin", "sh")); err != nil {
			a.log.Warn("补 /bin/sh 失败：%v", err)
		}
	}
	for _, m := range []string{"proc", "sys", "dev", "dev/pts", "tmp", "etc"} {
		os.MkdirAll(path.Join(rootfs, m), 0o755)
	}
	a.chrootRun(rootfs, "/sbin/ldconfig")
	a.chrootRun(rootfs, "/usr/sbin/update-ca-certificates", "--fresh")

	if err := a.dockerImport(rootfs, c.DockerImage); err != nil {
		a.log.Err("%v", err)
		return 1
	}
	a.stampImage(c.DockerImage)

	// 自检
	a.log.Build("验证镜像里的工具链")
	miss := 0
	checks := []string{"bash", "sh", "make", "gcc", "ld", "cc", "tar", "xz", "sed", "awk", "installpkg"}
	for _, t := range checks {
		out, err := execCommand("docker", "run", "--rm", "--entrypoint", "/bin/sh",
			c.DockerImage, "-c", "command -v "+t).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) == "" {
			a.log.Warn("  缺 %s", t)
			miss++
		}
	}
	sz := execCommand("docker", "images", "--format", "{{.Size}}", c.DockerImage)
	szOut, _ := sz.Output()
	a.log.Build("镜像就绪：%s 大小 %s，缺 %d 项", c.DockerImage, firstLine(string(szOut)), miss)
	return 0
}
