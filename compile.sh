#!/bin/bash

# 自检（comm 差集逻辑）：./compile.sh --selftest
selftest() {
    local d n
    d=$(mktemp -d) || return 1
    mkdir -p "$d/out"
    printf '%s\n' aaa_base-15.0-noarch-1.txz b-1.txz >"$d/inst"
    : >"$d/out/aaa_base-15.0-noarch-1.txz"
    : >"$d/out/b-1.txz"
    : >"$d/out/c-1.txz"
    LC_ALL=C sort -o "$d/inst" "$d/inst"
    ls "$d/out" | LC_ALL=C sort >"$d/now"
    n=$(comm -13 --nocheck-order "$d/inst" "$d/now" | grep -E '\.txz$' | grep -vE '^(glibc|gcc|binutils|aaa_|kernel-)' | wc -l)
    rm -rf "$d"
    if [ "$n" -ne 1 ]; then
        printf 'SELFTEST FAIL: 期望 1，实际 %s\n' "$n" >&2
        return 1
    fi
    printf 'SELFTEST OK\n'
}
if [ "${1:-}" = "--selftest" ]; then selftest; exit $?; fi
# compile.sh —— Slackware 源码树全量编译
#
#   ./compile.sh --sync            只同步源码树，不编译
#   ./compile.sh --list            列出将编译的包
#   ./compile.sh                  全量编译（多轮迭代）
#   ./compile.sh --group a        只编某个组
#   ./compile.sh --only bash      只编指定包
#   ./compile.sh --install        编完立刻装进 SYSROOT，供后续包使用
#   ./compile.sh --chroot         在 SYSROOT 沙箱里编，宿主零污染
#   ./compile.sh --docker         在 Docker 容器里编（更标准，PID/net 隔离）
#   ./compile.sh --no-skip         不跳过提取型包（默认跳过 aaa_libraries/aaa_elflibs/devs）
#   ./compile.sh --reset          清空状态与产物后重来
#   ./compile.sh --deps            汇总依赖关系，产出 out/deps.tsv、out/needed.tsv、out/order.txt
#   ./compile.sh --no-priv         容器不用 --privileged（改用 cap SYS_ADMIN + seccomp unconfined）
#   ./compile.sh --no-tc           不修补容器工具链（setuptools/meson/cargo 默认自动补齐）
#   ./compile.sh --no-stage-build   多产物包（x11）不分阶段，一次性构建
#
# 退出码：0 全绿；20 仍有失败（看 out/FAILED.txt）

set -uo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
cd "$ROOT" || exit 1

. ./build.conf

PKG_GROUPS="${PKG_GROUPS:-a ap d e f k l n t tcl x xap}"
MAX_PASSES="${MAX_PASSES:-6}"
PKG_TIMEOUT="${PKG_TIMEOUT:-1800}"
ARCH_OVERRIDE="${ARCH_OVERRIDE:-loongarch64}"   # configure 用的三元组
PKG_ARCH="${PKG_ARCH:-loong64}"                 # 包名后缀
JOBS="${JOBS:-$(nproc 2>/dev/null || echo 2)}"
# 多产物包按源码类别分阶段构建，每阶段装进容器再进下一阶段（x11.SlackBuild 的 $1）
X11_STAGES="${X11_STAGES:-proto data util xcb lib app doc xserver driver font}"

SRC="${SRC:-$ROOT/upstream/source}"
OUT="${OUT:-$ROOT/out/packages}"
WORK="${WORK:-$ROOT/work}"
LOG="$ROOT/log/compile.log"
STATE="$ROOT/out/.state"

SYNC_ONLY=0
LIST_ONLY=0
DO_RESET=0
ONLY_GROUP=""
ONLY_PKG=""
# 提取型包：从"已装系统"里收集库/设备节点，种子沙箱里编不出有意义的结果，直接沿用种子
SKIP_PKGS="${SKIP_PKGS:-aaa_libraries aaa_elflibs devs kernel-firmware}"
STAGE_BUILD=1
DO_INSTALL=0
DO_CHROOT=0
DO_DOCKER=0
DOCKER_IMAGE="${DOCKER_IMAGE:-sai-build:loong64}"
# 出网代理：容器/chroot 内 git clone、curl 源码走这里。留空 = 直连
PROXY="${PROXY-http://47.236.139.20:9880}"
NO_PROXY_LIST="localhost,127.0.0.1,10.0.0.0/8,mirrors.nju.edu.cn,127.0.0.0/8"
PROXY_ENV=()
if [ -n "$PROXY" ]; then
    PROXY_ENV=(-e "http_proxy=$PROXY" -e "https_proxy=$PROXY" \
               -e "HTTP_PROXY=$PROXY" -e "HTTPS_PROXY=$PROXY" -e "no_proxy=$NO_PROXY_LIST")
fi
DOCKER_CID=""
# unshare 需要 CAP_SYS_ADMIN：不加的话 python 包在构建期一律
# "unshare failed: Operation not permitted"，会连带拖垮依赖它们的包
DOCKER_PRIV="${DOCKER_PRIV:-1}"
DEPF="$ROOT/out/deps.tsv"      # 包 -> 缺失依赖（从失败日志抽）
NEEDF="$ROOT/out/needed.tsv"   # 包 -> SONAME（从产物抽，--deps 生成）
DEPS_ONLY=0
# 工具链修补：按版本号幂等补齐 setuptools/meson/cargo，不靠手工进容器
DO_TC=1

while [ $# -gt 0 ]; do
    case "$1" in
        --sync)  SYNC_ONLY=1 ;;
        --list)  LIST_ONLY=1 ;;
        --reset) DO_RESET=1 ;;
        --group) ONLY_GROUP="${2:-}"; shift ;;
        --only)  ONLY_PKG="${2:-}"; shift ;;
        --install) DO_INSTALL=1 ;;
        --chroot) DO_CHROOT=1; DO_INSTALL=1 ;;
        --docker) DO_DOCKER=1; DO_INSTALL=1 ;;
        --no-skip) SKIP_PKGS="" ;;
        --no-stage-build) STAGE_BUILD=0 ;;
        --deps)  DEPS_ONLY=1 ;;
        --no-priv) DOCKER_PRIV=0 ;;
        --no-tc) DO_TC=0 ;;
        -h|--help) sed -n '2,11p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "未知参数：$1" >&2; exit 2 ;;
    esac
    shift
done

mkdir -p "$ROOT/log/pkg" "$OUT" "$WORK/tmp" "$SRC"

log() { printf '%s [%-6s] %s\n' "$(date '+%F %T')" "$1" "${*:2}" | tee -a "$LOG"; }
err() { local m; m=$(printf '%s [ERR   ] %s' "$(date '+%F %T')" "$*"); printf '%s\n' "$m" | tee -a "$LOG" >&2; }
res() { printf 'RESULT %-18s %-4s rc=%s\n' "$1" "$2" "$3" | tee -a "$LOG"; }

# 自检：comm 排序/装包差集这条逻辑栽过，改动后先跑这个
selftest() {
    local d n
    d=$(mktemp -d) || return 1
    mkdir -p "$d/out"
    printf '%s\n' aaa_base-15.0-noarch-1.txz b-1.txz >"$d/inst"
    : >"$d/out/aaa_base-15.0-noarch-1.txz"
    : >"$d/out/b-1.txz"
    : >"$d/out/c-1.txz"
    LC_ALL=C sort -o "$d/inst" "$d/inst"
    ls "$d/out" | LC_ALL=C sort >"$d/now"
    n=$(comm -13 --nocheck-order "$d/inst" "$d/now" | grep -E '\.txz$' | grep -vE '^(glibc|gcc|binutils|aaa_|kernel-)' | wc -l)
    rm -rf "$d"
    if [ "$n" -ne 1 ]; then
        printf 'SELFTEST FAIL: 期望新包 1 个，实际 %s\n' "$n" >&2
        return 1
    fi
    printf 'SELFTEST OK\n'
}

exec 9>"$ROOT/log/.compile.lock"
if ! flock -n 9; then
    log lock "已有编译实例在跑，退出"
    exit 0
fi

if [ "$DO_RESET" = 1 ]; then
    log reset "清空状态与产物"
    rm -rf "$STATE" "$OUT" "$WORK/pkg" "$ART_DIR"
    mkdir -p "$OUT" "$WORK/pkg"
fi

[ "$ONLY_GROUP" = "all" ] && ONLY_GROUP=""
[ -n "$ONLY_GROUP" ] && PKG_GROUPS="$ONLY_GROUP"

# ---------- 同步源码树 ----------
sync_tree() {
    local g base="${RSYNC_BASE:?build.conf 里缺 RSYNC_BASE}"
    for g in $PKG_GROUPS; do
        log sync "$g <- $base/$g/"
        if rsync -a --delete --timeout=120 "$base/$g/" "$SRC/$g/" >"$ROOT/log/.rsync.$g" 2>&1; then
            local n
            n=$(find "$SRC/$g" -maxdepth 1 -mindepth 1 -type d 2>/dev/null | wc -l)
            log sync "$g ok $n 个包"
        else
            # 上游本来就没有这个组（比如 k 被拆成 k612/k73）：跳过，不当中断
            if grep -q "change_dir.*failed" "$ROOT/log/.rsync.$g" 2>/dev/null; then
                log warn "$g 在上游不存在，跳过"
                rm -f "$ROOT/log/.rsync.$g"
                continue
            fi
            cat "$ROOT/log/.rsync.$g" >>"$LOG" 2>/dev/null
            err "同步失败：$g"
            return 1
        fi
        cat "$ROOT/log/.rsync.$g" >>"$LOG" 2>/dev/null
        rm -f "$ROOT/log/.rsync.$g"
    done
    return 0
}

# ---------- 包清单 ----------
list_pkgs() {
    local g d
    for g in $PKG_GROUPS; do
        [ -d "$SRC/$g" ] || continue
        for d in "$SRC/$g"/*/; do
            [ -d "$d" ] || continue
            compgen -G "$d*.SlackBuild" >/dev/null || continue
            [ -n "$ONLY_PKG" ] && [ "$(basename "$d")" != "$ONLY_PKG" ] && continue
            printf '%s/%s\n' "$g" "$(basename "$d")"
        done
    done
}

if [ "$SYNC_ONLY" = 1 ]; then
    sync_tree && res sync OK 0 || res sync FAIL 20
    exit $?
fi

if [ "$LIST_ONLY" = 1 ]; then
    list_pkgs
    exit 0
fi

# 编译前补齐缺失的组：以前只跑 --sync 才同步，直接编译会静默跳过没有源码的组，
# 结果"全量编译"实际只编了 a 组，129 个包就收工
_missing=0
for _g in $PKG_GROUPS; do
    if [ ! -d "$SRC/$_g" ] || [ -z "$(ls -A "$SRC/$_g" 2>/dev/null)" ]; then
        _missing=1
        log sync "组未同步：$_g"
    fi
done
if [ "$_missing" = 1 ]; then
    log sync "开始同步缺失分组"
    sync_tree || { err "同步失败，编译中止"; exit 20; }
fi

[ -d "$SRC" ] && [ -n "$(find "$SRC" -maxdepth 3 -name '*.SlackBuild' -print -quit 2>/dev/null)" ] \
    || { err "源码树为空，先跑 ./compile.sh --sync"; exit 20; }

# ---------- 状态 ----------
declare -A ST=()
if [ -f "$STATE" ]; then
    while read -r p r; do
        [ -n "${p:-}" ] && ST["$p"]="$r"
    done <"$STATE"
fi

save_state() {
    local k
    for k in "${!ST[@]}"; do
        printf '%s %s\n' "$k" "${ST[$k]}"
    done | sort >"$STATE"
}

mark_skip() {
    ST["$1"]="SKIP"
    save_state
    log skip "$1"
}

# 旧包的 config.sub 不认 loongarch64，用系统较新的版本覆盖
fix_triplets() { # workdir
    local w=$1 sub guess f
    # 优先用沙箱里的 automake，和真正编译用的环境保持一致
    sub=""
    [ -n "${SYSROOT:-}" ] && sub=$(ls -1 "$SYSROOT"/usr/share/automake-*/config.sub 2>/dev/null | sort -V | tail -1)
    [ -n "$sub" ] || sub=$(ls -1 /usr/share/automake-*/config.sub 2>/dev/null | sort -V | tail -1)
    [ -n "$sub" ] && [ -x "$sub" ] || return 0
    # 注意：不能用 `| grep -q`，pipefail 下 grep 提前退出会让整条管道返回非 0
    local probe
    probe=$("$sub" loongarch64-slackware-linux 2>/dev/null)
    case "$probe" in *loongarch64*) ;; *) return 0 ;; esac
    guess="${sub%config.sub}config.guess"
    [ -x "$guess" ] || guess=""
    echo "DBG w=$w sub=$sub probe=$probe" >> "$ROOT/log/fix.log"
    find "$w" -type f -name config.sub 2>/dev/null | while read -r f; do
        cp -f "$sub" "$f" && chmod +x "$f"
    done
    if [ -n "$guess" ]; then
        find "$w" -type f -name config.guess 2>/dev/null | while read -r f; do
            cp -f "$guess" "$f" && chmod +x "$f"
        done
    fi
    # 老包常把 config.sub 内联进 configure 或干脆不放：给每个 configure 目录补齐
    find "$w" -type f -name configure 2>/dev/null | while read -r c; do
        d=$(dirname "$c")
        [ -e "$d/config.sub" ] || cp -f "$sub" "$d/config.sub"
    done
}

# makepkg 按 ARCH 出包名，统一改成 loong64 后缀
rename_pkg_arch() {
    local f
    for f in "$OUT"/*-"$ARCH_OVERRIDE"-*.txz; do
        [ -e "$f" ] || continue
        mv -f "$f" "${f//-$ARCH_OVERRIDE-/-$PKG_ARCH-}"
    done
}

# ---------- chroot 沙箱 ----------
CHROOT_MNT=""   # 宿主的 ROOT 在沙箱里的挂载点

chroot_prepare() {
    local m
    [ -n "${SYSROOT:-}" ] || { err "--chroot 需要设置 SYSROOT"; exit 1; }
    [ -x "$SYSROOT/bin/bash" ] || { err "SYSROOT 不像可用系统：$SYSROOT（缺 /bin/bash）"; exit 1; }
    [ "$(id -u)" -eq 0 ] || { err "--chroot 需要 root"; exit 1; }
    CHROOT_MNT="$SYSROOT/__sai"
    mkdir -p "$CHROOT_MNT"
    mountpoint -q "$CHROOT_MNT" || mount --bind "$ROOT" "$CHROOT_MNT" || { err "bind 失败"; exit 1; }
    for m in proc sys dev dev/pts; do
        mkdir -p "$SYSROOT/$m"
        mountpoint -q "$SYSROOT/$m" || mount --bind "/$m" "$SYSROOT/$m" 2>/dev/null || true
    done
    mkdir -p "$SYSROOT/var/log/packages" "$SYSROOT/tmp"
    if [ -f "$ROOT/files/sandbox/patch" ]; then
        mkdir -p "$SYSROOT/usr/local/bin"
        install -m755 "$ROOT/files/sandbox/patch" "$SYSROOT/usr/local/bin/patch"
    fi
    chmod 1777 "$SYSROOT/tmp" 2>/dev/null
    log info "沙箱就绪：$SYSROOT（源码树挂在 /__sai）"
}

chroot_release() {
    local m
    [ -n "$CHROOT_MNT" ] || return 0
    for m in dev/pts dev sys proc __sai; do
        mountpoint -q "$SYSROOT/$m" 2>/dev/null && umount "$SYSROOT/$m" 2>/dev/null
    done
}

# ---------- docker 沙箱 ----------
docker_prepare() {
    command -v docker >/dev/null 2>&1 || { err "没有 docker 命令"; exit 1; }
    docker image inspect "$DOCKER_IMAGE" >/dev/null 2>&1 \
        || { err "镜像不存在：$DOCKER_IMAGE（先 docker import 一个 loong64 rootfs）"; exit 1; }
    # 复用同名容器：频繁 create/rm 在 loongnix 版 docker + cgroup v1 上会触发 SIGBUS
    local priv=()
    if [ "$DOCKER_PRIV" = 1 ]; then
        priv=(--privileged)
    else
        priv=(--cap-add SYS_ADMIN --security-opt seccomp=unconfined)
    fi
    if docker container inspect sai-build-run >/dev/null 2>&1; then
        [ "$(docker inspect -f '{{.State.Status}}' sai-build-run 2>/dev/null)" = "dead" ] \
            && docker rm -f sai-build-run >/dev/null 2>&1
    fi
    # 旧容器是上一轮建的、没有 CAP_SYS_ADMIN，参数加了也不生效。
    # 但容器里装着 500+ 个已 installpkg 的依赖包，直接 rm 会把它们全丢，
    # 所以先 commit 成镜像再重建，从该镜像起新容器，依赖原样保留。
    if docker container inspect sai-build-run >/dev/null 2>&1 && [ "$DOCKER_PRIV" = 1 ] \
       && [ "$(docker inspect -f '{{.HostConfig.Privileged}}' sai-build-run 2>/dev/null)" != "true" ]; then
        local snap="${DOCKER_IMAGE}-dep"
        log warn "已有容器未开 privileged，先 commit 保存已装依赖再重建"
        if docker commit sai-build-run "$snap" >/dev/null 2>&1; then
            DOCKER_IMAGE="$snap"
            log info "依赖快照：$snap"
        else
            log warn "commit 失败，仍按原镜像重建（已装依赖会丢）"
        fi
        docker rm -f sai-build-run >/dev/null 2>&1
    fi
    if docker container inspect sai-build-run >/dev/null 2>&1; then
        docker start sai-build-run >/dev/null 2>&1
        DOCKER_CID=sai-build-run
    else
        DOCKER_CID=$(docker run -d --name sai-build-run "${priv[@]}" "${PROXY_ENV[@]}" \
            -v "$ROOT":/__sai -w /__sai \
            --entrypoint /bin/sleep "$DOCKER_IMAGE" infinity 2>/dev/null)
    fi
    [ -n "$DOCKER_CID" ] || { err "容器启动失败"; exit 1; }
    # 种子 rootfs 只解出了 ca-certificates 包，doinst.sh 没跑：/etc/ssl/certs 下
    # 缺 c_rehash 散列链接，curl/git 一律 "SSL peer certificate ... not OK"。从宿主补
    if [ -d /etc/ssl/certs ] && \
       [ "$(docker exec "$DOCKER_CID" ls /etc/ssl/certs 2>/dev/null | wc -l)" -lt 10 ]; then
        tar -C /etc/ssl -cf - certs | docker exec -i "$DOCKER_CID" tar -C /etc/ssl -xf - 2>/dev/null \
            && log info "已从宿主补齐容器 CA 证书（rootfs 缺散列链接）"
    fi
    # 种子里的 emacs 缺整套 X 库（ldd 列 47 个 not found），gettext 编 po-mode.elc 时
    # 会调用它并以 Error 127 失败。把可执行文件改名，让 configure 判定"没有 emacs"
    docker exec "$DOCKER_CID" sh -c 'for f in /usr/bin/emacs-[0-9]*; do case "$f" in *.off) ;; *) [ -e "$f" ] && mv -f "$f" "$f.off";; esac; done' >/dev/null 2>&1
    # 包里自带的 config.sub 老补丁会和 sai 的 triplet 替换冲突，用降级版 patch 兜住
    if [ -f "$ROOT/files/sandbox/patch" ]; then
        docker cp "$ROOT/files/sandbox/patch" "$DOCKER_CID":/usr/local/bin/patch >/dev/null 2>&1 \
            && docker exec "$DOCKER_CID" chmod 755 /usr/local/bin/patch >/dev/null 2>&1
    fi
    # git:// 协议(9418)不走 HTTP 代理，统一改写成 https://，否则代理形同虚设
    docker exec "$DOCKER_CID" git config --global url."https://".insteadOf git:// >/dev/null 2>&1
    if [ -n "$PROXY" ]; then
        log info "出网代理：$PROXY"
    fi
    log info "docker 沙箱就绪：$DOCKER_CID（$DOCKER_IMAGE，源码树挂在 /__sai）"
}

docker_release() {
    [ -n "$DOCKER_CID" ] || return 0
    docker stop "$DOCKER_CID" >/dev/null 2>&1
}

# ---------- 工具链修补 ----------
# 上游源码比沙箱里的构建工具新，会成片失败：
#   setuptools < 78 -> pyproject 的 PEP 639 project.license 直接 ValueError
#   meson < 1.11    -> fontconfig 拒配，连带整个 X 栈 40 多个包
#   cargo < 1.85    -> 不认 edition2024
# 启动时按版本号幂等补齐，可重复执行；--no-tc 可跳过。
TC_LOG="$ROOT/log/toolchain.log"

ver_ge() { # 实际版本 需要版本 -> 实际 >= 需要 返回 0
    [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -1)" = "$2" ]
}

toolchain_upgrade() {
    [ -n "$DOCKER_CID" ] || return 0
    [ "$DO_TC" = 1 ] || { log info "跳过工具链修补（--no-tc）"; return 0; }
    mkdir -p "$ROOT/log"
    local v

    # setuptools：PEP 639 的 project.license 字符串写法要 77+，取 78 稳妥
    v=$(docker exec "$DOCKER_CID" python3 -c 'import setuptools;print(setuptools.__version__)' 2>/dev/null)
    if [ -z "$v" ] || ! ver_ge "$v" 78 || ver_ge "$v" 82; then
        log tc "setuptools ${v:-无} 不在 78~81 区间（>=82 已移除 pkg_resources，老 setup.py 会挂）"
        docker exec "$DOCKER_CID" python3 -m pip install -q -U --break-system-packages pip 'setuptools>=78,<82' wheel \
            >>"$TC_LOG" 2>&1 || log warn "setuptools 升级失败，见 $TC_LOG"
    else
        log tc "setuptools $v 已够"
    fi

    # meson：fontconfig 2.18 要求 >= 1.11
    v=$(docker exec "$DOCKER_CID" meson --version 2>/dev/null)
    if [ -z "$v" ] || ! ver_ge "$v" 1.11; then
        log tc "meson ${v:-无} < 1.11，升级"
        docker exec "$DOCKER_CID" python3 -m pip install -q -U --break-system-packages 'meson>=1.11' \
            >>"$TC_LOG" 2>&1 || log warn "meson 升级失败，见 $TC_LOG"
        # pip 装进 /usr/local/bin，必须在 Slackware 的 /usr/bin/meson 之前
        docker exec "$DOCKER_CID" sh -c 'grep -q "/usr/local/bin" /etc/profile || echo "export PATH=/usr/local/bin:\$PATH" >> /etc/profile' >/dev/null 2>&1
    else
        log tc "meson $v 已够"
    fi

    # cargo：edition2024 要 1.85+，loongarch64 是 tier2，rustup 可装
    v=$(docker exec "$DOCKER_CID" cargo --version 2>/dev/null | awk '{print $2}')
    if [ -z "$v" ] || ! ver_ge "$v" 1.85; then
        log tc "cargo ${v:-无} < 1.85，用 rustup 装 stable"
        if docker exec "${PROXY_ENV[@]}" "$DOCKER_CID" sh -c \
             'curl --proto "=https" --tlsv1.2 -sSf https://sh.rustup.rs | sh -s -- -y --profile minimal --default-toolchain stable' \
             >>"$TC_LOG" 2>&1; then
            docker exec "$DOCKER_CID" sh -c \
                'for b in cargo rustc rustup; do [ -x /root/.cargo/bin/$b ] && ln -sf /root/.cargo/bin/$b /usr/local/bin/$b; done' >/dev/null 2>&1
            log tc "cargo $(docker exec "$DOCKER_CID" cargo --version 2>/dev/null | awk '{print $2}') 就位"
        else
            log warn "cargo 升级失败（rustup 或代理不可达），edition2024 的包会继续失败"
        fi
    else
        log tc "cargo $v 已够"
    fi
}

# ---------- 单包预构建修补 ----------
# 少数包会被沙箱里既有的同名头/库污染，编自己之前必须先屏蔽旧的
prebuild_hook() { # pkg
    case "$1" in
    protobuf)
        # 容器里装着 protobuf 28.3 的头和 .so，protobuf 自己编译时
        # #include <google/protobuf/...> 命中老头，模板签名全对不上，
        # 刷出几千行 RepeatedPtrField / incomplete type 错误
        docker exec "$DOCKER_CID" sh -c '
            for d in /usr/include/google /usr/local/include/google; do
                [ -d "$d" ] && [ ! -d "$d.off" ] && mv "$d" "$d.off"
            done
            for f in /usr/lib*/libprotobuf*.so* /usr/lib*/libprotoc*.so*; do
                [ -e "$f" ] && [ ! -e "$f.off" ] && mv "$f" "$f.off"
            done; true' >/dev/null 2>&1
        log hook "protobuf：已屏蔽容器内既有 protobuf 头/库，避免自编译时版本串味"
        ;;
    esac
}

# ---------- 依赖记录 ----------
# 从单包日志抽"缺了什么"，写 out/deps.tsv：包<TAB>类型<TAB>依赖
# 类型：pkgconfig / lib / header / python / cargo / prog
# 目的不是精确求图，是给出可读的失败原因与下一轮的补给清单
extract_missing() { # pkg logf
    local pkg=$1 logf=$2 tmp
    [ -f "$logf" ] || return 0
    tmp=$(mktemp); raw=$(mktemp)
    {
        grep -oE "No package '[^']+' found" "$logf" 2>/dev/null \
            | sed -E "s/No package '([^']+)' found/pkgconfig\t\1/" || true
        grep -oE "Package '[^']+', required by" "$logf" 2>/dev/null \
            | sed -E "s/Package '([^']+)'.*/pkgconfig\t\1/" || true
        grep -oE "cannot find -l[^ ]+" "$logf" 2>/dev/null \
            | sed -E 's/cannot find -l(.*)/lib\t\1/' || true
        grep -oE "fatal error: [^ :]+\.h: No such file" "$logf" 2>/dev/null \
            | sed -E 's/fatal error: ([^ :]+): No such file/header\t\1/' || true
        grep -oE "ModuleNotFoundError: No module named '[^']+'" "$logf" 2>/dev/null \
            | sed -E "s/.*No module named '([^']+)'/python\t\1/" || true
        grep -oE "command not found: [A-Za-z0-9_.+-]+" "$logf" 2>/dev/null \
            | sed -E 's/command not found: (.*)/prog\t\1/' || true
        grep -oE "unshare: unshare failed" "$logf" 2>/dev/null \
            | sed 's/.*/capability\tCAP_SYS_ADMIN/' || true
    } >"$raw"

    # 拼成 包<TAB>类型<TAB>依赖，不再用 while+管道（曾卡死在 anon_pipe_write）
    awk -F'\t' -v p="$pkg" 'NF>=2 && $1!="" && $2!="" {print p"\t"$1"\t"$2}' "$raw" | sort -u >"$tmp"

    # 与旧记录合并去重
    { grep -v "^${pkg}"$'\t' "$DEPF" 2>/dev/null || true; cat "$tmp"; } | sort -u >"$tmp.2"
    mv "$tmp.2" "$DEPF"
    rm -f "$tmp" "$raw"
}

# ---------- 单个包 ----------
# ---------- 产物完整性 ----------
ART_DIR="$ROOT/out/.artifacts"

artifacts_ok() { # pkg
    local pkg=$1 f="$ART_DIR/$pkg" one
    if [ ! -s "$f" ]; then
        # 没有清单（升级前的历史状态）：用包名前缀近似判断
        ls "$OUT/$pkg"-[0-9]*.txz >/dev/null 2>&1
        return $?
    fi
    while read -r one; do
        [ -n "$one" ] || continue
        [ -f "$OUT/$one" ] || return 1
    done <"$f"
    return 0
}

save_artifacts() { # pkg name...
    local pkg=$1
    shift
    [ "$#" -gt 0 ] || return 0
    mkdir -p "$ART_DIR"
    printf '%s\n' "$@" >"$ART_DIR/$pkg"
}

# SlackBuild 常把子构建失败吞掉：rc=0 但日志里早就报了致命错误（x11 就是典型）
# xtrans 的 configure.ac 要 XTRANS_CONNECTION_FLAGS，宏在 xtrans.m4 里；
# 不种进 /usr/share/aclocal，libX11 那条链第一环就断，257 个子包全缺
seed_aclocal_m4() {
    local r
    r=$(docker exec "$DOCKER_CID" /bin/bash -c '
        mkdir -p /usr/share/aclocal
        for t in /__sai/upstream/source/x/x11/src/lib/xtrans-*.tar.*; do
            [ -e "$t" ] || continue
            case "$t" in
                *.xz) tar -xJf "$t" --wildcards -O "xtrans-*/xtrans.m4" >/usr/share/aclocal/xtrans.m4 2>/dev/null ;;
                *.gz) tar -xzf "$t" --wildcards -O "xtrans-*/xtrans.m4" >/usr/share/aclocal/xtrans.m4 2>/dev/null ;;
            esac
        done
        if [ -s /usr/share/aclocal/xtrans.m4 ]; then echo SEEDED; else echo MISSING; fi
    ' 2>/dev/null | tail -1)
    [ "$r" = "SEEDED" ] && log pkg "aclocal 已种入 xtrans.m4" || log warn "aclocal 未找到 xtrans.m4（xtrans 可能仍会失败）"
}

log_has_fatal() { # logf
    grep -qE "configure: error:|configure\.ac:[0-9]+: error:[[:space:]]*(undefined or overquoted macro|possibly undefined macro)|No targets specified and no makefile found|\*\*\* \[[^]]+\] Error [0-9]" "$1"
}

# 多产物包按 modularize 清单核对，缺的写成 out/<pkg>-missing.txt
modular_missing() { # pkg dir
    local pkg=$1 dir=$2 name miss="" n=0
    [ -f "$dir/modularize" ] || return 0
    while read -r name; do
        case "$name" in ''|'#'*) continue ;; esac
        n=$((n + 1))
        ls "$OUT/$name"-[0-9]*.txz >/dev/null 2>&1 || miss="$miss $name"
    done <"$dir/modularize"
    if [ -n "$miss" ]; then
        printf '%s 共 %d 个子包，缺 %d 个:%s\n' "$pkg" "$n" \
            "$(printf '%s' "$miss" | wc -w)" "$miss" >"$ROOT/out/$pkg-missing.txt"
        log warn "$pkg 缺子包产物，清单见 out/$pkg-missing.txt"
        return 1
    fi
    return 0
}

# 容器里已装的包（用来判断 OUT 里哪些还没装过）
installed_base() {
    if [ "$DO_DOCKER" = 1 ]; then
        docker exec "$DOCKER_CID" ls /var/log/packages 2>/dev/null
    elif [ "$DO_CHROOT" = 1 ]; then
        ls "$SYSROOT/var/log/packages" 2>/dev/null
    elif [ -n "${SYSROOT:-}" ]; then
        ls "$SYSROOT/var/log/packages" 2>/dev/null
    fi
}

# 基础包不许覆盖：容器/沙箱的 glibc、gcc 是被反复踩过的坑
BASE_PKG_SKIP="^(glibc|gcc|gcc-g\+\+|binutils|aaa_|kernel-|linux-|make-|bash-|sysvinit|elogind)"

# 编好一个装一个：OUT 里新出现的 txz 立刻 installpkg，失败记进 .install_fail
install_new_artifacts() { # logf
    local logf=$1 one
    ls "$OUT" 2>/dev/null | LC_ALL=C sort >"$WORK/.now"
    comm -13 --nocheck-order "$WORK/.installed_stage" "$WORK/.now" | grep -E '\.txz$' \
        | grep -vE "$BASE_PKG_SKIP" >"$WORK/.newpkgs" || true
    while read -r one; do
        [ -n "$one" ] || continue
        if [ "$DO_DOCKER" = 1 ]; then
            docker exec "$DOCKER_CID" /sbin/installpkg --terse "/__sai/out/packages/$one" >>"$logf" 2>&1 \
                || { err "installpkg 失败：$one"; echo "$one" >>"$WORK/.install_fail"; }
        elif [ "$DO_CHROOT" = 1 ]; then
            chroot "$SYSROOT" /sbin/installpkg --terse "/__sai/out/packages/$one" >>"$logf" 2>&1 \
                || { err "installpkg 失败：$one"; echo "$one" >>"$WORK/.install_fail"; }
        else
            installpkg --root "${SYSROOT:?}" --terse "$OUT/$one" >>"$logf" 2>&1 \
                || { err "installpkg 失败：$one"; echo "$one" >>"$WORK/.install_fail"; }
        fi
        echo "$one" >>"$WORK/.installed_stage"
    done <"$WORK/.newpkgs"
}

build_one() { # pkg dir
    local pkg=$1 dir=$2
    local w="$WORK/pkg/$pkg"
    local logf="$ROOT/log/pkg/$pkg.log"
    local sb rc

    rm -rf "$w"
    mkdir -p "$WORK/pkg" "$WORK/tmp/$pkg"
    cp -a "$dir" "$w" || { err "复制失败 $pkg"; return 1; }
    fix_triplets "$w"
    # 上一轮解压出来的源码树：tar.gz 里的老 config.sub 在这里，第二轮才补得上
    [ -d "$WORK/tmp/$pkg" ] && fix_triplets "$WORK/tmp/$pkg"

    sb=$(find "$w" -maxdepth 1 -name '*.SlackBuild' | head -1)
    [ -n "$sb" ] || { err "没有 SlackBuild：$pkg"; return 1; }

    : >"$logf"
    printf '=== %s  %s\n' "$pkg" "$(date '+%F %T')" >>"$logf"
    # 单包超时：网络拉取（git clone / curl）卡死时不能堵住整条流水线
    TO=""
    if [ "${PKG_TIMEOUT:-0}" -gt 0 ] 2>/dev/null; then
        TO="timeout -k 30 $PKG_TIMEOUT"
    fi
    ls "$OUT" 2>/dev/null | sort > "$WORK/.before"

    # 带 modularize 的多产物包（x11）：按源码类别分阶段，每阶段装进容器再进下一阶段
    local stages=""
    if [ "${STAGE_BUILD:-1}" = "1" ] && [ -f "$w/modularize" ]; then
        stages="$X11_STAGES"
    fi

    if [ "$DO_DOCKER" = 1 ]; then
        prebuild_hook "$pkg"
        if [ -n "$stages" ]; then
            seed_aclocal_m4
            installed_base | sed 's/$/.txz/' | tr -d "\r" | LC_ALL=C sort >"$WORK/.installed_stage"
            : >"$WORK/.install_fail"
            for st in $stages; do
                log pkg "$pkg 分阶段 $st"
                $TO docker exec "${PROXY_ENV[@]}" \
                    -e NUMJOBS="-j$JOBS" \
                    -e PKG_CONFIG_PATH=/usr/lib64/pkgconfig:/usr/share/pkgconfig:/usr/lib/pkgconfig \
                    -e TMP="/__sai/work/tmp/$pkg" \
                    -e OUTPUT="/__sai/out/packages" \
                    -e ARCH="$ARCH_OVERRIDE" -e BUILD=1 -e TAG= -e PKGTYPE=txz \
                    -e MAKEFLAGS="-j$JOBS" \
                    "$DOCKER_CID" /bin/bash -c "cd '/__sai/work/pkg/$pkg' && bash '$(basename "$sb")' '$st'" \
                    >>"$logf" 2>&1 &
                local dpid=$!
                if [ "$DO_INSTALL" = 1 ]; then
                    # 编好一个装一个：构建在后台跑，前台盯着 OUT
                    while kill -0 "$dpid" 2>/dev/null; do
                        install_new_artifacts "$logf"
                        sleep 2
                    done
                fi
                wait "$dpid"
                rc=$?
                for f in "$WORK"/tmp/"$pkg"/*.txz; do
                    [ -e "$f" ] && mv -f "$f" "$OUT/"
                done
                if [ "$DO_INSTALL" = 1 ]; then
                    install_new_artifacts "$logf"
                fi
                if [ -s "$WORK/.install_fail" ]; then
                    err "$pkg 阶段 $st 装包失败：$(head -3 "$WORK/.install_fail" | tr '\n' ' ')"
                    rc=5
                    break
                fi
                [ "$rc" = 0 ] || break
            done
        else
        $TO docker exec "${PROXY_ENV[@]}" \
            -e PKG_CONFIG_PATH=/usr/lib64/pkgconfig:/usr/share/pkgconfig:/usr/lib/pkgconfig \
            -e TMP="/__sai/work/tmp/$pkg" \
            -e OUTPUT="/__sai/out/packages" \
            -e ARCH="$ARCH_OVERRIDE" -e BUILD=1 -e TAG= -e PKGTYPE=txz \
            -e MAKEFLAGS="-j$JOBS" -e NUMJOBS="-j$JOBS" \
            "$DOCKER_CID" /bin/bash -c "cd '/__sai/work/pkg/$pkg' && exec bash '$(basename "$sb")'" \
            >>"$logf" 2>&1
        rc=$?
        fi
    elif [ "$DO_CHROOT" = 1 ]; then
        # 沙箱内看到的路径：宿主 ROOT 挂到 /__sai
        $TO env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
               HOME=/root TERM=dumb LANG=C \
               PKG_CONFIG_PATH=/usr/lib64/pkgconfig:/usr/share/pkgconfig:/usr/lib/pkgconfig \
               ${PROXY:+http_proxy=$PROXY https_proxy=$PROXY HTTP_PROXY=$PROXY HTTPS_PROXY=$PROXY no_proxy=$NO_PROXY_LIST} \
               TMP="/__sai/work/tmp/$pkg" \
               OUTPUT="/__sai/out/packages" \
               ARCH="$ARCH_OVERRIDE" BUILD=1 TAG="" PKGTYPE=txz \
               MAKEFLAGS="-j$JOBS" \
               chroot "$SYSROOT" /bin/bash -c "cd '/__sai/work/pkg/$pkg' && exec bash '$(basename "$sb")'" \
            >>"$logf" 2>&1
        rc=$?
    else
        (
            cd "$w" || exit 1
            export TMP="$WORK/tmp/$pkg"
            export OUTPUT="$OUT"
            export ARCH="$ARCH_OVERRIDE"
            export BUILD=1
            export TAG=""
            export PKGTYPE=txz
            export MAKEFLAGS="-j$JOBS"
            [ -n "$PROXY" ] && export http_proxy="$PROXY" https_proxy="$PROXY" \
                HTTP_PROXY="$PROXY" HTTPS_PROXY="$PROXY" no_proxy="$NO_PROXY_LIST"
            $TO bash "$(basename "$sb")"
        ) >>"$logf" 2>&1
        rc=$?
    fi
    # 超时：把容器里还在跑的编译进程清掉，避免污染下一个包
    if [ "$rc" = 124 ]; then
        [ "$DO_DOCKER" = 1 ] && docker exec "$DOCKER_CID" pkill -f "$(basename "$sb")" >/dev/null 2>&1
        err "超时 ${PKG_TIMEOUT}s，已终止：$pkg"
    fi

    if [ "$rc" -eq 0 ] && log_has_fatal "$logf"; then
        err "$pkg 返回 0 但日志有致命错误（子构建被吞）：$(grep -m1 -E 'configure: error:|No targets specified' "$logf" | cut -c1-90)"
        rc=4
    fi

    if [ "$rc" -eq 0 ]; then
        # 老式 SlackBuild 把包直接写进 $TMP，不认 $OUTPUT —— 统一收编
        for f in "$WORK"/tmp/"$pkg"/*.txz; do
            [ -e "$f" ] && mv -f "$f" "$OUT/"
        done
        rename_pkg_arch
        if [ "$DO_INSTALL" = 1 ] && { [ -n "${SYSROOT:-}" ] || [ "$DO_DOCKER" = 1 ]; }; then
            local np one
            np=$(comm -13 --nocheck-order "$WORK/.before" <(ls "$OUT" 2>/dev/null | LC_ALL=C sort) \
                 | sed "s/-$ARCH_OVERRIDE-/-$PKG_ARCH-/")
            if [ -z "$np" ]; then
                err "编译通过但没产出包：$pkg"; rc=3
            else
                for one in $np; do
                    if [ "$DO_DOCKER" = 1 ]; then
                        docker exec "$DOCKER_CID" /sbin/installpkg --terse "/__sai/out/packages/$one" >>"$logf" 2>&1 \
                            || { err "installpkg 失败：$one"; rc=2; }
                    elif [ "$DO_CHROOT" = 1 ]; then
                        chroot "$SYSROOT" /sbin/installpkg --terse "/__sai/out/packages/$one" >>"$logf" 2>&1 \
                            || { err "installpkg 失败：$one"; rc=2; }
                    else
                        installpkg --root "$SYSROOT" --terse "$OUT/$one" >>"$logf" 2>&1 \
                            || { err "installpkg 失败：$one"; rc=2; }
                    fi
                done
            fi
        fi
        # 记录本次产物：下一轮据此判断"真的装好了"还是"状态标 OK 但文件丢了"
        local produced
        produced=$(comm -13 --nocheck-order "$WORK/.before" <(ls "$OUT" 2>/dev/null | LC_ALL=C sort))
        if [ -z "$produced" ]; then
            produced=$(ls "$OUT" 2>/dev/null | grep -E "^${pkg}-[0-9]" || true)
        fi
        [ -n "$produced" ] && save_artifacts "$pkg" $produced
    fi
    printf '=== end rc=%s\n' "$rc" >>"$logf"
    # 失败时把"缺了什么"落进 out/deps.tsv，下一轮按这份清单补沙箱或调顺序
    [ "$rc" -ne 0 ] && extract_missing "$pkg" "$logf"
    if [ "$rc" -ne 0 ]; then
        tail -5 "$logf" | sed 's/^/    /' >&2
    fi
    return $rc
}

# ---------- 多轮编译 ----------
RC=0
if [ "$DEPS_ONLY" = 1 ]; then
    log deps "汇总依赖关系"
    python3 "$ROOT/tools/deps.py" --root "$ROOT"
    RC=$?
    log deps "完成 rc=$RC"
    exit $RC
fi
if ! command -v makepkg >/dev/null 2>&1; then
    log warn "本机没有 makepkg（不是 Slackware），包会在打包步骤失败；仅可用于流程验证"
fi

if [ "$DO_DOCKER" = 1 ]; then
    docker_prepare
    toolchain_upgrade
    trap docker_release EXIT INT TERM
elif [ "$DO_CHROOT" = 1 ]; then
    chroot_prepare
    trap chroot_release EXIT INT TERM
fi

log build "开始编译，组：$PKG_GROUPS，最多 $MAX_PASSES 轮，并发 -j$JOBS"

PASS=0
while [ "$PASS" -lt "$MAX_PASSES" ]; do
    PASS=$((PASS + 1))
    PROGRESS=0
    NEW_OK=0
    NEW_FAIL=0

    for g in $PKG_GROUPS; do
        [ -d "$SRC/$g" ] || continue
        for dir in "$SRC/$g"/*/; do
            [ -d "$dir" ] || continue
            pkg=$(basename "$dir")
            compgen -G "$dir*.SlackBuild" >/dev/null || continue
            [ -n "$ONLY_PKG" ] && [ "$pkg" != "$ONLY_PKG" ] && continue
            if [ "${ST[$pkg]:-}" = "OK" ] && artifacts_ok "$pkg"; then
                continue
            fi
            if [ "${ST[$pkg]:-}" = "OK" ]; then
                log warn "$pkg 状态 OK 但产物不完整，重编"
            fi

            if printf ' %s ' "$SKIP_PKGS" | grep -q " $pkg "; then
                mark_skip "$pkg"
                continue
            fi
            if build_one "$pkg" "$dir"; then
                ST["$pkg"]="OK"
                PROGRESS=1
                NEW_OK=$((NEW_OK + 1))
                log pkg "$g/$pkg OK"
            else
                local_rc=$?
                ST["$pkg"]="FAIL"
                NEW_FAIL=$((NEW_FAIL + 1))
                modular_missing "$pkg" "$dir" || true
                log pkg "$g/$pkg FAIL rc=$local_rc  见 log/pkg/$pkg.log"
            fi
        done
    done

    save_state
    log pass "第 $PASS 轮：新增成功 $NEW_OK，仍失败 $NEW_FAIL"
    res "pass-$PASS" "$([ $NEW_FAIL = 0 ] && echo OK || echo PART)" 0

    [ "$PROGRESS" = 0 ] && break
done

# ---------- 汇总 ----------
TOTAL=0
OKN=0
FAILN=0
for p in "${!ST[@]}"; do
    TOTAL=$((TOTAL + 1))
    [ "${ST[$p]}" = "OK" ] && OKN=$((OKN + 1)) || FAILN=$((FAILN + 1))
done

log build "结果：共 $TOTAL，成功 $OKN，失败 $FAILN"

{
    echo "# $(date '+%F %T')  成功 $OKN / 共 $TOTAL"
    for p in "${!ST[@]}"; do
        [ "${ST[$p]}" = "OK" ] || echo "$p  log/pkg/$p.log"
    done | sort
} >"$ROOT/out/FAILED.txt"

if [ "$FAILN" -gt 0 ]; then
    RC=20
    {
        echo
        echo "[产物]"
        find "$OUT" -name '*.txz' -printf '%s  %p\n' 2>/dev/null | sort -k2 | tail -50
    } >>"$ROOT/out/FAILED.txt"
fi

log report "out/FAILED.txt"
log build "结束，退出码 $RC"
exit $RC
