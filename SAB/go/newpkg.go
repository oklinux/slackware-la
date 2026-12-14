package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ---------- --newpkg：把外部项目导入源码树并生成 SlackBuild ----------
//
// 树里原来没有的包（nss 就是典型）此前靠手写 SlackBuild + 手摆源码包，
// 每次都要重新对一遍 Slackware 的目录约定（前缀/架构后缀/build 号），
// 索性做成入口：给一个 tar 包、一个源码目录或一个 URL，探测构建系统，
// 在 upstream/source/<组>/<包名>/ 下落好源码、<包名>.SlackBuild、slack-desc。
//
// 生成的是骨架脚本，不是万能脚本：lib 落点、依赖、文档目录这些每家的写法
// 都不一样，第一次编必然要按上游调一次。之后的改动按 SAB 的规矩走
// patch/slackbuild/<包名>*.patch，不要直接改生成物。

var verTail = regexp.MustCompile(`^(.+?)[-_]v?([0-9][0-9A-Za-z._+-]*)$`)

type srcProbe struct {
	file    string   // 本地源码包
	srcnam  string   // 解压后的顶层目录名
	builtin string   // 探测到的构建系统
	files   []string // 顶层目录下的相对路径（前若干条，用于探测）
	archive string   // tar / zip
}

func (a *App) runNewPkg() int {
	c := a.cfg
	raw := strings.TrimSpace(c.NewPkgSrc)
	if raw == "" {
		a.log.Err("--newpkg 后面要给源码包、源码目录或 URL")
		return 2
	}

	file, clean, err := a.materializeNewSrc(raw)
	if err != nil {
		a.log.Err("取源码失败：%v", err)
		return 1
	}
	defer clean()

	p, err := probeSource(file)
	if err != nil {
		a.log.Err("识别源码包失败：%v", err)
		return 1
	}

	name := sanitizePkgName(firstNonEmpty(c.NewPkgName, guessNameFromSpec(p.srcnam, file)))
	ver := firstNonEmpty(c.NewPkgVer, guessVerFromSpec(p.srcnam, file))
	if name == "" {
		a.log.Err("推不出包名，用 --pkgname 指定")
		return 1
	}
	if ver == "" {
		ver = "1.0"
		a.log.Warn("推不出版本，先按 %s 写，可以用 --pkgver 覆盖", ver)
	}

	bs := c.NewBuildSys
	if bs == "" || bs == "auto" {
		bs = p.builtin
	}
	if bs == "" {
		bs = "custom"
	}
	switch bs {
	case "autotools", "cmake", "meson", "cargo", "go", "make", "python", "custom":
	default:
		a.log.Err("不认识的 --buildsystem %q（autotools|cmake|meson|cargo|go|make|python|custom）", bs)
		return 2
	}

	group := c.NewPkgGroup
	if group == "" {
		group = a.groupOfExisting(name)
	}
	if group == "" {
		group = "n"
		a.log.Warn("%s 不在树里，先放 n 组（可用 --to-group 指定）", name)
	}

	dstDir := filepath.Join(c.Src, group, name)
	if exists(dstDir) && !c.NewForce && !c.NewDry {
		a.log.Err("%s 已存在（要覆盖加 --force）", dstDir)
		return 1
	}

	ext := archiveExt(p.file)
	// 文件名按 Slackware 习惯：<名>-<版本>.<后缀>；顶层目录本身已带版本时直接沿用
	tarball := fmt.Sprintf("%s-%s%s", name, ver, ext)
	if hasVerTail(p.srcnam, ver) {
		tarball = p.srcnam + ext
	}

	extra := []string{}
	for _, one := range c.NewWithSrc {
		one = strings.TrimSpace(one)
		if one == "" {
			continue
		}
		if !exists(one) {
			a.log.Err("--with-src 给的 %s 不存在", one)
			return 1
		}
		extra = append(extra, one)
	}

	sb := genSlackBuild(sbSpec{
		name: name, ver: ver, srcnam: p.srcnam, tarball: tarball,
		archive: p.archive, bs: bs, extra: extra,
	})
	desc := genSlackDesc(name, ver, c.NewDesc, c.NewHomepage)
	doinst := genDoinst()

	if c.NewDry {
		fmt.Printf("--- %s\n%s\n", filepath.Join(dstDir, name+".SlackBuild"), sb)
		fmt.Printf("--- %s\n%s\n", filepath.Join(dstDir, "slack-desc"), desc)
		if doinst != "" {
			fmt.Printf("--- %s\n%s\n", filepath.Join(dstDir, "doinst.sh"), doinst)
		}
		fmt.Printf("--- %s\n%s\n", filepath.Join(dstDir, tarball), "（复制源码包）")
		return 0
	}

	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		a.log.Err("建目录失败：%v", err)
		return 1
	}
	if err := copySrcFile(p.file, filepath.Join(dstDir, tarball)); err != nil {
		a.log.Err("复制源码失败：%v", err)
		return 1
	}
	for _, one := range extra {
		if err := copySrcFile(one, filepath.Join(dstDir, filepath.Base(one))); err != nil {
			a.log.Err("复制附加源码失败：%v", err)
			return 1
		}
	}
	if err := os.WriteFile(filepath.Join(dstDir, name+".SlackBuild"), []byte(sb), 0o755); err != nil {
		a.log.Err("写 SlackBuild 失败：%v", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(dstDir, "slack-desc"), []byte(desc), 0o644); err != nil {
		a.log.Err("写 slack-desc 失败：%v", err)
		return 1
	}
	if doinst != "" {
		os.WriteFile(filepath.Join(dstDir, "doinst.sh"), []byte(doinst), 0o755)
	}

	if out, err := exec.Command("bash", "-n", filepath.Join(dstDir, name+".SlackBuild")).CombinedOutput(); err != nil {
		a.log.Err("生成的 SlackBuild 语法检查没过：%s", strings.TrimSpace(string(out)))
		return 1
	}

	a.log.Info("已导入 %s %s（%s）→ %s", name, ver, bs, dstDir)
	a.log.Info("  源码   %s", tarball)
	a.log.Info("  脚本   %s.SlackBuild / slack-desc", name)
	for _, one := range extra {
		a.log.Info("  附带   %s", filepath.Base(one))
	}
	a.log.Info("下一步 ./sab --add %s --chroot（模板是骨架，首次编大概率要按上游改一轮）", name)
	return 0
}

// 把输入变成本地文件：URL 下载，目录打 tar.xz，tar/zip 原样用
func (a *App) materializeNewSrc(raw string) (string, func(), error) {
	noop := func() {}
	// git 仓库：clone 出来再导出成源码包（tar 里不带 .git）
	if isGitSpec(raw) {
		f, err := a.exportGit(raw)
		return f, noop, err
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "ftp://") {
		dir := filepath.Join(a.cfg.Work, "cache", "import")
		mkdirp(dir)
		dst := filepath.Join(dir, filepath.Base(strings.SplitN(raw, "?", 2)[0]))
		if exists(dst) && !a.cfg.NewForce {
			a.log.Info("源码已在缓存：%s", dst)
			return dst, noop, nil
		}
		a.log.Info("下载 %s", raw)
		code, err := rustCurl(dst+".part", raw)
		if err != nil {
			return "", noop, fmt.Errorf("%s（http=%s）", err, code)
		}
		if err := os.Rename(dst+".part", dst); err != nil {
			return "", noop, err
		}
		return dst, noop, nil
	}
	abs, _ := filepath.Abs(raw)
	fi, err := os.Stat(abs)
	if err != nil {
		return "", noop, err
	}
	if !fi.IsDir() {
		return abs, noop, nil
	}
	// 目录：打成 tar.xz 再走同一套探测，省得两条路径
	base := filepath.Base(abs)
	dir := filepath.Join(a.cfg.Work, "cache", "import")
	mkdirp(dir)
	out := filepath.Join(dir, base+".tar.xz")
	os.Remove(out)
	cmd := exec.Command("tar", "-C", filepath.Dir(abs), "-cJf", out, base)
	if b, err := cmd.CombinedOutput(); err != nil {
		return "", noop, fmt.Errorf("打包目录失败：%s", strings.TrimSpace(string(b)))
	}
	a.log.Info("目录已打包成 %s", out)
	return out, func() { os.Remove(out) }, nil
}

func probeSource(file string) (*srcProbe, error) {
	p := &srcProbe{file: file}
	var list []string
	if strings.HasSuffix(file, ".zip") {
		out, err := exec.Command("unzip", "-Z1", file).Output()
		if err != nil {
			return nil, err
		}
		list = strings.Split(string(out), "\n")
		p.archive = "zip"
	} else {
		out, err := exec.Command("tar", "-tf", file).Output()
		if err != nil {
			return nil, err
		}
		list = strings.Split(string(out), "\n")
		p.archive = "tar"
	}

	// 顶层目录：所有条目第一段一致的那个名字
	tops := map[string]int{}
	var rel []string
	for _, line := range list {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "./"))
		if line == "" || line == "." {
			continue
		}
		parts := strings.SplitN(line, "/", 2)
		tops[parts[0]]++
		if len(parts) == 2 && parts[1] != "" {
			rel = append(rel, strings.TrimSuffix(parts[1], "/"))
		}
	}
	if len(tops) == 0 {
		return nil, fmt.Errorf("%s 里没有文件", file)
	}
	var names []string
	for k := range tops {
		names = append(names, k)
	}
	sort.Strings(names)
	p.srcnam = names[0]
	if len(names) > 1 {
		// 没有统一顶层目录（打包方式不规范）：按文件名推
		p.srcnam = strings.TrimSuffix(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)), ".tar")
	}

	has := map[string]bool{}
	for _, r := range rel {
		if strings.Count(r, "/") <= 1 {
			has[r] = true
			p.files = append(p.files, r)
		}
	}
	switch {
	case has["configure"] || has["configure.ac"]:
		p.builtin = "autotools"
	case has["CMakeLists.txt"]:
		p.builtin = "cmake"
	case has["meson.build"]:
		p.builtin = "meson"
	case has["Cargo.toml"]:
		p.builtin = "cargo"
	case has["go.mod"]:
		p.builtin = "go"
	case has["pyproject.toml"] || has["setup.py"]:
		p.builtin = "python"
	case has["Makefile"] || has["makefile"] || has["GNUmakefile"]:
		p.builtin = "make"
	}
	if has["autogen.sh"] && p.builtin == "" {
		p.builtin = "autotools"
	}
	return p, nil
}

// .tar.xz 这类双段后缀，filepath.Ext 只会给 .xz
func archiveExt(f string) string {
	for _, e := range []string{".tar.xz", ".tar.gz", ".tar.bz2", ".tar.zst", ".tar.lz", ".tar", ".tgz", ".tbz2", ".zip"} {
		if strings.HasSuffix(f, e) {
			return e
		}
	}
	return filepath.Ext(f)
}

func hasVerTail(s, ver string) bool {
	s = strings.TrimSuffix(s, "/")
	return strings.HasSuffix(s, "-"+ver) || strings.HasSuffix(s, "_"+ver) ||
		strings.HasSuffix(s, "-v"+ver) || strings.HasSuffix(s, "_v"+ver)
}

func guessNameFromSpec(srcnam, file string) string {
	base := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)), ".tar")
	base = strings.ReplaceAll(base, ".tar", "")
	if m := verTail.FindStringSubmatch(srcnam); m != nil {
		return m[1]
	}
	if m := verTail.FindStringSubmatch(base); m != nil {
		return m[1]
	}
	return srcnam
}

func guessVerFromSpec(srcnam, file string) string {
	if m := verTail.FindStringSubmatch(srcnam); m != nil {
		return m[2]
	}
	base := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)), ".tar")
	base = strings.ReplaceAll(base, ".tar", "")
	if m := verTail.FindStringSubmatch(base); m != nil {
		return m[2]
	}
	return ""
}

func sanitizePkgName(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '+', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			return x
		}
	}
	return ""
}

// 树里已有的同名包放在哪个组
func (a *App) groupOfExisting(name string) string {
	for _, g := range a.cfg.PkgGroups {
		if isDir(filepath.Join(a.cfg.Src, g, name)) {
			return g
		}
	}
	return ""
}

func copySrcFile(src, dst string) error {
	if s1, err := os.Stat(src); err == nil {
		if s2, err2 := os.Stat(dst); err2 == nil && os.SameFile(s1, s2) {
			return nil
		}
	}
	if err := exec.Command("cp", "-f", src, dst+".part").Run(); err != nil {
		return err
	}
	return os.Rename(dst+".part", dst)
}

// ---------- 脚本生成 ----------

type sbSpec struct {
	name    string
	ver     string
	srcnam  string
	tarball string
	archive string
	bs      string
	extra   []string
}

func genSlackBuild(s sbSpec) string {
	var unpack strings.Builder
	if s.archive == "zip" {
		fmt.Fprintf(&unpack, "mkdir -p $SRCNAM\nunzip -q $CWD/$TARBALL -d $SRCNAM\n")
	} else {
		fmt.Fprintf(&unpack, "tar xf $CWD/$TARBALL\n")
	}
	// 附加源码包：先解，主源码后解，保证主源码目录存在
	var pre strings.Builder
	for _, one := range s.extra {
		fmt.Fprintf(&pre, "tar xf $CWD/%s   # 附加源码\n", filepath.Base(one))
	}

	head := fmt.Sprintf(`#!/bin/bash
#
# SlackBuild for %[1]s %[2]s
# 由 SAB --newpkg 生成（构建系统：%[3]s）。这是骨架，首次编译大概率要按上游调。
# 后续改动请走 patch/slackbuild/%[1]s*.patch，别直接改这份生成物。
#
cd $(dirname $0) ; CWD=$(pwd)

PRGNAM=%[1]s
VERSION=${VERSION:-%[2]s}
BUILD=${BUILD:-1}
TAG=${TAG:-}
PKGTYPE=${PKGTYPE:-txz}

SRCNAM=%[4]s
TARBALL=%[5]s

if [ -z "$ARCH" ]; then
  case "$( uname -m )" in
    loongarch64) ARCH=loongarch64 ;;
    *) ARCH=$( uname -m ) ;;
  esac
fi

if [ "$ARCH" = "loongarch64" ]; then
  SLKCFLAGS="-O2"
  LIBDIRSUFFIX="64"
else
  SLKCFLAGS="-O2"
  LIBDIRSUFFIX=""
fi

set -e
PKG=$TMP/package-$PRGNAM
rm -rf $PKG
mkdir -p $TMP $PKG $OUTPUT
cd $TMP
rm -rf $SRCNAM
%[6]s%[7]s
cd $SRCNAM
chown -R root:root . 2>/dev/null || true
find -L . -perm /111 -a \! -perm 755 -a -exec chmod 755 {} \+ -o \
 \! -perm /111 -a \! -perm 644 -a -exec chmod 644 {} \+

`, s.name, s.ver, s.bs, s.srcnam, s.tarball, pre.String(), unpack.String())

	tail := `find $PKG -print0 | xargs -0 file 2>/dev/null | grep -e "executable" -e "shared object" | grep ELF \
  | cut -f 1 -d : | xargs strip --strip-unneeded 2> /dev/null || true

mkdir -p $PKG/usr/doc/$PRGNAM-$VERSION
cp -a README* INSTALL* COPYING* LICENSE* AUTHORS* ChangeLog* NEWS* TODO* \
  $PKG/usr/doc/$PRGNAM-$VERSION 2>/dev/null || true
cat $CWD/$PRGNAM.SlackBuild > $PKG/usr/doc/$PRGNAM-$VERSION/$PRGNAM.SlackBuild

mkdir -p $PKG/install
cat $CWD/slack-desc > $PKG/install/slack-desc
if [ -s $CWD/doinst.sh ]; then
  cat $CWD/doinst.sh > $PKG/install/doinst.sh
fi

cd $PKG
/sbin/makepkg -l y -c n $OUTPUT/$PRGNAM-$VERSION-$ARCH-$BUILD$TAG.$PKGTYPE
`
	return head + buildSteps(s.bs) + tail
}

func buildSteps(bs string) string {
	switch bs {
	case "autotools":
		return `CFLAGS="$SLKCFLAGS" \
CXXFLAGS="$SLKCFLAGS" \
./configure \
  --prefix=/usr \
  --libdir=/usr/lib${LIBDIRSUFFIX} \
  --sysconfdir=/etc \
  --localstatedir=/var \
  --mandir=/usr/man \
  --build=$ARCH-slackware-linux

make
make install DESTDIR=$PKG

`
	case "cmake":
		return `mkdir -p build
cd build
  cmake \
    -DCMAKE_C_FLAGS:STRING="$SLKCFLAGS" \
    -DCMAKE_CXX_FLAGS:STRING="$SLKCFLAGS" \
    -DCMAKE_INSTALL_PREFIX=/usr \
    -DCMAKE_INSTALL_LIBDIR=lib${LIBDIRSUFFIX} \
    -DCMAKE_BUILD_TYPE=Release \
    ..
  make
  make install/strip DESTDIR=$PKG || make install DESTDIR=$PKG
cd ..

`
	case "meson":
		return `meson setup build \
  --prefix=/usr \
  --libdir=lib${LIBDIRSUFFIX} \
  --sysconfdir=/etc \
  --localstatedir=/var \
  --buildtype=release
ninja -C build
DESTDIR=$PKG ninja -C build install

`
	case "cargo":
		return `# 纯 cargo 项目：依赖要能拉下来（容器里走 PROXY），离线请先 vendor
export CARGO_HOME=${CARGO_HOME:-$TMP/cargo-home}
cargo build --release --locked || cargo build --release
mkdir -p $PKG/usr/bin
for b in target/release/*; do
  if [ -f "$b" ] && [ -x "$b" ]; then
    install -m 0755 "$b" $PKG/usr/bin/
  fi
done
# 装错了/漏了：按上游 README 改成 cargo install --path . --root $PKG/usr

`
	case "go":
		return `# Go 项目：主包不在仓库根时把下面的 . 换成 ./cmd/<名>
export GOFLAGS="-mod=mod"
export CGO_ENABLED=${CGO_ENABLED:-1}
mkdir -p $PKG/usr/bin
go build -trimpath -ldflags="-s -w" -o $PKG/usr/bin/$PRGNAM .

`
	case "python":
		return `python3 -m build --wheel --no-isolation || python3 setup.py build
mkdir -p $PKG/usr
python3 -m installer -d $PKG dist/*.whl || \
  python3 setup.py install --root=$PKG --prefix=/usr

`
	case "make":
		return `make
make install DESTDIR=$PKG PREFIX=/usr

`
	default:
		return `# 没认出构建系统，先照上游 README 填这里：
#   ./configure --prefix=/usr --libdir=/usr/lib${LIBDIRSUFFIX} && make && make install DESTDIR=$PKG
echo "请先补全 $CWD/$PRGNAM.SlackBuild 的构建段" >&2
exit 1

`
	}
}

func genSlackDesc(name, ver, desc, homepage string) string {
	short := strings.TrimSpace(desc)
	if short == "" {
		short = "version " + ver
	}
	if strings.TrimSpace(homepage) == "" {
		homepage = "https://example.com/"
	}
	lines := []string{
		fmt.Sprintf("%s: %s (%s)", name, name, short),
		fmt.Sprintf("%s:", name),
		fmt.Sprintf("%s: %s, %s.", name, name, short),
		fmt.Sprintf("%s:", name),
		fmt.Sprintf("%s: 由 SAB --newpkg 生成，描述按上游改。", name),
		fmt.Sprintf("%s:", name),
		fmt.Sprintf("%s: Homepage: %s", name, strings.TrimSpace(homepage)),
		fmt.Sprintf("%s:", name),
		fmt.Sprintf("%s:", name),
		fmt.Sprintf("%s:", name),
		fmt.Sprintf("%s:", name),
	}
	return strings.Join(lines, "\n") + "\n"
}

func genDoinst() string {
	return `# 装完刷新库缓存（有 .so 的包才需要）
if [ -x /sbin/ldconfig ]; then
  /sbin/ldconfig 2> /dev/null
fi
`
}
