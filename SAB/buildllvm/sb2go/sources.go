package main

// sources.go —— 从官方镜像的 source 树里抓每个包的 .info（DOWNLOAD / HOMEPAGE），
// 据此给配方补官方源：官方下载地址、官方主页，以及由主页推出来的官方 git 仓库。
//
//	sb2go -fetch-sources [-mirror URL] [-out sources.map] [-jobs 16]
//
// 产出 sources.map，每行：包名 <TAB> 主页 <TAB> 下载 <TAB> git
// 空字段留成空串。配方生成时读这张表，不再现抓网络。

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

var httpc = &http.Client{Timeout: 30 * time.Second}

func get(url string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "sb2go/1.0 (slackware-la build tooling)")
		resp, err := httpc.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
			continue
		}
		body, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
			continue
		}
		if resp.StatusCode == 200 {
			return body, nil
		}
		lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			time.Sleep(time.Duration(attempt+1) * 800 * time.Millisecond)
			continue
		}
		return nil, lastErr
	}
	return nil, lastErr
}

// fileHrefs：目录页面里的文件名（不带结尾斜杠的条目）
func fileHrefs(page string) []string {
	var out []string
	for {
		i := strings.Index(page, `<a href="`)
		if i < 0 {
			break
		}
		page = page[i+9:]
		j := strings.Index(page, `"`)
		if j < 0 {
			break
		}
		h := page[:j]
		page = page[j+1:]
		if h == "" || strings.HasPrefix(h, "http") || strings.HasPrefix(h, "?") || strings.HasSuffix(h, "/") {
			continue
		}
		out = append(out, h)
	}
	return out
}

// parseURLFile：Slackware 的 <pkg>.url —— 一行或多行下载地址（源码 tarball 所在目录/文件）
func parseURLFile(b []byte) info {
	var it info
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") ||
			strings.HasPrefix(line, "ftp://") || strings.HasPrefix(line, "rsync://") {
			if it.Download == "" {
				it.Download = strings.TrimRight(line, "/")
			}
		}
	}
	return it
}

// hrefs：从目录页面里抽子目录名
func hrefs(page string) []string {
	var out []string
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
		if strings.HasSuffix(h, "/") && h != "../" && !strings.HasPrefix(h, "http") && !strings.HasPrefix(h, "?") {
			out = append(out, strings.TrimSuffix(h, "/"))
		}
	}
	return out
}

type info struct {
	Pkg      string
	Home     string
	Download string
}

// parseInfo：Slackware .info 里的 KEY="VALUE" 行
func parseInfo(b []byte) info {
	var it info
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.Index(line, "=")
		if i <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:i])
		v := strings.Trim(strings.TrimSpace(line[i+1:]), `"'`)
		switch k {
		case "HOMEPAGE":
			it.Home = v
		case "DOWNLOAD":
			it.Download = v
		}
	}
	return it
}

func fetchSources(mirror, out string, jobs int) int {
	base := strings.TrimRight(mirror, "/") + "/source/"
	idx, err := get(base)
	if err != nil {
		fmt.Fprintf(os.Stderr, "取 source 索引失败：%v\n", err)
		return 1
	}
	groups := hrefs(string(idx))
	sort.Strings(groups)

	// 组 → 包目录
	type job struct{ group, pkg string }
	var jobsList []job
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, jobs)
	for _, g := range groups {
		page, err := get(base + g + "/")
		if err != nil {
			fmt.Fprintf(os.Stderr, "跳过组 %s：%v\n", g, err)
			continue
		}
		for _, sub := range hrefs(string(page)) {
			j := job{group: g, pkg: sub}
			mu.Lock()
			jobsList = append(jobsList, j)
			mu.Unlock()
		}
	}
	fmt.Printf("共 %d 组、%d 个包目录，开始抓 .info\n", len(groups), len(jobsList))

	type result struct {
		pkg  string
		info info
		ok   bool
	}
	results := make([]result, 0, len(jobsList))
	resMu := sync.Mutex{}
	done := 0
	for _, j := range jobsList {
		wg.Add(1)
		sem <- struct{}{}
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()
			var it info
			body, err := get(base + j.group + "/" + j.pkg + "/" + j.pkg + ".url")
			if err == nil {
				it = parseURLFile(body)
			}
			if it.Download == "" && it.Home == "" {
				if b, e := get(base + j.group + "/" + j.pkg + "/" + j.pkg + ".info"); e == nil {
					it = parseInfo(b)
				}
			}
			if it.Download == "" && it.Home == "" {
				body2, err2 := get(base + j.group + "/" + j.pkg + "/")
				if err2 == nil {
					for _, f := range fileHrefs(string(body2)) {
						if !strings.HasSuffix(f, ".url") {
							continue
						}
						if b2, err3 := get(base + j.group + "/" + j.pkg + "/" + f); err3 == nil {
							it = parseURLFile(b2)
							break
						}
					}
				}
			}
			if false {
				// 目录名和包名不一致时，退一步在目录里找 *.info
				for _, f := range hrefs(string(body)) {
					if !strings.HasSuffix(f, ".info") {
						continue
					}
					if b2, err3 := get(base + j.group + "/" + j.pkg + "/" + f); err3 == nil {
						it = parseInfo(b2)
						break
					}
				}
			}
			it.Pkg = j.pkg
			resMu.Lock()
			done++
			if done%100 == 0 {
				fmt.Printf("  进度 %d/%d\n", done, len(jobsList))
			}
			results = append(results, result{pkg: j.pkg, info: it, ok: it.Home != "" || it.Download != ""})
			resMu.Unlock()
		}(j)
	}
	wg.Wait()

	// 按包名归并（同名包在不同组重复，取第一条有内容的）
	merged := map[string]info{}
	for _, r := range results {
		if !r.ok {
			continue
		}
		if _, has := merged[r.pkg]; !has {
			merged[r.pkg] = r.info
		}
	}
	names := make([]string, 0, len(merged))
	for n := range merged {
		names = append(names, n)
	}
	sort.Strings(names)

	var b strings.Builder
	b.WriteString("# 官方源对照表：包名 <TAB> 主页 <TAB> 下载 <TAB> 官方 git\n")
	b.WriteString("# 由 sb2go -fetch-sources 从 Slackware 官方 source 树的 .info 抓取，git 由主页推导\n")
	withGit := 0
	for _, n := range names {
		it := merged[n]
		git := deriveGit(it.Home)
		if git == "" {
			git = deriveGit(it.Download)
		}
		if git != "" {
			withGit++
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", n, it.Home, it.Download, git)
	}
	if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "写 %s 失败：%v\n", out, err)
		return 1
	}
	fmt.Printf("写出 %s：%d 个包有官方源信息，其中 %d 个有官方 git\n", out, len(names), withGit)
	return 0
}

func sourcesCmd(args []string) int {
	fs := flag.NewFlagSet("sources", flag.ContinueOnError)
	mirror := fs.String("mirror", "https://mirrors.nju.edu.cn/slackware/slackware64-current", "官方镜像根")
	out := fs.String("out", "sources.map", "输出文件")
	jobs := fs.Int("jobs", 16, "并发数")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	return fetchSources(*mirror, *out, *jobs)
}

// deriveOnly：重算 sources.map 的 git 列，不重新联网
func deriveOnly(pathIn, pathOut string) int {
	b, err := os.ReadFile(pathIn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读 %s 失败：%v\n", pathIn, err)
		return 1
	}
	var out strings.Builder
	out.WriteString("# 官方源对照表：包名 <TAB> 主页 <TAB> 下载 <TAB> 官方 git\n")
	out.WriteString("# 由 sb2go -fetch-sources 从 Slackware 官方 source 树的 .info 抓取，git 由主页推导\n")
	withGit, total := 0, 0
	for _, line := range strings.Split(string(b), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fd := strings.Split(line, "\t")
		if len(fd) < 3 {
			continue
		}
		for len(fd) < 4 {
			fd = append(fd, "")
		}
		git := deriveGit(fd[1])
		if git == "" {
			git = deriveGit(fd[2])
		}
		home := fd[1]
		if home == "" && git != "" {
			home = strings.TrimSuffix(git, ".git")
		}
		if home == "" && fd[2] != "" {
			if i := strings.Index(fd[2], "://"); i >= 0 {
				rest := fd[2][i+3:]
				if j := strings.Index(rest, "/"); j >= 0 {
					home = fd[2][:i+3] + rest[:j]
				}
			}
		}
		fd[1] = home
		if git != "" {
			withGit++
		}
		total++
		fmt.Fprintf(&out, "%s\t%s\t%s\t%s\n", fd[0], fd[1], fd[2], git)
	}
	if err := os.WriteFile(pathOut, []byte(out.String()), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "写 %s 失败：%v\n", pathOut, err)
		return 1
	}
	fmt.Printf("重算 %s：%d 条，%d 条有官方 git\n", pathOut, total, withGit)
	return 0
}
