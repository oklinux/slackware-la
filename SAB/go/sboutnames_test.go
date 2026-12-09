package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 复现 2026-12-08 的坑：glibc 被 glibc-zoneinfo 前缀命中而整步跳过
func TestSbOutNamesGlibc(t *testing.T) {
	dir := t.TempDir()
	sb := `#!/bin/sh
VERSION=2.44
/sbin/makepkg -l y -c n $TMP/glibc-profile-${VERSION}${VERTAG}-$SLACKWARE_ARCH-${BUILD}${TAG}.txz
/sbin/makepkg -l y -c n $TMP/glibc-i18n-${VERSION}${VERTAG}-$SLACKWARE_ARCH-${BUILD}${TAG}.txz
/sbin/makepkg -l y -c n $TMP/aaa_glibc-solibs-${VERSION}${VERTAG}-$SLACKWARE_ARCH-${BUILD}${TAG}.txz
/sbin/makepkg -l y -c n $TMP/glibc-${VERSION}${VERTAG}-$SLACKWARE_ARCH-${BUILD}${TAG}.txz
`
	if err := os.WriteFile(filepath.Join(dir, "glibc.SlackBuild"), []byte(sb), 0o644); err != nil {
		t.Fatal(err)
	}
	names := sbOutNames(dir)
	want := map[string]bool{"glibc": true, "glibc-profile": true, "glibc-i18n": true, "aaa_glibc-solibs": true}
	if len(names) != len(want) {
		t.Fatalf("解析出 %d 个名字：%v", len(names), names)
	}
	for _, n := range names {
		if !want[n] {
			t.Fatalf("多了不该有的产出名：%s", n)
		}
	}
	// zoneinfo 是另一个独立包，不能被当成 glibc 的产物
	if hitOutNames("glibc-zoneinfo-2026f-noarch-1.txz", "glibc", dir, names) {
		t.Fatal("glibc-zoneinfo 仍被当成 glibc 的产物")
	}
	if !hitOutNames("glibc-2.44-loong64-1.txz", "glibc", dir, names) {
		t.Fatal("glibc 主包没被认出来")
	}
}

// gcc 这类同源多包仍要能命中
func TestSbOutNamesGcc(t *testing.T) {
	dir := t.TempDir()
	sb := `PKGNAM=gcc
/sbin/makepkg -l y -c n $TMP/gcc-${VERSION}-$ARCH-${BUILD}.txz
/sbin/makepkg -l y -c n $TMP/gcc-g++-${VERSION}-$ARCH-${BUILD}.txz
`
	if err := os.WriteFile(filepath.Join(dir, "gcc.SlackBuild"), []byte(sb), 0o644); err != nil {
		t.Fatal(err)
	}
	names := sbOutNames(dir)
	if !hitOutNames("gcc-16.2.0-loong64-1.txz", "gcc", dir, names) {
		t.Fatal("gcc 主包没命中")
	}
	if !hitOutNames("gcc-g++-16.2.0-loong64-1.txz", "gcc", dir, names) {
		t.Fatal("gcc-g++ 子包没命中")
	}
	// 解析不出产出名时退回旧前缀逻辑，不能把已有产物全判空
	if !hitOutNames("unknown-1.0-loong64-1.txz", "unknown", t.TempDir(), nil) {
		t.Fatal("回退前缀逻辑失效")
	}
}
