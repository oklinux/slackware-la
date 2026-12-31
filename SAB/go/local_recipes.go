package main

// local_recipes.go — 我们自己项目的配方：go / ok-de / okuikit。
//
// 这三条不来自上游 SlackBuild（上游树里没有），所以手工写在这里，
// 和 sb_recipes_gen.go 生成的配方进同一张表、走同一个 buildrecipe.go 引擎：
// 同样的 --run-recipe 入口、同样的 Go makepkg、同样的 slack-desc/doinst.sh 处理。
//
// 装包布局说明：
//   go       官方预编译工具链转包（构建 Go 自身要跑 make.bash 那套 shell，
//            与 SAB 无 shell 的构建链路冲突，转包是干净做法）
//   ok-de    meson 工程，装 ok-de-backendd / ok-de-wmhelper / ok-de-shell 与 ui/
//   okuikit  Makefile 工程，装静态库、头文件、pkgconfig 与 demo

func init() {
	registerLocalRecipe(SBRecipe{
		Name:        "go",
		Dir:         "go",
		PKGNAM:      "go",
		VersionExpr: "1.27.5",
		Build:       "1",
		SourceHint:  "go1.27.5.linux-loong64.tar.gz",
		Tool:        "custom",
		InSrcRoot:   true,
		Home:        "https://go.dev",
		Download:    "https://go.dev/dl/",
		SlackDesc: `go: go (Go programming language)
go:
go: Go is an open source programming language that makes it easy to build
go: simple, reliable, and efficient software. This package is the official
go: loong64 toolchain, repackaged as-is.
go:
go: Homepage: https://go.dev
go:
`,
		MakeCmds: [][]string{
			{"mkdir", "-p", "$PKG/usr/lib64", "$PKG/usr/bin"},
			{"cp", "-a", "go", "$PKG/usr/lib64/go"},
			{"ln", "-sf", "/usr/lib64/go/bin/go", "$PKG/usr/bin/go"},
			{"ln", "-sf", "/usr/lib64/go/bin/gofmt", "$PKG/usr/bin/gofmt"},
		},
	})

	registerLocalRecipe(SBRecipe{
		Name:        "ok-de",
		Dir:         "ok-de",
		PKGNAM:      "ok-de",
		VersionExpr: "0.2.0",
		Build:       "1",
		SourceHint:  "ok-de-*.tar.?z",
		Tool:        "meson",
		Home:        "https://github.com/oklinux/linuxren-ok-de",
		Git:         "https://github.com/oklinux/linuxren-ok-de.git",
		SlackDesc: `ok-de: ok-de (ok-de desktop environment)
ok-de:
ok-de: ok-de desktop environment: C host and backend (ok-de-wm, ok-de-settingsd,
ok-de: ok-de-wmhelper, ok-de-backendd, ok-de-shell, ok-de-session,
ok-de: ok-de-screenshot) plus 24 HTML/CSS/JS apps and the ui/ pages.
ok-de: The Web engine is bound at install time (/usr/lib/ok-de/etc/ok-de/
ok-de: webengine.conf); this package binds qtwebengine6 and ships the
ok-de: QtWebEngine 6 engine plugin.
ok-de:
ok-de: Homepage: https://github.com/oklinux/linuxren-ok-de
`,
		// 全部装进 /usr/lib/ok-de 前缀：脚本按自身位置推 PREFIX，
		// doinst.sh 再在 /usr/bin 补链接（仓库自带的 Slackware 打包口径）
		MesonArgs: [][]string{
			{"setup", "build",
				"--prefix=/usr/lib/ok-de",
				"--bindir=/usr/lib/ok-de/bin",
				"--datadir=/usr/lib/ok-de/share",
				"--libdir=/usr/lib/ok-de/lib",
				"--buildtype=release", "--strip"},
			{"configure", "build", "-Dwerror=false"},
		},
		MakeCmds: [][]string{
			{"ninja", "-C", "build"},
			{"ninja", "-C", "build", "install"},
			// Web 引擎适配器是 CMake 工程（Qt 构建体系），装进引擎目录
			{"cmake", "-S", "engines/qtwebengine", "-B", "build-engine",
				"-DCMAKE_BUILD_TYPE=Release", "-DQT_MAJOR=6",
				"-DCMAKE_INSTALL_PREFIX=/usr/lib/ok-de"},
			{"cmake", "--build", "build-engine", "-j", "$JOBS"},
			{"install", "-d", "$PKG/usr/lib/ok-de/lib/ok-de/shell/engines"},
			{"install", "-m", "0755", "build-engine/libok-de-engine-qtwebengine6.so",
				"$PKG/usr/lib/ok-de/lib/ok-de/shell/engines/"},
		},
		Files: map[string]string{
			// 引擎绑定：安装期选定一个，运行期不探测/不回退
			"usr/lib/ok-de/etc/ok-de/webengine.conf": "# ok-de Web 引擎绑定（安装时选定一个，运行期不自动探测/回退）\n" +
				"# 可选值：webkitgtk / qtwebkit / qtwebengine5 / qtwebengine6\nengine = qtwebengine6\n",
			// 仓库自带的 Slackware 安装后脚本：/usr/bin 补链接 + 开 runlevel 4 自启
			"install/doinst.sh": `#!/bin/sh
# Slackware post-install script for ok-de (runs with cwd at the target root).
( cd usr/bin ; rm -rf ok-de-session )
( cd usr/bin ; ln -sf /usr/lib/ok-de/bin/ok-de-session ok-de-session )
( cd usr/bin ; rm -rf ok-de-start )
( cd usr/bin ; ln -sf /usr/lib/ok-de/bin/ok-de-start ok-de-start )
( cd usr/bin ; rm -rf ok-de-autostart )
( cd usr/bin ; ln -sf /usr/lib/ok-de/bin/ok-de-autostart ok-de-autostart )

# Enable runlevel 4 graphical autostart by default on installed systems.
if [ -x usr/lib/ok-de/bin/ok-de-autostart ] && [ -f etc/inittab ]; then
  OKDE_ROOT="$(pwd)" sh usr/lib/ok-de/bin/ok-de-autostart enable || true
fi
`,
		},
	})

	registerLocalRecipe(SBRecipe{
		Name:        "okuikit",
		Dir:         "okuikit",
		PKGNAM:      "okuikit",
		VersionExpr: "0.1.0",
		Build:       "1",
		SourceHint:  "okuikit-*.tar.?z",
		Tool:        "make",
		Home:        "https://github.com/oklinux/okuikit",
		Git:         "https://github.com/oklinux/okuikit.git",
		SlackDesc: `okuikit: okuikit (lightweight C GUI kit for ok-de)
okuikit:
okuikit: okuikit is a minimal C graphics library for the ok-de look: X11 +
okuikit: MIT-SHM, FreeType and libm only, widgets drawn in pure C and driven
okuikit: by theme tokens. It also ships a GTK3-shaped compatibility layer
okuikit: (ok_* API and simulated gtk+-3.0 pkg-config) so GTK3 C sources build
okuikit: against it unchanged.
okuikit:
okuikit: Homepage: https://github.com/oklinux/okuikit
`,
		MakeCmds: [][]string{
			{"make", "-j", "$JOBS"},
			{"install", "-d", "$PKG/usr/lib64", "$PKG/usr/lib64/pkgconfig"},
			{"install", "-d", "$PKG/usr/include/okuikit"},
			{"install", "-m", "0644", "build/libokuikit.a", "build/libokuikit-gtk.a", "$PKG/usr/lib64/"},
			{"install", "-m", "0644", "include/okuikit.h", "include/okuikit_std.h", "$PKG/usr/include/okuikit/"},
			{"cp", "-a", "compat", "$PKG/usr/include/okuikit/compat"},
			{"install", "-d", "$PKG/usr/bin"},
			{"install", "-m", "0755", "build/okuikit-demo", "build/okde-demo", "build/formal-demo", "$PKG/usr/bin/"},
		},
		Files: map[string]string{
			"usr/lib64/pkgconfig/okuikit.pc": `prefix=/usr
exec_prefix=${prefix}
libdir=${prefix}/lib64
includedir=${prefix}/include/okuikit

Name: okuikit
Description: Lightweight C GUI kit for ok-de (X11 + FreeType, no GTK/Qt)
Version: 0.1.0
Requires: x11 xext freetype2
Libs: -L${libdir} -lokuikit -lm
Cflags: -I${includedir}
`,
			"usr/lib64/pkgconfig/okuikit-gtk.pc": `prefix=/usr
exec_prefix=${prefix}
libdir=${prefix}/lib64
includedir=${prefix}/include/okuikit

Name: okuikit-gtk
Description: okuikit GTK3 source-level compatibility layer
Version: 0.1.0
Requires: x11 xext freetype2
Libs: -L${libdir} -lokuikit-gtk -lm
Cflags: -I${includedir}/compat/gtk -I${includedir}/compat/glib -I${includedir}/compat/gobject -I${includedir}
`,
		},
	})
}

// registerLocalRecipe：已有同名配方（上游有同名包）时不覆盖
func registerLocalRecipe(r SBRecipe) {
	if _, exists := SBRecipes[r.Name]; exists {
		return
	}
	SBRecipes[r.Name] = r
}
