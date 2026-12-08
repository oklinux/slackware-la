// Package run 统一封装命令执行：超时、stdout/stderr 分离、退出码、全量落日志。
//
// 分区和格式化一律用结构化参数传，不拼 shell 字符串；执行前把完整命令行
// 打进日志，出问题能一眼看出格式化的是哪块盘。
package run

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"sai/internal/log"
)

// DefaultTimeout 是单条命令的默认超时。mkfs 大分区、installpkg 大批量都在这以内。
const DefaultTimeout = 30 * time.Minute

// Result 保留原始输出，方便业务层再解析。
type Result struct {
	Out string
	Err string
}

// Do 执行命令，失败时返回包了上下文的 error。
func Do(ctx context.Context, name string, args ...string) (*Result, error) {
	return DoTimeout(ctx, DefaultTimeout, name, args...)
}

// DoTimeout 带显式超时执行。
func DoTimeout(ctx context.Context, timeout time.Duration, name string, args ...string) (*Result, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb

	log.Info("exec: %s %s", name, strings.Join(args, " "))

	err := cmd.Run()
	res := &Result{Out: out.String(), Err: errb.String()}
	if res.Out != "" {
		log.Info("  out: %s", strings.TrimSpace(res.Out))
	}
	if res.Err != "" {
		log.Info("  err: %s", strings.TrimSpace(res.Err))
	}

	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return res, fmt.Errorf("%s %s: 超时 %s", name, strings.Join(args, " "), timeout)
		}
		return res, fmt.Errorf("%s %s: %v (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(res.Err))
	}
	return res, nil
}

// Quiet 执行且不把 stdout 打进日志，适合 parted -s 这类输出很吵的命令。
func Quiet(ctx context.Context, name string, args ...string) (*Result, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb

	log.Info("exec: %s %s", name, strings.Join(args, " "))

	err := cmd.Run()
	res := &Result{Out: out.String(), Err: errb.String()}
	if err != nil {
		return res, fmt.Errorf("%s %s: %v (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(res.Err))
	}
	return res, nil
}
