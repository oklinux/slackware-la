package main

import (
	"strings"
	"testing"
)

func TestPkgInstallCmdUsesUpgradepkg(t *testing.T) {
	c := &Config{Root: "/tmp/sab", Sysroot: "/root/sai-build/fullroot", Out: "/tmp/sab/out/packages", DoChroot: true}
	a := &App{cfg: c, sbx: &Sandbox{cfg: c}}
	cmd := a.pkgInstallCmd("libproxy-0.5.12-loong64-1.txz")
	if cmd == nil {
		t.Fatal("nil cmd")
	}
	if cmd.Args[0] != "chroot" || cmd.Args[1] != c.Sysroot {
		t.Fatalf("args=%v", cmd.Args)
	}
	joined := strings.Join(cmd.Args, " ")
	for _, want := range []string{"/sbin/upgradepkg", "--install-new", "--reinstall", "--terse", "/__sai/out/packages/libproxy-0.5.12-loong64-1.txz"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q missing %q", joined, want)
		}
	}
}

func TestPkgInstallCmdHostRoot(t *testing.T) {
	c := &Config{Root: "/tmp/sab", Sysroot: "/root/sai-build/fullroot", Out: "/tmp/sab/out/packages"}
	a := &App{cfg: c, sbx: &Sandbox{cfg: c}}
	cmd := a.pkgInstallCmd("x-1-loong64-1.txz")
	if cmd == nil || cmd.Args[0] != "upgradepkg" {
		t.Fatalf("cmd=%v", cmd)
	}
	foundRoot := false
	for _, kv := range cmd.Env {
		if kv == "ROOT="+c.Sysroot {
			foundRoot = true
		}
	}
	if !foundRoot {
		t.Errorf("missing ROOT env in %v", cmd.Env)
	}
}
