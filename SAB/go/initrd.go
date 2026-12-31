package main

// initrd.go —— SAI initrd 追随流水线的 Go 实现（原 build.sh）
//
//   sab --mkinitrd                同步上游 + 构建 initrd
//   sab --mkinitrd --strict       上游文件有变化即停（不构建）
//   sab --mkinitrd --only initrd  只处理单个目标
//   sab --mkinitrd --iso          额外组装 ISO（需 build.conf 的 ISO_BASE）
//   sab --mkinitrd --update-baseline  用当前上游文件刷新基线
//   sab --mkinitrd --check        只同步并比对上游，不构建
//   sab --mkinitrd --list         列出目标清单
//   sab --mkinitrd --no-refresh   用 upstream 缓存，不重新下载
//
// 退出码：0 全绿；10 上游有变更但已按要求停止；20 有失败
//
// 与原 build.sh 的差别只在执行方式：同步、校验、cpio 解包/打包、ISO 组装都由本程序完成，
// 不再经过任何 shell；curl / xz / patch / xorriso 仍按原样调用，pipeline 里的 cpio 与 python 工具被本文件的实现取代。

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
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

// ---------- 轻量 build.conf 读取（build.sh 同名变量的语义） ----------

type mkConf struct {
	MirrorOfficial string
	MirrorLoong    string
	TargetsFile    string
	Strict         bool
	Refresh        bool
	KeepStage      bool
	UpstreamDir    string
	StageDir       string
	OutDir         string
	LogDir         string
	ISOBase        string
	ISOLabel       string
	SysGroups      string
	RsyncBase      string
}

func expandEnv(v string) string {
	// 处理 ${VAR:-default} / ${VAR}
	for {
		i := strings.Index(v, "${")
		if i < 0 {
			return v
		}
		j := strings.Index(v[i:], "}")
		if j < 0 {
			return v
		}
		expr := v[i+2 : i+j]
		def := ""
		name := expr
		if k := strings.Index(expr, ":-"); k >= 0 {
			name, def = expr[:k], expr[k+2:]
		}
		val := os.Getenv(name)
		if val == "" {
			val = def
		}
		v = v[:i] + val + v[i+j+1:]
	}
}

func loadMkConf(path string) *mkConf {
	c := &mkConf{
		MirrorOfficial: "https://mirrors.nju.edu.cn/slackware/slackware64-current/source",
		MirrorLoong:    "https://mirrors.nju.edu.cn/slackwareloong/slackwareloong64-current",
		TargetsFile:    "targets.list",
		Refresh:        true,
		UpstreamDir:    "upstream",
		StageDir:       "stage",
		OutDir:         "out",
		LogDir:         "log",
		ISOLabel:       "SAI",
	}
	f, err := os.Open(path)
	if err != nil {
		return c
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.Index(line, "=")
		if i <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:i])
		v := expandEnv(strings.TrimSpace(line[i+1:]))
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		switch k {
		case "MIRROR_OFFICIAL":
			c.MirrorOfficial = v
		case "MIRROR_LOONG":
			c.MirrorLoong = v
		case "TARGETS_FILE":
			c.TargetsFile = v
		case "STRICT":
			c.Strict = v == "1"
		case "REFRESH":
			c.Refresh = v != "0"
		case "KEEP_STAGE":
			c.KeepStage = v == "1"
		case "UPSTREAM_DIR":
			c.UpstreamDir = v
		case "STAGE_DIR":
			c.StageDir = v
		case "OUT_DIR":
			c.OutDir = v
		case "LOG_DIR":
			c.LogDir = v
		case "ISO_BASE":
			c.ISOBase = v
		case "ISO_LABEL":
			c.ISOLabel = v
		case "SYS_GROUPS":
			c.SysGroups = v
		case "RSYNC_BASE":
			c.RsyncBase = v
		}
	}
	return c
}

// ---------- 目标清单 ----------

type mkTarget struct {
	Kind string
	Name string
	Path string
}

func readTargets(file string) ([]mkTarget, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []mkTarget
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fd := strings.Fields(line)
		if len(fd) < 3 {
			continue
		}
		out = append(out, mkTarget{Kind: fd[0], Name: fd[1], Path: fd[2]})
	}
	return out, sc.Err()
}

// ---------- 日志 ----------

type mkRunner struct {
	conf     *mkConf
	root     string
	runLog   string
	errLog   string
	start    time.Time
	lockFile *os.File
}

func (r *mkRunner) log(kind, format string, a ...any) {
	msg := fmt.Sprintf("%s [%-6s] %s\n", time.Now().Format("2006-01-02 15:04:05"), kind, fmt.Sprintf(format, a...))
	fmt.Print(msg)
	f, err := os.OpenFile(r.runLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		f.WriteString(msg)
		f.Close()
	}
}

func (r *mkRunner) errf(format string, a ...any) {
	msg := fmt.Sprintf("%s [ERR   ] %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
	fmt.Fprint(os.Stderr, msg)
	for _, p := range []string{r.runLog, r.errLog} {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			f.WriteString(msg)
			f.Close()
		}
	}
}

func (r *mkRunner) res(name, st string, rc int) {
	msg := fmt.Sprintf("RESULT %-8s %-4s rc=%d 耗时=%ds\n", name, st, rc, int(time.Since(r.start).Seconds()))
	fmt.Print(msg)
	f, err := os.OpenFile(r.runLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		f.WriteString(msg)
		f.Close()
	}
}

// ---------- cpio newc：pack / extract / list / cat ----------

const devMapFile = ".sai-devmaps"

func pad4(n int64) int64 { return (n + 3) &^ 3 }

type cpioEntry struct {
	Name  string
	Mode  uint32
	UID   uint32
	GID   uint32
	MTime uint32
	Data  []byte
	RDev  [2]uint32
}

func parseCpio(r io.Reader) ([]cpioEntry, error) {
	br := bufio.NewReader(r)
	var out []cpioEntry
	for {
		hdr := make([]byte, 110)
		if _, err := io.ReadFull(br, hdr); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return out, nil
			}
			return out, err
		}
		if string(hdr[:6]) != "070701" && string(hdr[:6]) != "070702" {
			return out, nil
		}
		f := make([]uint32, 13)
		for i := 0; i < 13; i++ {
			v, err := strconv.ParseUint(string(hdr[6+i*8:14+i*8]), 16, 32)
			if err != nil {
				return out, err
			}
			f[i] = uint32(v)
		}
		mode, uid, gid, mtime, size := f[1], f[2], f[3], f[5], f[6]
		rmaj, rmin, namesize := f[9], f[10], f[11]
		nameBuf := make([]byte, namesize)
		if _, err := io.ReadFull(br, nameBuf); err != nil {
			return out, err
		}
		if p := pad4(110 + int64(namesize)); p > 110+int64(namesize) {
			io.CopyN(io.Discard, br, p-110-int64(namesize))
		}
		name := strings.TrimRight(string(nameBuf), "\x00")
		data := make([]byte, size)
		if size > 0 {
			if _, err := io.ReadFull(br, data); err != nil {
				return out, err
			}
			io.CopyN(io.Discard, br, pad4(int64(size))-int64(size))
		}
		if name == "TRAILER!!!" {
			return out, nil
		}
		out = append(out, cpioEntry{Name: name, Mode: mode, UID: uid, GID: gid, MTime: mtime, Data: data, RDev: [2]uint32{rmaj, rmin}})
	}
}

func writeCpioHeader(w io.Writer, mode, uid, gid, mtime, size, namesize, rmaj, rmin uint32) {
	fields := []uint32{1, mode, uid, gid, 1, mtime, size, 0, 0, rmaj, rmin, namesize, 0}
	var b strings.Builder
	b.WriteString("070701")
	for _, x := range fields {
		b.WriteString(fmt.Sprintf("%08X", x))
	}
	io.WriteString(w, b.String())
}

func writeCpioEntry(w io.Writer, e cpioEntry) error {
	nb := append([]byte(e.Name), 0)
	writeCpioHeader(w, e.Mode, e.UID, e.GID, e.MTime, uint32(len(e.Data)), uint32(len(nb)), e.RDev[0], e.RDev[1])
	if _, err := w.Write(nb); err != nil {
		return err
	}
	if p := pad4(110 + int64(len(nb))); p > 110+int64(len(nb)) {
		if _, err := w.Write(make([]byte, p-110-int64(len(nb)))); err != nil {
			return err
		}
	}
	if _, err := w.Write(e.Data); err != nil {
		return err
	}
	if p := pad4(int64(len(e.Data))); p > int64(len(e.Data)) {
		if _, err := w.Write(make([]byte, p-int64(len(e.Data)))); err != nil {
			return err
		}
	}
	return nil
}

// cpioExtract：解开 newc 到目录；非 root 建不出设备节点时把清单写进 .sai-devmaps
func cpioExtract(r io.Reader, dst string) error {
	entries, err := parseCpio(r)
	if err != nil {
		return err
	}
	var devmap strings.Builder
	for _, e := range entries {
		name := strings.TrimPrefix(e.Name, "./")
		if name == "" || name == "." {
			continue
		}
		target := filepath.Join(dst, name)
		typ := e.Mode & 0o170000
		switch typ {
		case 0o040000:
			if err := os.MkdirAll(target, os.FileMode(e.Mode&0o7777)); err != nil {
				return err
			}
		case 0o120000:
			os.MkdirAll(filepath.Dir(target), 0o755)
			os.Remove(target)
			if err := os.Symlink(string(e.Data), target); err != nil {
				return err
			}
		case 0o100000:
			os.MkdirAll(filepath.Dir(target), 0o755)
			if err := os.WriteFile(target, e.Data, os.FileMode(e.Mode&0o7777)); err != nil {
				return err
			}
		case 0o060000, 0o020000:
			// 块设备/字符设备：root 下直接 mknod，非 root 记清单
			os.MkdirAll(filepath.Dir(target), 0o755)
			mode := uint32(e.Mode & 0o7777)
			if typ == 0o060000 {
				mode |= syscall.S_IFBLK
			} else {
				mode |= syscall.S_IFCHR
			}
			dev := int((e.RDev[0] << 8) | e.RDev[1])
			if err := syscall.Mknod(target, mode, dev); err != nil {
				fmt.Fprintf(&devmap, "%s %d %d %o\n", name, e.RDev[0], e.RDev[1], e.Mode&0o7777)
			}
		case 0o010000:
			os.MkdirAll(filepath.Dir(target), 0o755)
			os.Remove(target)
			if err := syscall.Mkfifo(target, uint32(e.Mode&0o7777)); err != nil {
				return err
			}
		}
	}
	if devmap.Len() > 0 {
		os.WriteFile(filepath.Join(dst, devMapFile), []byte(devmap.String()), 0o644)
	}
	return nil
}

// cpioPack：按目录造 newc；.sai-devmaps 里的设备节点按记录还原
func cpioPack(root string, w io.Writer) error {
	devs := map[string][3]uint32{}
	if b, err := os.ReadFile(filepath.Join(root, devMapFile)); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			fd := strings.Fields(line)
			if len(fd) != 4 {
				continue
			}
			maj, _ := strconv.ParseUint(fd[1], 10, 32)
			min, _ := strconv.ParseUint(fd[2], 10, 32)
			mod, _ := strconv.ParseUint(fd[3], 8, 32)
			devs[fd[0]] = [3]uint32{uint32(maj), uint32(min), uint32(mod)}
		}
	}

	names := []string{"."}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if rel == devMapFile {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		names = append(names, rel)
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(names[1:])

	now := uint32(time.Now().Unix())
	for _, rel := range names {
		full := root
		entry := cpioEntry{Name: "./" + rel, MTime: now, UID: 0, GID: 0}
		if rel == "." {
			entry.Name = "."
		} else {
			full = filepath.Join(root, rel)
		}
		info, err := os.Lstat(full)
		if err != nil {
			continue
		}
		mode := info.Mode()
		entry.MTime = uint32(info.ModTime().Unix())
		switch {
		case mode.IsDir():
			entry.Mode = uint32(mode.Perm()) | 0o040000
		case mode&os.ModeSymlink != 0:
			entry.Mode = uint32(mode.Perm()) | 0o120000
			if tgt, err := os.Readlink(full); err == nil {
				entry.Data = []byte(tgt)
			}
		case mode&os.ModeDevice != 0, mode&os.ModeCharDevice != 0:
			if d, ok := devs[rel]; ok {
				if mode&os.ModeCharDevice != 0 {
					entry.Mode = d[2] | 0o020000
				} else {
					entry.Mode = d[2] | 0o060000
				}
				entry.RDev = [2]uint32{d[0], d[1]}
			} else if st, ok := info.Sys().(*syscall.Stat_t); ok {
				rdev := uint64(st.Rdev)
				entry.RDev = [2]uint32{uint32((rdev >> 8) & 0xfff), uint32(rdev&0xff | ((rdev >> 12) & 0xfff00))}
				if mode&os.ModeCharDevice != 0 {
					entry.Mode = uint32(mode.Perm()) | 0o020000
				} else {
					entry.Mode = uint32(mode.Perm()) | 0o060000
				}
			}
		case mode&os.ModeNamedPipe != 0:
			entry.Mode = uint32(mode.Perm()) | 0o010000
		default:
			entry.Mode = uint32(mode.Perm()) | 0o100000
			if b, err := os.ReadFile(full); err == nil {
				entry.Data = b
			}
		}
		if err := writeCpioEntry(w, entry); err != nil {
			return err
		}
	}
	// TRAILER
	nb := []byte("TRAILER!!!\x00")
	writeCpioHeader(w, 0, 0, 0, 0, 0, uint32(len(nb)), 0, 0)
	w.Write(nb)
	if p := pad4(110 + int64(len(nb))); p > 110+int64(len(nb)) {
		w.Write(make([]byte, p-110-int64(len(nb))))
	}
	return nil
}

// ---------- 各阶段 ----------

func (r *mkRunner) localFile(kind, name, p string) string {
	return filepath.Join(r.conf.UpstreamDir, name, filepath.Base(p))
}

func (r *mkRunner) remoteURL(kind, p string) (string, bool) {
	switch kind {
	case "src":
		return r.conf.MirrorOfficial + "/" + p, true
	case "bin":
		return r.conf.MirrorLoong + "/" + p, true
	}
	return "", false
}

func (r *mkRunner) fetch(url, dest string, refresh bool) bool {
	os.MkdirAll(filepath.Dir(dest), 0o755)
	if fi, err := os.Stat(dest); err == nil && fi.Size() > 0 && !refresh {
		return true
	}
	part := dest + ".part"
	cmd := exec.Command("curl", "-fsSL", "--retry", "3", "--retry-delay", "2",
		"--connect-timeout", "20", "-m", "1800", "-o", part, url)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		os.Remove(part)
		r.errf("下载失败 %s", url)
		return false
	}
	return os.Rename(part, dest) == nil
}

func (r *mkRunner) syncAll(targets []mkTarget, only string, refresh bool) bool {
	ok := true
	for _, t := range targets {
		if only != "" && t.Name != only {
			continue
		}
		url, k := r.remoteURL(t.Kind, t.Path)
		if !k {
			r.errf("未知 kind：%s（目标 %s）", t.Kind, t.Name)
			ok = false
			continue
		}
		dest := r.localFile(t.Kind, t.Name, t.Path)
		r.log("sync", "%s <- %s", t.Name, url)
		if r.fetch(url, dest, refresh) {
			fi, _ := os.Stat(dest)
			if fi != nil {
				r.log("sync", "%s ok %d 字节", t.Name, fi.Size())
			}
		} else {
			ok = false
		}
	}
	st := "OK"
	if !ok {
		st = "FAIL"
	}
	rc := 0
	if !ok {
		rc = 1
	}
	r.res("sync", st, rc)
	return ok
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// upsertLine：按 key 原地替换 "sha  key" 行，没有就追加（--only 不会冲掉别的目标记录）
func upsertLine(file, sha, key string) error {
	var lines []string
	if b, err := os.ReadFile(file); err == nil {
		lines = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		if len(lines) == 1 && lines[0] == "" {
			lines = nil
		}
	}
	done := false
	for i, l := range lines {
		fd := strings.Fields(l)
		if len(fd) == 2 && fd[1] == key {
			lines[i] = sha + "  " + key
			done = true
		}
	}
	if !done {
		lines = append(lines, sha+"  "+key)
	}
	return os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

func lookupLine(file, key string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		fd := strings.Fields(l)
		if len(fd) == 2 && fd[1] == key {
			return fd[0]
		}
	}
	return ""
}

// verifyAll 返回值：0 未变；6 有变更/新增；7 基线已刷新
func (r *mkRunner) verifyAll(targets []mkTarget, all []mkTarget, only string, updateBaseline bool) int {
	baseline := filepath.Join("manifest", "upstream.sha256")
	current := filepath.Join(r.conf.LogDir, ".current.sha256")
	os.MkdirAll(filepath.Dir(current), 0o755)
	if _, err := os.Stat(current); err != nil {
		os.WriteFile(current, nil, 0o644)
	}

	// 期望清单取自 targets.list 全量，不受 --only 影响
	expect := map[string]bool{}
	for _, t := range all {
		expect[t.Name+"/"+filepath.Base(t.Path)] = true
	}

	same, changed, add := 0, 0, 0
	for _, t := range targets {
		if only != "" && t.Name != only {
			continue
		}
		dest := r.localFile(t.Kind, t.Name, t.Path)
		fi, err := os.Stat(dest)
		if err != nil || fi.Size() == 0 {
			r.errf("文件缺失 %s", dest)
			continue
		}
		sha, err := sha256File(dest)
		if err != nil {
			r.errf("算 sha256 失败 %s", dest)
			continue
		}
		key := t.Name + "/" + filepath.Base(t.Path)
		upsertLine(current, sha, key)
		old := lookupLine(baseline, key)
		switch {
		case old == "":
			r.log("verify", "%s NEW %s", t.Name, sha[:12])
			add++
		case old != sha:
			r.log("verify", "%s CHANGED %s -> %s", t.Name, old[:12], sha[:12])
			changed++
		default:
			same++
		}
	}

	// 清掉已不在 targets.list 里的历史条目
	if b, err := os.ReadFile(current); err == nil {
		var keep []string
		for _, l := range strings.Split(string(b), "\n") {
			fd := strings.Fields(l)
			if len(fd) == 2 && expect[fd[1]] {
				keep = append(keep, l)
			}
		}
		os.WriteFile(current, []byte(strings.Join(keep, "\n")+"\n"), 0o644)
	}

	r.log("verify", "未变 %d 个，变更 %d 个，新增 %d 个", same, changed, add)
	if updateBaseline {
		os.MkdirAll(filepath.Dir(baseline), 0o755)
		if b, err := os.ReadFile(current); err == nil {
			os.WriteFile(baseline, b, 0o644)
			r.log("verify", "基线已刷新：%s", baseline)
		}
		return 7
	}
	if changed+add > 0 {
		return 6
	}
	return 0
}

// xzPipe：xz -dc 的输出作为流
func xzDecode(p string) (io.ReadCloser, error) {
	cmd := exec.Command("xz", "-dc", p)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &cmdReader{ReadCloser: out, cmd: cmd}, nil
}

type cmdReader struct {
	io.ReadCloser
	cmd *exec.Cmd
}

func (c *cmdReader) Close() error {
	c.ReadCloser.Close()
	return c.cmd.Wait()
}

func (r *mkRunner) stageInitrd() bool {
	d := filepath.Join(r.conf.StageDir, "initrd")
	base := filepath.Join(r.conf.UpstreamDir, "initrd", "initrd.img")
	skeleton := filepath.Join(r.conf.UpstreamDir, "skeleton", "skeleton_initrd.tar.gz")

	os.RemoveAll(d)
	os.MkdirAll(d, 0o755)

	if fi, err := os.Stat(base); err == nil && fi.Size() > 0 {
		rc, err := xzDecode(base)
		if err != nil {
			r.errf("解包基线 initrd 失败：%v", err)
			return false
		}
		err = cpioExtract(rc, d)
		rc.Close()
		if err != nil {
			r.errf("解包基线 initrd 失败：%v", err)
			return false
		}
		n := 0
		filepath.Walk(d, func(p string, info os.FileInfo, err error) error { n++; return nil })
		r.log("stage", "基线解包完成：%d 个条目", n)
	} else if fi, err := os.Stat(skeleton); err == nil && fi.Size() > 0 {
		f, err := os.Open(skeleton)
		if err != nil {
			r.errf("解包骨架失败：%v", err)
			return false
		}
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			r.errf("解包骨架失败：%v", err)
			return false
		}
		if err := untarTo(gz, d); err != nil {
			gz.Close()
			f.Close()
			r.errf("解包骨架失败：%v", err)
			return false
		}
		gz.Close()
		f.Close()
		r.log("stage", "仅骨架可用，解包完成（产物不含完整工具链）")
	} else {
		r.errf("既无基线 initrd 也无骨架包，先把 targets.list 里的下载做成功")
		return false
	}

	// 补丁：先 --dry-run 预检，过了再打
	patches, _ := filepath.Glob(filepath.Join(r.root, "..", "patches", "initrd", "*.patch"))
	sort.Strings(patches)
	for _, p := range patches {
		if !patchRun(p, d, true) {
			r.errf("补丁预检失败：%s —— 上游可能已变，stage 保留在 %s", p, d)
			return false
		}
		if !patchRun(p, d, false) {
			r.errf("补丁应用失败：%s", p)
			return false
		}
		r.log("patch", "%s ok", filepath.Base(p))
	}

	// files 覆盖
	filesDir := filepath.Join(r.root, "files", "initrd")
	if fi, err := os.Stat(filesDir); err == nil && fi.IsDir() {
		if err := copyTree(filesDir, d); err != nil {
			r.errf("files 覆盖失败：%v", err)
			return false
		}
		os.Chmod(filepath.Join(d, "sbin", "rc.sai"), 0o755)
		r.log("stage", "files 覆盖完成")
	}

	// 关键点校验
	b, err := os.ReadFile(filepath.Join(d, "etc", "inittab"))
	if err != nil || !hasExactLine(string(b), "::sysinit:/sbin/rc.sai") {
		r.errf("inittab 未指向 /sbin/rc.sai")
		return false
	}
	if fi, err := os.Stat(filepath.Join(d, "sbin", "rc.sai")); err != nil || fi.Mode()&0o111 == 0 {
		r.errf("/sbin/rc.sai 缺失或不可执行")
		return false
	}
	r.log("stage", "关键点校验通过")
	return true
}

func hasExactLine(text, want string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimRight(l, "\r") == want {
			return true
		}
	}
	return false
}

func patchRun(patch, dir string, dry bool) bool {
	args := []string{"-p1", "-d", dir, "--forward", "-s"}
	if dry {
		args = append(args, "--dry-run")
	}
	f, err := os.Open(patch)
	if err != nil {
		return false
	}
	defer f.Close()
	cmd := exec.Command("patch", args...)
	cmd.Stdin = f
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run() == nil
}

func untarTo(r io.Reader, dst string) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(dst, path.Clean(h.Name))
		if !strings.HasPrefix(target, filepath.Clean(dst)) {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			os.MkdirAll(target, os.FileMode(h.Mode))
		case tar.TypeSymlink:
			os.MkdirAll(filepath.Dir(target), 0o755)
			os.Remove(target)
			os.Symlink(h.Linkname, target)
		case tar.TypeLink:
			os.MkdirAll(filepath.Dir(target), 0o755)
			os.Remove(target)
			os.Link(filepath.Join(dst, h.Linkname), target)
		case tar.TypeReg:
			os.MkdirAll(filepath.Dir(target), 0o755)
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(h.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			out.Close()
		}
	}
}

func (r *mkRunner) packInitrd() bool {
	src := filepath.Join(r.conf.StageDir, "initrd")
	out := filepath.Join(r.conf.OutDir, "initrd.img")
	if _, err := exec.LookPath("xz"); err != nil {
		r.errf("缺少 xz")
		return false
	}
	os.MkdirAll(r.conf.OutDir, 0o755)
	f, err := os.Create(out)
	if err != nil {
		r.errf("建产物失败：%v", err)
		return false
	}
	xz := exec.Command("xz", "-9", "--check=crc32")
	xz.Stdout = f
	stdin, err := xz.StdinPipe()
	if err != nil {
		f.Close()
		return false
	}
	stderr := &bytes.Buffer{}
	xz.Stderr = stderr
	if err := xz.Start(); err != nil {
		f.Close()
		r.errf("xz 启动失败：%v", err)
		return false
	}
	perr := cpioPack(src, stdin)
	stdin.Close()
	werr := xz.Wait()
	f.Close()
	if perr != nil {
		r.errf("cpio 打包失败：%v", perr)
		return false
	}
	if werr != nil {
		r.errf("xz 压缩失败：%v %s", werr, stderr.String())
		return false
	}
	fi, err := os.Stat(out)
	if err != nil || fi.Size() < 20000000 {
		sz := int64(0)
		if fi != nil {
			sz = fi.Size()
		}
		r.errf("产物异常：%s 只有 %d 字节", out, sz)
		return false
	}
	r.log("pack", "initrd.img %d MB", fi.Size()/1048576)
	return true
}

func (r *mkRunner) verifyPack() bool {
	img := filepath.Join(r.conf.OutDir, "initrd.img")
	if fi, err := os.Stat(img); err != nil || fi.Size() == 0 {
		r.errf("产物不存在")
		return false
	}
	rc, err := xzDecode(img)
	if err != nil {
		r.errf("解压失败：%v", err)
		return false
	}
	entries, err := parseCpio(rc)
	rc.Close()
	if err != nil {
		r.errf("读 cpio 失败：%v", err)
		return false
	}
	hasSai := false
	inittab := ""
	for _, e := range entries {
		n := strings.TrimPrefix(e.Name, "./")
		if n == "sbin/rc.sai" {
			hasSai = true
		}
		if n == "etc/inittab" {
			inittab = string(e.Data)
		}
	}
	if !hasSai {
		r.errf("产物里没有 sbin/rc.sai")
		return false
	}
	r.log("verify-pack", "rc.sai 在位")
	if !hasExactLine(inittab, "::sysinit:/sbin/rc.sai") {
		r.errf("产物 inittab 未生效")
		return false
	}
	r.log("verify-pack", "inittab 指向正确")
	return true
}

func (r *mkRunner) assembleISO() bool {
	if r.conf.ISOBase == "" {
		r.log("iso", "未配置 ISO_BASE，跳过")
		return true
	}
	if fi, err := os.Stat(r.conf.ISOBase); err != nil || fi.Size() == 0 {
		r.errf("ISO_BASE 不存在：%s", r.conf.ISOBase)
		return false
	}
	if _, err := exec.LookPath("xorriso"); err != nil {
		r.errf("缺少 xorriso，跳过 ISO")
		return false
	}
	initrd := filepath.Join(r.conf.OutDir, "initrd.img")
	out := filepath.Join(r.conf.OutDir, "sai-"+time.Now().Format("20060102")+".iso")
	cmd := exec.Command("xorriso", "-indev", r.conf.ISOBase, "-outdev", out,
		"-boot_image", "any", "keep",
		"-map", initrd, "/isolinux/initrd.img",
		"-map", initrd, "/EFI/BOOT/initrd.img",
		"-commit")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		r.errf("xorriso 失败")
		return false
	}
	fi, _ := os.Stat(out)
	sz := int64(0)
	if fi != nil {
		sz = fi.Size() / 1048576
	}
	r.log("iso", "%s %d MB", out, sz)
	return true
}

func (r *mkRunner) report() {
	out := filepath.Join(r.conf.OutDir, "REPORT.txt")
	var b strings.Builder
	host, _ := os.Hostname()
	uname := ""
	if u, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		uname = strings.TrimSpace(string(u))
	}
	fmt.Fprintf(&b, "sai-build 构建报告\n时间：%s\n主机：%s  %s\n\n[上游]\n", time.Now().Format("2006-01-02 15:04:05"), host, uname)
	if cur, err := os.ReadFile(filepath.Join(r.conf.LogDir, ".current.sha256")); err == nil {
		b.Write(cur)
	}
	b.WriteString("\n[产物]\n")
	entries, _ := os.ReadDir(r.conf.OutDir)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".img") || strings.HasSuffix(e.Name(), ".iso") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		p := filepath.Join(r.conf.OutDir, n)
		sha, _ := sha256File(p)
		fi, _ := os.Stat(p)
		sz := int64(0)
		if fi != nil {
			sz = fi.Size()
		}
		fmt.Fprintf(&b, "%s  %d  %s\n", sha[:32], sz, n)
	}
	os.MkdirAll(r.conf.OutDir, 0o755)
	if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
		r.errf("写报告失败：%v", err)
		return
	}
	r.log("report", "%s", out)
}

// ---------- 入口 ----------

func mkinitrdMain(args []string) int {
	var (
		strict, doISO, updateBaseline, listOnly, checkOnly bool
		only                                               string
		refresh                                            = true
		rootDir                                            = ""
	)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--strict":
			strict = true
		case "--iso":
			doISO = true
		case "--update-baseline":
			updateBaseline = true
		case "--only":
			if i+1 < len(args) {
				only = args[i+1]
				i++
			}
		case "--list":
			listOnly = true
		case "--check":
			checkOnly = true
		case "--no-refresh":
			refresh = false
		case "--root":
			if i+1 < len(args) {
				rootDir = args[i+1]
				i++
			}
		case "-h", "--help":
			fmt.Println("用法: sab --mkinitrd [--strict] [--iso] [--update-baseline] [--only 名字] [--list] [--check] [--no-refresh]")
			return 0
		default:
			fmt.Fprintf(os.Stderr, "未知参数：%s\n", args[i])
			return 2
		}
	}

	if rootDir == "" {
		rootDir = "."
	}
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "取目录失败：%v\n", err)
		return 1
	}
	conf := loadMkConf(filepath.Join(abs, "build.conf"))
	if v := os.Getenv("STRICT"); v != "" {
		conf.Strict = v == "1"
	}
	if v := os.Getenv("REFRESH"); v != "" {
		conf.Refresh = v != "0"
	}
	defaults := []struct {
		key string
		dst *string
	}{
		{"MIRROR_OFFICIAL", &conf.MirrorOfficial},
		{"MIRROR_LOONG", &conf.MirrorLoong},
		{"TARGETS_FILE", &conf.TargetsFile},
		{"ISO_BASE", &conf.ISOBase},
		{"UPSTREAM_DIR", &conf.UpstreamDir},
		{"STAGE_DIR", &conf.StageDir},
		{"OUT_DIR", &conf.OutDir},
		{"LOG_DIR", &conf.LogDir},
	}
	for _, d := range defaults {
		if v := os.Getenv(d.key); v != "" {
			*d.dst = v
		}
	}

	r := &mkRunner{
		conf:   conf,
		root:   abs,
		runLog: filepath.Join(abs, conf.LogDir, "run.log"),
		errLog: filepath.Join(abs, conf.LogDir, "err.log"),
		start:  time.Now(),
	}
	for _, d := range []string{
		r.runLog, filepath.Join(abs, conf.LogDir, "target"),
		conf.OutDir, conf.UpstreamDir, conf.StageDir, filepath.Join(abs, "manifest"),
	} {
		os.MkdirAll(filepath.Join(abs, d), 0o755)
	}
	if !filepath.IsAbs(conf.OutDir) {
		conf.OutDir = filepath.Join(abs, conf.OutDir)
	}
	if !filepath.IsAbs(conf.UpstreamDir) {
		conf.UpstreamDir = filepath.Join(abs, conf.UpstreamDir)
	}
	if !filepath.IsAbs(conf.StageDir) {
		conf.StageDir = filepath.Join(abs, conf.StageDir)
	}

	// 单实例
	lock, ok := acquireLock(filepath.Join(abs, conf.LogDir, ".lock"))
	if !ok {
		r.log("lock", "已有实例在运行，本次退出")
		return 0
	}
	r.lockFile = lock
	defer func() {
		syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		lock.Close()
	}()

	targets, err := readTargets(filepath.Join(abs, conf.TargetsFile))
	if err != nil {
		r.errf("读目标清单失败：%v", err)
		return 1
	}

	if updateBaseline && only != "" {
		fmt.Fprintln(os.Stderr, "--update-baseline 会刷新全部基线，不能与 --only 同用")
		return 2
	}

	if listOnly {
		for _, t := range targets {
			fmt.Printf("%-4s %-12s %s\n", t.Kind, t.Name, t.Path)
		}
		return 0
	}

	rc := 0
	r.log("build", "开始，日志 %s", r.runLog)
	if !r.syncAll(targets, only, refresh) {
		r.errf("同步阶段有失败，继续用已有缓存")
		rc = 20
	}

	sub := targets
	if only != "" {
		sub = nil
		for _, t := range targets {
			if t.Name == only {
				sub = append(sub, t)
			}
		}
	}
	vrc := r.verifyAll(sub, targets, only, updateBaseline)
	if vrc == 7 {
		r.log("build", "基线已刷新，本次结束")
		return 0
	}
	if checkOnly {
		if vrc == 6 {
			r.log("build", "仅校验：上游有变化")
			return 10
		}
		r.log("build", "仅校验：上游未变")
		return 0
	}
	if vrc == 6 {
		if strict || conf.Strict {
			r.log("build", "严格模式：上游有变化，停止。确认后跑 --update-baseline")
			r.res("build", "STOP", 10)
			return 10
		}
		r.log("build", "上游有变化，继续构建")
	}

	if only == "" || only == "initrd" {
		if r.stageInitrd() {
			if r.packInitrd() && r.verifyPack() {
				r.res("initrd", "OK", 0)
			} else {
				r.res("initrd", "FAIL", 1)
				rc = 20
			}
		} else {
			r.res("initrd", "FAIL", 1)
			rc = 20
		}
	}

	if doISO {
		if r.assembleISO() {
			r.res("iso", "OK", 0)
		} else {
			r.res("iso", "FAIL", 1)
			rc = 20
		}
	}

	r.report()
	if !conf.KeepStage && rc == 0 {
		os.RemoveAll(conf.StageDir)
	}
	r.log("build", "结束，退出码 %d", rc)
	return rc
}
