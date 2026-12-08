#!/bin/bash
# sai-test.sh —— 在 g3 上用 loop 镜像验证 SAI 装机流程（不进真盘）
#
# 用法：
#   ./sai-test.sh prepare   建镜像盘、硬链安装源、起测试容器
#   ./sai-test.sh run       在容器里跑 SAI_AUTO 全流程
#   ./sai-test.sh check     不挂载，直接读分区表与 fstab/grub.cfg
#   ./sai-test.sh clean     拆容器、解 loop、删镜像
#
# 前置：/srv/saitest/sai（loong64 二进制）、镜像 sai-build:loong64-dep、
#       /root/sai-build/out/packages 已有产物
set -uo pipefail

R=/srv/saitest
IMG=$R/disk.img
SZ=${SZ:-8G}
CID=sai-test
BIN=$R/sai
SRC=$R/cdrom
SRC_GROUPS=${SRC_GROUPS:-"a ap d l n"}   # 不能叫 GROUPS：bash 内置只读数组
IMAGE=${IMAGE:-sai-build:loong64-dep}

log() { printf '%s %s\n' "$(date '+%H:%M:%S')" "$*"; }

prepare() {
    mkdir -p "$R" "$SRC/slackware64"

    # 1) 安装源：把 out/packages 里 base 组要用的包硬链成 slackware64/<组的结构
    if [ ! -d "$SRC/slackware64/a" ]; then
        for g in $SRC_GROUPS; do
            mkdir -p "$SRC/slackware64/$g"
            for d in /root/sai-build/upstream/source/$g/*/; do
                [ -d "$d" ] || continue
                p=$(basename "$d")
                f=$(ls /root/sai-build/out/packages/"$p"-*.txz 2>/dev/null | head -1)
                [ -n "$f" ] && ln -f "$f" "$SRC/slackware64/$g/" 2>/dev/null
            done
            log "源 $g: $(ls "$SRC/slackware64/$g" 2>/dev/null | wc -l) 个包"
        done
    fi

    # 2) 镜像盘
    [ -f "$IMG" ] || truncate -s "$SZ" "$IMG"
    log "镜像盘 $IMG $(du -h "$IMG" | cut -f1)"

    # 3) loop（宿主建，容器只拿设备节点；/sys/block 是共享的，SAI 能看到）
    LOOP=$(losetup -j "$IMG" 2>/dev/null | cut -d: -f1 | head -1)
    if [ -z "$LOOP" ]; then
        LOOP=$(losetup -f --show -P "$IMG")
    fi
    log "loop: $LOOP"

    # 4) 测试容器（独立于编译容器，避免互相干扰）
    docker rm -f "$CID" >/dev/null 2>&1
    docker run -d --name "$CID" --privileged \
        -v "$R":/t -v "$SRC":/cdrom --device "$LOOP" \
        --entrypoint /bin/sleep "$IMAGE" infinity >/dev/null
    log "容器 $CID 就绪（$IMAGE）"
    docker exec "$CID" sh -c 'for b in parted mkfs.vfat mkfs.ext4 mkswap wipefs installpkg; do
        command -v $b >/dev/null || echo "缺: $b"; done; echo 工具检查完'
}

run() {
    LOOP=$(losetup -j "$IMG" 2>/dev/null | cut -d: -f1 | head -1)
    [ -n "$LOOP" ] || { log "先跑 prepare"; exit 1; }
    docker exec \
        -e SAI_AUTO=1 -e SAI_ALLOW_LOOP=1 -e SAI_NO_NVRAM=1 \
        -e SAI_FAKE_DISPLAY=0 -e SAI_FAKE_SERIAL=0 \
        -e SAI_DISK="$LOOP" -e SAI_SCHEME="${SCHEME:-swap}" -e SAI_PKG="${PKG:-base}" \
        -e SAI_TZ=Asia/Shanghai -e SAI_HOST=saitest -e SAI_ROOTPASS="${PASS:-test123}" \
        -e SAI_SRC=/cdrom -e SAI_TARGET=/mnt \
        "$CID" /t/sai
    log "SAI 退出码：$?"
}

check() {
    LOOP=$(losetup -j "$IMG" 2>/dev/null | cut -d: -f1 | head -1)
    [ -n "$LOOP" ] || { log "先跑 prepare"; exit 1; }
    echo "== 分区表"; sfdisk -l "$LOOP" 2>/dev/null | tail -n +2
    echo "== 文件系统"; blkid "${LOOP}"* 2>/dev/null
    echo "== 挂载读产物"
    T=$(mktemp -d)
    mount -o ro "${LOOP}p3" "$T" 2>/dev/null || mount -o ro "${LOOP}p2" "$T" 2>/dev/null
    [ -f "$T/etc/fstab" ] && { echo "-- fstab"; cat "$T/etc/fstab"; }
    [ -f "$T/boot/grub/grub.cfg" ] && { echo "-- grub.cfg"; cat "$T/boot/grub/grub.cfg"; }
    ls "$T/boot/efi/EFI/BOOT/" 2>/dev/null
    umount "$T"; rmdir "$T"
}

clean() {
    docker rm -f "$CID" >/dev/null 2>&1
    LOOP=$(losetup -j "$IMG" 2>/dev/null | cut -d: -f1 | head -1)
    [ -n "$LOOP" ] && losetup -d "$LOOP"
    log "已清理（镜像盘保留：$IMG）"
}

case "${1:-}" in
    prepare) prepare ;;
    run) run ;;
    check) check ;;
    clean) clean ;;
    *) echo "用法: $0 {prepare|run|check|clean}"; exit 2 ;;
esac
