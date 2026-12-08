// SAI —— Slackware loongarch64 自动安装器。
//
// 单二进制，无参数启动。两个前端：终端（tcell）和网页（net/http），
// 共用同一份全局 State；写操作先校验控制权。
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"sai/internal/detect"
	"sai/internal/disk"
	"sai/internal/flow"
	"sai/internal/log"
	"sai/internal/state"
	"sai/internal/term"
	"sai/internal/web"
)

func main() {
	logPath := "/var/log/sai.log"
	if os.Geteuid() != 0 {
		logPath = "/tmp/sai.log"
	}
	if err := log.Init(logPath); err != nil {
		log.Init("/tmp/sai.log")
	}
	defer log.Close()

	log.Step("SAI 启动：%s", time.Now().Format("2006-01-02 15:04:05"))

	// 非交互模式：给容器 / CI 用，无 UI，退出码即结果
	if os.Getenv("SAI_AUTO") == "1" {
		os.Exit(runAuto())
	}

	env := detect.Probe()
	log.Info("环境：显示器=%v 串口=%v 安装介质根=%v", env.Display, env.Serial, env.FromISO)
	if env.Cmdline != "" {
		log.Info("cmdline: %s", env.Cmdline)
	}

	// cmdline 里的 sai.* 作为默认值来源
	cfg := &flow.Config{
		Scheme:   0,
		PkgMode:  pick(env.PkgMode, "full"),
		TZ:       pick(env.TZ, "Asia/Shanghai"),
		Hostname: pick(env.Hostname, "slackware"),
		SrcDir:   flow.NormalizeSrc(""),
		Target:   "/mnt",
	}

	st := state.Get()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// 先起 Web：失败只标不可用，不阻断终端
	srv, port, err := web.Start(ctx, cfg)
	if err != nil {
		st.SetWeb(false, 0)
		log.Warn("web 启动失败：%v", err)
	} else {
		st.SetWeb(true, port)
		log.Step("网页控制台：http://<本机IP>:%d", port)
	}

	// 有屏或有串口才初始化终端；真无头只留 Web
	if env.Display || env.Serial {
		mono := !env.Display && env.Serial
		if err := term.Run(ctx, mono, env.Lang); err != nil {
			log.Warn("终端初始化失败，退回网页模式：%v", err)
		}
	} else {
		log.Warn("没有检测到显示输出，也没有 console=ttyS，进入无头模式，仅提供网页")
		<-ctx.Done()
	}

	// 退出顺序：先 Shutdown，再关 screen（term.Run 已 Fini），最后等 goroutine 收敛
	if srv != nil {
		sctx, c := context.WithTimeout(context.Background(), 3*time.Second)
		srv.Shutdown(sctx)
		c()
	}
	log.Step("SAI 退出")
	time.Sleep(100 * time.Millisecond)
}

func pick(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// runAuto 是无人值守路径：所有输入来自环境变量，不打终端、不起 Web。
//
//	SAI_AUTO=1 SAI_DISK=/dev/loop0 SAI_SCHEME=swap|noswap SAI_PKG=full|base
//	SAI_TZ= Asia/Shanghai  SAI_HOST= SAI_ROOTPASS=  SAI_SRC=/cdrom SAI_TARGET=/mnt
//	SAI_ALLOW_LOOP=1  SAI_NO_NVRAM=1
func runAuto() int {
	env := detect.Probe()

	scheme := disk.EFIOnly
	if os.Getenv("SAI_SCHEME") == "swap" {
		scheme = disk.EFIWithSwap
	}

	cfg := &flow.Config{
		Disk:     os.Getenv("SAI_DISK"),
		Scheme:   scheme,
		PkgMode:  pick(os.Getenv("SAI_PKG"), pick(env.PkgMode, "base")),
		TZ:       pick(os.Getenv("SAI_TZ"), pick(env.TZ, "Asia/Shanghai")),
		Hostname: pick(os.Getenv("SAI_HOST"), pick(env.Hostname, "slackware")),
		RootPass: pick(os.Getenv("SAI_ROOTPASS"), "sai"),
		User:     os.Getenv("SAI_USER"),
		UserPass: os.Getenv("SAI_USERPASS"),
		SrcDir:   flow.NormalizeSrc(os.Getenv("SAI_SRC")),
		Target:   pick(os.Getenv("SAI_TARGET"), "/mnt"),
	}

	if cfg.Disk == "" {
		log.Error("SAI_AUTO 需要 SAI_DISK")
		return 2
	}
	log.Step("自动模式：disk=%s scheme=%v pkg=%s src=%s target=%s",
		cfg.Disk, scheme, cfg.PkgMode, cfg.SrcDir, cfg.Target)

	st := state.Get()
	st.SetPhase(state.Running)
	if err := flow.Auto(context.Background(), cfg, &flow.Result{}, nil); err != nil {
		log.Error("安装失败：%v", err)
		st.SetError(err.Error())
		return 1
	}
	st.SetPhase(state.Done)
	log.Step("安装完成")
	return 0
}
