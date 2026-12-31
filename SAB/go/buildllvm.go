package main

// buildllvm.go — `--buildllvm` / `--buildgcc` 的分发。
//
// 这里不再有 glibc/gcc/qt5/qt6/x11 的专用实现：所有包（含工具链）都走
// buildrecipe.go 的配方引擎，和全量编译是同一条路径、同一套沙箱、同一套装包。
// 编译器由 --buildllvm/--buildgcc 决定，落到配方环境里的 CC/CXX。

import "strings"

func (a *App) runBuildLLVM() int {
	c := a.cfg

	// 整组：不指定包名时按依赖顺序走一遍工具链
	if c.LLVMPkg == "" || c.LLVMPkg == "all" {
		order := []string{"glibc", "gcc", "llvm", "xorg", "qt5", "qt6"}
		for _, pkg := range order {
			c.LLVMPkg = pkg
			a.log.Build("--buildllvm 整组：开始 %s", pkg)
			if rc := a.runBuildLLVM(); rc != 0 {
				c.LLVMPkg = ""
				return rc
			}
		}
		c.LLVMPkg = ""
		a.log.Result("buildllvm", "OK", 0)
		return 0
	}

	// rust 与内核不走配方：各自有专用实现，避免两套逻辑抢同一批产物
	switch {
	case c.LLVMPkg == "rust" || c.LLVMPkg == "cargo":
		a.log.Err("rust / cargo 由专用路径出包，不用配方：./sab --rustpkg（官方工具链，含 rustc + cargo）")
		a.log.Result("buildllvm", "FAIL", 2)
		return 2
	case c.LLVMPkg == "kernel" || strings.HasPrefix(c.LLVMPkg, "kernel-") || c.LLVMPkg == "linux":
		a.log.Err("内核包由专用路径出包，不用配方：./sab --kernel（kernel-generic / kernel-modules / kernel-source / kernel-headers）")
		a.log.Result("buildllvm", "FAIL", 2)
		return 2
	}

	// X.Org 整组：353 个原始项目按 proto → util → xcb → lib → data → font → app → driver → xserver → doc
	if c.LLVMPkg == "xorg" {
		names := xorgBuildOrder()
		fail := []string{}
		for i, n := range names {
			c.LLVMPkg = n
			a.log.Build("xorg 整组 %d/%d：%s", i+1, len(names), n)
			if rc := a.runBuildXorg(); rc != 0 {
				fail = append(fail, n)
			}
		}
		c.LLVMPkg = ""
		if len(fail) > 0 {
			a.log.Err("xorg 整组：失败 %d 个：%s", len(fail), strings.Join(fail, " "))
			a.log.Result("xorg", "FAIL", 1)
			return 1
		}
		a.log.Result("xorg", "OK", 0)
		return 0
	}

	name := c.LLVMPkg
	if _, ok := SBRecipes[name]; !ok {
		a.log.Err("--llvm-pkg %q 没有 Go 配方（可用 all、xorg 或 sb_recipes_gen.go 里的任一配方名）", name)
		a.log.Result("llvm", "FAIL", 2)
		return 2
	}
	// 和全量编译同一条路：源码目录进 work/pkg → 配方构建 → 出包 → 装进构建根。
	// 上游树里没有的包（go / ok-de / okuikit 这类自己项目）直接跑配方：
	// 源码靠 work/pkg/<包名> 里的 tarball 或配方里的 git 拉取。
	p, ok := a.findPkg(name)
	if !ok {
		a.log.Info("%s：上游源码树里没有这个包，直接跑配方（源码取 work/pkg/%s 或配方 git）", name, name)
		rc := a.runBuildRecipe()
		if rc == 0 {
			a.log.Result("buildllvm", "OK", 0)
		} else {
			a.log.Result("buildllvm", "FAIL", rc)
		}
		return rc
	}
	rc := a.buildOne(p)
	if rc == 0 {
		a.log.Result("buildllvm", "OK", 0)
	} else {
		a.log.Result("buildllvm", "FAIL", rc)
	}
	return rc
}

// splitLLVMList：--llvm-projects/--llvm-runtimes 的值按分号/逗号/空白切开
func splitLLVMList(s string) []string {
	f := strings.FieldsFunc(s, func(r rune) bool {
		return r == ';' || r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	out := make([]string, 0, len(f))
	for _, x := range f {
		if x != "" {
			out = append(out, x)
		}
	}
	return out
}
