package sysconf

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"debug/elf"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"sai/internal/disk"
	"sai/internal/log"
	"sai/internal/run"
)

// InitrdName 返回带内核版本的 initrd 文件名。
func InitrdName(kver string) string {
	return "initrd-" + kver + ".gz"
}

// Initrd 独立生成目标系统的 initrd-<内核版本>.gz。
//
// 不再调用目标系统的 mkinitrd，也不依赖卷标：安装时在目标根写
// /etc/sai-root-id，initrd 里的 /init 扫描块设备，按标记文件找到根分区，
// 挂载后 switch_root 到目标系统。
func Initrd(ctx context.Context, t disk.Target, kver string) error {
	log.Step("生成 initrd（%s）", kver)
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Errorf("生成根分区标记失败：%w", err)
	}
	token := hex.EncodeToString(b[:])
	marker := filepath.Join(t.Root, "etc/sai-root-id")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(marker, []byte(token+"\n"), 0o644); err != nil {
		return fmt.Errorf("写入根分区标记失败：%w", err)
	}
	// 目标根刚装完包通常还没有 /etc/ld.so.cache；在生成 initrd 前刷新一遍，
	// 否则目标系统里放在 /lib 下的库（如 udevd 的 libblkid）会找不到。
	if _, err := run.Do(ctx, "ldconfig", "-r", t.Root); err != nil {
		log.Warn("ldconfig -r %s 失败：%v", t.Root, err)
	}
	img, err := buildInitramfs(t.Root, kver, token)
	if err != nil {
		return err
	}
	out := filepath.Join(t.Root, "boot", InitrdName(kver))
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(out, img, 0o644); err != nil {
		return fmt.Errorf("写入 %s 失败：%w", InitrdName(kver), err)
	}
	log.Info("initrd 写入：%s（%d 字节）", out, len(img))
	return nil
}

// buildInitramfs 从目标根挑出 init 脚本需要的可执行文件和运行库、
// 全部内核模块（/lib/modules/<kver>）和 udev 规则，打成 gzip cpio。
func buildInitramfs(root, kver, token string) ([]byte, error) {
	entries := map[string]*cpioEntry{}
	addDir := func(p string) {
		p = strings.Trim(p, "/")
		if p == "" {
			return
		}
		for cur := p; cur != "." && cur != "/" && cur != ""; cur = path.Dir(cur) {
			if _, ok := entries[cur]; !ok {
				entries[cur] = &cpioEntry{mode: 0o040755}
			}
			if cur == path.Base(cur) {
				break
			}
		}
	}
	addFile := func(p string, mode uint32, data []byte) {
		p = strings.Trim(p, "/")
		addDir(path.Dir(p))
		entries[p] = &cpioEntry{mode: mode, data: data}
	}
	for _, d := range []string{"bin", "sbin", "usr", "usr/bin", "usr/sbin", "lib64", "usr/lib64", "proc", "sys", "dev", "newroot", "run", "tmp", "etc", "etc/udev", "etc/udev/rules.d"} {
		addDir(d)
	}
	libDirs := initrdLibDirs(root)
	seen := map[string]bool{}
	// addELF(logical, dest)：logical 是在目标根里的路径，dest 是写进 initrd 的路径。
	// 所有运行库统一落到 /lib64（动态链接器的默认搜索目录），否则放在 /lib
	// 下的库（如 libtinfo）在 initrd 里没有 ld.so.cache 就加载不到。
	var addELF func(logical, dest string) error
	addELF = func(logical, dest string) error {
		logical = strings.Trim(logical, "/")
		dest = strings.Trim(dest, "/")
		if seen[logical] {
			return nil
		}
		seen[logical] = true
		actual, _, err := resolveInRoot(root, logical)
		if err != nil {
			return fmt.Errorf("initrd 缺少 %s：%w", logical, err)
		}
		data, err := os.ReadFile(actual)
		if err != nil {
			return err
		}
		addFile(dest, 0o100755, data)
		ef, err := elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return nil // 脚本或非 ELF 文件
		}
		defer ef.Close()
		for _, prog := range ef.Progs {
			if prog.Type != elf.PT_INTERP {
				continue
			}
			buf := make([]byte, prog.Filesz)
			if _, err := prog.ReadAt(buf, 0); err != nil && err != io.EOF {
				return err
			}
			interp := strings.TrimRight(string(buf), "\x00")
			if err := addELF(interp, interp); err != nil {
				return err
			}
		}
		libs, err := ef.ImportedLibraries()
		if err != nil && err != elf.ErrNoSymbols {
			return nil
		}
		for _, lib := range libs {
			found := ""
			for _, dir := range libDirs {
				cand := path.Join(dir, lib)
				if _, _, err := resolveInRoot(root, cand); err == nil {
					found = cand
					break
				}
			}
			if found == "" {
				return fmt.Errorf("目标根里找不到运行库 %s（%s 需要）", lib, logical)
			}
			if err := addELF(found, path.Join("lib64", path.Base(found))); err != nil {
				return err
			}
		}
		return nil
	}
	for _, bin := range []string{"bin/bash", "bin/mount", "bin/umount", "bin/mkdir", "sbin/blkid", "sbin/switch_root"} {
		if err := addELF(bin, bin); err != nil {
			return nil, err
		}
	}
	// udev 冷插拔 / modprobe 兜底：目标系统是完整 Slackware 时装包会带上；
	// 缺了也不至于让 initrd 生成失败，只是回退到内核内建驱动。
	for _, bin := range []string{"sbin/udevd", "sbin/udevadm", "sbin/modprobe"} {
		if _, _, err := resolveInRoot(root, bin); err != nil {
			log.Warn("initrd：目标根缺少 /%s，跳过", bin)
			continue
		}
		if err := addELF(bin, bin); err != nil {
			return nil, err
		}
	}

	// 全量内核模块：/lib/modules/<kver> 整棵原样进 initrd（.ko.zst 不展开，
	// 配合同步进去的 modules.dep / modules.alias，udevd 与 modprobe 直接可用）
	modRel := path.Join("lib/modules", kver)
	modRoot := filepath.Join(root, filepath.FromSlash(modRel))
	if _, err := os.Stat(modRoot); err != nil {
		return nil, fmt.Errorf("目标根缺少内核模块目录 /%s：%w", modRel, err)
	}
	modCount := 0
	if err := filepath.Walk(modRoot, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if info.IsDir() {
			addDir(rel)
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		addFile(rel, 0o100644, data)
		modCount++
		return nil
	}); err != nil {
		return nil, fmt.Errorf("打包内核模块失败：%w", err)
	}
	log.Info("initrd：内核模块 %d 个（/%s）", modCount, modRel)

	// udev 规则与配置：80-drivers.rules 负责按 modalias 调 kmod load
	for _, dir := range []string{"lib/udev/rules.d", "etc/udev/rules.d"} {
		dirRoot := filepath.Join(root, filepath.FromSlash(dir))
		if _, err := os.Stat(dirRoot); err != nil {
			continue
		}
		filepath.Walk(dirRoot, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !info.Mode().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			addFile(filepath.ToSlash(rel), 0o100644, data)
			return nil
		})
	}
	for _, rel := range []string{"etc/udev/udev.conf", "etc/group", "etc/ld.so.cache"} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if data, err := os.ReadFile(p); err == nil {
			addFile(rel, 0o100644, data)
		}
	}
	script := fmt.Sprintf(`#!/bin/bash
export PATH=/sbin:/bin:/usr/sbin:/usr/bin
mount -t proc proc /proc 2>/dev/null
mount -t sysfs sysfs /sys 2>/dev/null
mount -t devtmpfs devtmpfs /dev 2>/dev/null
mkdir -p /dev/pts /run /tmp
mount -t devpts devpts /dev/pts 2>/dev/null
mount -t tmpfs tmpfs /run 2>/dev/null

# 全量内核模块都在 /lib/modules：起 udevd 冷插拔按 modalias 自动加载，
# 再 modprobe 兜底根分区要用的存储驱动
if [ -x /sbin/udevd ]; then
    /sbin/udevd --daemon 2>/dev/null
    /sbin/udevadm trigger --action=add 2>/dev/null
    /sbin/udevadm settle --timeout=20 2>/dev/null
    /sbin/udevadm control --exit 2>/dev/null
fi
if [ -x /sbin/modprobe ]; then
    for m in virtio_dma_buf virtio-gpu virtio_input virtio_blk virtio_pci virtio_net \
             virtio_scsi sr_mod sd_mod usb_storage uas nvme ahci libata xhci_pci; do
        modprobe "$m" 2>/dev/null || true
    done
fi
ROOT_ID="%s"
found=""
for sys in /sys/class/block/*; do
    [ -e "$sys" ] || continue
    name="${sys##*/}"
    case "$name" in
        loop*|ram*|zram*|sr*|fd*|md*|nbd*) continue ;;
    esac
    dev="/dev/$name"
    [ -b "$dev" ] || continue
    fstype=$(blkid -o value -s TYPE "$dev" 2>/dev/null)
    [ "$fstype" = "ext4" ] || continue
    if mount -t ext4 -o ro "$dev" /newroot 2>/dev/null; then
        if [ -f /newroot/etc/sai-root-id ] && [ "$(< /newroot/etc/sai-root-id)" = "$ROOT_ID" ]; then
            found="$dev"
            break
        fi
        umount /newroot 2>/dev/null
    fi
done
if [ -z "$found" ]; then
    echo "sai-initrd: root partition not found" > /dev/console
    echo "sai-initrd: dropping to shell" > /dev/console
    exec /bin/bash -i
fi
mount -o remount,rw /newroot 2>/dev/null || mount -o remount,rw "$found" /newroot
exec /sbin/switch_root /newroot /sbin/init
`, token)
	addFile("init", 0o100755, []byte(script))
	return writeCPIOGzip(entries)
}

// resolveInRoot 在目标根内部解析路径和软链，不跟随到宿主机。
func resolveInRoot(root, p string) (string, string, error) {
	rel := strings.Trim(p, "/")
	for i := 0; i < 16; i++ {
		full := filepath.Join(root, rel)
		fi, err := os.Lstat(full)
		if err != nil {
			return "", "", err
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			return full, rel, nil
		}
		link, err := os.Readlink(full)
		if err != nil {
			return "", "", err
		}
		if strings.HasPrefix(link, "/") {
			rel = strings.Trim(link, "/")
		} else {
			rel = filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(rel), link)))
		}
	}
	return "", "", fmt.Errorf("软链层级过深：%s", p)
}

// initrdLibDirs 返回目标根的动态库搜索目录。
func initrdLibDirs(root string) []string {
	dirs := []string{"/lib64", "/usr/lib64", "/lib", "/usr/lib", "/usr/local/lib64", "/usr/local/lib"}
	seen := map[string]bool{}
	for _, d := range dirs {
		seen[d] = true
	}
	addConf := func(rel string) {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
			if strings.HasPrefix(line, "/") && !seen[line] {
				seen[line] = true
				dirs = append(dirs, line)
			}
		}
	}
	addConf("etc/ld.so.conf")
	if files, err := filepath.Glob(filepath.Join(root, "etc/ld.so.conf.d/*.conf")); err == nil {
		for _, f := range files {
			if rel, err := filepath.Rel(root, f); err == nil {
				addConf(filepath.ToSlash(rel))
			}
		}
	}
	return dirs
}

type cpioEntry struct {
	mode uint32
	data []byte
}

func writeCPIOGzip(entries map[string]*cpioEntry) ([]byte, error) {
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	var cpio bytes.Buffer
	ino := uint32(1)
	for _, name := range names {
		e := entries[name]
		writeCPIOEntry(&cpio, name, e.mode, e.data, ino)
		ino++
	}
	writeCPIOEntry(&cpio, "TRAILER!!!", 0, nil, 0)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(cpio.Bytes()); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return gz.Bytes(), nil
}

func writeCPIOEntry(w io.Writer, name string, mode uint32, data []byte, ino uint32) {
	if mode == 0 {
		mode = 0o100644
	}
	if strings.HasPrefix(name, "TRAILER") {
		mode = 0
	}
	nlink := uint32(1)
	if mode&0o170000 == 0o040000 {
		nlink = 2
	}
	nameSize := len(name) + 1
	hdr := fmt.Sprintf("070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X",
		ino, mode, 0, 0, nlink, 0, uint32(len(data)), 0, 0, 0, 0, uint32(nameSize), 0)
	io.WriteString(w, hdr)
	io.WriteString(w, name)
	w.Write([]byte{0})
	for pad := (4 - (len(hdr)+nameSize)%4) % 4; pad > 0; pad-- {
		w.Write([]byte{0})
	}
	w.Write(data)
	for pad := (4 - len(data)%4) % 4; pad > 0; pad-- {
		w.Write([]byte{0})
	}
}
