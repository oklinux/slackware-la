#!/bin/bash
# 独立生成 SAI 最小 Slackware initramfs（不走 SAB 的 initrd 修补流程）。
# 用法：
#   ./build-initrd.sh --pkgs /path/to/packages --sai ./sai --out ./sai-initrd.img
# --pkgs 可以是平铺的 txz 目录，也可以包含 slackware64/*/ 子目录。
set -euo pipefail

PKGS_DIR=""
SAI_BIN=""
OUT=""
ROOTFS=""
KEEP=0
KERNEL_PKG=""

usage() {
  echo "用法: $0 --pkgs <txz目录> --sai <sai二进制> [--out <输出.img>] [--rootfs <工作目录>] [--keep]" >&2
  exit 1
}

while [ $# -gt 0 ]; do
  case "$1" in
    --pkgs) PKGS_DIR="$2"; shift 2 ;;
    --sai) SAI_BIN="$2"; shift 2 ;;
    --out) OUT="$2"; shift 2 ;;
    --rootfs) ROOTFS="$2"; shift 2 ;;
    --kernel-pkg) KERNEL_PKG="$2"; shift 2 ;;
    --keep) KEEP=1; shift ;;
    -h|--help) usage ;;
    *) echo "未知参数: $1" >&2; usage ;;
  esac
done
[ -n "$PKGS_DIR" ] && [ -d "$PKGS_DIR" ] || usage
[ -n "$SAI_BIN" ] && [ -f "$SAI_BIN" ] || usage
OUT="${OUT:-sai-initrd.img}"
ROOTFS="${ROOTFS:-$(mktemp -d /tmp/sai-rootfs.XXXXXX)}"
PKGS_DIR="$(realpath -m "$PKGS_DIR")"
SAI_BIN="$(realpath -m "$SAI_BIN")"
ROOTFS="$(realpath -m "$ROOTFS")"
OUT="$(realpath -m "$OUT")"

# 最小运行集：SAI 本体（静态 Go）+ sysvinit + 分区/格式化/装包/引导所需工具
PKG_NAMES="
glibc glibc-zoneinfo
bash coreutils util-linux
e2fsprogs dosfstools parted lvm2
kmod eudev
sysvinit
pkgtools tar gzip xz zstd bzip2
findutils grep sed gawk diffutils less
acl attr libcap libcap-ng libseccomp pcre2 ncurses readline zlib
gmp mpfr libnvme libaio liburing openssl-solibs lz4 json-c keyutils
aaa_base
"

find_pkg() {
  local name="$1" f base
  # 包名必须精确到 <name>-<数字版本>，避免 libcap 命中 libcap-ng、glibc 命中 glibc-i18n
  for f in $(find "$PKGS_DIR" -maxdepth 3 -name "${name}-*.txz" 2>/dev/null | sort); do
    base=$(basename "$f")
    case "$base" in
      "$name"-[0-9]*) printf '%s\n' "$f"; return 0 ;;
    esac
  done
  return 0
}

mkdir -p "$ROOTFS"
if [ -d "$ROOTFS/sbin" ] || [ -d "$ROOTFS/usr" ]; then
  echo "rootfs 目录非空: $ROOTFS" >&2
  exit 1
fi

for name in $PKG_NAMES; do
  p=$(find_pkg "$name")
  if [ -z "$p" ]; then
    echo "缺少包: $name" >&2
    exit 1
  fi
  installpkg --root "$ROOTFS" --terse "$p" >/dev/null
done

# SAI 本体与启动脚本
install -D -m 0755 "$SAI_BIN" "$ROOTFS/sbin/sai"
mkdir -p "$ROOTFS/bin" "$ROOTFS/sbin" "$ROOTFS/etc" "$ROOTFS/proc" "$ROOTFS/sys" "$ROOTFS/dev" \
         "$ROOTFS/run" "$ROOTFS/tmp" "$ROOTFS/var/log" "$ROOTFS/var/run" "$ROOTFS/cdrom" \
         "$ROOTFS/root" "$ROOTFS/mnt" "$ROOTFS/media"
chmod 1777 "$ROOTFS/tmp"
[ -e "$ROOTFS/bin/sh" ] || ln -s bash "$ROOTFS/bin/sh"

cat >"$ROOTFS/init" <<'EOF'
#!/bin/sh
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export HOME=/root
export TERM="${TERM:-linux}"
mount -t proc proc /proc 2>/dev/null
mount -t sysfs sysfs /sys 2>/dev/null
mount -t devtmpfs devtmpfs /dev 2>/dev/null
mkdir -p /dev/pts /dev/shm /run /var/run /tmp /var/log /cdrom
mount -t devpts devpts /dev/pts 2>/dev/null
mount -t tmpfs tmpfs /run 2>/dev/null

# 载入 initrd 内置的 DRM 显示模块，让 tty0 在没有固件帧缓冲时也能显示控制台
KV=$(uname -r)
for m in virtio_dma_buf virtio-gpu virtio_input; do
  for d in /lib/modules/$KV/kernel/drivers/virtio /lib/modules/$KV/kernel/drivers/gpu/drm/virtio; do
    [ -f "$d/$m.ko" ] && insmod "$d/$m.ko" 2>/dev/null
  done
done

# 找只读安装源并挂到 /cdrom（ISO9660）
for dev in /dev/sr* /dev/sd* /dev/vd* /dev/nvme*n* /dev/loop*; do
    [ -b "$dev" ] || continue
    t=$(blkid -o value -s TYPE "$dev" 2>/dev/null || true)
    if [ "$t" = "iso9660" ]; then
        if mount -o ro "$dev" /cdrom 2>/dev/null; then
            echo "SAI initrd: mounted $dev -> /cdrom" >/dev/ttyS0 2>/dev/null || true
            break
        fi
    fi
done

exec /sbin/init
EOF
chmod 0755 "$ROOTFS/init"

cat >"$ROOTFS/etc/inittab" <<'EOF'
si::sysinit:/sbin/rc.sai
sh:2345:respawn:/bin/sh
ca::ctrlaltdel:/sbin/reboot
EOF

cat >"$ROOTFS/sbin/rc.sai" <<'EOF'
#!/bin/sh
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
if [ -x /sbin/sai ]; then
    /sbin/sai
fi
echo "SAI exited; starting rescue shell"
exec /bin/sh
EOF
chmod 0755 "$ROOTFS/sbin/rc.sai"

# 重建动态库缓存（宿主机是 loongarch64 时）
if command -v ldconfig >/dev/null 2>&1; then
  ldconfig -r "$ROOTFS" 2>/dev/null || true
fi

# 清理 SAI 用不到、且会拖进额外运行库的命令（pzstd/libstdc++、more/libmagic、
# fuse2fs/libfuse3、login 工具/libpam、lslogins/libsqlite）
rm -f "$ROOTFS/usr/bin/pzstd" "$ROOTFS/bin/pzstd" \
      "$ROOTFS/bin/more" "$ROOTFS/usr/bin/more" \
      "$ROOTFS/usr/bin/fuse2fs" \
      "$ROOTFS/sbin/runuser" "$ROOTFS/usr/bin/runuser" \
      "$ROOTFS/usr/bin/chfn" "$ROOTFS/usr/bin/chsh" \
      "$ROOTFS/usr/bin/lslogins" "$ROOTFS/usr/bin/lastlog2" \
      "$ROOTFS/sbin/pam_timestamp_check" "$ROOTFS/usr/sbin/pam_timestamp_check" 2>/dev/null || true

# 去掉文档和多余的语言/诊断包，减小 initrd
rm -rf "$ROOTFS/usr/doc" "$ROOTFS/usr/man" "$ROOTFS/usr/info" \
       "$ROOTFS/usr/share/locale" "$ROOTFS/usr/share/i18n" "$ROOTFS/usr/share/doc" 2>/dev/null || true

# 把内核里的 DRM 显示模块塞进 initrd（QEMU virtio-gpu 或没有固件帧缓冲的机器上 tty0 才有控制台）
[ -n "$KERNEL_PKG" ] || KERNEL_PKG=$(find "$PKGS_DIR" -maxdepth 3 -name "kernel-generic-*.txz" 2>/dev/null | sort | tail -1)
if [ -n "$KERNEL_PKG" ] && [ -f "$KERNEL_PKG" ]; then
  KVER=$(tar -tJf "$KERNEL_PKG" | sed -n 's|^\./lib/modules/\([^/]*\)/$|\1|p' | head -1)
  if [ -n "$KVER" ]; then
    MODDIR="$ROOTFS/lib/modules/$KVER"
    mkdir -p "$MODDIR"
    KM=$(mktemp -d /tmp/sai-kmod.XXXXXX)
    tar -xJf "$KERNEL_PKG" -C "$KM" --wildcards \
        './lib/modules/*/kernel/drivers/gpu/drm/virtio/*' \
        './lib/modules/*/kernel/drivers/virtio/virtio_dma_buf.ko*' \
        './lib/modules/*/kernel/drivers/virtio/virtio_input.ko*' 2>/dev/null || true
    if [ -d "$KM/lib/modules/$KVER" ]; then
      cp -a "$KM/lib/modules/$KVER/." "$MODDIR/"
      find "$MODDIR" -name '*.ko.zst' | while read -r f; do
        zstd -d -q -f "$f" -o "${f%.zst}" && rm -f "$f" || true
      done
      echo "initrd: 注入显示模块 $KVER: $(cd "$MODDIR" && find . -name '*.ko' | tr '\n' ' ')"
    fi
    rm -rf "$KM"
  fi
fi

(cd "$ROOTFS" && find . -print0 | cpio --null -o -H newc 2>/dev/null | xz -T0 -9 --check=crc32 > "$OUT")
echo "initrd: $OUT ($(du -h "$OUT" | cut -f1), rootfs $(du -sh "$ROOTFS" | cut -f1))"

if [ "$KEEP" -eq 0 ]; then rm -rf "$ROOTFS"; fi