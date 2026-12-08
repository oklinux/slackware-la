// Package detect 判定运行环境：有没有显示器、是不是串口、从哪启动。
//
// “有没有显示器”不能靠 tcell 初始化失败来判断——无显示器时它照样能初始化，
// 只是往一块没人看的 tty 写。只能看 drm 状态和 cmdline。
package detect

import (
	"os"
	"path/filepath"
	"strings"
)

// Env 是探测结果。
type Env struct {
	Display  bool   // 有 DRM 输出口 connected
	Serial   bool   // cmdline 里有 console=ttyS*
	FromISO  bool   // 从安装介质根启动
	Cmdline  string // 原始 /proc/cmdline
	Lang     string // sai.lang=
	PkgMode  string // sai.pkg=full|base
	TZ       string // sai.tz=
	Hostname string // sai.host=
}

// Probe 读环境。
func Probe() Env {
	var e Env
	if b, err := os.ReadFile("/proc/cmdline"); err == nil {
		e.Cmdline = strings.TrimSpace(string(b))
	}
	for _, kv := range strings.Fields(e.Cmdline) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			if strings.HasPrefix(kv, "console=ttyS") {
				e.Serial = true
			}
			continue
		}
		switch k {
		case "console":
			if strings.HasPrefix(v, "ttyS") {
				e.Serial = true
			}
		case "sai.lang":
			e.Lang = v
		case "sai.pkg":
			e.PkgMode = v
		case "sai.tz":
			e.TZ = v
		case "sai.host":
			e.Hostname = v
		}
	}
	e.Display = hasConnectedOutput()
	e.FromISO = isISORoot()
	// 容器里读到的是宿主内核，模拟测试时用这两个变量强制覆盖
	if v := os.Getenv("SAI_FAKE_DISPLAY"); v != "" {
		e.Display = v == "1"
	}
	if v := os.Getenv("SAI_FAKE_SERIAL"); v != "" {
		e.Serial = v == "1"
	}
	return e
}

// hasConnectedOutput 扫 /sys/class/drm/card*-*/status 是否有 connected。
func hasConnectedOutput() bool {
	dirs, err := filepath.Glob("/sys/class/drm/card*-*/status")
	if err != nil {
		return false
	}
	for _, p := range dirs {
		if b, err := os.ReadFile(p); err == nil {
			if strings.TrimSpace(string(b)) == "connected" {
				return true
			}
		}
	}
	return false
}

// isISORoot 看根挂载是不是安装介质。结果只影响提示文案，不影响权限模型。
func isISORoot() bool {
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		if f[1] == "/" {
			return strings.HasPrefix(f[2], "iso9660") ||
				strings.Contains(f[0], "loop") ||
				strings.Contains(f[0], "sr")
		}
	}
	return false
}
