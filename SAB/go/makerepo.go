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

// ---------- --makerepo：把 out/packages 做成可发布的 Slackware 仓库 ----------
//
// 产出的目录结构与官方 mirror 一致（顶层元数据 + 按组分的包目录）：
//
//	out/repo/
//	  slackware64/a/…  ap/…  d/…  （硬链接或复制过来的 .txz）
//	  PACKAGES.TXT        slackpkg 认的包索引
//	  CHECKSUMS.md5       各文件 md5
//	  CHECKSUMS.md5.asc   --repo-sign 时的分离签名
//	  GPG-KEY             --repo-sign 时导出的公钥
//	  FILELIST.TXT        ls -lR 风格的清单
//
// 格式照 Slackware 15.0 的真实文件写：
//   - PACKAGES.TXT 条目字段是 NAME / LOCATION / SIZE (compressed) / SIZE (uncompressed)
//     / DESCRIPTION，没有 FILE LIST 段（老版本才有，别照抄）。
//   - LOCATION 写目录（./slackware64/l），不是带文件名的路径。
//   - 组目录里不放 PACKAGES.TXT，官方仓库只有顶层一份。
//   - FILELIST.TXT 首行是 date(1) 那种 Thu Dec 10 00:25:12 UTC 2026，之后一段说明 + ls -lR。
//   - MANIFEST.bz2 现在的镜像上一律没有（14.1/14.2/15.0 都 404），不生成。

// 手工归属表：每行 "<包名> <组>"，# 注释
func loadRepoMap(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) >= 2 {
			out[f[0]] = f[1]
		}
	}
	return out, nil
}

type repoPkg struct {
	file   string // 文件名
	name   string // 包名
	group  string // 组
	comp   int64  // 压缩后大小
	uncomp int64  // 解压后大小（tar 流，含块填充）
}

func (a *App) runMakeRepo() int {
	c := a.cfg
	out := c.RepoOut
	if out == "" {
		out = filepath.Join(c.Root, "out", "repo")
	}
	sub := c.RepoSub
	if sub == "" {
		sub = "slackware64"
	}

	files, _ := filepath.Glob(filepath.Join(c.Out, "*.txz"))
	if len(files) == 0 {
		a.log.Err("%s 里没有 .txz", c.Out)
		return 1
	}

	idx := a.pkgOwnerIndex()
	if c.RepoMap != "" {
		extra, err := loadRepoMap(c.RepoMap)
		if err != nil {
			a.log.Err("读 --repo-map 失败：%v", err)
			return 1
		}
		for k, v := range extra {
			idx[k] = v
		}
		a.log.Info("归属表补充 %d 条：%s", len(extra), c.RepoMap)
	}
	var noOwner []string
	// 第一遍先算名字，剩下的交给文本兜底，再正式分组
	wantText := map[string]bool{}
	for _, f := range files {
		n, g := splitPkgFile(filepath.Base(f), idx)
		if g == "" {
			// 兜底返回的是 "<名>-<版本>"，再剥一次版本才是包名
			if m := verTail.FindStringSubmatch(n); m != nil {
				n = m[1]
			}
			wantText[n] = true
		}
	}
	if len(wantText) > 0 {
		before := len(wantText)
		a.resolveByText(idx, wantText)
		if len(wantText) < before {
			a.log.Info("%d 个包按 SlackBuild 文本补上了归属", before-len(wantText))
		}
	}

	var pkgs []repoPkg
	for _, f := range files {
		base := filepath.Base(f)
		if strings.HasSuffix(base, ".part") {
			continue
		}
		name, group := splitPkgFile(base, idx)
		if c.RepoFilter != "" && group != c.RepoFilter {
			continue
		}
		if group == "" {
			group = "extra"
			noOwner = append(noOwner, base)
		}
		comp, uncomp := pkgSizes(f, base)
		pkgs = append(pkgs, repoPkg{file: base, name: name, group: group, comp: comp, uncomp: uncomp})
	}
	if len(pkgs) == 0 {
		a.log.Err("过滤后没有包可放（--repo-filter %s）", c.RepoFilter)
		return 1
	}
	if len(noOwner) > 0 {
		head := noOwner
		if len(head) > 5 {
			head = head[:5]
		}
		a.log.Warn("%d 个包在源码树里找不到归属，放 extra/：%s%s", len(noOwner),
			strings.Join(head, " "), map[bool]string{true: " …"}[len(noOwner) > 5])
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].file < pkgs[j].file })

	if c.RepoClean {
		a.log.Info("清空 %s", out)
		os.RemoveAll(out)
	}
	for _, p := range pkgs {
		dir := filepath.Join(out, sub, p.group)
		mkdirp(dir)
		dst := filepath.Join(dir, p.file)
		os.Remove(dst)
		if err := linkOrCopy(filepath.Join(c.Out, p.file), dst, c.RepoCopy); err != nil {
			a.log.Err("放包失败 %s：%v", p.file, err)
			return 1
		}
	}
	a.log.Info("已放入 %d 个包到 %s/%s/<组>/", len(pkgs), out, sub)

	if err := writePkgsTxt(out, sub, pkgs); err != nil {
		a.log.Err("写 PACKAGES.TXT 失败：%v", err)
		return 1
	}
	if err := writeChecksums(out); err != nil {
		a.log.Err("写 CHECKSUMS.md5 失败：%v", err)
		return 1
	}
	if c.RepoSign != "" {
		if err := signChecksums(out, c.RepoSign, a); err != nil {
			a.log.Err("签名失败：%v", err)
			return 1
		}
	}
	if err := writeFileList(out); err != nil {
		a.log.Err("写 FILELIST.TXT 失败：%v", err)
		return 1
	}

	groups := map[string]int{}
	var totalC, totalU int64
	for _, p := range pkgs {
		groups[p.group]++
		totalC += p.comp
		totalU += p.uncomp
	}
	var gs []string
	for g := range groups {
		gs = append(gs, g)
	}
	sort.Strings(gs)
	a.log.Info("仓库就绪：%s（%d 个包，压缩 %.2f GB，解压 %.2f GB）", out, len(pkgs),
		float64(totalC)/1e9, float64(totalU)/1e9)
	a.log.Info("分组：%s", strings.Join(gs, " "))
	a.log.Info("发布：rsync -a --delete %s/ 镜像目标/（slackpkg 只需 PACKAGES.TXT 与各组的 txz）", out)
	return 0
}

// 产物名 → 组。目录名是主依据（Slackware 惯例：目录名 = 主包名），
// 再用 SlackBuild 声明的产物名补多产物包（glibc 那种）。
// $TMP/package-$PKGNAM 这种写法会被 sbOutNames 抓成 "package"，这里滤掉。
func (a *App) pkgOwnerIndex() map[string]string {
	// Slackware 标准归组：kernel-generic 在 a/，kernel-source 在 k/。
	idx := map[string]string{"kernel-generic": "a", "kernel-modules": "a", "kernel-firmware": "a", "kernel-headers": "d", "kernel-source": "k"}
	for _, g := range a.cfg.PkgGroups {
		ents, err := os.ReadDir(filepath.Join(a.cfg.Src, g))
		if err != nil {
			continue
		}
		for _, e := range ents {
			dir := filepath.Join(a.cfg.Src, g, e.Name())
			// 上游常把子包写成软链（d/libgccjit -> ../d/gcc），必须跟随
			if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
				continue
			}
			name := e.Name()
			if _, ok := idx[name]; !ok {
				idx[name] = g
			}
			// 一个目录出几十个子包的（x/x11 的 modularize）：build/ 下每个条目名就是一个包名。
			// 注意这些条目是几字节的小文件，不是目录，别用 IsDir 过滤。
			if subs, err := os.ReadDir(filepath.Join(a.cfg.Src, g, name, "build")); err == nil {
				for _, sub := range subs {
					sn := sub.Name()
					if strings.HasPrefix(sn, ".") {
						continue
					}
					if _, ok := idx[sn]; !ok {
						idx[sn] = g
					}
				}
			}
			for _, n := range sbOutNames(filepath.Join(a.cfg.Src, g, name)) {
				switch n {
				case "", "package", "tmp", "src", "build":
					continue
				}
				if _, ok := idx[n]; !ok {
					idx[n] = g
				}
			}
		}
	}
	return idx
}

// 兜底：还找不到归属的包名，去各 SlackBuild 的文本里找（aaa_terminfo 这种由
// ncurses 顺带产出、又没有 build/ 清单的）。只在候选数不多时做，避免病态扫描。
func (a *App) resolveByText(idx map[string]string, want map[string]bool) {
	if len(want) == 0 || len(want) > 300 {
		return
	}
	for _, g := range a.cfg.PkgGroups {
		ents, err := os.ReadDir(filepath.Join(a.cfg.Src, g))
		if err != nil {
			continue
		}
		for _, e := range ents {
			if len(want) == 0 {
				return
			}
			dir := filepath.Join(a.cfg.Src, g, e.Name())
			sb := findSlackBuild(dir)
			if sb == "" {
				continue
			}
			b, err := os.ReadFile(sb)
			if err != nil {
				continue
			}
			text := string(b)
			for n := range want {
				if _, ok := idx[n]; ok {
					delete(want, n)
					continue
				}
				if mentionsWord(text, n) {
					idx[n] = g
					delete(want, n)
				}
			}
		}
	}
}

// 包名出现在文本里，且前后不是包名字符（避免 ncurses 命中 ncurses-utils）
func mentionsWord(text, word string) bool {
	ok := func(r byte) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '+' || r == '-'
	}
	for i := 0; ; {
		j := strings.Index(text[i:], word)
		if j < 0 {
			return false
		}
		j += i
		before := byte(' ')
		if j > 0 {
			before = text[j-1]
		}
		after := byte(' ')
		if j+len(word) < len(text) {
			after = text[j+len(word)]
		}
		// 前面放宽到"非字母数字"即可：包名常写成 $TMP/package-aaa_terminfo
		beforeOK := !(before >= 'a' && before <= 'z' || before >= 'A' && before <= 'Z' ||
			before >= '0' && before <= '9' || before == '_' || before == '+')
		if beforeOK && !ok(after) {
			return true
		}
		i = j + len(word)
	}
}

// <名>-<版本>-<架构>-<构建>.txz，名字本身可能带 -，所以从右往左试
func splitPkgFile(file string, idx map[string]string) (string, string) {
	base := strings.TrimSuffix(file, ".txz")
	parts := strings.Split(base, "-")
	if len(parts) < 3 {
		return base, ""
	}
	for i := len(parts) - 2; i >= 1; i-- {
		cand := strings.Join(parts[:i], "-")
		if g, ok := idx[cand]; ok {
			return cand, g
		}
	}
	return strings.Join(parts[:len(parts)-2], "-"), ""
}

// 压缩后取 stat；解压后用 xz -l --robot 的 totals（tar 流大小，含块填充）
func pkgSizes(f, base string) (int64, int64) {
	var comp, uncomp int64
	if fi, err := os.Stat(f); err == nil {
		comp = fi.Size()
	}
	if out, err := exec.Command("xz", "-l", "--robot", f).Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if !strings.HasPrefix(line, "totals\t") {
				continue
			}
			fs := strings.Split(line, "\t")
			if len(fs) >= 5 {
				uncomp, _ = strconv.ParseInt(strings.TrimSpace(fs[4]), 10, 64)
			}
		}
	}
	if uncomp == 0 {
		// 兜底：真解一遍求和
		cmd := exec.Command("sh", "-c", fmt.Sprintf("tar -tvJf '%s' | awk '{s+=$3} END{print s+0}'", f))
		if o, err := cmd.Output(); err == nil {
			uncomp, _ = strconv.ParseInt(strings.TrimSpace(string(o)), 10, 64)
		}
	}
	_ = base
	return comp, uncomp
}

func linkOrCopy(src, dst string, copyMode bool) error {
	if !copyMode {
		if err := os.Link(src, dst); err == nil {
			return nil
		}
	}
	tmp := dst + ".part"
	os.Remove(tmp)
	if err := exec.Command("cp", "-f", src, tmp).Run(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// ls -l 行里最后一个字段是路径
func pathOfLine(line string) string {
	if i := strings.LastIndex(line, " "); i >= 0 {
		return line[i+1:]
	}
	return line
}

func slackDate(t time.Time) string {
	return t.UTC().Format("Mon Jan _2 15:04:05 MST 2006")
}

func writePkgsTxt(root, sub string, pkgs []repoPkg) error {
	var totalC, totalU int64
	for _, p := range pkgs {
		totalC += p.comp
		totalU += p.uncomp
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nPACKAGES.TXT;  %s\n\n", slackDate(time.Now()))
	fmt.Fprintf(&b, "This file provides details on the Slackware packages found\nin the ./%s/ directory.\n\n", sub)
	fmt.Fprintf(&b, "Total size of all packages (compressed):  %d MB\n", totalC/1048576)
	fmt.Fprintf(&b, "Total size of all packages (uncompressed):  %d MB\n\n\n", totalU/1048576)

	for _, p := range pkgs {
		fmt.Fprintf(&b, "PACKAGE NAME:  %s\n", p.file)
		fmt.Fprintf(&b, "PACKAGE LOCATION:  ./%s/%s\n", sub, p.group)
		fmt.Fprintf(&b, "PACKAGE SIZE (compressed):  %d K\n", (p.comp+1023)/1024)
		fmt.Fprintf(&b, "PACKAGE SIZE (uncompressed):  %d K\n", (p.uncomp+1023)/1024)
		b.WriteString("PACKAGE DESCRIPTION:\n")
		for _, line := range packageDesc(filepath.Join(root, sub, p.group, p.file), p.name) {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
	return os.WriteFile(filepath.Join(root, "PACKAGES.TXT"), []byte(b.String()), 0o644)
}

// 描述取包里的 install/slack-desc。有些包（zstd 这种）带的是 Slackware 原始模板，
// 前几行是 "# HOW TO EDIT THIS FILE:" 之类的注释，官方 PACKAGES.TXT 里没有这些行，
// 所以要滤掉；不足 11 行补成 name: 空行。
func packageDesc(pkgfile, name string) []string {
	for _, p := range []string{"install/slack-desc", "./install/slack-desc"} {
		out, err := exec.Command("tar", "-xOf", pkgfile, p).Output()
		if err != nil || len(out) == 0 {
			continue
		}
		var lines []string
		for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
			trimmed := strings.TrimSpace(line)
			// 模板留下的注释行与 handbook 标尺行都不算描述
			if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "|") ||
				strings.Contains(line, "handy-ruler") {
				continue
			}
			if strings.TrimSpace(line) == "" {
				if len(lines) == 0 {
					continue // 描述前的空行（模板留下的）不算内容
				}
				lines = append(lines, name+":")
				continue
			}
			lines = append(lines, line)
		}
		if len(lines) == 0 {
			continue
		}
		for len(lines) < 11 {
			lines = append(lines, name+":")
		}
		return lines
	}
	return []string{fmt.Sprintf("%s: %s (no slack-desc in package)", name, name), name + ":"}
}

const checksumsHead = `These are the MD5 message digests for the files in this directory.
If you want to test your files, use 'md5sum' and compare the values to
the ones listed here.

To test all these files, use this command:

tail -n +13 CHECKSUMS.md5 | md5sum -c --quiet - | less

'md5sum' can be found in the GNU coreutils package on ftp.gnu.org in
/pub/gnu, or at any GNU mirror site.

MD5 message digest                Filename
`

func writeChecksums(root string) error {
	files, err := allFiles(root)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString(checksumsHead)
	for _, rel := range files {
		cmd := exec.Command("md5sum", rel)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			return err
		}
		// md5sum 输出 "<md5>  <路径>"，路径已经是 rel
		b.Write(out)
	}
	return os.WriteFile(filepath.Join(root, "CHECKSUMS.md5"), []byte(b.String()), 0o644)
}

// 相对路径列表（以 ./ 开头），跳过 CHECKSUMS* 与临时文件
func allFiles(root string) ([]string, error) {
	var out []string
	err := filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		base := filepath.Base(rel)
		if strings.HasPrefix(base, "CHECKSUMS") || strings.HasSuffix(base, ".part") || base == "FILELIST.TXT" {
			return nil
		}
		out = append(out, "./"+rel)
		return nil
	})
	sort.Strings(out)
	return out, err
}

func signChecksums(root, key string, a *App) error {
	args := []string{"--batch", "--yes", "--detach-sign", "--armor",
		"--output", filepath.Join(root, "CHECKSUMS.md5.asc"),
		filepath.Join(root, "CHECKSUMS.md5")}
	if key != "1" && key != "auto" {
		args = append([]string{"--local-user", key}, args...)
	}
	cmd := exec.Command("gpg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v：%s", err, strings.TrimSpace(string(out)))
	}
	// 公钥一起放出去，slackpkg 要它验签
	keyID := key
	if keyID == "1" || keyID == "auto" {
		o, _ := exec.Command("sh", "-c", "gpg --list-secret-keys --with-colons | awk -F: '/^sec:/{print $5; exit}'").Output()
		keyID = strings.TrimSpace(string(o))
	}
	if keyID != "" {
		o, err := exec.Command("gpg", "--armor", "--export", keyID).Output()
		if err == nil && len(o) > 0 {
			os.WriteFile(filepath.Join(root, "GPG-KEY"), o, 0o644)
			a.log.Info("已导出公钥 GPG-KEY（%s）", keyID)
		}
	}
	a.log.Info("已签名 CHECKSUMS.md5.asc")
	return nil
}

func writeFileList(root string) error {
	path := filepath.Join(root, "FILELIST.TXT")
	// 先占位：官方清单里也含 FILELIST.TXT 自己（大小是 0）
	os.WriteFile(path, nil, 0o644)

	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", slackDate(time.Now()))
	b.WriteString("Here is the file list for this directory.  If you are using a \n")
	b.WriteString("mirror site and find missing or extra files in the disk \n")
	b.WriteString("subdirectories, please have the archive administrator refresh\n")
	b.WriteString("the mirror.\n\n")

	// ls -lR 会带 "total N" 与 "./a:" 段头，官方清单没有；用 find -printf 直接拼成 ls -l 的行式
	cmd := exec.Command("find", ".", "-printf", "%M %3n %-6u %-6g %8s %TY-%Tm-%Td %TH:%TM %p\n")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	// find 的遍历顺序在 ext4 下是 hash 序，官方清单是按路径排的
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	sort.SliceStable(lines, func(i, j int) bool {
		return pathOfLine(lines[i]) < pathOfLine(lines[j])
	})
	for _, line := range lines {
		b.WriteString(line + "\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}
