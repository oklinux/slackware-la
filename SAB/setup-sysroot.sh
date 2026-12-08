#!/bin/bash
# setup-sysroot.sh —— 用官方 loong 二进制包造一个编译沙箱根（宿主零污染）
#
#   sudo ./setup-sysroot.sh
#   SYSROOT=/srv/sysroot MIRROR=rsync://... ./setup-sysroot.sh
#
# 只在宿主留下一个目录：$SYSROOT（+ 下载缓存 $DL）。删掉即还原。

set -uo pipefail

MIRROR=${MIRROR:-rsync://mirrors.nju.edu.cn/slackwareloong/slackwareloong64-current}
SYSROOT=${SYSROOT:-/srv/sysroot}
DL=${DL:-/srv/sysroot-pkgs}
SYS_GROUPS=${SYS_GROUPS:-a ap d e l n}
TAG=$(date '+%F %T')

log()  { printf '%s [%s] %s\n' "$TAG" "$1" "$2"; }
err()  { printf '%s [ERR ] %s\n' "$TAG" "$2" >&2; }
die()  { err x "$1"; exit 1; }

[ "$(id -u)" -eq 0 ] || die "需要 root"
command -v installpkg >/dev/null || die "需要 Slackware 的 installpkg"

mkdir -p "$SYSROOT/var/log/packages" "$SYSROOT/var/log/scripts" "$SYSROOT/tmp" "$DL"
chmod 1777 "$SYSROOT/tmp"

# 1. 同步官方包
for g in $SYS_GROUPS; do
    log sync "组 $g"
    mkdir -p "$DL/$g"
    rsync -a --include='*.txz' --exclude='*' "$MIRROR/slackware64/$g/" "$DL/$g/" \
        || log warn "组 $g 下载不完整，继续"
done

# 2. 解包。installpkg 没有 --no-scripts，doinst.sh 会 chroot 执行；
#    前几个包时 /bin/sh 还不存在，脚本自动跳过，装完补链接再跑 update-ca-certificates 和 ldconfig。
log unpack "解包到 $SYSROOT"
declare -A SEEN=()
for g in $SYS_GROUPS; do
    for p in "$DL/$g"/*.txz; do
        [ -e "$p" ] || continue
        b=$(basename "$p")
        key=${b%-*-*-*}
        [ -n "${SEEN[$key]:-}" ] && continue
        SEEN[$key]=1
        installpkg --root "$SYSROOT" --terse "$p" >/dev/null 2>&1
    done
done
src_n=0; for g in $SYS_GROUPS; do src_n=$((src_n + $(find "$DL/$g" -name '*.txz' 2>/dev/null | wc -l))); done
got_n=$(ls "$SYSROOT/var/log/packages" 2>/dev/null | wc -l)
log stat "源包 $src_n，已登记 $got_n"

# 3. 补关键链接与缓存
[ -x "$SYSROOT/bin/bash" ] || die "沙箱里没有 /bin/bash，种子不完整"
[ -e "$SYSROOT/bin/sh" ] || ln -sf bash "$SYSROOT/bin/sh"
for l in awk; do
    [ -e "$SYSROOT/bin/$l" ] || ln -sf gawk "$SYSROOT/bin/$l" 2>/dev/null || true
done
[ -x "$SYSROOT/sbin/ldconfig" ] && chroot "$SYSROOT" /sbin/ldconfig 2>/dev/null
# ca-certificates 的散列链接由 doinst.sh 生成，上面 --root 安装时没跑，这里补
[ -x "$SYSROOT/usr/sbin/update-ca-certificates" ] && \
    chroot "$SYSROOT" /usr/sbin/update-ca-certificates --fresh >/dev/null 2>&1 || \
    log warn "update-ca-certificates 未跑通，容器内 https 可能仍失败"
for m in proc sys dev dev/pts; do mkdir -p "$SYSROOT/$m"; done

# 4. 自检
log check "验证沙箱工具链"
miss=0
for t in bash make gcc cc ld installpkg makepkg lzip xz; do
    if chroot "$SYSROOT" /bin/sh -c "command -v $t" >/dev/null 2>&1; then
        log ok "  $t"
    else
        log warn "  缺 $t"
        miss=$((miss+1))
    fi
done

log done "沙箱在 $SYSROOT，缺 $miss 项（缺则补装对应包后重跑）"
echo
echo "接下来："
echo "  SYSROOT=$SYSROOT ./compile.sh --chroot --group a"
