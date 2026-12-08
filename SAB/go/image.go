package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func execCommand(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) }

// ---------- 从官方包仓库造 rootfs 并导入成 docker 镜像 ----------
//
// 不再依赖外部 setup-sysroot.sh：rsync 拉 a ap d e l n 六组 *.txz，
// 纯 tar 解开（跳过包内 install/ 脚本目录），补 /bin/sh、ldconfig、
// CA 散列，再 docker import 成基础镜像。

// rootfs 需要的组：能跑 make/configure 的最小集合
var rootfsGroups = []string{"a", "ap", "d", "e", "l", "n"}

func (a *App) mkImage() int {
	c := a.cfg
	mirror := c.PkgMirror
	dl := filepath.Join(c.Root, "rootfs-pkgs")
	rootfs := filepath.Join(c.Root, "rootfs")

	a.log.Build("SAB 造镜像：%s → rootfs → %s", mirror, c.DockerImage)

	if c.ForceRebuild {
		a.log.Info("强制重建：先删旧 rootfs")
		os.RemoveAll(rootfs)
	}
	os.MkdirAll(dl, 0o755)
	os.MkdirAll(filepath.Join(rootfs, "var", "log", "packages"), 0o755)
	os.MkdirAll(filepath.Join(rootfs, "var", "log", "scripts"), 0o755)
	os.MkdirAll(filepath.Join(rootfs, "tmp"), 0o777)

	// 1. 同步官方包
	total := 0
	for _, g := range rootfsGroups {
		gd := filepath.Join(dl, g)
		os.MkdirAll(gd, 0o755)
		url := fmt.Sprintf("%s/slackware64/%s/", strings.TrimRight(mirror, "/"), g)
		a.log.Sync("组 %s <- %s", g, url)
		cmd := exec.Command("rsync", "-a", "--include=*.txz", "--exclude=*", url, gd+"/")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			a.log.Warn("组 %s 下载失败：%v（继续，用已有包）", g, err)
		}
		n := countFiles(gd, ".txz")
		a.log.Sync("组 %s 现有 %d 个包", g, n)
		total += n
	}
	if total == 0 {
		a.log.Err("一个包都没下到，检查网络或 PKG_MIRROR")
		return 1
	}

	// 2. 解包。纯 tar，跳过包内 install/（Slackware 的安装脚本目录）
	unpacked := 0
	for _, g := range rootfsGroups {
		gd := filepath.Join(dl, g)
		ents, _ := os.ReadDir(gd)
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".txz") {
				continue
			}
			pkg := filepath.Join(gd, e.Name())
			cmd := exec.Command("tar", "-xJf", pkg, "-C", rootfs,
				"--exclude=./install", "--exclude=./install/*",
				"--exclude=install", "--exclude=install/*")
			if out, err := cmd.CombinedOutput(); err != nil {
				a.log.Warn("解包失败 %s：%s", e.Name(), firstLine(string(out)))
				continue
			}
			// 记一条已装记录，容器里 installpkg 能认出来
			name := strings.TrimSuffix(e.Name(), ".txz")
			os.WriteFile(filepath.Join(rootfs, "var", "log", "packages", name), []byte(""), 0o644)
			unpacked++
		}
	}
	got := countFiles(filepath.Join(rootfs, "var", "log", "packages"), "")
	a.log.Info("源包 %d，已登记 %d（解包 %d）", total, got, unpacked)
	if got < 100 {
		a.log.Err("解包数量异常（%d），rootfs 不完整，放弃", got)
		return 1
	}

	// 3. 补关键链接与缓存
	if !exists(filepath.Join(rootfs, "bin", "bash")) {
		a.log.Err("rootfs 里没有 /bin/bash，种子不完整")
		return 1
	}
	if !exists(filepath.Join(rootfs, "bin", "sh")) {
		if err := os.Symlink("bash", filepath.Join(rootfs, "bin", "sh")); err != nil {
			a.log.Warn("补 /bin/sh 失败：%v", err)
		}
	}
	for _, m := range []string{"proc", "sys", "dev", "dev/pts", "tmp"} {
		os.MkdirAll(filepath.Join(rootfs, m), 0o755)
	}
	a.chrootRun(rootfs, "/sbin/ldconfig")
	a.chrootRun(rootfs, "/usr/sbin/update-ca-certificates", "--fresh")

	// 4. 导入镜像
	if err := a.dockerImport(rootfs, c.DockerImage); err != nil {
		a.log.Err("%v", err)
		return 1
	}

	// 5. 自检：新镜像能起容器、gcc 能跑
	a.log.Build("验证镜像里的工具链")
	miss := 0
	for _, t := range []string{"bash", "make", "gcc", "ld", "installpkg", "makepkg", "xz"} {
		out, err := exec.Command("docker", "run", "--rm", "--entrypoint", "/bin/sh",
			c.DockerImage, "-c", "command -v "+t).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) == "" {
			a.log.Warn("  缺 %s", t)
			miss++
		} else {
			a.log.Info("  %s", t)
		}
	}
	a.log.Build("镜像就绪：%s（缺 %d 项）", c.DockerImage, miss)
	if miss > 0 {
		a.log.Warn("有缺失项，对应包补下后重跑 --mkimage --force")
	}
	return 0
}

func (a *App) chrootRun(rootfs string, prog string, args ...string) {
	full := append([]string{"-r", rootfs, prog}, args...)
	cmd := exec.Command("chroot", full...)
	if out, err := cmd.CombinedOutput(); err != nil {
		a.log.Warn("%s 未跑通：%s", prog, firstLine(string(out)))
	}
}

func (a *App) dockerImport(rootfs string, image string) error {
	a.log.Info("docker import → %s", image)
	tarCmd := exec.Command("tar", "--numeric-owner", "-C", rootfs, "-cf", "-", ".")
	dockerCmd := exec.Command("docker", "import", "--change", `CMD ["/bin/bash"]`, "-", image)
	pipe, err := tarCmd.StdoutPipe()
	if err != nil {
		return err
	}
	dockerCmd.Stdin = pipe
	var eb strings.Builder
	dockerCmd.Stderr = &eb
	if err := dockerCmd.Start(); err != nil {
		return err
	}
	if err := tarCmd.Run(); err != nil {
		return fmt.Errorf("打包 rootfs 失败：%v", err)
	}
	if err := dockerCmd.Wait(); err != nil {
		return fmt.Errorf("docker import 失败：%s", firstLine(eb.String()))
	}
	a.log.Info("import 完成：%s", strings.TrimSpace(eb.String()))
	return nil
}

// 造完镜像顺手做个时间戳记录，方便对比哪次造的
func (a *App) stampImage(image string) {
	p := filepath.Join(a.cfg.Root, "out", "image.stamp")
	os.WriteFile(p, []byte(image+" "+time.Now().Format("2006-01-02 15:04:05")+"\n"), 0o644)
}

func countFiles(dir string, suffix string) int {
	n := 0
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		if suffix == "" || strings.HasSuffix(e.Name(), suffix) {
			n++
		}
	}
	return n
}
