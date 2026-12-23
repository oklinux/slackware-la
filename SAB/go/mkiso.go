package main

import (
	"crypto/md5"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------- --mkiso：SAI 源码 + 包仓库 → 可引导安装 ISO ----------
//
// 所有启动件都在本次运行现场生成：
//   1. 从 SAI 源码编译临时 SAI 二进制（或 --iso-sai-bin 指定）
//   2. 调用 SAI/build-initrd.sh 现装 rootfs 并生成 initrd-<kver>.img
//   3. 从仓库的 grub 包解出 grub-mkimage 与 loongarch64-efi 模块，现场生成 BOOTLOONGARCH64.EFI
//   4. 现场制作 El Torito 用的 efiboot.img（FAT）
//   5. 从 kernel-generic 包取出版本化内核，连同包仓库组装 ISO
//
// 用法：
//   ./sab --mkiso
//   ./sab --mkiso --iso-sai-src /path/to/SAI --iso-repo out/repo
//   ./sab --mkiso --iso-kernel out/packages/kernel-generic-*.txz --iso-out out/sai-installer-<YYYYMMDD>.iso

func (a *App) runMkISO() int {
	c := a.cfg
	root, _ := filepath.Abs(c.Root)
	repo := absOr(c.ISORepo, filepath.Join(root, "out", "repo"))
	outISO := absOr(c.ISOOut, filepath.Join(root, "out", "sai-installer-"+time.Now().Format("20060102")+".iso"))
	work := absOr(c.ISOWork, filepath.Join(root, "work", "mkiso"))
	saiSrc := c.ISOSaiSrc
	if saiSrc == "" {
		for _, cand := range []string{
			filepath.Join(root, "SAI"),
			filepath.Join(root, "work", "sai-src"),
			filepath.Join(root, "src", "SAI"),
		} {
			if isDir(cand) {
				saiSrc = cand
				break
			}
		}
	}
	if saiSrc == "" {
		saiSrc = filepath.Join(root, "SAI")
	}
	saiSrc = absOr(saiSrc, "")
	if !isDir(repo) {
		a.log.Err("mkiso：包仓库不存在：%s", repo)
		return 1
	}

	// 每次都在干净的工作目录里现场生成，不复用旧 initrd / EFI / 内核。
	if err := safeRemoveAll(work); err != nil {
		a.log.Err("mkiso：清理工作目录失败：%v", err)
		return 1
	}
	mkdirp(work)
	ok := false
	defer func() {
		if ok && !c.ISOKeep {
			os.RemoveAll(work)
		} else if !ok {
			a.log.Warn("mkiso：失败现场保留在 %s", work)
		}
	}()

	// 1. 现场编译 SAI（g3 等构建机可能没有 go，可用 --iso-go 指定或用 --iso-sai-bin）
	saiBin := c.ISOSaiBin
	if saiBin != "" {
		saiBin = absOr(saiBin, "")
		if !isFile(saiBin) {
			a.log.Err("mkiso：指定的 SAI 二进制不存在：%s", saiBin)
			return 1
		}
		a.log.Info("mkiso：使用指定的 SAI 二进制 %s", saiBin)
	} else {
		if !isFile(filepath.Join(saiSrc, "go.mod")) || !isFile(filepath.Join(saiSrc, "main.go")) {
			a.log.Err("mkiso：SAI 源码不完整：%s（需要 go.mod、main.go；可用 --iso-sai-src 指定）", saiSrc)
			return 1
		}
		goBin := c.ISOGo
		if goBin == "" {
			for _, cand := range []string{
				filepath.Join(root, "toolchain", "go", "bin", "go"),
				filepath.Join(root, "go", "bin", "go"),
			} {
				if isFile(cand) {
					goBin = cand
					break
				}
			}
		}
		if goBin == "" {
			var err error
			goBin, err = exec.LookPath("go")
			if err != nil {
				a.log.Err("mkiso：找不到 go，无法从源码编译 SAI（可用 --iso-go 指定 go，或 --iso-sai-bin 指定本次编译的 SAI）")
				return 1
			}
		}
		saiBin = filepath.Join(work, "sai")
		a.log.Info("mkiso：编译 SAI（%s）", saiSrc)
		cmd := exec.Command(goBin, "build", "-trimpath", "-ldflags", "-s -w", "-o", saiBin, ".")
		cmd.Dir = saiSrc
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=loong64")
		if err := cmd.Run(); err != nil {
			a.log.Err("mkiso：编译 SAI 失败：%v", err)
			return 1
		}
	}
	if fi, err := os.Stat(saiBin); err != nil || fi.Size() == 0 {
		a.log.Err("mkiso：SAI 二进制不可用：%s", saiBin)
		return 1
	}

	// 2. 从 kernel-generic 包取出版本化内核
	kernelSrc, kver, err := a.resolveISOKernel(root, work)
	if err != nil {
		a.log.Err("mkiso：%v", err)
		return 1
	}
	a.log.Info("mkiso：内核版本 %s（%s）", kver, kernelSrc)

	// 3. 现场运行 SAI/build-initrd.sh 生成 initrd
	script := c.ISOInitrdScript
	if script == "" {
		script = filepath.Join(saiSrc, "build-initrd.sh")
	}
	script = absOr(script, "")
	if !isFile(script) {
		a.log.Err("mkiso：找不到 initrd 生成脚本：%s", script)
		return 1
	}
	initrdOut := filepath.Join(work, "initrd-"+kver+".img")
	rootfs := filepath.Join(work, "sai-rootfs")
	a.log.Info("mkiso：现场生成 SAI initrd")
	cmd := exec.Command("bash", script, "--pkgs", repo, "--sai", saiBin, "--out", initrdOut, "--rootfs", rootfs)
	cmd.Dir = work
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		a.log.Err("mkiso：build-initrd.sh 失败：%v", err)
		return 1
	}
	if fi, err := os.Stat(initrdOut); err != nil || fi.Size() == 0 {
		a.log.Err("mkiso：initrd 未生成：%s", initrdOut)
		return 1
	}

	// 4. 现场从 grub 包解出 grub-mkimage 与模块，生成 LoongArch EFI
	efiFile, grubCfg, err := a.buildISOEFI(root, repo, work, kver)
	if err != nil {
		a.log.Err("mkiso：%v", err)
		return 1
	}
	if fi, err := os.Stat(efiFile); err != nil || fi.Size() == 0 {
		a.log.Err("mkiso：EFI 未生成：%s", efiFile)
		return 1
	}

	// 5. 组装 ISO 目录树
	stage := filepath.Join(work, "iso-root")
	bootEFI := filepath.Join(stage, "EFI", "BOOT")
	mkdirp(bootEFI)
	mkdirp(filepath.Join(stage, "isolinux"))
	mkdirp(filepath.Join(stage, "boot", "sai"))
	if err := copyFileMode(efiFile, filepath.Join(bootEFI, "BOOTLOONGARCH64.EFI"), 0o644); err != nil {
		a.log.Err("mkiso：复制 EFI 失败：%v", err)
		return 1
	}
	if err := copyFileMode(efiFile, filepath.Join(bootEFI, "BOOTLOONGARCH.EFI"), 0o644); err != nil {
		a.log.Err("mkiso：复制 EFI 失败：%v", err)
		return 1
	}
	if err := copyFileMode(grubCfg, filepath.Join(bootEFI, "grub.cfg"), 0o644); err != nil {
		a.log.Err("mkiso：复制 grub.cfg 失败：%v", err)
		return 1
	}
	kernelInISO := "vmlinuz-" + kver
	initrdInISO := "initrd-" + kver + ".img"
	if err := copyFileMode(kernelSrc, filepath.Join(stage, "boot", "sai", kernelInISO), 0o644); err != nil {
		a.log.Err("mkiso：复制内核失败：%v", err)
		return 1
	}
	if err := copyFileMode(initrdOut, filepath.Join(stage, "boot", "sai", initrdInISO), 0o644); err != nil {
		a.log.Err("mkiso：复制 initrd 失败：%v", err)
		return 1
	}

	// 现场制作 El Torito UEFI 启动镜像
	efiBootImg := filepath.Join(stage, "isolinux", "efiboot.img")
	if err := makeEFIBootImage(efiBootImg, efiFile, grubCfg); err != nil {
		a.log.Err("mkiso：制作 efiboot.img 失败：%v", err)
		return 1
	}

	nPkgs, err := stageRepoTree(repo, stage)
	if err != nil {
		a.log.Err("mkiso：放入包仓库失败：%v", err)
		return 1
	}
	a.log.Info("mkiso：ISO 已放入 %d 个包", nPkgs)

	// 6. 运行 xorriso 生成 ISO
	mkdirp(filepath.Dir(outISO))
	part := outISO + ".part"
	os.Remove(part)
	a.log.Info("mkiso：生成 %s", outISO)
	xorriso, err := exec.LookPath("xorriso")
	if err != nil {
		a.log.Err("mkiso：找不到 xorriso")
		return 1
	}
	cmd = exec.Command(xorriso, "-as", "mkisofs",
		"-R", "-J", "-joliet-long",
		"-V", "SAI",
		"-e", "isolinux/efiboot.img", "-no-emul-boot",
		"-o", part, stage)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		a.log.Err("mkiso：xorriso 失败：%v", err)
		os.Remove(part)
		return 1
	}
	if fi, err := os.Stat(part); err != nil || fi.Size() == 0 {
		a.log.Err("mkiso：ISO 未生成或为空")
		os.Remove(part)
		return 1
	}
	if err := os.Rename(part, outISO); err != nil {
		a.log.Err("mkiso：落盘失败：%v", err)
		return 1
	}
	fi, _ := os.Stat(outISO)
	md5sum, _ := fileMD5(outISO)
	a.log.Info("mkiso：产出 %s（%d 字节，md5 %s）", outISO, fi.Size(), md5sum)
	if c.ISOKeep {
		a.log.Info("mkiso：保留工作目录 %s", work)
	}
	ok = true
	a.log.Result("mkiso", "OK", 0)
	return 0
}

func absOr(v, def string) string {
	if v == "" {
		v = def
	}
	if v == "" {
		return ""
	}
	abs, err := filepath.Abs(v)
	if err != nil {
		return v
	}
	return abs
}

func safeRemoveAll(p string) error {
	if p == "" || p == "/" || p == "." {
		return fmt.Errorf("拒绝清理路径：%q", p)
	}
	return os.RemoveAll(p)
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

func (a *App) resolveISOKernel(root, work string) (string, string, error) {
	kpath := a.cfg.ISOKernel
	if kpath == "" {
		var cands []string
		for _, dir := range []string{
			filepath.Join(root, "out", "packages"),
			filepath.Join(root, "out", "repo", "slackware64", "a"),
		} {
			files, _ := filepath.Glob(filepath.Join(dir, "kernel-generic-*.txz"))
			cands = append(cands, files...)
		}
		if len(cands) == 0 {
			return "", "", fmt.Errorf("找不到 kernel-generic-*.txz（先跑 --kernel，或用 --iso-kernel 指定）")
		}
		sort.SliceStable(cands, func(i, j int) bool {
			fi, _ := os.Stat(cands[i])
			fj, _ := os.Stat(cands[j])
			if fi == nil || fj == nil {
				return cands[i] < cands[j]
			}
			return fi.ModTime().After(fj.ModTime())
		})
		kpath = cands[0]
	}
	kpath = absOr(kpath, "")
	if !isFile(kpath) {
		return "", "", fmt.Errorf("内核文件不存在：%s", kpath)
	}
	if strings.HasSuffix(kpath, ".txz") {
		ext := filepath.Join(work, "kernel-extract")
		mkdirp(ext)
		cmd := exec.Command("tar", "-xJf", kpath, "-C", ext, "./boot")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return "", "", fmt.Errorf("解出内核包失败：%w", err)
		}
		files, _ := filepath.Glob(filepath.Join(ext, "boot", "vmlinuz-generic-*"))
		if len(files) == 0 {
			files, _ = filepath.Glob(filepath.Join(ext, "boot", "vmlinuz-*"))
		}
		if len(files) == 0 {
			return "", "", fmt.Errorf("内核包里找不到 boot/vmlinuz-* 或 boot/vmlinuz-generic-*")
		}
		sort.Strings(files)
		img := files[0]
		for _, f := range files {
			if isFile(f) {
				img = f
				break
			}
		}
		base := filepath.Base(img)
		ver := strings.TrimPrefix(base, "vmlinuz-generic-")
		if ver == base {
			ver = strings.TrimPrefix(base, "vmlinuz-")
		}
		if ver == base || ver == "" {
			return "", "", fmt.Errorf("无法从内核文件名确定版本：%s", base)
		}
		return img, ver, nil
	}
	base := filepath.Base(kpath)
	ver := strings.TrimPrefix(base, "vmlinuz-generic-")
	if ver == base {
		ver = strings.TrimPrefix(base, "vmlinuz-")
	}
	if ver == base || ver == "" {
		return "", "", fmt.Errorf("无法从内核文件名确定版本：%s（请用 vmlinuz-<版本> 或 kernel-generic 包）", base)
	}
	return kpath, ver, nil
}

func (a *App) buildISOEFI(root, repo, work, kver string) (string, string, error) {
	grubPkg := ""
	var cands []string
	for _, dir := range []string{
		filepath.Join(root, "out", "packages"),
		filepath.Join(root, "out", "repo", "slackware64", "a"),
	} {
		files, _ := filepath.Glob(filepath.Join(dir, "grub-*.txz"))
		cands = append(cands, files...)
	}
	if len(cands) == 0 {
		return "", "", fmt.Errorf("找不到 grub 包（out/packages/grub-*.txz）")
	}
	sort.SliceStable(cands, func(i, j int) bool {
		fi, _ := os.Stat(cands[i])
		fj, _ := os.Stat(cands[j])
		if fi == nil || fj == nil {
			return cands[i] < cands[j]
		}
		return fi.ModTime().After(fj.ModTime())
	})
	grubPkg = cands[0]
	grubRoot := filepath.Join(work, "grub")
	mkdirp(grubRoot)
	a.log.Info("mkiso：从 %s 解出 grub-mkimage", filepath.Base(grubPkg))
	cmd := exec.Command("tar", "-xJf", grubPkg, "-C", grubRoot,
		"usr/bin/grub-mkimage", "usr/lib/grub/loongarch64-efi")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("解出 grub 包失败：%w", err)
	}
	mkimage := filepath.Join(grubRoot, "usr", "bin", "grub-mkimage")
	modDir := filepath.Join(grubRoot, "usr", "lib", "grub", "loongarch64-efi")
	if !isFile(mkimage) || !isDir(modDir) {
		return "", "", fmt.Errorf("grub 包缺少 grub-mkimage 或 loongarch64-efi 模块")
	}
	os.Chmod(mkimage, 0o755)

	earlyCfg := filepath.Join(work, "early.cfg")
	early := fmt.Sprintf(`search --no-floppy --file --set=root /boot/sai/vmlinuz-%s
configfile ($root)/EFI/BOOT/grub.cfg
`, kver)
	if err := os.WriteFile(earlyCfg, []byte(early), 0o644); err != nil {
		return "", "", err
	}
	grubCfg := filepath.Join(work, "grub.cfg")
	cfg := fmt.Sprintf(`set timeout=5
set default=0

menuentry "Start SAI Installer (Slackware loong64)" {
    search --no-floppy --file --set=root /boot/sai/vmlinuz-%s
    linux /boot/sai/vmlinuz-%s console=ttyS0,115200 console=tty0 ro quiet
    initrd /boot/sai/initrd-%s.img
}
`, kver, kver, kver)
	if err := os.WriteFile(grubCfg, []byte(cfg), 0o644); err != nil {
		return "", "", err
	}

	efiFile := filepath.Join(work, "BOOTLOONGARCH64.EFI")
	modules := []string{
		"part_gpt", "part_msdos", "fat", "iso9660",
		"linux", "normal", "configfile",
		"search", "search_fs_file", "search_label",
		"echo", "ls", "cat", "boot",
		"efi_gop", "all_video",
		"gzio", "zstd",
		"true", "probe", "loadenv", "minicmd",
		"reboot", "halt", "test", "help",
	}
	args := []string{"-O", "loongarch64-efi", "-p", "/EFI/BOOT", "-d", modDir, "-c", earlyCfg, "-o", efiFile}
	args = append(args, modules...)
	a.log.Info("mkiso：现场生成 BOOTLOONGARCH64.EFI")
	cmd = exec.Command(mkimage, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("grub-mkimage 失败：%w", err)
	}
	return efiFile, grubCfg, nil
}

func makeEFIBootImage(img, efiFile, grubCfg string) error {
	const size = 16 << 20
	f, err := os.OpenFile(img, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	run := func(name string, args ...string) error {
		cmd := exec.Command(name, args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Env = append(os.Environ(), "MTOOLS_SKIP_CHECK=1")
		return cmd.Run()
	}
	mkfs, err := exec.LookPath("mkfs.vfat")
	if err != nil {
		mkfs = "/sbin/mkfs.vfat"
	}
	if err := run(mkfs, "-F", "16", "-n", "SAI_EFI", img); err != nil {
		return err
	}
	if err := run("mmd", "-i", img, "::/EFI"); err != nil {
		return err
	}
	if err := run("mmd", "-i", img, "::/EFI/BOOT"); err != nil {
		return err
	}
	if err := run("mcopy", "-i", img, efiFile, "::/EFI/BOOT/BOOTLOONGARCH64.EFI"); err != nil {
		return err
	}
	if err := run("mcopy", "-i", img, efiFile, "::/EFI/BOOT/BOOTLOONGARCH.EFI"); err != nil {
		return err
	}
	if err := run("mcopy", "-i", img, grubCfg, "::/EFI/BOOT/grub.cfg"); err != nil {
		return err
	}
	return nil
}

func stageRepoTree(repo, stage string) (int, error) {
	entries, err := os.ReadDir(repo)
	if err != nil {
		return 0, err
	}
	n := 0
	linkOrCopy := func(src, dst string) error {
		mkdirp(filepath.Dir(dst))
		if err := os.Link(src, dst); err == nil {
			return nil
		}
		return copyFileMode(src, dst, 0o644)
	}
	for _, e := range entries {
		name := e.Name()
		srcPath := filepath.Join(repo, name)
		dstPath := filepath.Join(stage, name)
		if e.IsDir() {
			// 包目录（如 slackware64/<组>/*.txz）按组逐包硬链接
			groups, err := os.ReadDir(srcPath)
			if err != nil {
				return 0, err
			}
			for _, g := range groups {
				if !g.IsDir() {
					continue
				}
				gdir := filepath.Join(srcPath, g.Name())
				files, err := os.ReadDir(gdir)
				if err != nil {
					return 0, err
				}
				for _, f := range files {
					if f.IsDir() || !strings.HasSuffix(f.Name(), ".txz") {
						continue
					}
					if err := linkOrCopy(filepath.Join(gdir, f.Name()), filepath.Join(dstPath, g.Name(), f.Name())); err != nil {
						return n, err
					}
					n++
				}
			}
		} else if name == "PACKAGES.TXT" || name == "CHECKSUMS.md5" || name == "FILELIST.TXT" {
			if err := linkOrCopy(srcPath, dstPath); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

func fileMD5(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
