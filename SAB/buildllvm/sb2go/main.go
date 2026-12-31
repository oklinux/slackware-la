package main

// sb2go：用 Go 把 all-slackbuilds 下的 SlackBuild 批量转成 Go 配方。
// 输入：../all-slackbuilds、../patches/slackbuild
// 输出：../../go_full/sb_recipes_gen.go、../conversion_progress.log

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type recipe struct {
	Name, Dir, PKGNAM, VersionExpr, Build, SourceHint, Tool string
	Home, Download, Git                                     string
	ConfigureArgs, CMakeArgs, MesonArgs, QMakeArgs          [][]string
	MakeCmds                                                [][]string
	Patches, SlackBuildPatches                              []string
	Vars                                                    map[string]string
	SlackDesc                                               string
	Files                                                   map[string]string
	HasSlackDesc, HasDoinst, Complex                        bool
	Lines                                                   int
}

var (
	rePkgName   = regexp.MustCompile(`(?m)^\s*PKGNAM=(\S+)`)
	reVersion   = regexp.MustCompile(`(?m)^\s*VERSION=(.*)$`)
	reBuild     = regexp.MustCompile(`(?m)^\s*BUILD=(.*)$`)
	reSource    = regexp.MustCompile(`(?:tar\s+xf|tar\s+xvf|tar\s+-xf)\s+\$CWD/([^\s|;]+)|\$CWD/([A-Za-z0-9_.+$-]+\.tar\.\?z\*?)`)
	rePatchRef  = regexp.MustCompile(`\$CWD/([^\s;|]+\.(?:patch|diff)(?:\.gz)?)`)
	reComplex   = regexp.MustCompile(`\b(?:python|perl|ruby|node|npm|cargo|go build|rustc|sed -i|awk)\b`)
	rePatchHead = regexp.MustCompile(`--- a/(.+?)\.SlackBuild`)
	reHomepage  = regexp.MustCompile(`(?m)^\s*HOMEPAGE=["']?([^"'\s]+)`)
	reDownload  = regexp.MustCompile(`(?m)^\s*DOWNLOAD=["']?([^"'\s]+)`)
	reGitClone  = regexp.MustCompile(`git\s+clone\s+(?:-[^\s]+\s+)*(?:--\S+\s+)*([^\s"'\\)]+)`)
)

func quote(s string) string { return strconv.Quote(s) }

// sourceOverrides：官方 source 树里没带 .url 的关键工具链包，按各自官网补上
// （格式同 sources.map：主页 <TAB> 下载 <TAB> git）
var sourceOverrides = map[string][3]string{
	"gcc":      {"https://gcc.gnu.org", "https://gcc.gnu.org/pub/gcc/releases", "https://gcc.gnu.org/git/gcc.git"},
	"glibc":    {"https://www.gnu.org/software/libc", "https://ftp.gnu.org/gnu/glibc", "https://sourceware.org/git/glibc.git"},
	"binutils": {"https://sourceware.org/binutils", "https://ftp.gnu.org/gnu/binutils", "https://sourceware.org/git/binutils-gdb.git"},
	"gdb":      {"https://www.gnu.org/software/gdb", "https://ftp.gnu.org/gnu/gdb", "https://sourceware.org/git/binutils-gdb.git"},
	"linux":    {"https://www.kernel.org", "https://cdn.kernel.org/pub/linux/kernel/v6.x", "https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git"},
}

// srcTable：官方源对照表（sources.map），生成配方时优先用它的主页/下载/git
var srcTable = map[string][3]string{}

func loadSrcTable(paths ...string) {
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fd := strings.Split(line, "\t")
			if len(fd) < 4 {
				continue
			}
			srcTable[fd[0]] = [3]string{fd[1], fd[2], fd[3]}
		}
		fmt.Printf("官方源对照表：%s（%d 条）\n", p, len(srcTable))
		return
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-fetch-sources" {
		os.Exit(sourcesCmd(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "-fetch-xorg" {
		out := filepath.Join("..", "go", "x11_recipes_gen.go")
		if len(os.Args) > 3 && os.Args[2] == "-out" {
			out = os.Args[3]
		}
		os.Exit(fetchXorg(out))
	}
	if len(os.Args) > 1 && os.Args[1] == "-derive" {
		in, out := "sb2go/sources.map", "sb2go/sources.map"
		rest := os.Args[2:]
		if len(rest) >= 1 {
			in = rest[0]
		}
		if len(rest) >= 2 {
			out = rest[1]
		}
		os.Exit(deriveOnly(in, out))
	}
	base, _ := os.Getwd()
	loadSrcTable(filepath.Join(base, "sb2go", "sources.map"), filepath.Join(base, "sources.map"))
	root := filepath.Join(base, "all-slackbuilds")
	patchDir := filepath.Join(base, "patches", "slackbuild")
	out := filepath.Join(base, "..", "go", "sb_recipes_gen.go")
	logPath := filepath.Join(base, "conversion_progress.log")

	pmap := map[string][]string{}
	patches, _ := filepath.Glob(filepath.Join(patchDir, "*.patch"))
	sort.Strings(patches)
	for _, p := range patches {
		b, _ := os.ReadFile(p)
		first := strings.SplitN(string(b), "\n", 2)[0]
		if m := rePatchHead.FindStringSubmatch(first); m != nil {
			pmap[m[1]] = append(pmap[m[1]], p)
		}
	}
	all := []string{}
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".SlackBuild") {
			all = append(all, path)
		}
		return nil
	})
	sort.Strings(all)
	totalFiles := len(all)
	byname := map[string]string{}
	for _, p := range all {
		nm := strings.TrimSuffix(filepath.Base(p), ".SlackBuild")
		cur, ok := byname[nm]
		if !ok || (filepath.Base(filepath.Dir(p)) == nm && filepath.Base(filepath.Dir(cur)) != nm) {
			byname[nm] = p
		}
	}
	paths := make([]string, 0, len(byname))
	for _, p := range byname {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool {
		return strings.TrimSuffix(filepath.Base(paths[i]), ".SlackBuild") < strings.TrimSuffix(filepath.Base(paths[j]), ".SlackBuild")
	})

	recipes := make([]recipe, 0, len(paths))
	patchHits := 0
	skipped := []string{}
	var prog []string
	for i, p := range paths {
		nm := strings.TrimSuffix(filepath.Base(p), ".SlackBuild")
		if isExcluded(nm) {
			skipped = append(skipped, nm)
			continue
		}
		r := convertOne(p, pmap[nm])
		if len(r.SlackBuildPatches) > 0 {
			patchHits++
		}
		recipes = append(recipes, r)
		if (i+1)%10 == 0 || i+1 == len(paths) {
			start := i - 9
			if start < 0 {
				start = 0
			}
			var names []string
			for _, x := range recipes[start : i+1] {
				names = append(names, x.Name)
			}
			prog = append(prog, fmt.Sprintf("[%4d/%4d] 本10个: %s | 已套用SlackBuild补丁的包累计 %d", i+1, len(paths), strings.Join(names, ","), patchHits))
		}
	}
	tools := map[string]int{}
	complex := 0
	for _, r := range recipes {
		tools[r.Tool]++
		if r.Complex {
			complex++
		}
	}
	var keys []string
	for k := range tools {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	prog = append(prog, "", fmt.Sprintf("总计: 文件 %d 个 SlackBuild，去重后唯一包 %d 个，套用补丁的包 %d 个", totalFiles, len(recipes), patchHits))
	var ts []string
	for _, k := range keys {
		ts = append(ts, fmt.Sprintf("%s=%d", k, tools[k]))
	}
	prog = append(prog, "工具分布: "+strings.Join(ts, ", "), fmt.Sprintf("Complex 标记: %d", complex))
	os.WriteFile(logPath, []byte(strings.Join(prog, "\n")+"\n"), 0644)

	var sb strings.Builder
	sb.WriteString("package main\n\n// Code generated by buildllvm/sb2go/main.go; DO NOT EDIT.\n\n")
	sb.WriteString("type SBRecipe struct {\n\tName string\n\tDir string\n\tPKGNAM string\n\tVersionExpr string\n\tBuild string\n\tSourceHint string\n\tTool string\n\tHome string\n\tDownload string\n\tGit string\n\tConfigureArgs [][]string\n\tCMakeArgs [][]string\n\tMesonArgs [][]string\n\tQMakeArgs [][]string\n\tMakeCmds [][]string\n\tPatches []string\n\tSlackBuildPatches []string\n\tVars map[string]string\n\tSlackDesc string\n\tFiles map[string]string\n\tInSrcRoot bool\n\tHasSlackDesc bool\n\tHasDoinst bool\n\tComplex bool\n\tLines int\n}\n\n")
	sb.WriteString("// 不含 rust 与 kernel 相关配方：rust 由 ./sab --rustpkg 出包，内核由 ./sab --kernel 出包，\n")
	sb.WriteString("// 这两条路径是专用实现（带官方工具链与内核四包结构），配方表里重复会互相打架。\n")
	sb.WriteString("var SBRecipes = map[string]SBRecipe{\n")
	for _, r := range recipes {
		sb.WriteString("\t" + quote(r.Name) + ": {\n")
		fmt.Fprintf(&sb, "\t\tName: %s,\n\t\tDir: %s,\n\t\tPKGNAM: %s,\n\t\tVersionExpr: %s,\n\t\tBuild: %s,\n\t\tSourceHint: %s,\n\t\tTool: %s,\n",
			quote(r.Name), quote(r.Dir), quote(r.PKGNAM), quote(r.VersionExpr), quote(r.Build), quote(r.SourceHint), quote(r.Tool))
		fmt.Fprintf(&sb, "\t\tHome: %s,\n\t\tDownload: %s,\n\t\tGit: %s,\n",
			quote(r.Home), quote(r.Download), quote(r.Git))
		fmt.Fprintf(&sb, "\t\tConfigureArgs: %s,\n\t\tCMakeArgs: %s,\n\t\tMesonArgs: %s,\n\t\tQMakeArgs: %s,\n\t\tMakeCmds: %s,\n",
			sliceLit(r.ConfigureArgs), sliceLit(r.CMakeArgs), sliceLit(r.MesonArgs), sliceLit(r.QMakeArgs), sliceLit(r.MakeCmds))
		fmt.Fprintf(&sb, "\t\tPatches: %s,\n\t\tSlackBuildPatches: %s,\n", strSlice(r.Patches), strSlice(r.SlackBuildPatches))
		fmt.Fprintf(&sb, "\t\tVars: %s,\n", mapLit(r.Vars))
		fmt.Fprintf(&sb, "\t\tSlackDesc: %s,\n\t\tFiles: %s,\n", quote(r.SlackDesc), mapLit(r.Files))
		fmt.Fprintf(&sb, "\t\tHasSlackDesc: %v,\n\t\tHasDoinst: %v,\n\t\tComplex: %v,\n\t\tLines: %d,\n\t},\n", r.HasSlackDesc, r.HasDoinst, r.Complex, r.Lines)
	}
	sb.WriteString("}\n")
	if err := os.WriteFile(out, []byte(sb.String()), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "写 %s 失败: %v\n", out, err)
		os.Exit(1)
	}
	if len(skipped) > 0 {
		fmt.Printf("已按规则剔除 %d 个配方（rust / kernel 专用路径负责）：%s\n", len(skipped), strings.Join(skipped, ", "))
	}
	fmt.Printf("converted %d recipes (files %d)\n", len(recipes), totalFiles)
}

// mapLit：把变量表渲染成 Go 的 map 字面量（键按字母序，输出稳定）
func mapLit(m map[string]string) string {
	if len(m) == 0 {
		return "nil"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var q []string
	for _, k := range keys {
		q = append(q, quote(k)+": "+quote(m[k]))
	}
	return "map[string]string{" + strings.Join(q, ", ") + "}"
}

// reAssign：SlackBuild 顶部的简单变量赋值（PKGVER=/OPTS=/LANGS= 这类）
var reAssign = regexp.MustCompile(`(?m)^([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)

// captureVars：抓 SlackBuild 里能静态确定的变量值，供配方直接套用。
// 含 $(...) 或反引号的（要靠命令算出来的）一律不抓，留给配方引擎在运行时推导，
// 避免把猜错的值固化进配方。
func captureVars(text string) map[string]string {
	out := map[string]string{}
	// 只看脚本前 90 行：变量段都在开头，再往下是 heredoc（.desktop、slack-desc 内容）
	lines := strings.Split(text, "\n")
	if len(lines) > 90 {
		lines = lines[:90]
	}
	for _, m := range reAssign.FindAllStringSubmatch(strings.Join(lines, "\n"), -1) {
		name, val := m[1], strings.TrimSpace(m[2])
		val = strings.TrimSuffix(val, ";;")
		if val == "" || strings.Contains(val, "$(") || strings.Contains(val, "`") {
			continue
		}
		// ${NAME:-默认} / ${NAME-default} 取默认值；纯 ${NAME} 视为动态跳过
		if i := strings.Index(val, "${"); i >= 0 {
			j := strings.IndexByte(val[i:], '}')
			if j < 0 {
				continue
			}
			inner := val[i+2 : i+j]
			k := strings.Index(inner, ":-")
			if k < 0 {
				k = strings.Index(inner, "-")
			}
			if k < 0 {
				continue
			}
			val = strings.TrimSpace(inner[k+2:])
			if val == "" || strings.Contains(val, "$") {
				continue
			}
		}
		if strings.Contains(val, "$") {
			continue
		}
		val = strings.Trim(val, `"'`)
		if val == "" || strings.HasPrefix(val, "(") {
			continue
		}
		out[name] = val
	}
	return out
}

func strSlice(v []string) string {
	if len(v) == 0 {
		return "nil"
	}
	var q []string
	for _, x := range v {
		q = append(q, quote(x))
	}
	return "[]string{" + strings.Join(q, ", ") + "}"
}

func sliceLit(v [][]string) string {
	if len(v) == 0 {
		return "nil"
	}
	var parts []string
	for _, g := range v {
		parts = append(parts, "[]string{"+strings.Join(quoteAll(g), ", ")+"}")
	}
	return "[][]string{" + strings.Join(parts, ", ") + "}"
}

func quoteAll(v []string) []string {
	out := make([]string, len(v))
	for i, x := range v {
		out[i] = quote(x)
	}
	return out
}

func convertOne(path string, patches []string) recipe {
	name := strings.TrimSuffix(filepath.Base(path), ".SlackBuild")
	dir := filepath.Base(filepath.Dir(path))
	rawb, _ := os.ReadFile(path)
	raw := string(rawb)
	text, used := applyPatches(name, raw, patches)
	r := recipe{Name: name, Dir: dir, PKGNAM: name, Build: "1", Tool: "custom", SlackBuildPatches: used, Lines: len(strings.Split(raw, "\n")) - 1}
	if m := rePkgName.FindStringSubmatch(text); m != nil {
		v := strings.Trim(m[1], `"'`)
		if v != "" && !strings.Contains(v, "$") {
			r.PKGNAM = v
		}
	}
	if m := reVersion.FindStringSubmatch(text); m != nil {
		r.VersionExpr = strings.TrimSpace(m[1])
	}
	if m := reBuild.FindStringSubmatch(text); m != nil {
		b := strings.TrimSpace(m[1])
		mb := regexp.MustCompile(`\$\{BUILD:-([^}]+)\}`).FindStringSubmatch(b)
		if mb != nil {
			b = mb[1]
		}
		if b != "" {
			r.Build = b
		}
	}
	if m := reSource.FindStringSubmatch(text); m != nil {
		if m[1] != "" {
			r.SourceHint = m[1]
		} else if len(m) > 2 {
			r.SourceHint = m[2]
		}
	}
	r.Home, r.Download, r.Git = sourceMeta(text)
	if m, ok := srcTable[name]; ok {
		if m[0] != "" {
			r.Home = m[0]
		}
		if m[1] != "" {
			r.Download = m[1]
		}
		if m[2] != "" {
			r.Git = m[2]
		}
	}
	// 官方 source 树里没有 .url 的关键工具链包，用官网地址覆盖（优先级最高）
	if m, ok := sourceOverrides[name]; ok {
		r.Home, r.Download, r.Git = m[0], m[1], m[2]
	}
	var conf, cmake, meson, qmake [][]string
	for _, logical := range logicalLines(text) {
		cmd := stripRedirect(logical)
		if cmd == "" {
			continue
		}
		toks := shellSplit(cmd)
		if len(toks) == 0 {
			continue
		}
		// 命令前可能带 CFLAGS=... 赋值，按 token 找到真正的构建命令
		idx := -1
		exe := ""
		for k, tok := range toks {
			b := filepath.Base(tok)
			if b == "configure" || b == "cmake" || b == "meson" || b == "qmake" || b == "make" {
				idx, exe = k, b
				break
			}
			if strings.Contains(tok, "=") {
				continue
			}
		}
		if idx < 0 {
			continue
		}
		args := toks[idx+1:]
		switch exe {
		case "configure":
			if len(conf) < 3 {
				conf = append(conf, args)
			}
		case "cmake":
			if len(cmake) < 3 {
				cmake = append(cmake, args)
			}
		case "meson":
			if len(meson) < 3 {
				meson = append(meson, args)
			}
		case "qmake":
			if len(qmake) < 3 {
				qmake = append(qmake, args)
			}
		case "make":
			if len(r.MakeCmds) < 16 {
				r.MakeCmds = append(r.MakeCmds, toks[idx:])
			}
		}
	}
	r.ConfigureArgs, r.CMakeArgs, r.MesonArgs, r.QMakeArgs = conf, cmake, meson, qmake
	switch {
	case len(cmake) > 0:
		r.Tool = "cmake"
	case len(meson) > 0:
		r.Tool = "meson"
	case len(qmake) > 0:
		r.Tool = "qmake"
	case len(conf) > 0:
		r.Tool = "autoconf"
	case len(r.MakeCmds) > 0:
		r.Tool = "make"
	}
	seen := map[string]bool{}
	for _, m := range rePatchRef.FindAllStringSubmatch(text, -1) {
		x := strings.Trim(m[1], `"'`)
		if !seen[x] {
			seen[x] = true
			r.Patches = append(r.Patches, x)
		}
	}
	r.Vars = captureVars(text)
	r.HasSlackDesc = strings.Contains(text, "slack-desc")
	r.HasDoinst = strings.Contains(text, "doinst.sh")
	r.Complex = reComplex.MatchString(text)
	return r
}

func logicalLines(text string) []string {
	lines := strings.Split(text, "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		s := strings.TrimSpace(lines[i])
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		for strings.HasSuffix(s, "\\") && i+1 < len(lines) {
			i++
			s = strings.TrimSpace(strings.TrimSuffix(s, "\\") + " " + strings.TrimSpace(lines[i]))
		}
		out = append(out, s)
	}
	return out
}

func stripRedirect(s string) string {
	if i := strings.Index(s, "|| exit"); i >= 0 {
		s = s[:i]
	}
	if i := strings.Index(s, "2>&1"); i >= 0 {
		s = s[:i]
	}
	if i := strings.Index(s, ">/dev/null"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// shellSplit 保留 $(...) 作为一个 token，并支持单双引号/反斜杠。
func shellSplit(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	var quoteCh rune
	escaped := false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quoteCh != '\'' {
			escaped = true
			continue
		}
		if quoteCh != 0 {
			if r == quoteCh {
				quoteCh = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		if r == '\'' || r == '"' {
			quoteCh = r
			continue
		}
		if r == '$' {
			cur.WriteRune(r)
			continue
		}
		if r == '(' && strings.HasSuffix(cur.String(), "$") {
			depth++
			cur.WriteRune(r)
			continue
		}
		if depth > 0 {
			cur.WriteRune(r)
			if r == ')' {
				depth--
			}
			continue
		}
		if r == ' ' || r == '\t' {
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return out
}

func applyPatches(name, text string, patches []string) (string, []string) {
	if len(patches) == 0 {
		return text, nil
	}
	td, _ := os.MkdirTemp("", "sb2go")
	defer os.RemoveAll(td)
	ad := filepath.Join(td, "a")
	os.MkdirAll(ad, 0755)
	fn := filepath.Join(ad, name+".SlackBuild")
	os.WriteFile(fn, []byte(text), 0644)
	var used []string
	for _, p := range patches {
		base := filepath.Base(p)
		// 先反向 dry-run：已包含我们的补丁则只记录、不改文本
		rr := exec.Command("patch", "-p1", "--dry-run", "-R", "--batch", "-i", p)
		rr.Dir = ad
		if rr.Run() == nil {
			used = append(used, base+"(已包含)")
			continue
		}
		rd := exec.Command("patch", "-p1", "--dry-run", "--batch", "-i", p)
		rd.Dir = ad
		if rd.Run() == nil {
			ap := exec.Command("patch", "-p1", "--batch", "-i", p)
			ap.Dir = ad
			if ap.Run() == nil {
				used = append(used, base)
			}
			continue
		}
		used = append(used, base+"(上下文不同，未改文本)")
	}
	b, _ := os.ReadFile(fn)
	return string(b), used
}

// sourceMeta：从 SlackBuild 原文里抽官方主页、官方下载地址，并尽量推出官方 git 地址。
// 优先用脚本里真实出现的 git clone；其次从 HOMEPAGE / DOWNLOAD 的主机名推导。
func sourceMeta(text string) (home, dl, git string) {
	if m := reHomepage.FindStringSubmatch(text); m != nil {
		home = strings.TrimRight(m[1], "/")
	}
	if m := reDownload.FindStringSubmatch(text); m != nil {
		dl = strings.TrimRight(m[1], "/")
	}
	if m := reGitClone.FindStringSubmatch(text); m != nil {
		git = cleanGitURL(m[1])
	}
	if git == "" {
		git = deriveGit(home)
	}
	if git == "" {
		git = deriveGit(dl)
	}
	return home, dl, git
}

func cleanGitURL(u string) string {
	u = strings.TrimSuffix(u, "/")
	u = strings.TrimSuffix(u, ".git")
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	if !strings.HasPrefix(u, "git://") && !strings.HasPrefix(u, "https://") &&
		!strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "ssh://") {
		return ""
	}
	if strings.Contains(u, "$") || strings.Contains(u, "{") {
		return ""
	}
	return u + ".git"
}

// deriveGit：把主页/下载地址按常见托管站规则换成 git 仓库地址
func deriveGit(u string) string {
	if u == "" || strings.Contains(u, "$") {
		return ""
	}
	s := strings.TrimSuffix(u, "/")
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	} else {
		return ""
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	host, rest := s, ""
	if i := strings.Index(s, "/"); i >= 0 {
		host, rest = s[:i], strings.Trim(s[i+1:], "/")
	}
	segs := strings.Split(rest, "/")
	two := func() string {
		if len(segs) < 2 {
			return ""
		}
		return segs[0] + "/" + strings.TrimSuffix(segs[1], ".git")
	}
	base := func(scheme, path string) string { return scheme + "://" + path + ".git" }

	switch {
	case host == "github.com", host == "www.github.com":
		if p := two(); p != "" {
			return base("https", "github.com/"+p)
		}
	case host == "codeberg.org", host == "bitbucket.org", host == "gitee.com",
		host == "gitlab.com", host == "gitlab.gnome.org", host == "gitlab.freedesktop.org",
		host == "invent.kde.org", host == "framagit.org", host == "git.sr.ht",
		host == "gitlab.xfce.org", host == "gitlab.archlinux.org", host == "gitlab.freedesktop.org":
		if p := two(); p != "" {
			return base("https", host+"/"+p)
		}
	case host == "git.savannah.gnu.org", host == "git.savannah.nongnu.org":
		if strings.HasPrefix(rest, "git/") && len(segs) >= 2 {
			n := strings.TrimSuffix(segs[1], ".git")
			return base("https", host+"/git/"+n)
		}
	case host == "www.gnu.org", host == "gnu.org":
		if len(segs) >= 2 && segs[0] == "software" {
			return base("https", "git.savannah.gnu.org/git/"+strings.TrimSuffix(segs[1], ".git"))
		}
	case host == "savannah.nongnu.org", host == "savannah.gnu.org":
		if len(segs) >= 2 && (segs[0] == "projects" || segs[0] == "software") {
			return base("https", "git.savannah.nongnu.org/git/"+strings.TrimSuffix(segs[1], ".git"))
		}
	case host == "sourceforge.net", host == "www.sourceforge.net":
		if len(segs) >= 2 && segs[0] == "projects" {
			return "https://git.code.sf.net/p/" + segs[1] + "/code"
		}
	case strings.HasSuffix(host, "kernel.org"):
		if strings.HasPrefix(rest, "pub/scm/") && len(segs) >= 3 {
			return base("https", host+"/"+strings.TrimSuffix(rest, ".git"))
		}
	case host == "anongit.freedesktop.org", host == "cgit.freedesktop.org",
		host == "gitlab.freedesktop.org":
		if rest != "" {
			return base("https", host+"/"+strings.TrimSuffix(rest, ".git"))
		}
	case host == "launchpad.net":
		if p := two(); p != "" {
			return base("https", "git.launchpad.net/"+p)
		}
	case host == "download.savannah.gnu.org", host == "download.savannah.nongnu.org",
		host == "ftp.gnu.org", host == "ftp.nongnu.org":
		if len(segs) >= 2 {
			proj := strings.TrimSuffix(segs[1], ".git")
			if segs[0] == "releases" || segs[0] == "gnu" || segs[0] == "pub" {
				if strings.HasSuffix(host, "nongnu.org") {
					return base("https", "git.savannah.nongnu.org/git/"+proj)
				}
				return base("https", "git.savannah.gnu.org/git/"+proj)
			}
		}
	case host == "archive.xfce.org", host == "www.xfce.org":
		if len(segs) >= 3 && segs[0] == "src" {
			return base("https", "gitlab.xfce.org/"+segs[1]+"/"+strings.TrimSuffix(segs[2], ".git"))
		}
	case host == "download.gnome.org", host == "ftp.gnome.org", host == "ftp.acc.umu.se":
		if len(segs) >= 2 && segs[0] == "sources" {
			return base("https", "gitlab.gnome.org/GNOME/"+strings.TrimSuffix(segs[1], ".git"))
		}
	case host == "gstreamer.freedesktop.org":
		if len(segs) >= 2 && strings.HasSuffix(host, "freedesktop.org") && (segs[0] == "src" || segs[0] == "releases") {
			return base("https", "gitlab.freedesktop.org/gstreamer/"+strings.TrimSuffix(segs[1], ".git"))
		}
	case host == "wayland.freedesktop.org":
		return "https://gitlab.freedesktop.org/wayland/wayland.git"
	case host == "www.netfilter.org", host == "netfilter.org":
		if len(segs) >= 2 && (segs[0] == "project" || segs[0] == "pub") {
			return base("https", "git.netfilter.org/"+strings.TrimSuffix(segs[1], ".git"))
		}
	case host == "gnupg.org", host == "www.gnupg.org":
		if len(segs) >= 3 && segs[0] == "download" {
			return base("https", "git.gnupg.org/git/"+strings.TrimSuffix(segs[1], ".git"))
		}
	case host == "download.kde.org":
		if len(segs) >= 3 && (segs[0] == "stable" || segs[0] == "unstable") {
			proj := strings.TrimSuffix(segs[2], ".git")
			return base("https", "invent.kde.org/frameworks/"+proj)
		}
	case host == "git.kernel.dk", host == "git.zx2c4.com", host == "git.suckless.org",
		host == "git.2f30.org", host == "git.musl-libc.org", host == "repo.or.cz":
		if rest != "" {
			return base("https", host+"/"+strings.TrimSuffix(rest, ".git"))
		}
	case strings.HasSuffix(host, "googlesource.com"):
		if rest != "" {
			return "https://" + host + "/" + strings.TrimSuffix(rest, ".git")
		}
	}
	return ""
}

// isExcluded：rust 与 kernel 相关包不进配方表。
//
//	rust / cargo      → ./sab --rustpkg（官方预编译工具链出包，含 rustc 与 cargo）
//	kernel / kernel-generic|modules|source|headers / linux → ./sab --kernel（Slackware 标准四包）
//
// 只按“与专用路径重复”判定：kernel-firmware 是固件包，--kernel 不出固件，故保留；
// rust-bindgen、cargo-c 等第三方 crate 包同理保留。
func isExcluded(name string) bool {
	switch name {
	case "rust", "cargo":
		return true
	case "kernel", "kernel-generic", "kernel-modules", "kernel-source", "kernel-headers", "linux":
		return true
	case "x11":
		// x11 不再是"一个大包"：X.Org 已按原始项目拆成 353 条配方（x11_recipes_gen.go）
		return true
	}
	return false
}
