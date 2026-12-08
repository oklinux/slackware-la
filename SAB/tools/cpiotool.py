#!/usr/bin/env python3
"""cpio newc 工具，供没有 cpio 的构建机使用。

  python3 cpiotool.py pack <目录>    > out.cpio
  python3 cpiotool.py extract <目录> < in.cpio
  python3 cpiotool.py list           < in.cpio
  python3 cpiotool.py cat <路径>     < in.cpio

extract 在非 root 下建不出设备节点，会把清单写进 <目录>/.sai-devmaps，
pack 时再按该文件还原，避免 /dev 下的 console、null 之类条目丢失。
"""
import os
import stat
import sys

DEVMAP = ".sai-devmaps"


def _pad4(n):
    return (n + 3) & ~3


def iter_entries(f):
    f = f if hasattr(f, "read") else open(f, "rb")
    while True:
        hdr = f.read(110)
        if len(hdr) < 110 or hdr[:6] not in (b"070701", b"070702"):
            return
        v = [int(hdr[6 + i * 8:14 + i * 8], 16) for i in range(13)]
        ino, mode, uid, gid, nlink, mtime, filesize, dmaj, dmin, rmaj, rmin, namesize, _ = v
        name = f.read(namesize).rstrip(b"\0").decode("utf-8", "replace")
        # 头固定 110 字节，不是 4 的倍数，名字段按 110+namesize 一起对齐
        pad = _pad4(110 + namesize) - (110 + namesize)
        if pad:
            f.read(pad)
        data = f.read(filesize)
        pad = _pad4(filesize) - filesize
        if pad:
            f.read(pad)
        if name == "TRAILER!!!":
            return
        yield dict(name=name, mode=mode, uid=uid, gid=gid, nlink=nlink, mtime=mtime,
                   size=filesize, data=data, rdev=(rmaj, rmin))


def _hdr(mode, uid, gid, mtime, size, namesize, rdev=(0, 0), ino=1):
    fields = [ino, mode, uid, gid, 1, mtime, size, 0, 0, rdev[0], rdev[1], namesize, 0]
    return b"070701" + b"".join(b"%08X" % (x & 0xFFFFFFFF) for x in fields)


def _emit(out, mode, uid, gid, mtime, name, data=b"", rdev=(0, 0), ino=1):
    nb = name.encode() + b"\0"
    out.write(_hdr(mode, uid, gid, mtime, len(data), len(nb), rdev, ino))
    out.write(nb)
    out.write(b"\0" * (_pad4(110 + len(nb)) - 110 - len(nb)))
    out.write(data)
    out.write(b"\0" * (_pad4(len(data)) - len(data)))


def pack(root):
    root = os.path.abspath(root)
    out = sys.stdout.buffer

    entries = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames.sort()
        filenames.sort()
        rel = os.path.relpath(dirpath, root)
        if rel != ".":
            entries.append(rel)
        for n in filenames:
            entries.append(n if rel == "." else os.path.join(rel, n))
    entries = [e for e in entries if os.path.basename(e) != DEVMAP]
    entries.sort(key=lambda p: (0 if os.path.isdir(os.path.join(root, p)) else 1, p))

    ino = 1
    for rel in entries:
        full = os.path.join(root, rel)
        st = os.lstat(full)
        if stat.S_ISLNK(st.st_mode):
            data = os.readlink(full).encode()
            rdev = (0, 0)
        elif stat.S_ISREG(st.st_mode):
            with open(full, "rb") as f:
                data = f.read()
            rdev = (0, 0)
        else:
            data = b""
            rdev = (0, 0)
        _emit(out, st.st_mode, st.st_uid, st.st_gid, int(st.st_mtime), rel, data, rdev, ino)
        ino += 1

    # 还原无法在非 root 下创建的设备节点
    dm = os.path.join(root, DEVMAP)
    if os.path.exists(dm):
        with open(dm) as f:
            for line in f:
                parts = line.split()
                if len(parts) != 4:
                    continue
                name, maj, mi, kind = parts
                mode = (stat.S_IFCHR if kind == "c" else stat.S_IFBLK) | 0o600
                _emit(out, mode, 0, 0, 0, name.lstrip("./"), b"", (int(maj), int(mi)), ino)
                ino += 1

    _emit(out, 0, 0, 0, 0, "TRAILER!!!", b"")
    out.flush()


def extract(root):
    root = os.path.abspath(root)
    os.makedirs(root, exist_ok=True)
    devmap = []
    count = 0
    for e in iter_entries(sys.stdin.buffer):
        name = e["name"].lstrip("./")
        if not name:
            continue
        path = os.path.join(root, name)
        mode = e["mode"]
        count += 1
        try:
            if stat.S_ISDIR(mode):
                os.makedirs(path, exist_ok=True)
            elif stat.S_ISLNK(mode):
                os.makedirs(os.path.dirname(path), exist_ok=True)
                if os.path.lexists(path):
                    os.remove(path)
                os.symlink(e["data"].decode(), path)
            elif stat.S_ISREG(mode):
                os.makedirs(os.path.dirname(path), exist_ok=True)
                with open(path, "wb") as f:
                    f.write(e["data"])
                os.chmod(path, mode & 0o7777)
                os.utime(path, (e["mtime"], e["mtime"]))
            elif stat.S_ISCHR(mode) or stat.S_ISBLK(mode):
                os.makedirs(os.path.dirname(path), exist_ok=True)
                try:
                    os.mknod(path, mode, os.makedev(*e["rdev"]))
                except (PermissionError, OSError):
                    kind = "c" if stat.S_ISCHR(mode) else "b"
                    devmap.append("%s %d %d %s" % (name, e["rdev"][0], e["rdev"][1], kind))
            elif stat.S_ISFIFO(mode):
                os.makedirs(os.path.dirname(path), exist_ok=True)
                try:
                    os.mkfifo(path)
                except OSError:
                    pass
        except Exception as exc:  # 单个条目失败不该中断整包
            print("warn: %s %s" % (name, exc), file=sys.stderr)

    if devmap:
        with open(os.path.join(root, DEVMAP), "w") as f:
            f.write("\n".join(devmap) + "\n")
    print("extracted %d entries, devmap %d" % (count, len(devmap)), file=sys.stderr)
    return 0


def main():
    if len(sys.argv) < 2:
        print(__doc__)
        return 2
    cmd = sys.argv[1]
    if cmd == "pack" and len(sys.argv) > 2:
        pack(sys.argv[2])
    elif cmd == "extract" and len(sys.argv) > 2:
        return extract(sys.argv[2])
    elif cmd == "list":
        for e in iter_entries(sys.stdin.buffer):
            m = e["mode"]
            kind = "d" if stat.S_ISDIR(m) else ("l" if stat.S_ISLNK(m) else ("c" if stat.S_ISCHR(m) else ("b" if stat.S_ISBLK(m) else "-")))
            print("%s %8d %s" % (kind, e["size"], e["name"].lstrip("./")))
    elif cmd == "cat" and len(sys.argv) > 2:
        want = sys.argv[2].lstrip("./")
        for e in iter_entries(sys.stdin.buffer):
            if e["name"].lstrip("./") == want:
                sys.stdout.buffer.write(e["data"])
                return 0
        return 1
    else:
        print(__doc__)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
