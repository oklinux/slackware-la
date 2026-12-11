package main

import (
	"bufio"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// 依赖库：包 <-> 依赖 <-> 构建顺序，全部落在 out/deps.db（SQLite，纯 Go 驱动）
type Dep struct {
	Src    string // 依赖方包
	Kind   string // pkgconfig / lib / header / python / prog / capability / requires / soname
	Target string // 依赖项
}

type PkgRow struct {
	Name      string
	Group     string
	Status    string
	Artifacts []string
}

type DepDB struct {
	db *sql.DB
	// 依赖名 → 包名 的别名表（patch/dep-map.txt），
	// 专治 mbim-glib→libmbim 这种“库给的 .pc 名和包名不一样”的情况
	Alias map[string]string
}

func openDepDB(path string) (*DepDB, error) {
	mkdirp(filepath.Dir(path))
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite 并发写弱，与 bbs-go 同样的取舍
	d := &DepDB{db: db, Alias: map[string]string{}}
	if err := d.migrate(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *DepDB) Close() { d.db.Close() }

func (d *DepDB) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS package (
			name TEXT PRIMARY KEY,
			grp TEXT DEFAULT '',
			status TEXT DEFAULT '',
			artifacts TEXT DEFAULT '',
			built_at TEXT DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS dependency (
			src TEXT NOT NULL,
			kind TEXT NOT NULL,
			target TEXT NOT NULL,
			provider TEXT DEFAULT '',
			first_seen TEXT DEFAULT '',
			last_seen TEXT DEFAULT '',
			PRIMARY KEY (src, kind, target)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_dep_target ON dependency(target)`,
		`CREATE TABLE IF NOT EXISTS build_order (
			name TEXT PRIMARY KEY,
			seq INTEGER NOT NULL,
			indegree INTEGER NOT NULL,
			computed_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT)`,
	}
	for _, s := range stmts {
		if _, err := d.db.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

func (d *DepDB) UpsertPackage(name, grp, status string, artifacts []string) error {
	_, err := d.db.Exec(`INSERT INTO package(name,grp,status,artifacts,built_at)
		VALUES(?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET grp=excluded.grp, status=excluded.status,
			artifacts=excluded.artifacts, built_at=excluded.built_at`,
		name, grp, status, strings.Join(artifacts, "\n"), time.Now().Format(time.RFC3339))
	return err
}

func (d *DepDB) AddDeps(deps []Dep) error {
	if len(deps) == 0 {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Format(time.RFC3339)
	for _, dp := range deps {
		if dp.Src == "" || dp.Target == "" || dp.Kind == "" {
			continue
		}
		_, err := tx.Exec(`INSERT INTO dependency(src,kind,target,first_seen,last_seen)
			VALUES(?,?,?,?,?)
			ON CONFLICT(src,kind,target) DO UPDATE SET last_seen=excluded.last_seen`,
			dp.Src, dp.Kind, dp.Target, now, now)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DepDB) Packages() ([]PkgRow, error) {
	rows, err := d.db.Query(`SELECT name, COALESCE(grp,''), COALESCE(status,''), COALESCE(artifacts,'') FROM package ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PkgRow
	for rows.Next() {
		var p PkgRow
		var arts string
		if err := rows.Scan(&p.Name, &p.Group, &p.Status, &arts); err != nil {
			return nil, err
		}
		if arts != "" {
			p.Artifacts = strings.Split(arts, "\n")
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---------- 依赖抽取 ----------

var (
	reNoPkg       = regexp.MustCompile(`No package '([^']+)' found`)
	reReqBy       = regexp.MustCompile(`Package '([^']+)', required by`)
	reLinkLib     = regexp.MustCompile(`cannot find -l([^ \t]+)`)
	reHeader      = regexp.MustCompile(`fatal error: ([^ :]+): No such file`)
	rePyModule    = regexp.MustCompile(`ModuleNotFoundError: No module named '([^']+)'`)
	reProg        = regexp.MustCompile(`command not found: ([A-Za-z0-9_.+-]+)`)
	// 反过来的语序：gtkdocize: command not found
	reProgAlt = regexp.MustCompile(`(?m)^([A-Za-z0-9_.+-]+): command not found$`)
	// configure 直说缺哪个包：libgpg-error is needed.
	reConfigNeed = regexp.MustCompile(`configure: error: ([A-Za-z0-9_.+-]+) is (?:needed|required)`)
	// 带版本门槛的说法：Leptonica 1.80 or higher is required
	reVersionNeed = regexp.MustCompile(`([A-Za-z][A-Za-z0-9_.+-]*) (?:version )?[0-9][0-9.]* or (?:higher|newer) is required`)
	reUnshare     = regexp.MustCompile(`unshare: unshare failed`)
	reDepNotFound = regexp.MustCompile(`Dependency ([A-Za-z0-9_.+-]+) (?:for host machine )?found: NO`)
	// meson 的两种新说法
	reMesonMissing = regexp.MustCompile(`Dependency "([^"]+)" not found`)
	reMesonLookup  = regexp.MustCompile(`Dependency lookup for ([A-Za-z0-9_.+-]+) with method`)
	// autoconf 的 PKG_CHECK_MODULES 失败
	rePkgReqNotMet = regexp.MustCompile(`Package requirements \(([A-Za-z0-9_.+-]+)`)
	// 构建期工具自己起不来：cmake 缺 libarchive.so.13 之类，报的是一行 loader 错误
	reShLibLoad  = regexp.MustCompile(`error while loading shared libraries: ([^ :]+): cannot open shared object file`)
	reSLRequires = regexp.MustCompile(`(?m)^REQUIRES="([^"]*)"`)
	reLinkFlag   = regexp.MustCompile(`(?:\s|^)-l([A-Za-z0-9_.+-]+)`)
	reTrailNum   = regexp.MustCompile(`-\d+$`)
	reTrailVer   = regexp.MustCompile(`\.\d+$`)
	reTxzName    = regexp.MustCompile(`^(.+)-[^-]+-[^-]+\.txz$`)
)

// 与 compile.sh 的 extract_missing 同一套形态，另补 meson 的 Dependency found: NO
func extractMissing(pkg, logf string) []Dep {
	b, err := os.ReadFile(logf)
	if err != nil {
		return nil
	}
	s := string(b)
	seen := map[string]bool{}
	var out []Dep
	add := func(kind, target string) {
		// 报错文本常带尾随冒号/逗号，如 "Package requirements (vga:"，剪掉再解析
		target = strings.TrimRight(strings.TrimSpace(target), ":,;")
		if target == "" {
			return
		}
		k := kind + "\x00" + target
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, Dep{Src: pkg, Kind: kind, Target: target})
	}
	for _, m := range reNoPkg.FindAllStringSubmatch(s, -1) {
		add("pkgconfig", m[1])
	}
	for _, m := range reReqBy.FindAllStringSubmatch(s, -1) {
		add("pkgconfig", m[1])
	}
	for _, m := range reLinkLib.FindAllStringSubmatch(s, -1) {
		add("lib", m[1])
	}
	for _, m := range reHeader.FindAllStringSubmatch(s, -1) {
		add("header", m[1])
	}
	for _, m := range rePyModule.FindAllStringSubmatch(s, -1) {
		add("python", m[1])
	}
	for _, m := range reProg.FindAllStringSubmatch(s, -1) {
		add("prog", m[1])
	}
	for _, m := range reProgAlt.FindAllStringSubmatch(s, -1) {
		add("prog", m[1])
	}
	for _, m := range reConfigNeed.FindAllStringSubmatch(s, -1) {
		add("pkg", m[1])
	}
	for _, m := range reVersionNeed.FindAllStringSubmatch(s, -1) {
		// 报错里常写项目名（Leptonica），包名是小写（leptonica）
		add("pkg", strings.ToLower(m[1]))
	}
	if reUnshare.MatchString(s) {
		add("capability", "CAP_SYS_ADMIN")
	}
	for _, m := range reDepNotFound.FindAllStringSubmatch(s, -1) {
		add("pkgconfig", m[1])
	}
	for _, m := range reMesonMissing.FindAllStringSubmatch(s, -1) {
		add("pkgconfig", m[1])
	}
	for _, m := range reMesonLookup.FindAllStringSubmatch(s, -1) {
		add("pkgconfig", m[1])
	}
	for _, m := range rePkgReqNotMet.FindAllStringSubmatch(s, -1) {
		add("pkgconfig", m[1])
	}
	for _, m := range reShLibLoad.FindAllStringSubmatch(s, -1) {
		add("soname", m[1])
	}
	return out
}

// 成功包也要采：从构建日志的链接参数里抽 -lxxx，作为构建期依赖
// 基础运行时（c/m/dl/pthread…）由 baseSoname 同款规则排除
func extractLinkLibs(pkg, logf string) []Dep {
	b, err := os.ReadFile(logf)
	if err != nil {
		return nil
	}
	skip := map[string]bool{
		"c": true, "m": true, "dl": true, "pthread": true, "rt": true, "util": true,
		"gcc": true, "gcc_s": true, "stdc++": true, "resolv": true, "nsl": true,
		"atomic": true, "mvec": true, "supc++": true,
	}
	seen := map[string]bool{}
	var out []Dep
	for _, m := range reLinkFlag.FindAllStringSubmatch(string(b), -1) {
		name := m[1]
		if skip[name] || len(name) < 2 || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, Dep{Src: pkg, Kind: "link", Target: name})
	}
	return out
}

// SlackBuild 里的 REQUIRES="a b c"
func extractRequires(pkg, sbPath string) []Dep {
	b, err := os.ReadFile(sbPath)
	if err != nil {
		return nil
	}
	m := reSLRequires.FindSubmatch(b)
	if m == nil {
		return nil
	}
	var out []Dep
	for _, t := range strings.Fields(string(m[1])) {
		out = append(out, Dep{Src: pkg, Kind: "requires", Target: t})
	}
	return out
}

// ---------- 依赖 → 本地包解析 ----------

// 基础运行时：每个包都依赖，入树没有意义，直接排除
func baseSoname(name string) bool {
	for _, p := range []string{
		"libc.so", "libm.so", "libdl.so", "libpthread.so", "librt.so",
		"libgcc_s.so", "libstdc++.so", "ld-linux", "libresolv.so",
		"libnsl.so", "libutil.so", "libmvec.so", "libatomic.so",
	} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// SONAME 与包名对不上的常见项：可维护的别名，允许 out/soname-alias.tsv 追加覆盖
// key 是 normalize() 之后的形式：libgobject-2.0.so.0 -> gobject2
var sonameAlias = map[string]string{
	"z": "zlib", "crypto": "openssl", "ssl": "openssl",
	"tinfo": "ncurses", "ncursesw": "ncurses", "ncurses": "ncurses",
	"gobject2": "glib2", "gio2": "glib2", "gmodule2": "glib2", "glib20": "glib2",
	"crypt": "libxcrypt", "pcre28": "pcre2", "ffi": "libffi",
	"uuid": "libuuid", "lzma": "xz", "bz2": "bzip2",
	"jpeg": "libjpeg-turbo", "jpeg8": "libjpeg-turbo",
	"png": "libpng", "png16": "libpng",
	"sqlite3": "sqlite", "bz2_": "bzip2",
}

// pkg-config 名、库名、头文件名和 Slackware 包名不是一一对应，
// 用一组可核查的规则落到最可能的包：完全同名 → 去 lib 前缀 → 去 -dev 后缀 → 前缀匹配唯一
func normalize(s string) string {
	s = strings.ToLower(s)
	// SONAME：libdbus-glib-1.so.2 -> dbus-glib
	if i := strings.Index(s, ".so"); i > 0 {
		s = s[:i]
	}
	s = strings.TrimSuffix(s, ".h")
	s = strings.TrimPrefix(s, "lib")
	s = reTrailNum.ReplaceAllString(s, "")
	s = reTrailVer.ReplaceAllString(s, "")
	s = strings.TrimPrefix(s, "lib")
	s = strings.ReplaceAll(s, "_", "")
	s = strings.ReplaceAll(s, "-", "")
	return s
}

// resolveName 把一个依赖名落到最可能的本地包：别名表 → 同名 → normalize 唯一 → 多候选取最短
// src 是依赖方自己，不能解析成自己（自引用会让拓扑排序成环）
func resolveName(target, src string, byName map[string]string, byNorm map[string][]string) string {
	low := strings.ToLower(target)
	if alias, ok := sonameAlias[normalize(target)]; ok {
		if v, ok := byName[alias]; ok && v != src {
			return v
		}
	}
	if v, ok := byName[low]; ok && v != src {
		return v
	}
	cands := byNorm[normalize(target)]
	if len(cands) == 1 && cands[0] != src {
		return cands[0]
	}
	if len(cands) > 1 {
		best := cands[0]
		for _, cand := range cands[1:] {
			if len(cand) < len(best) {
				best = cand
			}
		}
		if best != src {
			return best
		}
	}
	return ""
}

// ProviderFor 把一个缺失依赖名解析成本地包名，供“报错先找依赖”用
func (d *DepDB) ProviderFor(target, src string) (string, error) {
	if d.Alias != nil {
		if to, ok := d.Alias[strings.ToLower(target)]; ok {
			return to, nil
		}
	}
	pkgs, err := d.Packages()
	if err != nil {
		return "", err
	}
	byName := map[string]string{}
	byNorm := map[string][]string{}
	for _, p := range pkgs {
		byName[strings.ToLower(p.Name)] = p.Name
		byNorm[normalize(p.Name)] = append(byNorm[normalize(p.Name)], p.Name)
	}
	return resolveName(target, src, byName, byNorm), nil
}

func (d *DepDB) Resolve() (resolved, total int, err error) {
	pkgs, err := d.Packages()
	if err != nil {
		return 0, 0, err
	}
	byName := map[string]string{}
	byNorm := map[string][]string{}
	for _, p := range pkgs {
		byName[strings.ToLower(p.Name)] = p.Name
		n := normalize(p.Name)
		byNorm[n] = append(byNorm[n], p.Name)
	}
	rows, err := d.db.Query(`SELECT src, kind, target FROM dependency`)
	if err != nil {
		return 0, 0, err
	}
	type pair struct{ src, kind, target string }
	var all []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.src, &p.kind, &p.target); err != nil {
			rows.Close()
			return 0, 0, err
		}
		all = append(all, p)
	}
	rows.Close()

	tx, err := d.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	for _, p := range all {
		total++
		prov := ""
		low := strings.ToLower(p.target)
		if alias, ok := sonameAlias[normalize(p.target)]; ok {
			if v, ok := byName[alias]; ok && v != p.src {
				prov = v
			}
		}
		if prov == "" {
			if v, ok := byName[low]; ok && v != p.src {
				prov = v
			} else {
				cands := byNorm[normalize(p.target)]
				if len(cands) == 1 && cands[0] != p.src {
					prov = cands[0]
				} else if len(cands) > 1 {
					// 多个候选时取名字最短的（libXrender 优于 libXrender-devel 之类）
					best := cands[0]
					for _, cand := range cands[1:] {
						if len(cand) < len(best) {
							best = cand
						}
					}
					if best != p.src {
						prov = best
					}
				}
			}
		}
		if prov != "" {
			resolved++
		}
		if _, err := tx.Exec(`UPDATE dependency SET provider=? WHERE src=? AND kind=? AND target=?`,
			prov, p.src, p.kind, p.target); err != nil {
			return 0, 0, err
		}
	}
	return resolved, total, tx.Commit()
}

// ---------- 拓扑排序 ----------

// Kahn：先出无依赖的，再逐层推进；剩下的成环，按名字排序追加并记录环大小
func (d *DepDB) RebuildOrder() (order []string, cycle int, err error) {
	pkgs, err := d.Packages()
	if err != nil {
		return nil, 0, err
	}
	exists := map[string]bool{}
	for _, p := range pkgs {
		exists[p.Name] = true
	}
	// 只让高置信度边参与拓扑：link 是链接期扫描，互相依赖多、噪音大，只做记录
	rows, err := d.db.Query(`SELECT src, provider FROM dependency
		WHERE provider<>'' AND kind IN ('soname','pkgconfig','requires','lib')`)
	if err != nil {
		return nil, 0, err
	}
	deps := map[string]map[string]bool{} // pkg -> 它依赖的包
	indeg := map[string]int{}            // 被依赖计数
	for _, p := range pkgs {
		deps[p.Name] = map[string]bool{}
		indeg[p.Name] = 0
	}
	for rows.Next() {
		var src, prov string
		if err := rows.Scan(&src, &prov); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if !exists[src] || !exists[prov] || src == prov {
			continue
		}
		if deps[src][prov] {
			continue
		}
		deps[src][prov] = true
		indeg[prov]++
	}
	rows.Close()

	// 拓扑：outdeg = 该包还依赖多少个包；先出 outdeg=0（无依赖的基础包），
	// 弹出后递减所有依赖它的包。用反查表 rev。
	rev := map[string][]string{}
	outdeg := map[string]int{}
	for n, set := range deps {
		outdeg[n] = len(set)
		for p := range set {
			rev[p] = append(rev[p], n)
		}
	}
	ready := []string{}
	for n, d := range outdeg {
		if d == 0 {
			ready = append(ready, n)
		}
	}
	sortByReach := func() {
		sort.Slice(ready, func(i, j int) bool {
			li, lj := len(rev[ready[i]]), len(rev[ready[j]])
			if li != lj {
				return li > lj
			}
			return ready[i] < ready[j]
		})
	}
	sortByReach()
	done := map[string]bool{}
	order = make([]string, 0, len(exists))
	for len(ready) > 0 {
		n := ready[0]
		ready = ready[1:]
		if done[n] {
			continue
		}
		done[n] = true
		order = append(order, n)
		for _, p := range rev[n] {
			if done[p] {
				continue
			}
			outdeg[p]--
			if outdeg[p] <= 0 {
				ready = append(ready, p)
				sortByReach()
			}
		}
	}
	// 环：剩下的全部排出，确保不漏包
	var rest []string
	for n := range exists {
		if !done[n] {
			rest = append(rest, n)
		}
	}
	sort.Strings(rest)
	cycle = len(rest)
	order = append(order, rest...)

	now := time.Now().Format(time.RFC3339)
	tx, err := d.db.Begin()
	if err != nil {
		return nil, cycle, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM build_order`); err != nil {
		return nil, cycle, err
	}
	for i, n := range order {
		deg := 0
		for p := range deps[n] {
			if exists[p] {
				deg++
			}
		}
		_ = deg
		if _, err := tx.Exec(`INSERT INTO build_order(name,seq,indegree,computed_at) VALUES(?,?,?,?)`,
			n, i+1, deg, now); err != nil {
			return nil, cycle, err
		}
	}
	if _, err := tx.Exec(`INSERT INTO meta(k,v) VALUES('order_computed_at',?)
		ON CONFLICT(k) DO UPDATE SET v=excluded.v`, now); err != nil {
		return nil, cycle, err
	}
	return order, cycle, tx.Commit()
}

func (d *DepDB) OrderFromDB() ([]string, error) {
	rows, err := d.db.Query(`SELECT name FROM build_order ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// 把 bash 版留下的历史数据导进 SQLite：.state 的包状态 + deps.tsv 的依赖边
func (d *DepDB) ImportLegacy(root string) (pkgs, deps int, err error) {
	if b, e := os.ReadFile(filepath.Join(root, "out", ".state")); e == nil {
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(strings.TrimSpace(line))
			if len(f) < 2 {
				continue
			}
			if err := d.UpsertPackage(f[0], "", f[1], nil); err != nil {
				return pkgs, deps, err
			}
			pkgs++
		}
	}
	if b, e := os.ReadFile(filepath.Join(root, "out", "deps.tsv")); e == nil {
		var batch []Dep
		for _, line := range strings.Split(string(b), "\n") {
			cols := strings.Split(strings.TrimSpace(line), "\t")
			if len(cols) < 3 {
				continue
			}
			kind := strings.TrimSpace(cols[1])
			target := strings.TrimSpace(cols[2])
			if i := strings.Index(target, " -> "); i > 0 {
				target = target[:i]
			}
			if kind == "soname" && baseSoname(target) {
				continue
			}
			batch = append(batch, Dep{Src: strings.TrimSpace(cols[0]), Kind: kind, Target: target})
		}
		if e := d.AddDeps(batch); e != nil {
			return pkgs, deps, e
		}
		deps = len(batch)
	}
	// needed.tsv：包 -> 它需要的 SONAME（由 tools/deps.py 从产物里扫出来）
	filtered := 0
	if b, e := os.ReadFile(filepath.Join(root, "out", "needed.tsv")); e == nil {
		d.db.Exec(`DELETE FROM dependency WHERE kind='soname'`)
		var batch []Dep
		for _, line := range strings.Split(string(b), "\n") {
			cols := strings.Split(strings.TrimSpace(line), "\t")
			if len(cols) < 2 || cols[0] == "" || cols[1] == "" {
				continue
			}
			src, tgt := strings.TrimSpace(cols[0]), strings.TrimSpace(cols[1])
			if src == "" || tgt == "" {
				continue
			}
			if baseSoname(tgt) {
				filtered++
				continue
			}
			batch = append(batch, Dep{Src: src, Kind: "soname", Target: tgt})
		}
		if e := d.AddDeps(batch); e != nil {
			return pkgs, deps, e
		}
		deps += len(batch)
		fmt.Printf("soname 入库 %d 条，基础运行时过滤 %d 条\n", len(batch), filtered)
	}
	// 已产出的 txz 全部登记成包：x11 这类多产物包的子包（libX11/libXrender…）
	// 不在 .state 里，只有从文件名反推才能进树
	if ents, e := os.ReadDir(filepath.Join(root, "out", "packages")); e == nil {
		for _, ent := range ents {
			name := ent.Name()
			if !strings.HasSuffix(name, ".txz") {
				continue
			}
			if m := reTxzName.FindStringSubmatch(name); m != nil {
				parts := strings.Split(m[1], "-")
				if len(parts) >= 2 {
					d.upsertIfMissing(strings.Join(parts[:len(parts)-1], "-"), "")
					pkgs++
				}
			}
		}
	}
	// .artifacts：x11 这类多产物包的子包（libX11/libXrender…）也要进包表，
	// 否则 pkgconfig 依赖永远解析不到它们
	if ents, e := os.ReadDir(filepath.Join(root, "out", ".artifacts")); e == nil {
		for _, ent := range ents {
			if ent.IsDir() {
				continue
			}
			b, e := os.ReadFile(filepath.Join(root, "out", ".artifacts", ent.Name()))
			if e != nil {
				continue
			}
			for _, line := range strings.Split(string(b), "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				if m := reTxzName.FindStringSubmatch(line); m != nil {
					base := m[1]
					parts := strings.Split(base, "-")
					if len(parts) >= 2 {
						name := strings.Join(parts[:len(parts)-1], "-")
						d.upsertIfMissing(name, ent.Name())
						pkgs++
					}
				}
			}
		}
	}
	return
}

func (d *DepDB) upsertIfMissing(name, grp string) {
	d.db.Exec(`INSERT INTO package(name,grp,status,artifacts,built_at) VALUES(?,?,?,?,?)
		ON CONFLICT(name) DO NOTHING`, name, grp, "OK", "", time.Now().Format(time.RFC3339))
}

// 依赖树覆盖率：有 provider 的边 / 全部边
func (d *DepDB) Coverage() (resolved, total int) {
	d.db.QueryRow(`SELECT COUNT(*) FROM dependency WHERE provider<>''`).Scan(&resolved)
	d.db.QueryRow(`SELECT COUNT(*) FROM dependency`).Scan(&total)
	return
}

// 有已解析依赖的包数：判断依赖树是否足以指导排序，比全边解析率更贴近实际
func (d *DepDB) PackagesWithDeps() int {
	var n int
	d.db.QueryRow(`SELECT COUNT(DISTINCT src) FROM dependency WHERE provider<>''`).Scan(&n)
	return n
}

func (d *DepDB) PrintStats() {
	var np, nd, no int
	d.db.QueryRow(`SELECT COUNT(*) FROM package`).Scan(&np)
	d.db.QueryRow(`SELECT COUNT(*) FROM dependency`).Scan(&nd)
	d.db.QueryRow(`SELECT COUNT(*) FROM build_order`).Scan(&no)
	r, t := d.Coverage()
	fmt.Printf("包 %d 个，依赖边 %d 条（已解析 %d，未解析 %d），构建序 %d 条\n", np, t, r, t-r, no)
	rows, _ := d.db.Query(`SELECT kind, COUNT(*) FROM dependency GROUP BY kind ORDER BY 2 DESC`)
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
			var k string
			var c int
			rows.Scan(&k, &c)
			fmt.Printf("  %-12s %d\n", k, c)
		}
	}
}

// 把依赖库落成人类可读的 TSV，兼容旧的 out/deps.tsv 用法
func (d *DepDB) ExportTSV(path string) error {
	rows, err := d.db.Query(`SELECT src, kind, target, provider FROM dependency ORDER BY src, kind, target`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var s, k, t, p string
		if err := rows.Scan(&s, &k, &t, &p); err != nil {
			return err
		}
		tag := t
		if p != "" {
			tag = t + " -> " + p
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\n", s, k, tag)
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// 读 patch/dep-map.txt：每行 “依赖名 包名”，# 开头是注释。
// 用法：库的 pkgconfig 名和 Slackware 包名不一致时（mbim-glib → libmbim）在这里补。
func (d *DepDB) LoadAlias(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		d.Alias[strings.ToLower(f[0])] = f[1]
	}
	return sc.Err()
}
