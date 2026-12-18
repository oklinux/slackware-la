// Package term 是 tcell 终端后端。
//
// 主 goroutine 里 PollEvent 拿按键与尺寸事件，配合 time.Ticker 定时重绘，
// 一个 select 同时处理事件、定时刷新和退出信号。
// 终端文案全部 ASCII：内核控制台默认字体没有汉字字形，写中文只会得到方块。
package term

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gdamore/tcell/v2"

	"sai/internal/disk"
	"sai/internal/flow"
	"sai/internal/log"
	"sai/internal/state"
)

// UI 是终端界面。
type UI struct {
	scr  tcell.Screen
	st   *state.State
	mono bool // 串口无彩色

	// 向导状态
	page    int // 0 选盘 1 方案 2 包策略 3 参数 4 确认
	disks   []disk.Disk
	cursor  int
	scheme  disk.Scheme
	pkgMode string
	tz      string
	host    string
	pass    string
	field   int // 当前输入框
	msg     string

	logTop  int
	running bool
}

// Run 启动终端界面，阻塞到退出。
func Run(ctx context.Context, mono bool, envLang string) error {
	scr, err := tcell.NewScreen()
	if err != nil {
		return err
	}
	if err := scr.Init(); err != nil {
		return err
	}
	defer scr.Fini()

	ui := &UI{scr: scr, st: state.Get(), mono: mono, tz: "Asia/Shanghai", host: "slackware", pkgMode: "full"}
	ui.disks, _ = disk.List()
	ui.render()

	// PollEvent 会阻塞；放到单独 goroutine，主循环才能按时重绘进度
	evCh := make(chan tcell.Event, 16)
	go func() {
		for {
			ev := scr.PollEvent()
			if ev == nil {
				return
			}
			select {
			case evCh <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			ui.st.Sweep()
			ui.render()
		case ev := <-evCh:
			switch e := ev.(type) {
			case *tcell.EventResize:
				scr.Sync()
				ui.render()
			case *tcell.EventKey:
				if quit := ui.key(ctx, e); quit {
					return nil
				}
				ui.render()
			}
		}
	}
}

// ---- 渲染 ----

func (u *UI) style(rev bool) tcell.Style {
	if u.mono {
		if rev {
			return tcell.StyleDefault.Reverse(true)
		}
		return tcell.StyleDefault
	}
	base := tcell.StyleDefault.Background(tcell.ColorNavy).Foreground(tcell.ColorWhite)
	if rev {
		base = base.Reverse(true)
	}
	return base
}

func (u *UI) render() {
	u.scr.Clear()
	w, h := u.scr.Size()
	s := u.st.Snapshot()

	// 外框
	u.box(0, 0, w, h)
	u.put(2, 0, " SAI - Slackware LoongArch64 Installer ", true)

	phase := fmt.Sprintf("phase: %s   owner: %s", asciiPhase(s.Phase), asciiOwner(s.OwnerName))
	u.put(2, 1, phase, false)
	if s.WebOK {
		u.put(w-30, 1, fmt.Sprintf("web: http://<ip>:%d", s.Port), false)
	}

	body := 2
	if u.running || s.Phase == state.Running || s.Phase == state.Error || s.Phase == state.Done {
		u.drawProgress(s, body, w)
		u.drawLog(w, h, body+4)
	} else {
		u.drawWizard(body, w, h)
	}

	u.put(2, h-2, " Q quit   Up/Down move   Enter select   PgUp/PgDn log ", true)
	u.scr.Show()
}

func (u *UI) box(x, y, w, h int) {
	hs, vs := tcell.RuneHLine, tcell.RuneVLine
	for i := x + 1; i < x+w-1; i++ {
		u.scr.SetContent(i, y, hs, nil, u.style(false))
		u.scr.SetContent(i, y+h-1, hs, nil, u.style(false))
	}
	for j := y + 1; j < y+h-1; j++ {
		u.scr.SetContent(x, j, vs, nil, u.style(false))
		u.scr.SetContent(x+w-1, j, vs, nil, u.style(false))
	}
	u.scr.SetContent(x, y, tcell.RuneULCorner, nil, u.style(false))
	u.scr.SetContent(x+w-1, y, tcell.RuneURCorner, nil, u.style(false))
	u.scr.SetContent(x, y+h-1, tcell.RuneLLCorner, nil, u.style(false))
	u.scr.SetContent(x+w-1, y+h-1, tcell.RuneLRCorner, nil, u.style(false))
}

func (u *UI) put(x, y int, s string, rev bool) {
	for i, r := range s {
		u.scr.SetContent(x+i, y, r, nil, u.style(rev))
	}
}

func (u *UI) drawProgress(s state.Snapshot, y, w int) {
	task := s.Task
	if task == "" {
		task = "-"
	}
	u.put(2, y, fmt.Sprintf("[%3d%%] %s", s.Progress, task), true)

	barW := w - 8
	fill := s.Progress * barW / 100
	bar := strings.Repeat("#", fill) + strings.Repeat(".", barW-fill)
	u.put(3, y+1, "["+bar+"]", false)

	if s.Err != "" {
		u.put(2, y+2, "ERROR: "+s.Err, true)
	}
}

func (u *UI) drawLog(w, h, y int) {
	if y >= h-2 {
		return
	}
	lines := log.Tail(h - 3 - y)
	for i, l := range lines {
		txt := fmt.Sprintf("%3d %-5s %s", l.Seq, l.Level, trunc(l.Msg, w-12))
		u.put(2, y+i, txt, l.Level == "ERR")
	}
}

func trunc(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + ">"
}

func (u *UI) drawWizard(y, w, h int) {
	switch u.page {
	case 0:
		u.put(2, y, "Step 1/4  Select target disk (ALL DATA WILL BE ERASED)", true)
		for i, d := range u.disks {
			if i >= h-8 {
				break
			}
			mark := " "
			if i == u.cursor {
				mark = ">"
			}
			txt := fmt.Sprintf("%s %-16s %8s  %s", mark, d.Dev, d.Size, d.Model)
			if d.HasData {
				txt += "  [has data]"
			}
			u.put(3, y+2+i, txt, i == u.cursor)
		}
	case 1:
		u.put(2, y, "Step 2/4  Partition scheme", true)
		for i, t := range []string{"EFI + swap + root", "EFI + root"} {
			mark := " "
			if disk.Scheme(i) == u.scheme {
				mark = ">"
			}
			u.put(3, y+2+i, fmt.Sprintf("%s %s", mark, t), disk.Scheme(i) == u.scheme)
		}
	case 2:
		u.put(2, y, "Step 3/4  Package set", true)
		for i, t := range []string{"full (recommended)", "base (minimal)"} {
			m := map[int]string{0: "full", 1: "base"}[i]
			mark := " "
			if u.pkgMode == m {
				mark = ">"
			}
			u.put(3, y+2+i, fmt.Sprintf("%s %s", mark, t), u.pkgMode == m)
		}
	case 3:
		u.put(2, y, "Step 4/4  System settings", true)
		labels := []string{"Timezone", "Hostname", "Root password"}
		vals := []string{u.tz, u.host, strings.Repeat("*", len(u.pass))}
		for i := range labels {
			cur := ""
			if i == u.field {
				cur = "_"
			}
			u.put(3, y+2+i*2, fmt.Sprintf("%-14s %s%s", labels[i], vals[i], cur), i == u.field)
		}
		u.put(3, y+9, "Tab next field   Enter confirm", false)
	case 4:
		u.put(2, y, "Confirm - the selected disk will be wiped", true)
		dev := ""
		if u.cursor < len(u.disks) {
			dev = u.disks[u.cursor].Dev
		}
		u.put(3, y+2, fmt.Sprintf("disk    : %s", dev), false)
		u.put(3, y+3, fmt.Sprintf("scheme  : %s", map[disk.Scheme]string{0: "EFI+swap", 1: "EFI only"}[u.scheme]), false)
		u.put(3, y+4, fmt.Sprintf("packages: %s", u.pkgMode), false)
		u.put(3, y+5, fmt.Sprintf("tz/host : %s / %s", u.tz, u.host), false)
		u.put(3, y+7, "Press ENTER to start, ESC to go back", true)
	}
	if u.msg != "" {
		u.put(3, h-4, u.msg, true)
	}
}

func asciiPhase(p state.Phase) string {
	return map[state.Phase]string{
		state.WaitingInput: "waiting",
		state.Running:      "running",
		state.Error:        "error",
		state.Done:         "done",
	}[p]
}

func asciiOwner(s string) string {
	switch s {
	case "终端":
		return "term"
	case "网页":
		return "web"
	}
	return "none"
}

// ---- 输入 ----

// key 处理按键，返回 true 表示退出。
func (u *UI) key(ctx context.Context, e *tcell.EventKey) bool {
	s := u.st.Snapshot()

	if e.Key() == tcell.KeyCtrlC || (e.Rune() == 'q' || e.Rune() == 'Q') && s.Phase != state.Running {
		return true
	}

	switch s.Phase {
	case state.Running:
		return false
	case state.Error:
		switch e.Rune() {
		case 'r', 'R':
			u.running = true
			go u.startFlow(context.Background(), s.Step)
		case 's', 'S':
			u.shell()
		}
		return false
	case state.Done:
		if e.Key() == tcell.KeyEnter {
			u.put(2, 4, "Reboot requested. System will restart.", true)
			u.scr.Show()
		}
		return false
	}

	// 向导
	switch u.page {
	case 0:
		switch e.Key() {
		case tcell.KeyUp:
			if u.cursor > 0 {
				u.cursor--
			}
		case tcell.KeyDown:
			if u.cursor < len(u.disks)-1 {
				u.cursor++
			}
		case tcell.KeyEnter:
			if len(u.disks) == 0 {
				u.msg = "No disk found."
				return false
			}
			if err := disk.CheckTarget(u.disks[u.cursor]); err != nil {
				u.msg = err.Error()
				return false
			}
			u.page = 1
		}
	case 1:
		switch e.Key() {
		case tcell.KeyUp, tcell.KeyDown:
			if u.scheme == disk.EFIWithSwap {
				u.scheme = disk.EFIOnly
			} else {
				u.scheme = disk.EFIWithSwap
			}
		case tcell.KeyEnter:
			u.page = 2
		}
	case 2:
		switch e.Key() {
		case tcell.KeyUp, tcell.KeyDown:
			if u.pkgMode == "full" {
				u.pkgMode = "base"
			} else {
				u.pkgMode = "full"
			}
		case tcell.KeyEnter:
			u.page = 3
		}
	case 3:
		switch e.Key() {
		case tcell.KeyTab, tcell.KeyDown:
			u.field = (u.field + 1) % 3
		case tcell.KeyEnter:
			u.page = 4
		case tcell.KeyBackspace, tcell.KeyBackspace2:
			u.editBackspace()
		case tcell.KeyRune:
			u.editRune(e.Rune())
		}
	case 4:
		switch e.Key() {
		case tcell.KeyEnter:
			u.running = true
			go u.startFlow(context.Background(), "")
		case tcell.KeyEscape:
			u.page = 3
		}
	}
	return false
}

func (u *UI) editRune(r rune) {
	switch u.field {
	case 0:
		u.tz += string(r)
	case 1:
		u.host += string(r)
	case 2:
		u.pass += string(r)
	}
}

func (u *UI) editBackspace() {
	cut := func(s string) string {
		r := []rune(s)
		if len(r) == 0 {
			return s
		}
		return string(r[:len(r)-1])
	}
	switch u.field {
	case 0:
		u.tz = cut(u.tz)
	case 1:
		u.host = cut(u.host)
	case 2:
		u.pass = cut(u.pass)
	}
}

func (u *UI) startFlow(ctx context.Context, resume string) {
	defer func() { u.running = false }()

	dev := ""
	if u.cursor < len(u.disks) {
		dev = u.disks[u.cursor].Dev
	}
	cfg := &flow.Config{
		Disk:       dev,
		Scheme:     u.scheme,
		PkgMode:    u.pkgMode,
		TZ:         u.tz,
		Hostname:   u.host,
		RootPass:   u.pass,
		SrcDir:     "/cdrom",
		Target:     "/mnt",
		ResumeFrom: resume,
	}

	u.st.SetPhase(state.Running)
	err := flow.Auto(ctx, cfg, &flow.Result{}, nil)
	if err != nil {
		u.st.SetError(err.Error())
	} else {
		u.st.SetPhase(state.Done)
	}
}

func (u *UI) shell() {
	u.scr.Suspend()
	defer u.scr.Resume()
	log.Warn("进入 shell，exit 后回到安装器")
}
