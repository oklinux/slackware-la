package web

import (
	"context"
	"os/exec"
	"time"
)

// execShell 供出错排查用，单条命令 60 秒超时。
func execShell(cmdline string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/sh", "-c", cmdline).CombinedOutput()
	return string(out), err
}
