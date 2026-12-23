# patches

全仓补丁集中在这里，SAB 与 SAI 都不再各自维护 `patches/`。

跨项目共用的补丁，SAB 与 SAI 之外的第三方源码改动放这里，按上游项目分目录：

```
patches/<上游项目>/<补丁名>.patch
```

约定：

- 文件名 `<包名>-<改动摘要>.patch`，例如 `bash-fix-loongarch-jump.patch`
- 一律 `-p1` 应用，补丁头两行为 `--- a/<路径>` / `+++ b/<路径>`
- SlackBuild 补丁放 `patches/slackbuild/`，initrd 补丁放 `patches/initrd/`
- 内核补丁放 `patches/linux/`；SAB 编译前执行 `go generate ./...`，拷贝到 `SAB/go/kerneldata/oldworld/` 供 `//go:embed` 打包
- 每个补丁在提交说明里写清失败现象与适用版本

