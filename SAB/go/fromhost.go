package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// ---------- 从本机工具链造镜像（零下载，体积收敛） ----------
//
// 上一版把 /usr/lib64 整个带进去，出来 11.8G。这版改成精确清单：
// 二进制白名单 + ldd 递归出来的动态库 + gcc 内部目录 + 必要的头文件。
// 目标是几百兆，能跑 configure/make/gcc 就行。

// 必需的可执行：编译器、汇编链接、构建工具、以及 configure 脚本最常用的一批
var hostBins = []string{
	"gcc", "g++", "cc", "c++", "cpp", "as", "ld", "ar", "nm", "ranlib",
	"objcopy", "objdump", "strip", "readelf", "strings", "size", "addr2line", "elfedit",
	"make", "m4", "bison", "flex", "lex", "yacc", "makeinfo", "patch",
	"bash", "sh", "env", "cat", "cp", "mv", "rm", "ln", "ls", "mkdir", "rmdir",
	"chmod", "chown", "touch", "echo", "printf", "true", "false", "test", "expr",
	"sed", "grep", "egrep", "fgrep", "awk", "gawk", "tar", "gzip", "xz", "bzip2",
	"zstd", "find", "xargs", "diff", "file", "sleep", "sort", "uniq", "head",
	"tail", "cut", "tr", "wc", "tee", "install", "mktemp", "cpio", "uname",
	"date", "id", "realpath", "readlink", "du", "stat", "which", "basename",
	"dirname", "pwd", "hostname", "tr", "seq", "nproc", "getconf", "locale",
	"makepkg", "installpkg", "explodepkg", "upgradepkg", "pkgtool",
	"ldconfig", "ldd",
	// installpkg 第 428 行用 rev 取扩展名，缺了它整条安装链就断在 exit 5，
	// 后面 perl/zlib/python3 编完都装不进去。util-linux 这一批一起带上。
	"rev", "col", "column", "getopt", "script", "more", "look", "whereis",
	"namei", "cal", "clear", "tput", "stty", "mountpoint", "flock",
	"od", "nl", "fold", "fmt", "pr", "split", "csplit", "join", "paste", "comm",
	"tsort", "shuf", "numfmt", "base32", "base64", "sum", "cksum",
	"md5sum", "sha1sum", "sha256sum", "sha512sum", "b2sum",
	// 工具数据与打包器：容器里只带二进制会缺数据文件
	// lzip   —— glibc 的 solibs/i18n 产物是 .tar.lz，makepkg 直接 exec 它
	// texi2any / install-info —— texinfo 的两个入口，makeinfo 已在上方
	// python3 —— glibc configure 显式要 python，标准库目录见 hostDirs
	// rustc / cargo —— gcc 的 rust 前端（gccrs）configure 硬要 cargo，
	// 容器里没有就 assert 退出；rustlib 目录与 librustc_driver 见下面两处
	"lzip", "plzip", "lzma", "unlzma", "python3", "texi2any", "install-info",
	"rustc", "cargo",
}

// dlopen 型的库 ldd 看不到，按名字补
var hostLibPatterns = []string{
	"libnss_files.so*", "libnss_dns.so*", "libnss_compat.so*", "libresolv.so*",
	"libgcc_s.so*", "libstdc++.so*", "libz.so*", "liblzma.so*", "libbz2.so*",
	"libzstd.so*", "libncursesw.so*", "libncurses.so*", "libtinfo.so*",
	"libreadline.so*", "libacl.so*", "libattr.so*", "libcrypt.so*",
	"libselinux.so*", "libpcre2-8.so*", "libgmp.so*", "libmpfr.so*",
	"libmpc.so*", "libisl.so*", "libelf.so*", "libffi.so*", "libmount.so*",
	"libblkid.so*", "libuuid.so*", "libcap.so*", "libcom_err.so*",
	"libkeyutils.so*", "libctf.so*", "libbfd*.so*", "libopcodes*.so*",
	"libsframe.so*", "libdebuginfod.so*", "libipt.so*", "libzstd.so*",
	"libxml2.so*", "libjansson.so*", "libjson-c.so*", "libgssapi_krb5.so*", "libkrb5.so*", "libk5crypto.so*",
	"libpython3*.so*", "libperl.so*",
	// gettext：libstdc++/gcc 的 po 目录要用 msgfmt，msgfmt 动态链 libgettextsrc，
	// 只带 /usr/bin/msgfmt 不带库就会 Error 127 把 stage1 判死
	"libgettextsrc-*.so*", "libgettextlib-*.so*", "libgettextpo*.so*",
	"libasprintf*.so*", "libunistring.so*",
	// rust：rustc 与 cargo 都动态链 librustc_driver，后者带私有 LLVM
	"librustc_driver-*.so*", "libLLVM*.so*", "libstd-*.so*",
	"ld-linux-loongarch64-linux-gnu.so*", "libc.so*", "libm.so*", "libdl.so*",
	"libpthread.so*", "librt.so*", "libutil.so*", "libanl.so*",
}

func (a *App) mkImageFromHost() int {
	c := a.cfg
	a.log.Build("SAB 造镜像：本机工具链精确清单（零下载）")
	for _, t := range [][]string{{"gcc", "--version"}, {"ld", "--version"}, {"ldd", "--version"}} {
		if out, err := exec.Command(t[0], t[1:]...).Output(); err == nil {
			a.log.Info("宿主 %s：%s", t[0], firstLine(string(out)))
		}
	}

	list, nlib := a.buildHostList()
	a.log.Info("清单：%d 条目（其中动态库 %d 个）", len(list), nlib)

	listFile := filepath.Join(c.Root, "out", "host-image.list")
	os.MkdirAll(filepath.Dir(listFile), 0o755)
	if err := os.WriteFile(listFile, []byte(strings.Join(list, "\n")+"\n"), 0o644); err != nil {
		a.log.Err("%v", err)
		return 1
	}

	// --hard-dereference：把跨目录的硬链接展开成真实文件。
	// 否则清单只带了其中一端，docker import 解包时报 "link xxx: no such file"
	args := []string{"--numeric-owner", "--hard-dereference", "--wildcards", "-C", "/", "-cf", "-"}
	for _, e := range []string{
		"usr/lib64/gcc/*/plugin", "usr/libexec/gcc/*/*/adalib", "usr/libexec/gcc/*/*/adainclude",
		"usr/include/boost", "usr/include/clang", "usr/include/llvm",
		"usr/include/mlir", "usr/include/qt5", "usr/include/qt6",
		"lib/firmware", "lib/modules", "lib/udev", "tmp/*",
		"etc/ssh", "etc/shadow", "etc/shadow-", "etc/gshadow", "etc/gshadow-",
		"etc/ssl/private", "etc/passwd-", "etc/group-",
		// ccache 是宿主缓存包装，容器里没有它的库就报 127，sqlite configure 会判编译器不可用
		"usr/bin/ccache",
		// mysql_config/mariadb_config 是宿主探针：perl 的 Configure 一看到它就去试
		// DBD::mysql，根里没有 libmariadb 就 "Can't link/include C library 'mariadb', aborting"
		"usr/bin/mysql_config", "usr/bin/mariadb_config",
		// emacs 是在 usr/bin 整目录里被顺手带进来的，它自己链 libtiff/libgif/libotf 一大堆；
		// gettext 的 po-mode 一看到 emacs 就去编 .elc，直接 127
		"usr/bin/emacs*", "usr/share/emacs*",
	} {
		args = append(args, "--exclude="+e)
	}
	args = append(args, "-T", listFile) // 位置参数必须放最后
	if err := a.importFrom(exec.Command("tar", args...), c.DockerImage); err != nil {
		a.log.Err("%v", err)
		return 1
	}
	a.stampImage(c.DockerImage)

	a.log.Build("验证镜像（脚本挂载执行，避免 -c 传大段文本被 docker 解析坏）")
	scriptPath := filepath.Join(c.Root, "out", "check.sh")
	os.WriteFile(scriptPath, []byte(`#!/bin/sh
miss=""
for t in bash sh make gcc g++ ld as tar xz sed awk patch installpkg ldconfig file; do
  command -v "$t" >/dev/null 2>&1 || miss="$miss $t"
done
echo "MISS:$miss"
printf '#include <stdio.h>\nint main(){puts("HELLO_OK");return 0;}\n' > /tmp/t.c
if gcc /tmp/t.c -o /tmp/t 2>/tmp/gccerr && /tmp/t >/dev/null 2>&1; then
  echo "HELLO:OK"
else
  echo "HELLO:FAIL"
  head -3 /tmp/gccerr
fi
`), 0o755)

	miss := 0
	txt, _ := a.sbx.docker("run", "--rm", "-v", scriptPath+":/check.sh",
		"--entrypoint", "/bin/sh", c.DockerImage, "/check.sh")
	for _, line := range strings.Split(txt, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "MISS:") {
			for _, t := range strings.Fields(strings.TrimPrefix(line, "MISS:")) {
				a.log.Warn("  缺 %s", t)
				miss++
			}
		}
		if strings.HasPrefix(line, "HELLO:") {
			if strings.Contains(line, "OK") {
				a.log.Info("  hello 编译通过")
			} else {
				a.log.Warn("  hello 编译失败")
			}
		}
	}
	sz, _ := a.sbx.docker("images", "--format", "{{.Size}}", c.DockerImage)
	a.log.Build("镜像就绪：%s 大小 %s，缺 %d 项", c.DockerImage, firstLine(sz), miss)
	return 0
}

// buildHostList 生成 tar 清单：目录 + 白名单二进制 + ldd 闭包
func (a *App) buildHostList() ([]string, int) {
	set := map[string]bool{}
	add := func(p string) {
		if !exists(p) {
			return
		}
		if r, err := filepath.EvalSymlinks(p); err == nil && r != p {
			set[r] = true // 链接本体
		}
		set[p] = true // 链接本身
	}

	// 目录：整个带走
	for _, d := range []string{
		// usr/bin、usr/sbin 整个带走：逐文件白名单漏过 cmp、ccache 这类
		// 编译期随手调用的小工具，gcc 的 s-tm-texi 一步就靠 cmp
		"bin", "sbin", "usr/bin", "usr/sbin",
		"etc", "lib", "lib64",
		"usr/lib64/gcc", "usr/lib64/gconv", "usr/lib64/ldscripts",
		"tmp", "usr/libexec/gcc", "usr/share/aclocal", "usr/share/pkgconfig", "usr/share/libtool",
		// 工具数据：只有二进制没有数据，工具一跑就 "cannot open"。
		// bison      glibc 的 intl/plural.c 生成要 m4sugar
		// texinfo    makeinfo/texi2any 的 .pm 与 texinfo 模板
		// python3.12 glibc configure 的 python 脚本要标准库
		"usr/share/bison", "usr/share/texinfo", "usr/lib64/python3.12",
		// perl：hostLibPatterns 带了 usr/bin/perl，却不带 libperl.so 与 perl5/CORE 时，
		// makeinfo 一跑就 "libperl.so: cannot open shared object file"，bfd 的 info 直接 Error 127
		// perl 的核心模块不在 lib64 而在 share：strict.pm 等在 /usr/share/perl5，
		// 只带 libperl.so 会变成 "Can't locate strict.pm in @INC"
		"usr/lib64/perl5", "usr/lib64/perl5/vendor_perl", "usr/share/perl5",
		// rust：rustc 的 target 库与 std 都在这里，不在 PATH 也不会被 ldd 发现
		"usr/lib64/rustlib",
	} {
		if exists("/" + d) {
			set["/"+d] = true // 统一用绝对路径做 key，父目录判断才不会错
		}
	}

	// 头文件：整个 /usr/include 全带走（834M 里的大头 boost/clang/llvm/mlir/qt
	// 在 tar 的 --exclude 里砍掉）。
	// 以前是白名单，结果 Ada 的 gnatlib 用到 net/if.h 这种不在名单里的目录就断，
	// 白名单永远补不完。
	for _, d := range []string{
		"usr/include",
	} {
		if exists("/" + d) {
			set["/"+d] = true
		}
	}

	// 链接阶段要用的启动文件与链接脚本。
	// 只按确切名字取：宽通配会把几百个 .so 链接也塞进清单，tar 白白变大
	for _, pat := range []string{
		"/usr/lib64/crt*.o", "/lib64/crt*.o",
		"/usr/lib64/*crt1.o", "/lib64/*crt1.o",
		"/usr/lib64/gcrt*.o", "/lib64/gcrt*.o",
	} {
		for _, p := range mustGlob(pat) {
			set[p] = true
		}
	}
	for _, d := range []string{"/usr/lib64", "/lib64"} {
		for _, n := range []string{"libc.so", "libm.so", "libpthread.so", "libdl.so",
			"librt.so", "libresolv.so", "libutil.so", "libnsl.so", "libanl.so",
			"libcrypt.so", "libc_nonshared.a", "libm_nonshared.a", "libpthread_nonshared.a"} {
			p := d + "/" + n
			if exists(p) {
				set[p] = true
			}
		}
	}

	// 顶层头文件（stdio.h 这些）在 Go 里展开，交给 tar 的 --wildcards 不认
	for _, h := range mustGlob("/usr/include/*.h") {
		set[h] = true
	}

	// 二进制：名字可能在 /usr/bin，也可能在 /bin、/sbin、/usr/sbin
	for _, b := range hostBins {
		for _, d := range []string{"usr/bin", "bin", "sbin", "usr/sbin"} {
			p := "/" + d + "/" + b
			if exists(p) {
				add(p)
				break
			}
		}
	}

	// gcc 内部：cc1、cc1plus、collect2 的依赖也要，用 ldd 一起算
	seeds := []string{}
	for p := range set {
		if strings.HasPrefix(p, "/usr/lib64/gcc/") && !isDir(p) && !strings.Contains(p, "/include") {
			seeds = append(seeds, p)
		}
	}
	for _, b := range hostBins {
		for _, d := range []string{"usr/bin", "bin", "sbin", "usr/sbin"} {
			p := "/" + d + "/" + b
			if exists(p) {
				seeds = append(seeds, p)
				break
			}
		}
	}


	// 用 readelf 的 NEEDED 做 BFS。ldd 在缺库时会自己失败（ld 就是这种），
	// 拿不到它的依赖，结果镜像里 ld 一起跑不起来。
	nlib := 0
	queue := append([]string{}, seeds...)
	seen := map[string]bool{}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		for _, name := range elfNeeded(p) {
			r := resolveLib(name)
			if r == "" {
				a.log.Warn("依赖找不到：%s（来自 %s）", name, filepath.Base(p))
				continue
			}
			if !set[r] {
				add(r)
				nlib++
				queue = append(queue, r)
			}
		}
	}
	// ldd 结果作为补充（有些库是 ldd 才看得到的）
	for _, p := range seeds {
		for _, l := range lddLibs(p) {
			if !set[l] {
				set[l] = true
				nlib++
			}
		}
	}

	// dlopen 型补充
	for _, pat := range hostLibPatterns {
		for _, dir := range []string{"/usr/lib64", "/lib64", "/usr/lib", "/lib"} {
			ms, _ := filepath.Glob(filepath.Join(dir, pat))
			for _, m := range ms {
				add(m)
			}
		}
	}

	// 父目录已在清单里就不要再列子项，否则 tar 会展出重复路径，
	// docker import 直接报 "duplicates of file paths not supported"
	var out []string
	for p := range set {
		if coveredByParent(p, set) {
			continue
		}
		out = append(out, strings.TrimPrefix(p, "/"))
	}
	sort.Strings(out)
	return out, nlib
}

func mustGlob(pat string) []string {
	ms, _ := filepath.Glob(pat)
	return ms
}

func coveredByParent(p string, set map[string]bool) bool {
	for parent := filepath.Dir(p); parent != "/" && parent != "."; parent = filepath.Dir(parent) {
		if set[parent] {
			return true
		}
	}
	return false
}

// elfNeeded 从 readelf -d 里抽 NEEDED 库名
func elfNeeded(path string) []string {
	out, err := exec.Command("readelf", "-d", path).Output()
	if err != nil {
		return nil
	}
	var libs []string
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "NEEDED") {
			continue
		}
		j := strings.Index(line, "[")
		k := strings.Index(line, "]")
		if j >= 0 && k > j {
			libs = append(libs, line[j+1:k])
		}
	}
	return libs
}

func resolveLib(name string) string {
	for _, d := range []string{"/usr/lib64", "/lib64", "/usr/lib", "/lib"} {
		p := filepath.Join(d, name)
		if exists(p) {
			return p
		}
	}
	return ""
}

// lddLibs 解析 ldd 输出里 "/xxx/libfoo.so.1 (0x...)" 的路径
func lddLibs(path string) []string {
	out, err := exec.Command("ldd", path).Output()
	if err != nil {
		return nil
	}
	var libs []string
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		for _, tok := range f {
			if strings.HasPrefix(tok, "/") && strings.Contains(tok, ".so") {
				libs = append(libs, tok)
			}
		}
	}
	return libs
}

// importFrom 先落地成 tar 文件再 import。
// 直接走管道时 docker CLI 一旦退化成 defunct，tar 会一直阻塞在写端，无法诊断。
func (a *App) importFrom(tarCmd *exec.Cmd, image string) error {
	tmp := filepath.Join(a.cfg.Root, "out", "host-image.tar")
	os.MkdirAll(filepath.Dir(tmp), 0o755)
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	tarCmd.Stdout = f
	var eb strings.Builder
	tarCmd.Stderr = &eb
	if err := tarCmd.Run(); err != nil {
		f.Close()
		return fmt.Errorf("打包失败：%v %s", err, firstLine(eb.String()))
	}
	f.Close()
	if st, err := os.Stat(tmp); err == nil {
		a.log.Info("tar 产物：%s（%.0f MB）", tmp, float64(st.Size())/1048576)
	}

	a.log.Info("docker import → %s", image)
	out, err := a.sbx.docker("import", "--change", `CMD ["/bin/bash"]`, tmp, image)
	if err != nil {
		return fmt.Errorf("docker import 失败：%s", firstLine(out))
	}
	a.log.Info("import 完成：%s", firstLine(out))
	os.Remove(tmp)
	return nil
}
