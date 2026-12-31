package main

// saitest.go —— 在测试机上用 loop 镜像验证 SAI 装机流程（不进真盘）
//
// 原 docker/sai-test.sh 的 Go 实现，行为逐条对齐：
//   sab --saitest prepare   建镜像盘、硬链安装源、起测试容器
//   sab --saitest run       在容器里跑 SAI_AUTO 全流程
//   sab --saitest check     不挂载，直接读分区表与 fstab/grub.cfg
//   sab --saitest clean     拆容器、解 loop、删镜像（镜像盘保留）
//
// 前置：/srv/saitest/sai（loong64 二进制）、镜像 sai-build:loong64-dep、
//       /root/sai-build/out/packages 已有产物
//
// 环境变量与原脚本一致：SZ / SRC_GROUPS / IMAGE / SCHEME / PKG / PASS。
// 全程不经过 shell：容器内的工具自检由本程序自己的二进制完成（见 probeTools）。

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	saiTestRoot   = "/srv/saitest"
	saiTestImg    = saiTestRoot + "/disk.img"
	saiTestCID    = "sai-test"
	saiTestBin    = saiTestRoot + "/sai"
	saiTestSrc    = saiTestRoot + "/cdrom"
	saiTestPkgs   = "/root/sai-build/out/packages"
	saiTestUpstrm = "/root/sai-build/upstream/source"
)

func saiTestLog(format string, a ...any) {
	fmt.Printf("%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// run：跑一条外部命令，输出直通终端
func stRun(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// stRunQuiet：只要输出，不要噪音
func stExec(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// loopOf：找镜像盘现在挂在哪个 loop 上
func loopOf(img string) string {
	out, err := stRun("losetup", "-j", img)
	if err != nil || out == "" {
		return ""
	}
	line := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	return strings.SplitN(line, ":", 2)[0]
}

func saiTestPrepare() int {
	rc := 0
	srcGroups := strings.Fields(envOr("SRC_GROUPS", "a ap d l n"))
	image := envOr("IMAGE", "sai-build:loong64-dep")
	sz := envOr("SZ", "8G")

	if err := os.MkdirAll(filepath.Join(saiTestSrc, "slackware64"), 0o755); err != nil {
		saiTestLog("建目录失败：%v", err)
		return 1
	}

	// 1) 安装源：把 out/packages 里 base 组要用的包硬链成 slackware64/<组> 的结构
	if fi, err := os.Stat(filepath.Join(saiTestSrc, "slackware64", "a")); err != nil || !fi.IsDir() {
		for _, g := range srcGroups {
			dst := filepath.Join(saiTestSrc, "slackware64", g)
			os.MkdirAll(dst, 0o755)
			entries, _ := os.ReadDir(filepath.Join(saiTestUpstrm, g))
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				if e.IsDir() {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			for _, p := range names {
				matches, _ := filepath.Glob(filepath.Join(saiTestPkgs, p+"-*.txz"))
				if len(matches) == 0 {
					continue
				}
				sort.Strings(matches)
				os.Link(matches[0], filepath.Join(dst, filepath.Base(matches[0])))
			}
			n, _ := os.ReadDir(dst)
			saiTestLog("源 %s: %d 个包", g, len(n))
		}
	}

	// 2) 镜像盘
	if _, err := os.Stat(saiTestImg); err != nil {
		if err := stExec("truncate", "-s", sz, saiTestImg); err != nil {
			saiTestLog("建镜像盘失败：%v", err)
			return 1
		}
	}
	if out, err := stRun("du", "-h", saiTestImg); err == nil {
		f := strings.Fields(out)
		if len(f) > 0 {
			saiTestLog("镜像盘 %s %s", saiTestImg, f[0])
		}
	}

	// 3) loop（宿主建，容器只拿设备节点；/sys/block 是共享的，SAI 能看到）
	loop := loopOf(saiTestImg)
	if loop == "" {
		out, err := stRun("losetup", "-f", "--show", "-P", saiTestImg)
		if err != nil {
			saiTestLog("建 loop 失败：%v %s", err, strings.TrimSpace(out))
			return 1
		}
		loop = strings.TrimSpace(out)
	}
	saiTestLog("loop: %s", loop)

	// 4) 测试容器（独立于编译容器，避免互相干扰）
	stRun("docker", "rm", "-f", saiTestCID)
	if err := stExec("docker", "run", "-d", "--name", saiTestCID, "--privileged",
		"-v", saiTestRoot+":/t", "-v", saiTestSrc+":/cdrom", "--device", loop,
		"--entrypoint", "/bin/sleep", image, "infinity"); err != nil {
		saiTestLog("起容器失败：%v", err)
		return 1
	}
	saiTestLog("容器 %s 就绪（%s）", saiTestCID, image)

	// 工具自检：不在容器里跑 shell，用挂进去的 sab 自己探测
	if err := probeTools(); err != nil {
		saiTestLog("工具自检失败：%v", err)
		rc = 1
	}
	return rc
}

// probeTools：容器里缺哪些装机工具，逐条报出来（替代原脚本的 sh -c 循环）
func probeTools() error {
	tools := []string{"parted", "mkfs.vfat", "mkfs.ext4", "mkswap", "wipefs", "installpkg"}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"exec", "-e", "SAB_PROBE=" + strings.Join(tools, " "), saiTestCID, "/t/sab", "--which"}
	out, err := stRun("docker", args...)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "" {
			saiTestLog("%s", line)
		}
	}
	if err != nil {
		return fmt.Errorf("%v", strings.TrimSpace(out))
	}
	saiTestLog("工具检查完（%s）", self)
	return nil
}

// whichMode：--which 的实现，供容器内自检调用
func whichMode() int {
	list := strings.Fields(os.Getenv("SAB_PROBE"))
	missing := 0
	for _, b := range list {
		if _, err := exec.LookPath(b); err != nil {
			fmt.Printf("缺: %s\n", b)
			missing++
		}
	}
	fmt.Printf("自检 %d 项，缺 %d 项\n", len(list), missing)
	return 0
}

func saiTestRun() int {
	loop := loopOf(saiTestImg)
	if loop == "" {
		saiTestLog("先跑 prepare")
		return 1
	}
	args := []string{"exec",
		"-e", "SAI_AUTO=1", "-e", "SAI_ALLOW_LOOP=1", "-e", "SAI_NO_NVRAM=1",
		"-e", "SAI_FAKE_DISPLAY=0", "-e", "SAI_FAKE_SERIAL=0",
		"-e", "SAI_DISK=" + loop,
		"-e", "SAI_SCHEME=" + envOr("SCHEME", "swap"),
		"-e", "SAI_PKG=" + envOr("PKG", "base"),
		"-e", "SAI_TZ=Asia/Shanghai", "-e", "SAI_HOST=saitest",
		"-e", "SAI_ROOTPASS=" + envOr("PASS", "test123"),
		"-e", "SAI_SRC=/cdrom", "-e", "SAI_TARGET=/mnt",
		saiTestCID, "/t/sai"}
	err := stExec("docker", args...)
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		code = 1
	}
	saiTestLog("SAI 退出码：%d", code)
	return code
}

func saiTestCheck() int {
	loop := loopOf(saiTestImg)
	if loop == "" {
		saiTestLog("先跑 prepare")
		return 1
	}
	fmt.Println("== 分区表")
	if out, err := stRun("sfdisk", "-l", loop); err == nil {
		lines := strings.Split(out, "\n")
		if len(lines) > 1 {
			fmt.Println(strings.Join(lines[1:], "\n"))
		}
	}
	fmt.Println("== 文件系统")
	parts, _ := filepath.Glob(loop + "*")
	sort.Strings(parts)
	if len(parts) > 0 {
		if out, err := stRun("blkid", parts...); err == nil {
			fmt.Print(out)
		}
	}
	fmt.Println("== 挂载读产物")
	tmp, err := os.MkdirTemp("", "saicheck")
	if err != nil {
		return 1
	}
	defer os.Remove(tmp)
	mounted := false
	for _, p := range []string{loop + "p3", loop + "p2"} {
		if _, err := stRun("mount", "-o", "ro", p, tmp); err == nil {
			mounted = true
			break
		}
	}
	if mounted {
		if b, err := os.ReadFile(filepath.Join(tmp, "etc/fstab")); err == nil {
			fmt.Println("-- fstab")
			fmt.Print(string(b))
		}
		if b, err := os.ReadFile(filepath.Join(tmp, "boot/grub/grub.cfg")); err == nil {
			fmt.Println("-- grub.cfg")
			fmt.Print(string(b))
		}
		entries, _ := os.ReadDir(filepath.Join(tmp, "boot/efi/EFI/BOOT"))
		for _, e := range entries {
			fmt.Println(e.Name())
		}
		stRun("umount", tmp)
	}
	os.Remove(tmp)
	return 0
}

func saiTestClean() int {
	stRun("docker", "rm", "-f", saiTestCID)
	if loop := loopOf(saiTestImg); loop != "" {
		stRun("losetup", "-d", loop)
	}
	saiTestLog("已清理（镜像盘保留：%s）", saiTestImg)
	return 0
}

// saiTestMain：--saitest 入口
func saiTestMain(args []string) int {
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "prepare":
		return saiTestPrepare()
	case "run":
		return saiTestRun()
	case "check":
		return saiTestCheck()
	case "clean":
		return saiTestClean()
	}
	fmt.Fprintln(os.Stderr, "用法: sab --saitest {prepare|run|check|clean}")
	return 2
}
