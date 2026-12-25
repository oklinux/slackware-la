package main

import "testing"

func TestBuildTmpEnv(t *testing.T) {
	env := buildTmpEnv("/__sai/work/tmp/dbus")
	want := map[string]string{"TMP": "/__sai/work/tmp/dbus", "TMPDIR": "/tmp", "TEMP": "/tmp"}
	if len(env) != len(want) {
		t.Fatalf("buildTmpEnv=%v", env)
	}
	got := map[string]string{}
	for _, kv := range env {
		for i := 0; i < len(kv); i++ {
			if kv[i] == '=' {
				got[kv[:i]] = kv[i+1:]
				break
			}
		}
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s=%q, want %q", k, got[k], v)
		}
	}
}

func TestWithoutTmpEnv(t *testing.T) {
	in := []string{"PATH=/bin", "TMP=/old", "TMPDIR=/old", "TEMP=/old", "HOME=/root"}
	out := withoutTmpEnv(in)
	if len(out) != 2 || out[0] != "PATH=/bin" || out[1] != "HOME=/root" {
		t.Fatalf("withoutTmpEnv=%v", out)
	}
}
