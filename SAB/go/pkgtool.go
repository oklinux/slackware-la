package main

// pkgtool.go —— Slackware 打包/装包的 Go 实现。
//
// 对应 /sbin/makepkg、/sbin/installpkg、/sbin/upgradepkg 这三个 Slackware
// 自带的 shell 脚本。行为细节按原脚本对齐：
//   - makepkg：按扩展名选压缩器（xz -9 --threads=0 等）；-l y 时把符号链接从
//     包里摘出来、改写成 install/doinst.sh 里的 rm/ln 两条命令；-c n 不改属主；
//     没有 install/slack-desc 直接报错，不伪造包。
//   - installpkg：解包、写 /var/log/packages/<包名>（名称/压缩大小/解压大小/
//     来源路径/slack-desc/文件清单）、最后用解释器跑 install/doinst.sh。
//   - upgradepkg：装新包，删掉旧包里新包没有的文件，再删旧包记录。
//
// 全部路径都按 Slackware 的写法：包内条目不带前导 ./（根目录条目本身是 ./），
// 目录条目带结尾斜杠。

import (
	"archive/tar"
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ---------- makepkg ----------

func goMakepkg(args []string) int {
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "makepkg: 取不到当前目录：%v\n", err)
		return 1
	}
	return goMakepkgIn(cwd, args)
}

// goMakepkgIn：在指定目录（$PKG）打包。解释器里的 makepkg 必须用解释器自己的
// 当前目录，不能用进程 cwd，否则打进的是根目录本身。
func goMakepkgIn(cwd string, args []string) int {
	linkadd := false
	chown := true
	out := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-l" || a == "--linkadd":
			if i+1 < len(args) {
				linkadd = args[i+1] == "y" || args[i+1] == "Y"
				i++
			}
		case a == "-c" || a == "--chown":
			if i+1 < len(args) {
				chown = args[i+1] == "y" || args[i+1] == "Y"
				i++
			}
		case a == "--threads":
			i++
		case strings.HasPrefix(a, "-"):
			// -h/--help、-o 之类，忽略
		default:
			out = a
		}
	}
	if out == "" {
		fmt.Fprintln(os.Stderr, "makepkg: 没有给包文件名")
		return 1
	}
	if _, err := os.Stat(filepath.Join(cwd, "install", "slack-desc")); err != nil {
		fmt.Fprintf(os.Stderr, "makepkg: %s/install/slack-desc 不存在，不能生成标准包\n", cwd)
		return 1
	}

	var links []linkEntry
	var err error
	if linkadd {
		links, err = collectLinks(cwd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "makepkg: 扫描符号链接失败：%v\n", err)
			return 1
		}
		if err := writeDoinstFromLinks(cwd, links); err != nil {
			fmt.Fprintf(os.Stderr, "makepkg: 写 install/doinst.sh 失败：%v\n", err)
			return 1
		}
	}

	// 先出未压缩 tar，再交给压缩器，和 makepkg 的 tar | compressor 一致
	tmp, err := os.CreateTemp(filepath.Dir(out), ".makepkg-*.tar")
	if err != nil {
		fmt.Fprintf(os.Stderr, "makepkg: 建临时文件失败：%v\n", err)
		return 1
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := writeTar(cwd, tmp, links, chown); err != nil {
		tmp.Close()
		fmt.Fprintf(os.Stderr, "makepkg: 生成 tar 失败：%v\n", err)
		return 1
	}
	if err := tmp.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "makepkg: 关临时文件失败：%v\n", err)
		return 1
	}
	// GNU tar 默认 20×512 记录，流长度补齐到 10240 的整数倍；
	// installpkg 报的 UNCOMPRESSED PACKAGE SIZE 就是按这个流长度算的
	if err := padTo(tmpName, 10240); err != nil {
		fmt.Fprintf(os.Stderr, "makepkg: 补齐 tar 块失败：%v\n", err)
		return 1
	}

	if err := compressTo(tmpName, out); err != nil {
		fmt.Fprintf(os.Stderr, "makepkg: 压缩失败：%v\n", err)
		return 1
	}
	fmt.Printf("Slackware package %s created.\n", out)
	return 0
}

// padTo：把文件补零到 block 的整数倍
func padTo(name string, block int64) error {
	st, err := os.Stat(name)
	if err != nil {
		return err
	}
	if r := st.Size() % block; r != 0 {
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		if _, err := f.Write(make([]byte, block-r)); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	return nil
}

type linkEntry struct {
	rel    string // 相对包根的路径，形如 usr/lib/libz.so
	target string // 链接原文（可能是相对路径）
}

// collectLinks：收集包根下所有符号链接，按路径排序（makepkg 的 find 输出顺序即排序后顺序）
func collectLinks(root string) ([]linkEntry, error) {
	var out []linkEntry
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		target, err := os.Readlink(p)
		if err != nil {
			return nil
		}
		out = append(out, linkEntry{rel: filepath.ToSlash(rel), target: target})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out, err
}

// writeDoinstFromLinks：把链接写成 install/doinst.sh 的 rm/ln 两条命令，
// 生成内容在前，包内原有的 doinst.sh（若有）接在后面，与 makepkg -l y 一致。
func writeDoinstFromLinks(root string, links []linkEntry) error {
	if len(links) == 0 {
		return nil
	}
	var b strings.Builder
	for _, l := range links {
		dir := path.Dir(l.rel)
		base := path.Base(l.rel)
		if dir == "." {
			dir = ""
		}
		if dir != "" {
			fmt.Fprintf(&b, "( cd %s ; rm -rf %s )\n", dir, base)
			fmt.Fprintf(&b, "( cd %s ; ln -sf %s %s )\n", dir, l.target, base)
		} else {
			fmt.Fprintf(&b, "rm -rf %s\n", base)
			fmt.Fprintf(&b, "ln -sf %s %s\n", l.target, base)
		}
	}
	instDir := filepath.Join(root, "install")
	if err := os.MkdirAll(instDir, 0o755); err != nil {
		return err
	}
	doinst := filepath.Join(instDir, "doinst.sh")
	var shipped []byte
	if b2, err := os.ReadFile(doinst); err == nil {
		shipped = b2
	}
	var all []byte
	all = append(all, b.String()...)
	all = append(all, shipped...)
	return os.WriteFile(doinst, all, 0o644)
}

// writeTar：把 dir 下的内容写成 Slackware 风格的 tar。
// 根目录记成 "./"，目录带结尾斜杠，属主 root:root，硬链接按 inode 合并。
func writeTar(dir string, w io.Writer, links []linkEntry, chown bool) error {
	skip := map[string]bool{}
	for _, l := range links {
		skip[l.rel] = true
	}
	tw := tar.NewWriter(w)
	defer tw.Close()

	now := fileTime(dir)
	root := &tar.Header{
		Typeflag: tar.TypeDir, Name: "./", Mode: 0o755,
		ModTime: now, Format: tar.FormatGNU,
	}
	if chown {
		root.Uid, root.Gid, root.Uname, root.Gname = 0, 0, "root", "root"
	}
	if err := tw.WriteHeader(root); err != nil {
		return err
	}

	type inode struct {
		name string
		dev  uint64
	}
	seen := map[[2]uint64]string{}

	return filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || p == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if skip[rel] {
			return nil
		}
		link, err := os.Readlink(p)
		var hdr *tar.Header
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			hdr, err = tar.FileInfoHeader(info, link)
			if err != nil {
				return nil
			}
			hdr.Name = rel
		case info.IsDir():
			hdr = &tar.Header{
				Typeflag: tar.TypeDir, Name: rel + "/", Mode: int64(info.Mode().Perm()),
				ModTime: info.ModTime(), Format: tar.FormatGNU,
			}
		default:
			key, hasKey := inodeKey(info)
			if hasKey {
				if first, dup := seen[key]; dup {
					hdr = &tar.Header{
						Typeflag: tar.TypeLink, Name: rel, Linkname: first,
						Mode: int64(info.Mode().Perm()), ModTime: info.ModTime(),
						Format: tar.FormatGNU,
					}
					seen[key] = first
					break
				}
				seen[key] = rel
			}
			hdr = &tar.Header{
				Typeflag: tar.TypeReg, Name: rel, Size: info.Size(),
				Mode: int64(info.Mode().Perm()), ModTime: info.ModTime(),
				Format: tar.FormatGNU,
			}
		}
		if hdr == nil {
			return nil
		}
		if chown {
			hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "root", "root"
		} else {
			setOwnerFromInfo(hdr, info)
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(tw, f)
			f.Close()
			if cerr != nil {
				return cerr
			}
		}
		return nil
	})
}

func fileTime(dir string) time.Time {
	if st, err := os.Stat(dir); err == nil {
		return st.ModTime()
	}
	return time.Now()
}

// inodeKey：同一 inode 且硬链接数 > 1 才算硬链接，返回 (dev,ino)
func inodeKey(info os.FileInfo) ([2]uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink <= 1 {
		return [2]uint64{}, false
	}
	return [2]uint64{uint64(st.Dev), uint64(st.Ino)}, true
}

// setOwnerFromInfo：-c n 时保留原属主
func setOwnerFromInfo(hdr *tar.Header, info os.FileInfo) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	hdr.Uid, hdr.Gid = int(st.Uid), int(st.Gid)
}

// compressTo：按扩展名挑压缩器，参数与 makepkg 一致
func compressTo(src, dst string) error {
	name, args := "", []string{}
	switch {
	case strings.HasSuffix(dst, ".txz") || strings.HasSuffix(dst, ".tar.xz"):
		name, args = "xz", []string{"-9", "--threads=0", "-c"}
	case strings.HasSuffix(dst, ".tgz") || strings.HasSuffix(dst, ".tar.gz"):
		name, args = "gzip", []string{"-9", "-cn"}
	case strings.HasSuffix(dst, ".tbz") || strings.HasSuffix(dst, ".tar.bz2"):
		name, args = "bzip2", []string{"-9", "-c"}
	case strings.HasSuffix(dst, ".tlz"):
		name, args = "lzip", []string{"-9", "-c"}
	case strings.HasSuffix(dst, ".tar.lzma"):
		name, args = "lzma", []string{"-9", "-c"}
	default:
		return fmt.Errorf("不认识的包扩展名：%s", filepath.Base(dst))
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	cmd := exec.Command(name, args...)
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = os.Stderr
	err = cmd.Run()
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// ---------- installpkg ----------

func goInstallpkg(root string, args []string) int {
	pkgPath := ""
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		pkgPath = a
	}
	if pkgPath == "" {
		fmt.Fprintln(os.Stderr, "installpkg: 没有给包文件")
		return 1
	}
	if err := installOne(root, pkgPath); err != nil {
		fmt.Fprintf(os.Stderr, "installpkg: %s 装失败：%v\n", filepath.Base(pkgPath), err)
		return 1
	}
	fmt.Printf("Installing package %s:\n", filepath.Base(pkgPath))
	fmt.Printf("PACKAGE DESCRIPTION:\n")
	if d, err := os.ReadFile(filepath.Join(root, "var/log/packages", shortName(pkgPath))); err == nil {
		for _, line := range strings.Split(string(d), "\n") {
			if strings.HasPrefix(line, pkgBase(pkgPath)+":") {
				fmt.Printf("#%s\n", strings.TrimPrefix(line, pkgBase(pkgPath)+":"))
			}
		}
	}
	return 0
}

func goUpgradepkg(root string, args []string) int {
	pkgPath := ""
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		pkgPath = a
	}
	if pkgPath == "" {
		fmt.Fprintln(os.Stderr, "upgradepkg: 没有给包文件")
		return 1
	}
	adm := filepath.Join(root, "var/log/packages")
	base := pkgBase(pkgPath)
	oldEntries, _ := filepath.Glob(filepath.Join(adm, base+"-*"))
	var oldFiles map[string]bool
	var oldNames []string
	for _, e := range oldEntries {
		oldNames = append(oldNames, filepath.Base(e))
		if m := readFileList(e); m != nil {
			if oldFiles == nil {
				oldFiles = map[string]bool{}
			}
			for k := range m {
				oldFiles[k] = true
			}
		}
	}
	if err := installOne(root, pkgPath); err != nil {
		fmt.Fprintf(os.Stderr, "upgradepkg: %s 装失败：%v\n", filepath.Base(pkgPath), err)
		return 1
	}
	newFiles := readFileList(filepath.Join(adm, shortName(pkgPath)))
	// 新包里没有的旧文件删掉（保持旧包升级语义）
	for f := range oldFiles {
		if newFiles != nil && newFiles[f] {
			continue
		}
		os.RemoveAll(filepath.Join(root, strings.TrimPrefix(f, "/")))
	}
	for _, n := range oldNames {
		if n != shortName(pkgPath) {
			os.Remove(filepath.Join(adm, n))
		}
	}
	fmt.Printf("Upgrading package %s:\n", filepath.Base(pkgPath))
	return 0
}

func installOne(root, pkgPath string) error {
	rc, err := openPkg(pkgPath)
	if err != nil {
		return err
	}
	defer rc.Close()
	counter := &countingReader{r: rc}
	tr := tar.NewReader(counter)
	var names []string
	var desc []byte
	var haveDoinst bool
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		name = strings.TrimPrefix(name, "./")
		if name == "" {
			names = append(names, "./")
			continue
		}
		dst := filepath.Join(root, filepath.FromSlash(name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, os.FileMode(hdr.Mode)); err != nil {
				return err
			}
			names = append(names, name+"/")
		case tar.TypeSymlink:
			os.Remove(dst)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, dst); err != nil {
				return err
			}
			names = append(names, name)
			if name == "install/doinst.sh" {
				haveDoinst = true
			}
		case tar.TypeLink:
			src := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(hdr.Linkname, "./")))
			os.Remove(dst)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if err := os.Link(src, dst); err != nil {
				return err
			}
			names = append(names, name)
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			names = append(names, name)
			if name == "install/slack-desc" {
				if b, err := os.ReadFile(dst); err == nil {
					desc = b
				}
			}
			if name == "install/doinst.sh" {
				haveDoinst = true
			}
		}
	}

	// tar 读到结尾标记就停了，剩下的块（GNU tar 的 10240 补齐）也要算进解压大小
	io.Copy(io.Discard, counter)
	if err := writePkgLog(root, pkgPath, names, desc, counter.n); err != nil {
		return err
	}
	if haveDoinst {
		if err := runDoinst(root); err != nil {
			return fmt.Errorf("跑 install/doinst.sh 失败：%w", err)
		}
	}
	return nil
}

func writePkgLog(root, pkgPath string, names []string, desc []byte, streamSize int64) error {
	adm := filepath.Join(root, "var/log/packages")
	if err := os.MkdirAll(adm, 0o755); err != nil {
		return err
	}
	var b strings.Builder
	sn := shortName(pkgPath)
	fmt.Fprintf(&b, "PACKAGE NAME:     %s\n", sn)
	fmt.Fprintf(&b, "COMPRESSED PACKAGE SIZE:     %s\n", duH(pkgPath))
	fmt.Fprintf(&b, "UNCOMPRESSED PACKAGE SIZE:     %s\n", kH(streamSize))
	fmt.Fprintf(&b, "PACKAGE LOCATION: %s\n", pkgPath)
	b.WriteString("PACKAGE DESCRIPTION:\n")
	base := pkgBase(pkgPath)
	if len(desc) > 0 {
		var kept []string
		for _, line := range strings.Split(string(desc), "\n") {
			if strings.HasPrefix(line, base+":") {
				kept = append(kept, line)
			}
		}
		if len(kept) == 0 {
			kept = strings.Split(strings.TrimRight(string(desc), "\n"), "\n")
		}
		for _, line := range kept {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	b.WriteString("FILE LIST:\n")
	for _, n := range names {
		b.WriteString(n)
		b.WriteByte('\n')
	}
	return os.WriteFile(filepath.Join(adm, sn), []byte(b.String()), 0o644)
}

// runDoinst：doinst.sh 也交给 Go 解释器跑，不调 shell
func runDoinst(root string) error {
	if root == "" || root == "/" {
		// installpkg 跑 doinst.sh 时工作目录就是根，这里同样
		os.Setenv("SAB_RUN_DIR", "/")
		defer os.Unsetenv("SAB_RUN_DIR")
		return exitStatusErr(runSlackBuild([]string{"/install/doinst.sh"}))
	}
	if err := installRunner(root); err != nil {
		return err
	}
	cmd := exec.Command("chroot", root, "/bin/sab", "--run-script", "/install/doinst.sh")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func exitStatusErr(code int) error {
	if code == 0 {
		return nil
	}
	return fmt.Errorf("退出码 %d", code)
}

// ---------- 包名与大小 ----------

func shortName(pkgPath string) string {
	b := filepath.Base(pkgPath)
	for _, ext := range []string{".tar.xz", ".tar.gz", ".tar.bz2", ".tar.lzma", ".txz", ".tgz", ".tbz", ".tlz"} {
		if strings.HasSuffix(b, ext) {
			return strings.TrimSuffix(b, ext)
		}
	}
	return strings.TrimSuffix(b, filepath.Ext(b))
}

// pkgBase：包名去掉 "版本-架构-构建号" 三段
func pkgBase(pkgPath string) string {
	sn := shortName(pkgPath)
	parts := strings.Split(sn, "-")
	if len(parts) >= 4 {
		return strings.Join(parts[:len(parts)-3], "-")
	}
	return sn
}

func duH(p string) string {
	out, err := exec.Command("du", "-sh", p).Output()
	if err != nil {
		return "?"
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return "?"
	}
	return f[0]
}

// kH：installpkg 的 UNCOMPRESSED PACKAGE SIZE 是解压后 tar 流长度，
// 按 1K 向上取整，这里照同一口径算。
func kH(n int64) string {
	k := (n + 1023) / 1024
	if k >= 1024 {
		return strconv.FormatInt((k+1023)/1024, 10) + "M"
	}
	return strconv.FormatInt(k, 10) + "K"
}

// countingReader：记录解压流读了多少字节（tar 流长度）
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	return n, err
}

// readFileList：读 /var/log/packages/<名> 里的 FILE LIST
func readFileList(logPath string) map[string]bool {
	f, err := os.Open(logPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	m := map[string]bool{}
	inList := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !inList {
			if line == "FILE LIST:" {
				inList = true
			}
			continue
		}
		if line == "" {
			continue
		}
		m["/"+strings.TrimPrefix(line, "./")] = true
	}
	return m
}

// openPkg：按扩展名解压，返回包内容的 reader
func openPkg(pkgPath string) (io.ReadCloser, error) {
	f, err := os.Open(pkgPath)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasSuffix(pkgPath, ".txz"), strings.HasSuffix(pkgPath, ".tar.xz"):
		cmd := exec.Command("xz", "-dc")
		cmd.Stdin = f
		out, err := cmd.StdoutPipe()
		if err != nil {
			f.Close()
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			f.Close()
			return nil, err
		}
		return &pipeCloser{r: out, cmd: cmd, f: f}, nil
	case strings.HasSuffix(pkgPath, ".tgz"), strings.HasSuffix(pkgPath, ".tar.gz"):
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return &gzCloser{gz: gz, f: f}, nil
	case strings.HasSuffix(pkgPath, ".tbz"), strings.HasSuffix(pkgPath, ".tar.bz2"):
		return &gzCloser{gz: io.NopCloser(bzip2.NewReader(f)), f: f}, nil
	}
	return nil, fmt.Errorf("不认识的包扩展名：%s", filepath.Base(pkgPath))
}

type pipeCloser struct {
	r   io.ReadCloser
	cmd *exec.Cmd
	f   *os.File
}

func (p *pipeCloser) Read(b []byte) (int, error) { return p.r.Read(b) }
func (p *pipeCloser) Close() error {
	p.r.Close()
	err := p.cmd.Wait()
	p.f.Close()
	return err
}

type gzCloser struct {
	gz io.ReadCloser
	f  *os.File
}

func (g *gzCloser) Read(b []byte) (int, error) { return g.gz.Read(b) }
func (g *gzCloser) Close() error               { g.gz.Close(); return g.f.Close() }

// pkgRootArg：拆出 --root DIR，其余当参数
func pkgRootArg(args []string) (string, []string) {
	root := "/"
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--root" && i+1 < len(args) {
			root = args[i+1]
			i++
			continue
		}
		rest = append(rest, args[i])
	}
	return root, rest
}

// goRemovepkg：按包名删包——删文件清单里的文件，再删 /var/log/packages 记录
func goRemovepkg(root string, args []string) int {
	name := ""
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		name = a
	}
	if name == "" {
		fmt.Fprintln(os.Stderr, "removepkg: 没有给包名")
		return 1
	}
	adm := filepath.Join(root, "var/log/packages")
	matches, _ := filepath.Glob(filepath.Join(adm, name))
	if len(matches) == 0 {
		matches, _ = filepath.Glob(filepath.Join(adm, name+"-*"))
	}
	if len(matches) == 0 {
		fmt.Fprintf(os.Stderr, "removepkg: %s 没有安装记录\n", name)
		return 1
	}
	for _, m := range matches {
		files := readFileList(m)
		for f := range files {
			os.RemoveAll(filepath.Join(root, strings.TrimPrefix(f, "/")))
		}
		os.Remove(m)
	}
	fmt.Printf("Removing package %s:\n", name)
	return 0
}
