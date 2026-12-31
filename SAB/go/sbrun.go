package main

// sbrun.go — 用 Go 解释执行包的安装脚本（doinst.sh），全程不调用 shell。
//
// 编译不再走这里：SlackBuild 已彻底退出构建链路，包体由 buildrecipe.go 的配方
// 直接构建。这里只留下装包阶段的两件事：把 sab 自身放进构建根当执行入口，
// 以及在装包时用进程内 Go 解释器跑 doinst.sh（不 exec /bin/bash）。

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

// runScriptGo 是进程内执行一段 shell 脚本（当前只有 doinst.sh 用）。
// 返回进程退出码，直接给 os.Exit 用。
func runScriptGo(argv []string) int {
	if len(argv) == 0 {
		fmt.Fprintln(os.Stderr, "sab --run-doinst 要跟脚本路径")
		return 2
	}
	script := argv[0]
	params := argv[1:]

	f, err := os.Open(script)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sab: 打不开脚本 %s：%v\n", script, err)
		return 1
	}
	defer f.Close()

	prog, err := syntax.NewParser().Parse(f, script)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sab: 解析 %s 失败：%v\n", script, err)
		return 1
	}

	dir := os.Getenv("SAB_RUN_DIR")
	if dir == "" {
		if abs, err := filepath.Abs(script); err == nil {
			dir = filepath.Dir(abs)
		}
	}

	runner, err := interp.New(
		interp.Env(expand.ListEnviron(os.Environ()...)),
		interp.Dir(dir),
		interp.StdIO(os.Stdin, os.Stdout, os.Stderr),
		interp.Params(params...),
		interp.ExecHandlers(pkgExecHandler),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sab: 初始化解释器失败：%v\n", err)
		return 1
	}

	if err := runner.Run(context.Background(), prog); err != nil {
		if st, ok := interp.IsExitStatus(err); ok {
			return int(st)
		}
		fmt.Fprintf(os.Stderr, "sab: 执行 %s 失败：%v\n", script, err)
		return 1
	}
	return 0
}

// pkgExecHandler：脚本里调 makepkg/installpkg/upgradepkg/removepkg 时，
// 直接走本文件的 Go 实现，不再落到 Slackware 的 shell 脚本上。
func pkgExecHandler(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		if len(args) > 0 {
			switch path.Base(args[0]) {
			case "makepkg", "installpkg", "upgradepkg", "removepkg":
				hc := interp.HandlerCtx(ctx)
				var code int
				switch path.Base(args[0]) {
				case "makepkg":
					code = goMakepkgIn(hc.Dir, args[1:])
				case "installpkg":
					code = goInstallpkg("/", absArgs(hc.Dir, args[1:]))
				case "upgradepkg":
					code = goUpgradepkg("/", absArgs(hc.Dir, args[1:]))
				case "removepkg":
					code = goRemovepkg("/", absArgs(hc.Dir, args[1:]))
				}
				if code != 0 {
					return interp.NewExitStatus(uint8(code))
				}
				return nil
			}
		}
		return next(ctx, args)
	}
}

// absArgs：把非选项的相对路径按解释器当前目录补成绝对路径
func absArgs(dir string, args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && a != "" && !path.IsAbs(a) && dir != "" {
			a = path.Join(dir, a)
		}
		out = append(out, a)
	}
	return out
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// installRunner 把当前可执行文件放进构建根（<root>/bin/sab）。
// 构建根里没有它就没有执行入口，构建一律先确保它在，再拿它解释 SlackBuild。
func installRunner(root string) error {
	if root == "" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("取不到自身路径：%w", err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	src, err := os.Stat(exe)
	if err != nil {
		return err
	}
	dst := filepath.Join(root, "bin", "sab")
	if st, err := os.Stat(dst); err == nil && st.Size() == src.Size() && !src.ModTime().After(st.ModTime()) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// writePkgRecordDocker：glibc raw 换根后补包记录，走 docker cp，不用 sh -c。
func (a *App) writePkgRecordDocker(cid, base, logf string) error {
	if err := runToLog(exec.Command("docker", "exec", cid, "mkdir", "-p", "/var/log/packages"), logf); err != nil {
		return err
	}
	f, err := os.CreateTemp("", "pkgrec-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := fmt.Fprintf(f, "PACKAGE NAME:  %s\n", base); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return runToLog(exec.Command("docker", "cp", f.Name(), cid+":/var/log/packages/"+base), logf)
}
