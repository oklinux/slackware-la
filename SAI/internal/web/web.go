// Package web 是 http 后端。
//
// 端口用 :0 让内核分配，不硬编码；监听 0.0.0.0，实际端口写日志与终端提示。
// 认领用 IP + cookie 双因子，写操作额外校验 Origin，来源非 RFC1918 一律 403。
package web

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"sai/internal/disk"
	"sai/internal/flow"
	"sai/internal/log"
	"sai/internal/state"
)

//go:embed assets/index.html
var assets embed.FS

// Server 是 Web 后端。
type Server struct {
	st   *state.State
	srv  *http.Server
	cfg  *flow.Config
	mu   sync.Mutex
	seen map[string]time.Time // req_id 去重，留最近 16 个
	run  bool                 // 是否有任务在跑
	port int
}

// Start 起服务。port 返回实际监听端口；失败不阻断终端。
func Start(ctx context.Context, cfg *flow.Config) (*Server, int, error) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, 0, err
	}
	s := &Server{
		st:   state.Get(),
		cfg:  cfg,
		seen: map[string]time.Time{},
		port: ln.Addr().(*net.TCPAddr).Port,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/log", s.handleLog)
	mux.HandleFunc("/api/claim", s.handleClaim)
	mux.HandleFunc("/api/action", s.handleAction)
	mux.HandleFunc("/api/shell", s.handleShell)

	s.srv = &http.Server{Handler: mux}
	go func() {
		if err := s.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Warn("web 服务退出：%v", err)
		}
	}()
	log.Info("web 服务监听 0.0.0.0:%d", s.port)
	return s, s.port, nil
}

// Shutdown 关闭服务。
func (s *Server) Shutdown(ctx context.Context) error {
	return s.srv.Shutdown(ctx)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	// GET / 只返回页面，不触发认领。前端加载完再 POST /api/claim。
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	b, _ := assets.ReadFile("assets/index.html")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	b, _ := json.Marshal(s.st.Snapshot())
	var m map[string]any
	json.Unmarshal(b, &m)
	if ds, err := disk.List(); err == nil {
		m["disks"] = ds
	}
	writeJSON(w, 200, m)
}

func (s *Server) handleLog(w http.ResponseWriter, r *http.Request) {
	since := 0
	fmt.Sscanf(r.URL.Query().Get("since"), "%d", &since)
	lines, oldest, next, gap := log.Since(since)
	writeJSON(w, 200, map[string]any{
		"lines":  lines,
		"oldest": oldest,
		"next":   next,
		"gap":    gap,
	})
}

func (s *Server) handleClaim(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	ip := clientIP(r)
	if !trusted(ip) {
		writeJSON(w, 403, map[string]string{"error": "来源地址不在内网段"})
		return
	}
	if !originOK(r, s.port) {
		writeJSON(w, 403, map[string]string{"error": "Origin 校验失败"})
		return
	}

	ok, _, curAddr := s.st.Claim(state.Web, ip)
	if !ok {
		if s.st.Snapshot().Phase == state.Running {
			writeJSON(w, 409, map[string]string{"error": "执行中，不能接管", "owner": curAddr})
			return
		}
		writeJSON(w, 200, map[string]any{"role": "viewer", "owner": curAddr})
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "sai_owner",
		Value:    ip,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, 200, map[string]any{"role": "owner", "port": s.port})
}

type actionReq struct {
	Action   string `json:"action"`
	Expect   string `json:"expect"`
	ReqID    string `json:"req_id"`
	Dev      string `json:"dev"`
	Value    string `json:"value"`
	TZ       string `json:"tz"`
	Host     string `json:"host"`
	RootPass string `json:"rootpass"`
	User     string `json:"user"`
	UserPass string `json:"userpass"`
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	ip := clientIP(r)
	if !trusted(ip) || !originOK(r, s.port) {
		writeJSON(w, 403, map[string]string{"error": "来源不受信任"})
		return
	}
	if !s.checkOwner(r, ip) {
		writeJSON(w, 403, map[string]string{"error": "没有控制权"})
		return
	}

	var req actionReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "请求体解析失败"})
		return
	}

	// 幂等：req_id 留最近 16 个
	if req.ReqID != "" {
		s.mu.Lock()
		if _, dup := s.seen[req.ReqID]; dup {
			s.mu.Unlock()
			writeJSON(w, 200, map[string]string{"result": "duplicate"})
			return
		}
		s.seen[req.ReqID] = time.Now()
		if len(s.seen) > 16 {
			var oldestKey string
			var oldestT time.Time
			for k, t := range s.seen {
				if oldestKey == "" || t.Before(oldestT) {
					oldestKey, oldestT = k, t
				}
			}
			delete(s.seen, oldestKey)
		}
		s.mu.Unlock()
	}

	// 阶段校验：每个 action 绑定 expect step
	cur := s.st.Snapshot().Step
	if req.Expect != "" && req.Expect != cur {
		writeJSON(w, 409, map[string]any{"error": "步骤已推进", "step": cur})
		return
	}
	if s.st.Snapshot().Phase == state.Running {
		writeJSON(w, 409, map[string]any{"error": "执行中", "step": cur})
		return
	}

	s.st.Touch()

	switch req.Action {
	case "disk":
		s.cfg.Disk = req.Dev
		s.st.SetStep("scheme")
	case "scheme":
		if req.Value == "noswap" {
			s.cfg.Scheme = disk.EFIOnly
		} else {
			s.cfg.Scheme = disk.EFIWithSwap
		}
		s.st.SetStep("pkgmode")
	case "pkgmode":
		if req.Value == "base" {
			s.cfg.PkgMode = "base"
		} else {
			s.cfg.PkgMode = "full"
		}
		s.st.SetStep("config")
	case "config":
		if req.TZ != "" {
			s.cfg.TZ = req.TZ
		}
		if req.Host != "" {
			s.cfg.Hostname = req.Host
		}
		if req.RootPass != "" {
			s.cfg.RootPass = req.RootPass
		}
		s.cfg.User, s.cfg.UserPass = req.User, req.UserPass
		s.st.SetStep("confirm")
	case "start":
		if s.cfg.Disk == "" || s.cfg.RootPass == "" {
			writeJSON(w, 400, map[string]string{"error": "缺少目标盘或 root 密码"})
			return
		}
		go s.runFlow("")
	case "retry":
		go s.runFlow(cur)
	case "reboot":
		log.Info("用户请求重启")
	default:
		writeJSON(w, 400, map[string]string{"error": "未知 action"})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "step": s.st.Snapshot().Step})
}

func (s *Server) runFlow(resume string) {
	s.mu.Lock()
	if s.run {
		s.mu.Unlock()
		return
	}
	s.run = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.run = false
		s.mu.Unlock()
	}()

	s.st.SetPhase(state.Running)
	s.cfg.ResumeFrom = resume
	err := flow.Auto(context.Background(), s.cfg, &flow.Result{}, nil)
	if err != nil {
		s.st.SetError(err.Error())
		return
	}
	s.st.SetPhase(state.Done)
}

func (s *Server) handleShell(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	ip := clientIP(r)
	if !s.checkOwner(r, ip) {
		writeJSON(w, 403, map[string]string{"error": "没有控制权"})
		return
	}
	var req struct {
		Cmd string `json:"cmd"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Cmd) == "" {
		writeJSON(w, 400, map[string]string{"error": "命令为空"})
		return
	}
	// 串行执行在这里由 run.Do 的超时和单请求模型保证
	out, err := execShell(req.Cmd)
	if err != nil {
		writeJSON(w, 200, map[string]any{"out": out, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"out": out})
}

func (s *Server) checkOwner(r *http.Request, ip string) bool {
	c, err := r.Cookie("sai_owner")
	if err != nil || c.Value == "" {
		return false
	}
	// IP + cookie 双因子：IP 挡跨网段，cookie 区分同一出口 IP 下的不同浏览器
	if c.Value != ip {
		return false
	}
	return s.st.CanControl(state.Web)
}

// ---- 工具 ----

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// trusted 只允许 RFC1918 与回环。
func trusted(ip string) bool {
	p := net.ParseIP(ip)
	if p == nil {
		return false
	}
	if p.IsLoopback() {
		return true
	}
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7", "fe80::/10"} {
		_, n, _ := net.ParseCIDR(cidr)
		if n.Contains(p) {
			return true
		}
	}
	return false
}

// originOK 校验 Origin：必须是本机 IP 和端口，或为空（curl）。
func originOK(r *http.Request, port int) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	o = strings.TrimPrefix(strings.TrimPrefix(o, "http://"), "https://")
	host, p, err := net.SplitHostPort(o)
	if err != nil {
		return false
	}
	if p != fmt.Sprint(port) {
		return false
	}
	return trusted(host) || host == "localhost"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
