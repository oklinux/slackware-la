// Package pkg 从安装源把包装进目标根。
//
// installpkg 不解决依赖，也不管顺序，所以这里按组顺序铺：
// a 先装（基础库和 shell），d 最后（编译器依赖 a 里的一堆）。
package pkg

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"sai/internal/log"
	"sai/internal/run"
)

// 完整安装的组顺序。
var order = []string{"a", "ap", "d", "e", "f", "k", "l", "n", "t", "tcl", "x", "xap", "extra"}

// 精简基础安装只装这些。
var baseGroups = []string{"a", "ap", "d", "l", "n"}

// Group 是一组包。
type Group struct {
	Name  string
	Pkgs  []string
	Bytes uint64
}

// Scan 扫安装源，返回按顺序排好的组。
func Scan(src string, mode string) ([]Group, error) {
	root := filepath.Join(src, "slackware64")
	if _, err := os.Stat(root); err != nil {
		return nil, fmt.Errorf("安装源不完整：%s 不存在", root)
	}
	want := order
	if mode == "base" {
		want = baseGroups
	}
	var out []Group
	for _, g := range want {
		dir := filepath.Join(root, g)
		ents, err := os.ReadDir(dir)
		if err != nil {
			log.Warn("组 %s 不存在，跳过", g)
			continue
		}
		var g2 Group
		g2.Name = g
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".txz") {
				continue
			}
			p := filepath.Join(dir, e.Name())
			g2.Pkgs = append(g2.Pkgs, p)
			if fi, err := e.Info(); err == nil {
				g2.Bytes += uint64(fi.Size())
			}
		}
		sort.Strings(g2.Pkgs)
		out = append(out, g2)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("安装源里没有任何包")
	}
	return out, nil
}

// Install 按组装包。progress 收到 (0-100, 描述)。
func Install(ctx context.Context, target string, groups []Group, progress func(int, string)) error {
	total := 0
	for _, g := range groups {
		total += len(g.Pkgs)
	}
	if total == 0 {
		return fmt.Errorf("没有可安装的包")
	}
	done := 0

	for _, g := range groups {
		log.Step("安装组 %s（%d 个包）", g.Name, len(g.Pkgs))
		// 每批 40 个，失败就降级为单包装，能定位到具体是哪个包坏了
		const batch = 40
		for i := 0; i < len(g.Pkgs); i += batch {
			end := i + batch
			if end > len(g.Pkgs) {
				end = len(g.Pkgs)
			}
			chunk := g.Pkgs[i:end]
			args := append([]string{"--root", target, "--terse"}, chunk...)
			if _, err := run.Do(ctx, "installpkg", args...); err != nil {
				log.Warn("批量安装失败，逐包重试：%v", err)
				for _, p := range chunk {
					if _, e := run.Do(ctx, "installpkg", "--root", target, "--terse", p); e != nil {
						return fmt.Errorf("安装 %s 失败：%w", filepath.Base(p), e)
					}
					done++
					if progress != nil {
						progress(done*100/total, filepath.Base(p))
					}
				}
				continue
			}
			done += len(chunk)
			if progress != nil {
				progress(done*100/total, "组 "+g.Name)
			}
		}
	}
	return nil
}

// Verify 检查目标根是否像个能跑的系统。
func Verify(target string) error {
	need := []string{
		"bin/sh", "sbin/init", "etc/fstab", "boot/efi",
	}
	for _, n := range need {
		if _, err := os.Stat(filepath.Join(target, n)); err != nil {
			return fmt.Errorf("目标根缺少 %s，安装不完整", n)
		}
	}
	kernels, _ := filepath.Glob(filepath.Join(target, "boot/vmlinuz*"))
	if len(kernels) == 0 {
		return fmt.Errorf("目标根 /boot 下没有内核")
	}
	return nil
}
