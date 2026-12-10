package main

// ---------- 安全删除：先卸绑定，再删根 ----------
//
// chreboot 的 rootfs 里有几处 bind 挂载：
//   sysroot/proc  sysroot/sys  sysroot/dev  sysroot/run  sysroot/__sai → $ROOT
// 直接 rm -rf 会顺着 __sai 把宿主 $ROOT 整棵删掉，顺着 /proc 去动内核的虚拟目录。
// 所以删除前必须：
//   1. 从 /proc/mounts 找出路径落在 rootfs 之下的所有挂载点（含嵌套的 __sai/sysroot）
//   2. 按路径长度倒序 umount -l，反复几轮直到一个不剩
//   3. 复查：sysroot/__sai 必须是空目录（非空说明还在绑着宿主）
//   4. 以上都过了才 RemoveAll

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// mountPointsUnder：返回挂载点路径以 dir 为前缀的所有挂载点
func mountPointsUnder(dir string) []string {
	f, err := os.Open("/proc/mounts")
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		mp := fields[1]
		if mp == dir || strings.HasPrefix(mp, dir+"/") {
			out = append(out, mp)
		}
	}
	// 深的先卸，浅的后卸（__sai/sysroot/proc 必须在 __sai/sysroot 之前）
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// unmountRootfs：把 rootfs 下所有绑定挂载卸掉，返回剩余数量
func (a *App) unmountRootfs(dir string) int {
	for round := 0; round < 8; round++ {
		mps := mountPointsUnder(dir)
		if len(mps) == 0 {
			return 0
		}
		for _, mp := range mps {
			a.log.Info("卸载 %s", mp)
			// 先正常卸，不行再懒卸
			if err := exec.Command("umount", mp).Run(); err != nil {
				exec.Command("umount", "-l", mp).Run()
			}
		}
	}
	return len(mountPointsUnder(dir))
}

// boundToHost：判断 rootfs 下的占位目录是否还绑着宿主内容
func boundToHost(p string) bool {
	ents, err := os.ReadDir(p)
	if err != nil {
		return false
	}
	return len(ents) > 0
}

func humanSize(n int64) string {
	const u = 1024
	if n < u {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	v := float64(n)
	for _, s := range units {
		v /= u
		if v < u {
			return fmt.Sprintf("%.1f %s", v, s)
		}
	}
	return fmt.Sprintf("%.1f PB", v)
}

func dirSize(p string) int64 {
	var total int64
	filepath.Walk(p, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

// runClean：--clean [root|pkgs|all]
func (a *App) runClean() int {
	c := a.cfg
	mode := c.CleanMode
	if mode == "" {
		mode = "all"
	}
	rootfs := c.Sysroot
	if rootfs == "" || strings.HasPrefix(rootfs, "${") || strings.HasPrefix(rootfs, "$") {
		rootfs = filepath.Join(c.Root, "sysroot")
	}

	doRoot := mode == "root" || mode == "all"
	doPkgs := mode == "pkgs" || mode == "all"
	if !doRoot && !doPkgs {
		a.log.Err("不认识的 clean 范围：%s（可选 root / pkgs / all）", mode)
		return 2
	}

	freed := int64(0)

	if doRoot {
		if st, err := os.Stat(rootfs); err != nil || st.IsDir() == false {
			a.log.Info("rootfs 不存在，跳过：%s", rootfs)
		} else {
			a.log.Info("清理 rootfs：%s", rootfs)
			// 1) 先卸绑定
			if left := a.unmountRootfs(rootfs); left > 0 {
				a.log.Err("仍有 %d 个挂载卸不掉，为免误删宿主，放弃删除", left)
				for _, mp := range mountPointsUnder(rootfs) {
					a.log.Err("  %s", mp)
				}
				return 1
			}
			// 2) 复查占位目录（__sai 若是非空，说明还绑着 $ROOT）
			for _, p := range []string{
				filepath.Join(rootfs, "__sai"),
				filepath.Join(rootfs, "proc"),
				filepath.Join(rootfs, "sys"),
				filepath.Join(rootfs, "dev"),
			} {
				if st, err := os.Stat(p); err == nil && st.IsDir() && boundToHost(p) {
					a.log.Err("%s 仍是绑定目录（非空），放弃删除", p)
					return 1
				}
			}
			// 3) 计数后删除
			sz := dirSize(rootfs)
			if err := os.RemoveAll(rootfs); err != nil {
				a.log.Err("删除 rootfs 失败：%v", err)
				return 1
			}
			freed += sz
			a.log.Info("rootfs 已删除，约 %s", humanSize(sz))
		}
	}

	if doPkgs {
		for _, p := range []string{c.Out, filepath.Join(c.Root, "work")} {
			if st, err := os.Stat(p); err != nil || !st.IsDir() {
				continue
			}
			sz := dirSize(p)
			if err := os.RemoveAll(p); err != nil {
				a.log.Err("删除 %s 失败：%v", p, err)
				return 1
			}
			freed += sz
			a.log.Info("%s 已清空，约 %s", p, humanSize(sz))
		}
		os.MkdirAll(c.Out, 0o755)
		os.MkdirAll(filepath.Join(c.Root, "work", "tmp"), 0o755)
	}

	a.log.Info("清理完成，共释放约 %s", humanSize(freed))
	return 0
}
