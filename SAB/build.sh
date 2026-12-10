#!/bin/bash
# sai-build —— 跟随上游的 Slackware loongarch 安装器构建流水线
#
#   ./build.sh                    同步上游 + 构建 initrd
#   ./build.sh --strict           上游文件有变化即停（不构建）
#   ./build.sh --only initrd      只处理单个目标
#   ./build.sh --iso              额外组装 ISO（需 build.conf 的 ISO_BASE）
#   ./build.sh --update-baseline  用当前上游文件刷新基线
#   ./build.sh --check            只同步并比对上游，不构建
#   ./build.sh --list             列出目标清单
#   ./build.sh --no-refresh       用 upstream 缓存，不重新下载
#
# 退出码：0 全绿；10 上游有变更但已按要求停止；20 有失败

set -uo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
cd "$ROOT" || exit 1

STRICT=0
DO_ISO=0
UPDATE_BASELINE=0
ONLY=""
LIST_ONLY=0
CHECK_ONLY=0

while [ $# -gt 0 ]; do
    case "$1" in
        --strict)          STRICT=1 ;;
        --iso)             DO_ISO=1 ;;
        --update-baseline) UPDATE_BASELINE=1 ;;
        --only)            ONLY="${2:-}"; shift ;;
        --list)            LIST_ONLY=1 ;;
        --check)           CHECK_ONLY=1 ;;
        --no-refresh)      REFRESH=0 ;;
        -h|--help)         sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *)                 echo "未知参数：$1" >&2; exit 2 ;;
    esac
    shift
done

. ./build.conf

RUN_LOG="$LOG_DIR/run.log"
ERR_LOG="$LOG_DIR/err.log"
BASELINE="manifest/upstream.sha256"
CURRENT="$LOG_DIR/.current.sha256"
mkdir -p "$LOG_DIR/target" "$OUT_DIR" "$UPSTREAM_DIR" "$STAGE_DIR" manifest

log()  { printf '%s [%-6s] %s\n' "$(date '+%F %T')" "$1" "${*:2}" | tee -a "$RUN_LOG"; }
err()  { local m; m=$(printf '%s [ERR   ] %s' "$(date '+%F %T')" "$*"); printf '%s\n' "$m" | tee -a "$RUN_LOG" >&2; printf '%s\n' "$m" >> "$ERR_LOG"; }
res()  { printf 'RESULT %-8s %-4s rc=%s 耗时=%ss\n' "$1" "$2" "$3" "$4" | tee -a "$RUN_LOG"; }

# 单实例：后台跑的时候不允许叠第二个
exec 9>"$LOG_DIR/.lock"
if ! flock -n 9; then
    log lock "已有实例在运行，本次退出"
    exit 0
fi

mapfile -t TARGETS < <(grep -vE '^[[:space:]]*(#|$)' "$TARGETS_FILE")

if [ "$UPDATE_BASELINE" = 1 ] && [ -n "$ONLY" ]; then
    echo "--update-baseline 会刷新全部基线，不能与 --only 同用" >&2
    exit 2
fi

if [ "$LIST_ONLY" = 1 ]; then
    for line in "${TARGETS[@]}"; do
        read -r kind name path <<<"$line"
        printf '%-4s %-12s %s\n' "$kind" "$name" "$path"
    done
    exit 0
fi

# 路径工具：kind + path → 本地 upstream 文件
local_file() { # kind name path
    printf '%s/%s/%s' "$UPSTREAM_DIR" "$2" "$(basename "$3")"
}
remote_url() { # kind path
    case "$1" in
        src) printf '%s/%s' "$MIRROR_OFFICIAL" "$2" ;;
        bin) printf '%s/%s' "$MIRROR_LOONG" "$2" ;;
        *)   return 1 ;;
    esac
}

fetch() { # url dest
    local url=$1 dest=$2
    mkdir -p "$(dirname "$dest")"
    if [ -s "$dest" ] && [ "${REFRESH:-1}" != 1 ]; then
        return 0
    fi
    if ! curl -fsSL --retry 3 --retry-delay 2 --connect-timeout 20 -m 1800 \
            -o "$dest.part" "$url"; then
        rm -f "$dest.part"
        err "下载失败 $url"
        return 1
    fi
    mv -f "$dest.part" "$dest"
}

# ---------- 1. 同步 ----------
sync_all() {
    local fail=0 kind name path url dest
    for line in "${TARGETS[@]}"; do
        read -r kind name path <<<"$line"
        [ -n "$ONLY" ] && [ "$name" != "$ONLY" ] && continue
        if ! url=$(remote_url "$kind" "$path"); then
            err "未知 kind：$kind（目标 $name）"
            fail=1; continue
        fi
        dest=$(local_file "$kind" "$name" "$path")
        log sync "$name <- $url"
        if fetch "$url" "$dest"; then
            log sync "$name ok $(stat -c %s "$dest") 字节"
        else
            fail=1
        fi
    done
    res sync "$([ $fail = 0 ] && echo OK || echo FAIL)" "$fail" "$SECONDS"
    return $fail
}

# ---------- 2. 校验上游是否漂移 ----------
# 按 key 原地更新某一行，保证 --only 不会把其他目标的记录冲掉
upsert_sha() { # sha key
    local sha=$1 key=$2 tmp="$CURRENT.tmp"
    awk -v s="$sha" -v k="$key" '
        BEGIN { done = 0 }
        $2 == k { print s "  " k; done = 1; next }
        { print }
        END { if (!done) print s "  " k }
    ' "$CURRENT" >"$tmp" && mv -f "$tmp" "$CURRENT"
}

verify_all() {
    local changed=0 new=0 same=0 kind name path dest sha old
    local expect="$LOG_DIR/.expect"

    # 期望清单取自 targets.list 全量，不受 --only 影响，免得把其他目标的记录冲掉
    : >"$expect"
    while read -r kind name path; do
        [ -n "${name:-}" ] || continue
        printf '%s/%s\n' "$name" "$(basename "$path")" >>"$expect"
    done < <(grep -vE '^[[:space:]]*(#|$)' "$TARGETS_FILE")

    touch "$CURRENT"
    for line in "${TARGETS[@]}"; do
        read -r kind name path <<<"$line"
        [ -n "$ONLY" ] && [ "$name" != "$ONLY" ] && continue
        dest=$(local_file "$kind" "$name" "$path")
        [ -s "$dest" ] || { err "文件缺失 $dest"; continue; }
        sha=$(sha256sum "$dest" | cut -d' ' -f1)
        upsert_sha "$sha" "$name/$(basename "$path")"
        old=$(awk -v k="$name/$(basename "$path")" '$2==k{print $1}' "$BASELINE" 2>/dev/null)
        if [ -z "$old" ]; then
            log verify "$name NEW ${sha:0:12}"
            new=$((new + 1))
        elif [ "$old" != "$sha" ]; then
            log verify "$name CHANGED ${old:0:12} -> ${sha:0:12}"
            changed=$((changed + 1))
        else
            same=$((same + 1))
        fi
    done

    # 清掉已经不在 targets.list 里的历史条目
    grep -F -f "$expect" "$CURRENT" >"$CURRENT.tmp" 2>/dev/null || true
    mv -f "$CURRENT.tmp" "$CURRENT"

    log verify "未变 $same 个，变更 $changed 个，新增 $new 个"
    if [ "$UPDATE_BASELINE" = 1 ]; then
        cp -f "$CURRENT" "$BASELINE"
        log verify "基线已刷新：$BASELINE"
        return 7
    fi
    [ $((changed + new)) -gt 0 ] && return 6
    return 0
}

# ---------- 3. 组装 initrd ----------
stage_initrd() {
    local d="$STAGE_DIR/initrd" base pkg p
    base="$UPSTREAM_DIR/initrd/initrd.img"
    pkg="$UPSTREAM_DIR/skeleton/skeleton_initrd.tar.gz"

    rm -rf "$d"
    mkdir -p "$d"

    # 优先以官方 initrd 产物为基线：里面是完整工具链，解包改完重打包即可
    if [ -s "$base" ]; then
        xz -dc "$base" | python3 tools/cpiotool.py extract "$d" 2>>"$ERR_LOG" \
            || { err "解包基线 initrd 失败"; return 1; }
        log stage "基线解包完成：$(find "$d" | wc -l) 个条目"
    elif [ -s "$pkg" ]; then
        tar xzf "$pkg" -C "$d" || { err "解包骨架失败"; return 1; }
        log stage "仅骨架可用，解包完成（产物不含完整工具链）"
    else
        err "既无基线 initrd 也无骨架包，先把 targets.list 里的下载做成功"
        return 1
    fi

    for p in "$ROOT"/../patches/initrd/*.patch; do
        [ -e "$p" ] || continue
        if ! patch -p1 -d "$d" --forward --dry-run -s <"$p" >/dev/null 2>>"$ERR_LOG"; then
            err "补丁预检失败：$p —— 上游可能已变，stage 保留在 $d"
            return 1
        fi
        patch -p1 -d "$d" --forward -s <"$p" >>"$ERR_LOG" 2>&1 || {
            err "补丁应用失败：$p"; return 1;
        }
        log patch "$(basename "$p") ok"
    done

    if [ -d files/initrd ]; then
        cp -a files/initrd/. "$d/"
        chmod 755 "$d/sbin/rc.sai" 2>/dev/null
        log stage "files 覆盖完成"
    fi

    grep -qx '::sysinit:/sbin/rc.sai' "$d/etc/inittab" \
        || { err "inittab 未指向 /sbin/rc.sai"; return 1; }
    [ -x "$d/sbin/rc.sai" ] \
        || { err "/sbin/rc.sai 缺失或不可执行"; return 1; }
    log stage "关键点校验通过"
    return 0
}

# ---------- 4. 打包 initrd ----------
pack_initrd() {
    local src="$STAGE_DIR/initrd" out="$OUT_DIR/initrd.img"
    command -v xz >/dev/null 2>&1 || { err "缺少 xz"; return 1; }

    if command -v cpio >/dev/null 2>&1; then
        ( cd "$src" && find . -print0 | cpio --null -o -H newc --quiet 2>>"$ROOT/$ERR_LOG" \
            | xz -9 --check=crc32 >"$ROOT/$out" )
    else
        log pack "系统无 cpio，使用内置 tools/cpiotool.py"
        python3 tools/cpiotool.py pack "$src" | xz -9 --check=crc32 >"$out"
    fi

    local size
    size=$(stat -c %s "$out" 2>/dev/null || echo 0)
    if [ "$size" -lt 20000000 ]; then
        err "产物异常：$out 只有 $size 字节"
        return 1
    fi
    log pack "initrd.img $((size / 1048576)) MB"
    return 0
}

# ---------- 5. 回读校验 ----------
verify_pack() {
    local img="$OUT_DIR/initrd.img"
    [ -s "$img" ] || { err "产物不存在"; return 1; }

    # 注意：不能用 grep -q，提前退出会让上游 python 吃到 SIGPIPE，pipefail 下误判
    if python3 tools/cpiotool.py list < <(xz -dc "$img") 2>/dev/null \
        | grep 'sbin/rc\.sai' >/dev/null; then
        log verify-pack "rc.sai 在位"
    else
        err "产物里没有 sbin/rc.sai"
        return 1
    fi

    if python3 tools/cpiotool.py cat etc/inittab < <(xz -dc "$img") \
        | grep -x '::sysinit:/sbin/rc.sai' >/dev/null; then
        log verify-pack "inittab 指向正确"
    else
        err "产物 inittab 未生效"
        return 1
    fi
    return 0
}

# ---------- 6. 组装 ISO ----------
assemble_iso() {
    if [ -z "${ISO_BASE:-}" ]; then
        log iso "未配置 ISO_BASE，跳过"
        return 0
    fi
    [ -s "$ISO_BASE" ] || { err "ISO_BASE 不存在：$ISO_BASE"; return 1; }
    command -v xorriso >/dev/null 2>&1 || { err "缺少 xorriso，跳过 ISO"; return 1; }

    local out="$OUT_DIR/sai-$(date +%Y%m%d).iso"
    xorriso -indev "$ISO_BASE" -outdev "$out" \
        -boot_image any keep \
        -map "$OUT_DIR/initrd.img" /isolinux/initrd.img \
        -map "$OUT_DIR/initrd.img" /EFI/BOOT/initrd.img \
        -commit >>"$RUN_LOG" 2>>"$ERR_LOG" || { err "xorriso 失败"; return 1; }
    log iso "$out $(( $(stat -c %s "$out") / 1048576 )) MB"
    return 0
}

# ---------- 7. 报告 ----------
report() {
    local r="$OUT_DIR/REPORT.txt"
    {
        echo "sai-build 构建报告"
        echo "时间：$(date '+%F %T')"
        echo "主机：$(hostname)  $(uname -r)"
        echo
        echo "[上游]"
        if [ -s "$CURRENT" ]; then cat "$CURRENT"; fi
        echo
        echo "[产物]"
        local f
        for f in "$OUT_DIR"/*.img "$OUT_DIR"/*.iso; do
            [ -e "$f" ] || continue
            printf '%s  %s  %s\n' "$(md5sum "$f" | cut -d' ' -f1)" \
                "$(stat -c %s "$f")" "$(basename "$f")"
        done
    } >"$r"
    log report "$r"
}

# ---------- main ----------
RC=0
log build "开始，日志 $RUN_LOG"

if ! sync_all; then
    err "同步阶段有失败，继续用已有缓存"
    RC=20
fi

verify_all
vrc=$?
if [ "$vrc" = 7 ]; then
    log build "基线已刷新，本次结束"
    exit 0
fi
if [ "$CHECK_ONLY" = 1 ]; then
    if [ "$vrc" = 6 ]; then
        log build "仅校验：上游有变化"
        exit 10
    fi
    log build "仅校验：上游未变"
    exit 0
fi

if [ "$vrc" = 6 ]; then
    if [ "$STRICT" = 1 ]; then
        log build "严格模式：上游有变化，停止。确认后跑 --update-baseline"
        res build STOP 10 "$SECONDS"
        exit 10
    fi
    log build "上游有变化，继续构建"
fi

if [ -z "$ONLY" ] || [ "$ONLY" = initrd ]; then
    if stage_initrd; then
        if pack_initrd && verify_pack; then
            res initrd OK 0 "$SECONDS"
        else
            res initrd FAIL 1 "$SECONDS"
            RC=20
        fi
    else
        res initrd FAIL 1 "$SECONDS"
        RC=20
    fi
fi

if [ "$DO_ISO" = 1 ]; then
    if assemble_iso; then res iso OK 0 "$SECONDS"; else res iso FAIL 1 "$SECONDS"; RC=20; fi
fi

report

[ "$KEEP_STAGE" = 1 ] || [ "$RC" != 0 ] || rm -rf "$STAGE_DIR"

log build "结束，退出码 $RC"
exit $RC
