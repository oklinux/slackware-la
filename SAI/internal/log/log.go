// Package log 提供环形缓冲与文件双写的运行日志。
//
// 环形缓冲按 seq 递增编号对外暴露，不能用切片下标——回绕后下标就失效了。
// Web 端 GET /api/log?since=N 依赖这个 seq 做增量拉取。
package log

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// Line 是一条日志。
type Line struct {
	Seq   int    `json:"seq"`
	Time  string `json:"time"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

const ringSize = 2000

var (
	mu     sync.Mutex
	buf    = make([]Line, ringSize)
	next   = 1 // 下一条要写入的 seq，从 1 开始
	oldest = 1 // 缓冲里最旧一条的 seq
	first  = true
	file   *os.File
)

// Init 打开日志文件，失败只降级为仅内存，不阻断安装流程。
func Init(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	file = f
	return nil
}

// Close 刷新并关闭日志文件。
func Close() {
	mu.Lock()
	defer mu.Unlock()
	if file != nil {
		file.Sync()
		file.Close()
		file = nil
	}
}

func add(level, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	now := time.Now().Format("2006-01-02 15:04:05")

	mu.Lock()
	defer mu.Unlock()

	l := Line{Seq: next, Time: now, Level: level, Msg: msg}
	buf[next%ringSize] = l
	next++
	if next-oldest > ringSize {
		oldest = next - ringSize
	}

	if file != nil {
		fmt.Fprintf(file, "%s [%-5s] %s\n", now, level, msg)
		file.Sync()
	}
}

// Info 记录一般信息。
func Info(format string, a ...any) { add("INFO", format, a...) }

// Step 记录流程步骤，终端和网页都会高亮。
func Step(format string, a ...any) { add("STEP", format, a...) }

// Warn 记录可继续的异常。
func Warn(format string, a ...any) { add("WARN", format, a...) }

// Error 记录导致任务失败的异常。
func Error(format string, a ...any) { add("ERR", format, a...) }

// Tail 返回最近 n 条，供终端渲染用。
func Tail(n int) []Line {
	mu.Lock()
	defer mu.Unlock()
	if n <= 0 || n > int(next-oldest) {
		n = int(next - oldest)
	}
	out := make([]Line, 0, n)
	for seq := next - n; seq < next; seq++ {
		if seq < oldest {
			continue
		}
		out = append(out, buf[seq%ringSize])
	}
	return out
}

// Since 返回 seq 之后的增量。
// gap 为 true 表示 since 已经滑出缓冲，前端应当整屏重画而不是假装连续。
func Since(since int) (lines []Line, oldestSeq int, nextSeq int, gap bool) {
	mu.Lock()
	defer mu.Unlock()

	oldestSeq, nextSeq = oldest, next
	if since < oldest-1 {
		return nil, oldestSeq, nextSeq, true
	}
	if since < oldest {
		since = oldest - 1
	}
	for seq := since + 1; seq < next; seq++ {
		lines = append(lines, buf[seq%ringSize])
	}
	return lines, oldestSeq, nextSeq, false
}
