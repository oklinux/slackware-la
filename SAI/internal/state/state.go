// Package state 保存安装器的全局状态：阶段、控制权、进度。
//
// 全局唯一实例，用 sync.RWMutex 保护。渲染和接口读快照走 RLock，
// 状态推进走 Lock。临界区必须短——绝不跨越命令执行，mkfs 跑三分钟
// 若持锁，/api/state 会全部卡死，前端会以为服务挂了。
package state

import (
	"sync"
	"time"
)

// Phase 是安装器所处阶段。
type Phase int

const (
	WaitingInput Phase = iota // 等用户操作
	Running                   // 正在执行链路，全部只读，锁死
	Error                     // 失败，可重试 / 切专家 / 进 shell
	Done                      // 完成，只剩重启与 chroot
)

func (p Phase) String() string {
	switch p {
	case WaitingInput:
		return "等待输入"
	case Running:
		return "执行中"
	case Error:
		return "出错"
	case Done:
		return "完成"
	}
	return "未知"
}

// Owner 表示控制权归属。
type Owner int

const (
	NoOwner Owner = iota
	Term          // 终端
	Web           // 浏览器
)

// ClaimTimeout 是空闲超时。只在 WaitingInput / Error 计时，Running 不计时。
const ClaimTimeout = 5 * time.Minute

// Snapshot 是对外暴露的值拷贝，渲染与接口一律用它。
type Snapshot struct {
	Phase     Phase     `json:"-"`
	PhaseName string    `json:"phase"`
	Owner     Owner     `json:"-"`
	OwnerName string    `json:"owner"`
	OwnerAddr string    `json:"owner_addr"`
	Progress  int       `json:"progress"`
	Task      string    `json:"task"`
	Step      string    `json:"step"`
	Err       string    `json:"err"`
	Port      int       `json:"port"`
	WebOK     bool      `json:"web_ok"`
	Started   time.Time `json:"started"`
}

// State 是全局状态。
type State struct {
	mu        sync.RWMutex
	phase     Phase
	owner     Owner
	ownerAddr string
	ownerSeen time.Time
	progress  int
	task      string
	step      string
	errMsg    string
	port      int
	webOK     bool
	started   time.Time
}

var global = &State{phase: WaitingInput, started: time.Now()}

// Get 返回全局实例。
func Get() *State { return global }

// Snapshot 拷出当前状态。
func (s *State) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Snapshot{
		Phase:     s.phase,
		PhaseName: s.phase.String(),
		Owner:     s.owner,
		OwnerName: ownerName(s.owner),
		OwnerAddr: s.ownerAddr,
		Progress:  s.progress,
		Task:      s.task,
		Step:      s.step,
		Err:       s.errMsg,
		Port:      s.port,
		WebOK:     s.webOK,
		Started:   s.started,
	}
}

func ownerName(o Owner) string {
	switch o {
	case Term:
		return "终端"
	case Web:
		return "网页"
	}
	return "无"
}

// SetPhase 推进阶段。进入 Running 时清空 err，进入 Error 时解除 Running 锁。
func (s *State) SetPhase(p Phase) {
	s.mu.Lock()
	s.phase = p
	if p != Error {
		s.errMsg = ""
	}
	if p == Done {
		s.progress = 100
	}
	s.mu.Unlock()
}

// SetProgress 更新进度和当前任务描述。
func (s *State) SetProgress(p int, task string) {
	s.mu.Lock()
	if p < 0 {
		p = 0
	}
	if p > 100 {
		p = 100
	}
	s.progress, s.task = p, task
	s.mu.Unlock()
}

// SetStep 更新当前步骤标识（自动模式里是 step 名，用于幂等校验）。
func (s *State) SetStep(step string) {
	s.mu.Lock()
	s.step = step
	s.mu.Unlock()
}

// SetError 记录失败原因并转入 Error。
func (s *State) SetError(msg string) {
	s.mu.Lock()
	s.errMsg = msg
	s.phase = Error
	s.mu.Unlock()
}

// SetWeb 记录 Web 服务是否可用与端口。
func (s *State) SetWeb(ok bool, port int) {
	s.mu.Lock()
	s.webOK, s.port = ok, port
	s.mu.Unlock()
}

// CanControl 判断调用方是否持有控制权。
// 执行期间不需要控制权——没人发指令，也不需要谁点按钮，只在等输入和出错时检查。
func (s *State) CanControl(o Owner) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.phase == Running {
		return false
	}
	return s.owner == o
}

// Claim 尝试取得控制权。返回是否成功，以及当前持有者。
// IP + cookie 的双因子校验在 web 层做，这里只负责归属与超时。
func (s *State) Claim(o Owner, addr string) (ok bool, cur Owner, curAddr string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Running 阶段所有抢占请求返回 409，由调用方转成 HTTP 状态。
	if s.phase == Running {
		return false, s.owner, s.ownerAddr
	}
	// 已有主且没超时，不放。
	if s.owner != NoOwner && s.owner != o {
		if (s.phase == WaitingInput || s.phase == Error) &&
			time.Since(s.ownerSeen) > ClaimTimeout {
			// 超时释放，允许重新认领
		} else {
			return false, s.owner, s.ownerAddr
		}
	}
	s.owner, s.ownerAddr = o, addr
	s.ownerSeen = time.Now()
	return true, o, addr
}

// Touch 刷新控制权活跃时间。
func (s *State) Touch() {
	s.mu.Lock()
	s.ownerSeen = time.Now()
	s.mu.Unlock()
}

// Release 主动释放控制权。
func (s *State) Release() {
	s.mu.Lock()
	s.owner, s.ownerAddr = NoOwner, ""
	s.mu.Unlock()
}

// Sweep 清理空闲超时的控制权，由后台定时器调用。
func (s *State) Sweep() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner == NoOwner {
		return false
	}
	if s.phase == Running || s.phase == Done {
		return false
	}
	if time.Since(s.ownerSeen) > ClaimTimeout {
		s.owner, s.ownerAddr = NoOwner, ""
		return true
	}
	return false
}
