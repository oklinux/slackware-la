#!/usr/bin/env python3
"""汇总 Slackware 源码树的依赖关系，给下一轮编译定顺序。

输入：
  out/deps.tsv       包 <TAB> 类型 <TAB> 缺失依赖   （compile.sh 失败时自动写）
  out/packages/*.txz 产物包，用来抽 ELF 的 DT_NEEDED / DT_SONAME

输出：
  out/needed.tsv     包 <TAB> 需要的 soname
  out/provides.tsv   soname <TAB> 提供者包
  out/order.txt      按依赖层级排好的编译顺序
  out/deps-report.txt  缺失依赖聚合，按被需要次数排序

用法：tools/deps.py --root /root/sai-build
"""
import argparse
import os
import re
import struct
import sys
import tarfile
from collections import defaultdict

ELF_MAGIC = b"\x7fELF"
PT_LOAD, PT_DYNAMIC = 1, 2
DT_NEEDED, DT_STRTAB, DT_SONAME = 1, 5, 14


def parse_elf(data):
    """返回 (soname, [needed...])，不是 ELF 或解析失败返回 (None, [])。"""
    if len(data) < 64 or not data.startswith(ELF_MAGIC):
        return None, []
    if data[4] != 2 or data[5] != 1:  # 只处理 64 位小端（loongarch64）
        return None, []
    try:
        e_phoff = struct.unpack_from("<Q", data, 0x20)[0]
        e_phentsize = struct.unpack_from("<H", data, 0x36)[0]
        e_phnum = struct.unpack_from("<H", data, 0x38)[0]
    except struct.error:
        return None, []

    loads, dyn_off = [], None
    for i in range(e_phnum):
        base = e_phoff + i * e_phentsize
        try:
            p_type = struct.unpack_from("<I", data, base)[0]
            p_offset = struct.unpack_from("<Q", data, base + 0x08)[0]
            p_vaddr = struct.unpack_from("<Q", data, base + 0x10)[0]
            p_filesz = struct.unpack_from("<Q", data, base + 0x20)[0]
            p_memsz = struct.unpack_from("<Q", data, base + 0x28)[0]
        except struct.error:
            return None, []
        if p_type == PT_LOAD:
            loads.append((p_vaddr, p_offset, p_filesz))
        elif p_type == PT_DYNAMIC:
            dyn_off = p_offset
            dyn_sz = p_memsz
    if dyn_off is None:
        return None, []

    # 先扫一遍动态表，拿到 strtab 的虚地址
    strtab_vaddr = None
    entries = []
    n = dyn_sz // 16
    for i in range(n):
        base = dyn_off + i * 16
        try:
            tag, val = struct.unpack_from("<QQ", data, base)
        except struct.error:
            break
        if tag == 0:
            break
        entries.append((tag, val))
        if tag == DT_STRTAB:
            strtab_vaddr = val
    if strtab_vaddr is None:
        return None, []

    strtab_off = None
    for vaddr, offset, filesz in loads:
        if vaddr <= strtab_vaddr < vaddr + filesz:
            strtab_off = offset + (strtab_vaddr - vaddr)
            break
    if strtab_off is None:
        return None, []

    def cstr(off):
        end = data.find(b"\x00", off)
        if end < 0:
            return ""
        return data[off:end].decode("utf-8", "replace")

    soname, needed = None, []
    for tag, val in entries:
        if tag == DT_NEEDED:
            needed.append(cstr(strtab_off + val))
        elif tag == DT_SONAME:
            soname = cstr(strtab_off + val)
    return soname, needed


def pkg_name(filename):
    # bash-5.2.37-loong64-1.txz -> bash
    base = os.path.basename(filename)
    for suf in (".txz", ".tgz", ".tar.gz"):
        if base.endswith(suf):
            base = base[: -len(suf)]
            break
    return base.split("-")[0]


def scan_packages(pkgdir):
    """扫产物，返回 needed: pkg->set(soname)，provides: soname->set(pkg)。"""
    needed = defaultdict(set)
    provides = defaultdict(set)
    files = sorted(f for f in os.listdir(pkgdir) if f.endswith(".txz"))
    for i, f in enumerate(files, 1):
        pkg = pkg_name(f)
        path = os.path.join(pkgdir, f)
        try:
            with tarfile.open(path, "r:*") as tf:
                for m in tf:
                    if not m.isfile() or m.size > 80 << 20:
                        continue
                    if not (m.name.endswith(".so") or ".so." in m.name or "/lib/" in m.name
                            or "/bin/" in m.name or "/sbin/" in m.name or "/usr/libexec/" in m.name):
                        continue
                    fh = tf.extractfile(m)
                    if fh is None:
                        continue
                    data = fh.read()
                    soname, deps = parse_elf(data)
                    if soname:
                        provides[soname].add(pkg)
                    elif m.name.endswith(".so"):
                        provides[os.path.basename(m.name)].add(pkg)
                    for d in deps:
                        if d:
                            needed[pkg].add(d)
        except (tarfile.TarError, OSError) as e:
            print(f"warn: {f}: {e}", file=sys.stderr)
        if i % 100 == 0:
            print(f"  扫描 {i}/{len(files)}", file=sys.stderr)
    return needed, provides


MISSING_PATTERNS = [
    (re.compile(r"No package '([^']+)' found"), "pkgconfig"),
    (re.compile(r"Package '([^']+)', required by"), "pkgconfig"),
    (re.compile(r"cannot find -l(\S+)"), "lib"),
    (re.compile(r"fatal error: ([^ :]+\.h): No such file"), "header"),
    (re.compile(r"No module named '([^']+)'"), "python"),
    (re.compile(r"command not found: ([A-Za-z0-9_.+-]+)"), "prog"),
]


def backfill_from_logs(root):
    """新机制上线前的历史日志也要算进来，否则 deps.tsv 永远是空的。"""
    logdir = os.path.join(root, "log", "pkg")
    statedir = os.path.join(root, "out", ".state")
    failed = set()
    if os.path.exists(statedir):
        with open(statedir, encoding="utf-8", errors="replace") as fh:
            for line in fh:
                parts = line.split()
                if len(parts) >= 2 and parts[-1] == "FAIL":
                    failed.add(parts[0])
    if not os.path.isdir(logdir):
        return 0
    out = {}
    names = os.listdir(logdir)
    for name in names:
        pkg = name[:-4] if name.endswith(".log") else name
        if failed and pkg not in failed:
            continue
        path = os.path.join(logdir, name)
        try:
            size = os.path.getsize(path)
            with open(path, "rb") as fh:
                if size > 400_000:
                    fh.seek(-400_000, os.SEEK_END)
                text = fh.read().decode("utf-8", "replace")
        except OSError:
            continue
        found = set()
        for rx, kind in MISSING_PATTERNS:
            for m in rx.finditer(text):
                found.add((kind, m.group(1)))
        if "unshare failed" in text or "Operation not permitted" in text:
            found.add(("capability", "CAP_SYS_ADMIN"))
        found = {(k, d) for k, d in found if len(d) >= 3 and not d.endswith(':')}
        if found:
            out[pkg] = found
    if not out:
        return 0
    path = os.path.join(root, "out", "deps.tsv")
    merged = {}
    if os.path.exists(path):
        with open(path, encoding="utf-8", errors="replace") as fh:
            for line in fh:
                parts = line.rstrip("\n").split("\t")
                if len(parts) >= 3:
                    merged.setdefault(parts[0], set()).add((parts[1], parts[2]))
    for pkg, items in out.items():
        merged.setdefault(pkg, set()).update(items)
    with open(path, "w", encoding="utf-8") as fh:
        for pkg in sorted(merged):
            for kind, dep in sorted(merged[pkg]):
                fh.write(f"{pkg}\t{kind}\t{dep}\n")
    return len(out)


def load_deps(path):
    out = defaultdict(set)
    if not os.path.exists(path):
        return out
    with open(path, encoding="utf-8", errors="replace") as fh:
        for line in fh:
            parts = line.rstrip("\n").split("\t")
            if len(parts) >= 3 and parts[0]:
                out[parts[0]].add((parts[1], parts[2]))
    return out


def topo_levels(edges, nodes):
    """edges: pkg -> set(dep_pkg)。返回 pkg -> level（依赖为零的一层）。"""
    level = {}
    visiting = set()

    def visit(n):
        if n in level:
            return level[n]
        if n in visiting:  # 环，就地截断
            return 0
        visiting.add(n)
        lv = 0
        for d in edges.get(n, ()):
            if d in nodes:
                lv = max(lv, visit(d) + 1)
        visiting.discard(n)
        level[n] = lv
        return lv

    for n in nodes:
        visit(n)
    return level


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--root", default=".")
    args = ap.parse_args()
    root = os.path.abspath(args.root)
    outdir = os.path.join(root, "out")
    pkgdir = os.path.join(outdir, "packages")

    if not os.path.isdir(pkgdir):
        print(f"没有产物目录 {pkgdir}", file=sys.stderr)
        return 2

    print("扫产物 ELF ...", file=sys.stderr)
    needed, provides = scan_packages(pkgdir)

    n_back = backfill_from_logs(root)
    print(f"从历史失败日志回填 {n_back} 个包的缺失依赖", file=sys.stderr)

    with open(os.path.join(outdir, "needed.tsv"), "w", encoding="utf-8") as fh:
        for pkg in sorted(needed):
            for s in sorted(needed[pkg]):
                fh.write(f"{pkg}\t{s}\n")
    with open(os.path.join(outdir, "provides.tsv"), "w", encoding="utf-8") as fh:
        for s in sorted(provides):
            for pkg in sorted(provides[s]):
                fh.write(f"{s}\t{pkg}\n")

    missing = load_deps(os.path.join(outdir, "deps.tsv"))

    # soname -> 提供者包，用于把 ELF 依赖翻译成包依赖
    son2pkg = {s: sorted(v)[0] for s, v in provides.items()}
    edges = defaultdict(set)
    for pkg, deps in needed.items():
        for s in deps:
            provider = son2pkg.get(s)
            if provider and provider != pkg:
                edges[pkg].add(provider)

    # 缺失依赖按名字聚合，映射到可能提供它的包
    agg = defaultdict(lambda: {"count": 0, "pkgs": set(), "kind": set()})
    for pkg, items in missing.items():
        for kind, dep in items:
            key = dep
            a = agg[key]
            a["count"] += 1
            a["pkgs"].add(pkg)
            a["kind"].add(kind)

    allpkgs = set(needed) | {p for p in missing} | set(son2pkg.values())
    levels = topo_levels(edges, allpkgs)

    bylevel = defaultdict(list)
    for p, lv in levels.items():
        bylevel[lv].append(p)

    order_path = os.path.join(outdir, "order.txt")
    with open(order_path, "w", encoding="utf-8") as fh:
        fh.write("# 按 ELF 依赖层级排出的编译顺序（层内无先后）\n")
        fh.write("# 生成自 out/packages 的 DT_NEEDED，未包含 configure 期依赖\n\n")
        for lv in sorted(bylevel):
            fh.write(f"## level {lv}  （{len(bylevel[lv])} 个）\n")
            for p in sorted(bylevel[lv]):
                fh.write(p + "\n")
            fh.write("\n")

    rep_path = os.path.join(outdir, "deps-report.txt")
    with open(rep_path, "w", encoding="utf-8") as fh:
        fh.write(f"# 缺失依赖聚合，共 {len(agg)} 项，覆盖 {len(missing)} 个失败包\n\n")
        for dep, a in sorted(agg.items(), key=lambda kv: -kv[1]["count"]):
            kinds = ",".join(sorted(a["kind"]))
            fh.write(f"{a['count']:4d}  {dep:32s} [{kinds}]  <- {', '.join(sorted(a['pkgs'])[:6])}\n")

    print(f"产物 {len(needed)} 个包，SONAME {len(provides)} 个，依赖边 {sum(len(v) for v in edges.values())}")
    print(f"缺失依赖 {len(agg)} 项，涉及 {len(missing)} 个失败包")
    print(f"写出：out/needed.tsv  out/provides.tsv  out/order.txt  out/deps-report.txt")
    print("\n缺失最多的 15 项：")
    for dep, a in sorted(agg.items(), key=lambda kv: -kv[1]["count"])[:15]:
        print(f"  {a['count']:4d}  {dep}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
