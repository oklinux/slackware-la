package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const usage = `SAB —— Slackware Auto Builder（loongarch64 全量编译）

  ./sab                     全量编译（多轮，按依赖树排序）
  ./sab --sync              只同步源码树
  ./sab --list              列出将编译的包
  ./sab --group a           只编某个组
  ./sab --add bash,less     补编：只编指定包（连同它们缺的依赖），不看旧状态，单轮退出
  ./sab --only bash         同 --add（旧名字）
  ./sab --install           编完即装（默认只编不装，别的包缺时才按需装）
  ./sab --chroot            在 SYSROOT 里编
  ./sab --docker            在 Docker 容器里编
  ./sab --chreboot          chroot 换根自举（自建 rootfs，不用 docker）
  ./sab --clean [root|pkgs|all]  安全删除 rootfs/产物（先卸绑定再删，默认 all）
  ./sab --reset             清空状态与产物
  ./sab --kernel             陈华才 linux-loongson 内核 + 旧世界补丁 → Slackware 包并入库
                            --kernel-src DIR 用已有源码树 --kernel-config FILE 用自定义配置
                            --kernel-url URL --kernel-build N
  ./sab --mkiso             SAI 源码 + 包仓库现场生成可引导安装 ISO
                            --iso-sai-src DIR --iso-repo DIR --iso-out FILE
                            --iso-kernel PKG_OR_VMLINUZ --iso-sai-bin FILE
                            --iso-go PATH --iso-initrd-script FILE --iso-work DIR --iso-keep
  ./sab --rustpkg           官方预编译 rust 工具链 → 包（--rust-list 只看地址）
                            --rust-version V --rust-triple T --rust-mirror URL
                            --rust-with 组件,组件 --rust-src DIR --rust-clean
                            --rust-build N --rust-libdir lib64 --install 装根
  ./sab --buildllvm [包名]   用 llvm/clang 编译并打包（CC=clang CXX=clang++）
  ./sab --buildgcc  包名     用 gcc 编译并打包（CC=gcc CXX=g++），其余与 --buildllvm 相同
  ./sab --update             构建前先从官方 git / 官方下载地址拉该包最新源码
                             （gcc/glibc/llvm 与全部配方都支持；x11 是多模块合集，不适用）
                            --llvm-src DIR --llvm-version V --llvm-build N
                            --llvm-jobs N --llvm-projects A;B --llvm-runtimes A;B
                            --llvm-out FILE --llvm-keep --llvm-dry --llvm-clean
  ./sab --newpkg SRC        把外部项目导进源码树并生成 SlackBuild（tar/目录/URL）
                            --pkgname N --pkgver V --to-group n
                            --buildsystem auto|autotools|cmake|meson|cargo|go|make|python
                            --with-src 文件 --desc "一句话" --homepage URL --dry
                            git 仓库也行：--newpkg https://…/x.git --git-ref v1.2.3
                            --git-depth 1 --git-submodules
  ./sab --makerepo          把 out/packages 做成 Slackware 仓库（PACKAGES.TXT 等）
                            --repo-out DIR --repo-sub slackware64 --repo-copy
                            --repo-clean --repo-sign KEY --repo-filter 组 --repo-map 文件
  ./sab --deps              解析依赖并重建依赖树
  ./sab --order             只重算构建顺序
  ./sab --AMI               一条命令：造镜像 → 自举工具链 → 全量构建
  ./sab --mkimage [--full|--minimal]  造基础镜像，默认取本机工具链（零下载）
  ./sab --bootstrap         自举：建 seed 镜像 → 容器内重编工具链 → 初始化镜像
  ./sab --import            把 .state 与 deps.tsv 导入依赖库
  ./sab --db                打印依赖库统计
  ./sab --no-skip           不跳过提取型包
  ./sab --no-stage-build    x11 不分阶段
  ./sab --no-priv           容器不用 --privileged
  ./sab --no-tc             不修补工具链
  ./sab --mkinitrd [--iso] [--strict] [--check]  追随上游重建 initrd（含打补丁、回读校验、可选 ISO）
  ./sab --saitest {prepare|run|check|clean}  用 loop 镜像验证 SAI 装机流程（不进真盘）
  ./sab --selftest          自检
  ./sab --version           版本
  ./sab --root DIR          指定编译根目录

退出码：0 全绿；20 仍有失败（看 out/FAILED.txt）`

func main() {
	// 装包阶段跑 doinst.sh：进程内 Go 解释器，不 exec shell
	if len(os.Args) > 1 && os.Args[1] == "--run-doinst" {
		os.Exit(runScriptGo(os.Args[2:]))
	}
	// 构建根/容器里的执行入口：跑 Go 配方，不读 SlackBuild、不 exec shell
	if len(os.Args) > 1 && os.Args[1] == "--run-recipe" && len(os.Args) > 2 {
		root := ""
		rest := []string{}
		for i := 2; i < len(os.Args); i++ {
			if os.Args[i] == "--root" && i+1 < len(os.Args) {
				root = os.Args[i+1]
				i++
				continue
			}
			rest = append(rest, os.Args[i])
		}
		if root == "" {
			root, _ = os.Getwd()
		}
		if r, err := filepath.Abs(root); err == nil {
			root = r
		}
		cfg := defaultConfig(root)
		cfg.LLVMPkg = rest[0]
		if len(rest) > 1 && rest[1] == "--dry" {
			cfg.LLVMDry = true
		}
		if v := os.Getenv("SAB_BUILD_TOOL"); v != "" {
			cfg.BuildTool = v
		}
		log := newLogger(cfg.LogFile)
		os.Exit((&App{cfg: cfg, log: log}).runBuildRecipe())
	}
	// initrd 追随流水线入口（原 build.sh 的 Go 版）
	if len(os.Args) > 1 && os.Args[1] == "--mkinitrd" {
		os.Exit(mkinitrdMain(os.Args[2:]))
	}
	// 装机流程自检入口（原 docker/sai-test.sh 的 Go 版）
	if len(os.Args) > 1 && os.Args[1] == "--saitest" {
		os.Exit(saiTestMain(os.Args[2:]))
	}
	// 容器内工具自检：--which 读 SAB_PROBE，逐条报缺
	if len(os.Args) > 1 && os.Args[1] == "--which" {
		os.Exit(whichMode())
	}
	// 包操作入口：SAB 自己装/升级包时直接调这里，不经过 Slackware 的 shell 脚本
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--makepkg":
			os.Exit(goMakepkg(os.Args[2:]))
		case "--installpkg", "--upgradepkg", "--removepkg":
			root, rest := pkgRootArg(os.Args[2:])
			switch os.Args[1] {
			case "--installpkg":
				os.Exit(goInstallpkg(root, rest))
			case "--upgradepkg":
				os.Exit(goUpgradepkg(root, rest))
			default:
				os.Exit(goRemovepkg(root, rest))
			}
		}
	}
	root := ""
	args := os.Args[1:]
	// 先抓 --root，其余照常解析
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--root" && i+1 < len(args) {
			root = args[i+1]
			i++
			continue
		}
		rest = append(rest, args[i])
	}
	if root == "" {
		wd, _ := os.Getwd()
		root = wd
	}
	abs, _ := filepath.Abs(root)
	cfg := defaultConfig(abs)

	if len(rest) > 0 && rest[0] == "--selftest" {
		os.Exit(selftest())
	}
	if len(rest) > 0 && (rest[0] == "--version" || rest[0] == "-v") {
		fmt.Printf("SAB %s.%d\n", Version, Revision)
		os.Exit(0)
	}
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--sync":
			cfg.SyncOnly = true
		case "--list":
			cfg.ListOnly = true
		case "--reset":
			cfg.Reset = true
		case "--deps":
			cfg.DepRun = true
		case "--order":
			cfg.OrderRun = true
		case "--AMI", "--ami":
			cfg.AMI = true
		case "--mkimage":
			cfg.MkImage = true
		case "--full":
			cfg.FullImage = true
		case "--minimal":
			cfg.Minimal = true
		case "--force":
			cfg.ForceRebuild, cfg.NewForce = true, true
		case "--bootstrap":
			cfg.Bootstrap = true
		case "--import":
			cfg.ImportLegacy = true
		case "--nolock":
			cfg.NoLock = true
		case "--db":
			cfg.ShowDB = true
		case "--install":
			// 编完即装；不给这个开关时，全量编译只在别人缺它的时候才装
			cfg.DoInstall, cfg.WantInstall = true, true
		case "--chroot":
			cfg.DoChroot = true
		case "--clean":
			// 安全删除 rootfs / 产物：先卸 rootfs 下的绑定挂载，再删
			cfg.Clean = true
			cfg.CleanMode = "all"
			if i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-") {
				cfg.CleanMode = rest[i+1]
				i++
			}
		case "--buildllvm":
			cfg.BuildLLVMRun = true
			cfg.BuildTool = "llvm"
			if i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-") {
				cfg.LLVMPkg = rest[i+1]
				i++
			}
		case "--buildgcc":
			cfg.BuildLLVMRun = true
			cfg.BuildTool = "gcc"
			if i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-") {
				cfg.LLVMPkg = rest[i+1]
				i++
			}
		case "--update":
			cfg.Update = true
		case "--llvm-src", "--llvm-version", "--llvm-build", "--llvm-jobs",
			"--llvm-projects", "--llvm-runtimes", "--llvm-out", "--llvm-pkg":
			if i+1 >= len(rest) {
				fmt.Fprintf(os.Stderr, "%s 后面要跟值\n", rest[i])
				os.Exit(2)
			}
			v := rest[i+1]
			switch rest[i] {
			case "--llvm-src":
				cfg.LLVMSrcDir = v
			case "--llvm-version":
				cfg.LLVMVersion = v
			case "--llvm-build":
				cfg.LLVMBuild = v
			case "--llvm-jobs":
				n, err := strconv.Atoi(v)
				if err != nil || n <= 0 {
					fmt.Fprintf(os.Stderr, "--llvm-jobs 要跟正整数：%q\n", v)
					os.Exit(2)
				}
				cfg.LLVMJobs = n
			case "--llvm-projects":
				cfg.LLVMProjects = splitLLVMList(v)
			case "--llvm-runtimes":
				cfg.LLVMRuntimes = splitLLVMList(v)
			case "--llvm-out":
				cfg.LLVMOut = v
			case "--llvm-pkg":
				cfg.LLVMPkg = v
			}
			i++
		case "--llvm-keep":
			cfg.LLVMKeep = true
		case "--llvm-dry":
			cfg.LLVMDry = true
		case "--llvm-clean":
			cfg.LLVMClean = true
		case "--llvm-no-package":
			cfg.LLVMNoPackage = true
		case "--newpkg", "--importsrc":
			cfg.NewPkgRun = true
			if i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-") {
				cfg.NewPkgSrc = rest[i+1]
				i++
			}
		case "--pkgname", "--pkgver", "--to-group", "--buildsystem", "--desc", "--homepage":
			if i+1 >= len(rest) {
				fmt.Fprintf(os.Stderr, "%s 后面要跟值\n", rest[i])
				os.Exit(2)
			}
			switch rest[i] {
			case "--pkgname":
				cfg.NewPkgName = rest[i+1]
			case "--pkgver":
				cfg.NewPkgVer = rest[i+1]
			case "--to-group":
				cfg.NewPkgGroup = rest[i+1]
			case "--buildsystem":
				cfg.NewBuildSys = rest[i+1]
			case "--desc":
				cfg.NewDesc = rest[i+1]
			case "--homepage":
				cfg.NewHomepage = rest[i+1]
			}
			i++
		case "--with-src":
			i++
			for i < len(rest) && !strings.HasPrefix(rest[i], "-") {
				for _, one := range strings.FieldsFunc(rest[i], func(r rune) bool { return r == ',' || r == ' ' }) {
					if one != "" {
						cfg.NewWithSrc = append(cfg.NewWithSrc, one)
					}
				}
				i++
			}
			i--
		case "--makerepo":
			cfg.RepoRun = true
		case "--repo-out", "--repo-sub", "--repo-sign", "--repo-filter", "--repo-map":
			if i+1 >= len(rest) {
				fmt.Fprintf(os.Stderr, "%s 后面要跟值\n", rest[i])
				os.Exit(2)
			}
			switch rest[i] {
			case "--repo-out":
				cfg.RepoOut = rest[i+1]
			case "--repo-sub":
				cfg.RepoSub = rest[i+1]
			case "--repo-sign":
				cfg.RepoSign = rest[i+1]
			case "--repo-filter":
				cfg.RepoFilter = rest[i+1]
			case "--repo-map":
				cfg.RepoMap = rest[i+1]
			}
			i++
		case "--repo-copy":
			cfg.RepoCopy = true
		case "--repo-clean":
			cfg.RepoClean = true
		case "--git-ref", "--git-depth":
			if i+1 >= len(rest) {
				fmt.Fprintf(os.Stderr, "%s 后面要跟值\n", rest[i])
				os.Exit(2)
			}
			if rest[i] == "--git-ref" {
				cfg.NewGitRef = rest[i+1]
			} else {
				cfg.NewGitDepth = rest[i+1]
			}
			i++
		case "--git-submodules":
			cfg.NewGitSub = true
		case "--dry":
			cfg.NewDry = true
		case "--kernel":
			cfg.KernelRun = true
		case "--mkiso":
			cfg.MkISORun = true
		case "--iso-sai-src", "--iso-sai-bin", "--iso-go", "--iso-initrd-script",
			"--iso-kernel", "--iso-repo", "--iso-out", "--iso-work":
			if i+1 >= len(rest) {
				fmt.Fprintf(os.Stderr, "%s 后面要跟值\n", rest[i])
				os.Exit(2)
			}
			val := rest[i+1]
			i++
			switch rest[i-1] {
			case "--iso-sai-src":
				cfg.ISOSaiSrc = val
			case "--iso-sai-bin":
				cfg.ISOSaiBin = val
			case "--iso-go":
				cfg.ISOGo = val
			case "--iso-initrd-script":
				cfg.ISOInitrdScript = val
			case "--iso-kernel":
				cfg.ISOKernel = val
			case "--iso-repo":
				cfg.ISORepo = val
			case "--iso-out":
				cfg.ISOOut = val
			case "--iso-work":
				cfg.ISOWork = val
			}
		case "--iso-keep":
			cfg.ISOKeep = true
		case "--kernel-src", "--kernel-config", "--kernel-url", "--kernel-build":
			if i+1 >= len(rest) {
				fmt.Fprintf(os.Stderr, "%s 后面要跟值\n", rest[i])
				os.Exit(2)
			}
			val := rest[i+1]
			i++
			switch rest[i-1] {
			case "--kernel-src":
				cfg.KernelSrc = val
			case "--kernel-config":
				cfg.KernelConfig = val
			case "--kernel-url":
				cfg.KernelURL = val
			case "--kernel-build":
				cfg.KernelBuild = val
			}
		case "--rustpkg", "--rust":
			cfg.RustRun = true
		case "--rust-list":
			cfg.RustRun, cfg.RustList = true, true
		case "--rust-clean":
			cfg.RustRun, cfg.RustClean = true, true
		case "--rust-version", "--rust-triple", "--rust-mirror", "--rust-src", "--rust-build", "--rust-libdir", "--rust-with":
			if i+1 >= len(rest) {
				fmt.Fprintf(os.Stderr, "%s 后面要跟值\n", rest[i])
				os.Exit(2)
			}
			val := rest[i+1]
			i++
			switch rest[i-1] {
			case "--rust-version":
				cfg.RustVersion = val
			case "--rust-triple":
				cfg.RustTriple = val
			case "--rust-mirror":
				cfg.RustMirror = val
			case "--rust-src":
				cfg.RustSrcDir = val
			case "--rust-build":
				cfg.RustBuild = val
			case "--rust-libdir":
				cfg.RustLibDir = val
			case "--rust-with":
				for _, one := range strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == ' ' }) {
					if one != "" {
						cfg.RustWith = append(cfg.RustWith, one)
					}
				}
			}
		case "--chreboot":
			// chroot 换根自举：自建 rootfs，全程在根里编，装完 glibc 换根
			cfg.ChReboot, cfg.Bootstrap = true, true
		case "--docker":
			cfg.DoDocker = true
		case "--no-skip":
			cfg.SkipPkgs = map[string]bool{}
		case "--no-stage-build":
			cfg.StageBuild = false
		case "--no-priv":
			cfg.DockerPriv = false
		case "--no-tc":
			cfg.DoTC = false
		case "--group":
			if i+1 < len(rest) {
				cfg.OnlyGroup = rest[i+1]
				i++
			}
		case "--add", "--only":
			// 补编：--add 可以给多次，一次给多个用逗号/空格分开。
			// --only 保留旧名，行为一致。
			got := 0
			for i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-") {
				for _, one := range strings.FieldsFunc(rest[i+1], func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
					if one == "" {
						continue
					}
					cfg.AddPkgs[one] = true
					if cfg.OnlyPkg == "" {
						cfg.OnlyPkg = one
					}
					got++
				}
				i++
				break
			}
			if got == 0 {
				fmt.Fprintln(os.Stderr, "--add/--only 后面要跟包名，多个用逗号分开")
				os.Exit(2)
			}
		case "-h", "--help":
			fmt.Println(usage)
			os.Exit(0)
		default:
			fmt.Fprintf(os.Stderr, "未知参数：%s\n", rest[i])
			os.Exit(2)
		}
	}

	// docker 已从 g3 卸掉：--bootstrap 默认走 chreboot（chroot 造根换根），
	// 只有显式 --docker 才走容器路线
	if cfg.Bootstrap && !cfg.DoDocker {
		cfg.ChReboot = true
	}

	if cfg.OnlyGroup == "all" {
		cfg.OnlyGroup = ""
	}
	if cfg.OnlyGroup != "" {
		cfg.PkgGroups = strings.Fields(cfg.OnlyGroup)
	}

	if cfg.RepoRun {
		log := newLogger(cfg.LogFile)
		app := &App{cfg: cfg, log: log, st: loadState(cfg)}
		os.Exit(app.runMakeRepo())
	}

	if cfg.NewPkgRun {
		log := newLogger(cfg.LogFile)
		app := &App{cfg: cfg, log: log, st: loadState(cfg)}
		os.Exit(app.runNewPkg())
	}

	if cfg.KernelRun {
		log := newLogger(cfg.LogFile)
		app := &App{cfg: cfg, log: log, st: loadState(cfg)}
		os.Exit(app.runKernel())
	}

	if cfg.MkISORun {
		log := newLogger(cfg.LogFile)
		app := &App{cfg: cfg, log: log, st: loadState(cfg)}
		os.Exit(app.runMkISO())
	}

	if cfg.RustRun {
		log := newLogger(cfg.LogFile)
		app := &App{cfg: cfg, log: log, st: loadState(cfg)}
		os.Exit(app.runRustPkg())
	}

	if cfg.BuildLLVMRun {
		log := newLogger(cfg.LogFile)
		app := &App{cfg: cfg, log: log, st: loadState(cfg)}
		app.applyBuildTool()
		os.Exit(app.runBuildLLVM())
	}

	if cfg.Clean {
		log := newLogger(cfg.LogFile)
		app := &App{cfg: cfg, log: log}
		os.Exit(app.runClean())
	}

	mkdirp(filepath.Join(cfg.Root, "log", "pkg"))
	mkdirp(cfg.Out)
	mkdirp(filepath.Join(cfg.Work, "tmp"))
	mkdirp(cfg.Src)

	log := newLogger(cfg.LogFile)

	db, err := openDepDB(cfg.DepDB)
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开依赖库失败：%v\n", err)
		os.Exit(1)
	}
	defer db.Close()
	// 依赖名 → 包名 的别名表（可选）：patch/dep-map.txt
	if cfg.PatchDir != "" {
		if p := filepath.Join(cfg.PatchDir, "dep-map.txt"); exists(p) {
			if err := db.LoadAlias(p); err != nil {
				log.Warn("别名表读取失败：%v", err)
			} else {
				log.Info("别名表已装载：%s", p)
			}
		}
	}

	app := &App{cfg: cfg, log: log, st: loadState(cfg), sbx: newSandbox(cfg, log), db: db}

	// 只读命令不需要锁
	switch {
	case cfg.ShowDB:
		db.PrintStats()
		os.Exit(0)
	case cfg.DepRun, cfg.OrderRun, cfg.ImportLegacy:
		if cfg.ImportLegacy {
			np, nd, err := db.ImportLegacy(cfg.Root)
			if err != nil {
				fmt.Fprintf(os.Stderr, "导入失败：%v\n", err)
				os.Exit(1)
			}
			log.Deps("导入历史数据：包 %d 个，依赖边 %d 条", np, nd)
		}
		app.rebuildOrder()
		db.PrintStats()
		os.Exit(0)
	}

	// --nolock：造镜像/查库这种只读动作不该被正在跑的自举挡住
	if cfg.NoLock {
		log.Info("跳过文件锁（--nolock）")
	} else {
		lock, ok := acquireLock(filepath.Join(cfg.Root, "log", ".compile.lock"))
		if !ok {
			log.Info("已有编译实例在跑，退出")
			os.Exit(0)
		}
		defer lock.Close()
	}

	if cfg.Reset {
		log.Info("清空状态与产物")
		os.Remove(cfg.StateFile)
		os.RemoveAll(cfg.Out)
		os.RemoveAll(filepath.Join(cfg.Work, "pkg"))
		os.RemoveAll(cfg.ArtDir)
		// WAL 模式：只删主库会从 -wal 恢复旧数据，三个文件一起清
		os.Remove(cfg.DepDB)
		os.Remove(cfg.DepDB + "-wal")
		os.Remove(cfg.DepDB + "-shm")
		mkdirp(cfg.Out)
		mkdirp(filepath.Join(cfg.Work, "pkg"))
	}

	if cfg.SyncOnly {
		if err := app.syncTree(); err != nil {
			log.Result("sync", "FAIL", 20)
			os.Exit(20)
		}
		log.Result("sync", "OK", 0)
		os.Exit(0)
	}

	if cfg.ListOnly {
		for _, p := range app.scanPackages() {
			fmt.Printf("%s/%s\n", p.Group, p.Name)
		}
		os.Exit(0)
	}

	// 一条命令走完三步：本机工具链造镜像 → 容器内自举工具链 → 用新工具链全量构建
	if cfg.AMI {
		if rc := app.mkImageFromHost(); rc != 0 {
			log.Err("第一步失败：造镜像")
			os.Exit(rc)
		}
		if rc := app.bootstrap(); rc != 0 {
			log.Err("第二步失败：自举工具链")
			os.Exit(rc)
		}
		if b, err := os.ReadFile(filepath.Join(cfg.Root, "out", "bootstrap.image")); err == nil {
			if img := strings.TrimSpace(string(b)); img != "" {
				log.Info("切换构建镜像：%s → %s", cfg.DockerImage, img)
				cfg.DockerImage = img
			}
		}
		cfg.DoDocker = true
		log.Build("第三步：用自举出的工具链全量构建")
	}

	// 第二步：容器内自举工具链。之前重构时把这段分支删掉了，
	// --bootstrap 会直接掉进全量构建，报"按依赖树排序 1144 个包"
	if cfg.Bootstrap {
		if cfg.ChReboot {
			os.Exit(app.bootstrapChroot())
		}
		os.Exit(app.bootstrap())
	}

	// 造镜像与自举都不碰源码树，放在缺失组检查之前，省掉那六分钟 rsync
	if !cfg.AMI && cfg.MkImage {
		switch {
		case cfg.Minimal:
			os.Exit(app.mkMinImage())
		case cfg.FullImage:
			os.Exit(app.mkImage())
		default:
			os.Exit(app.mkImageFromHost())
		}
	}

	// 编译前补齐缺失的组：直接编译会静默跳过没有源码的组
	var lacking []string
	for _, g := range cfg.PkgGroups {
		d := filepath.Join(cfg.Src, g)
		// 只认目录不存在：目录在、包数偏少多半是上游本来就这么几个，
		// 每轮都判缺会拖出四十多分钟整树 rsync。
		if !isDir(d) {
			lacking = append(lacking, g)
			log.Sync("组未同步：%s", g)
		} else if n := len(listPkgDirs(d)); n == 0 {
			log.Warn("组 %s 目录存在但没包，跳过同步", g)
		}
	}
	if len(lacking) > 0 {
		log.Sync("开始同步缺失分组：%v", lacking)
		if err := app.syncGroups(lacking); err != nil {
			log.Err("同步失败，编译中止")
			os.Exit(20)
		}
	}

	if !hasAnySlackBuild(cfg.Src) {
		log.Err("源码树为空，先跑 ./sab --sync")
		os.Exit(20)
	}

	// 沙箱
	switch {
	case cfg.DoDocker:
		if err := app.sbx.dockerPrepare(); err != nil {
			log.Err("%v", err)
			os.Exit(1)
		}
		defer app.sbx.dockerRelease()
		app.sbx.toolchainUpgrade()
	case cfg.DoChroot:
		if err := app.sbx.chrootPrepare(); err != nil {
			log.Err("%v", err)
			os.Exit(1)
		}
		defer app.sbx.chrootRelease()
	}

	os.Exit(app.buildAll())
}

func hasAnySlackBuild(root string) bool {
	found := false
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !info.IsDir() && strings.HasSuffix(p, ".SlackBuild") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}
