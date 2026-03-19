# ChromiumDL

快速查询指定大版本的 Chromium 夜间构建下载链接的小工具。

只需要输入一个 **大版本号**，就能直接拿到对应平台的最新可用构建信息，包括**完整版本号、构建号和下载直链**，省去手动翻 GCS 目录和反复比对版本的麻烦。

支持平台：

- Windows
- Mac Apple Silicon
- Mac Intel
- Linux

输出内容：

- 完整版本号
- 构建号
- 直链下载地址

## 快速开始

运行：

```powershell
go run .\main.go
```

构建：

```powershell
powershell -ExecutionPolicy Bypass -File .\build.ps1
```

构建产物输出到 `dist\`：

- `chromium_dl_windows.exe`
- `chromium_dl_darwin`
- `chromium_dl_linux`

## GitHub Actions

- 推送到 `main` 或提交 PR 时会自动构建
- 推送标签（如 `v1.0.0`）时会自动创建 GitHub Release
- Release 会附带 Windows、macOS、Linux 的构建产物
- macOS 和 Linux 产物在打包前会自动添加执行权限

## 截图

运行界面：

![界面截图](assets/界面截图.png)

查询结果：

![结果截图](assets/结果截图.png)

## 说明

- Windows：从 ZIP 内 `.manifest` 文件提取版本号
- Mac：从 ZIP 路径中的 `Versions/x.x.x.x/` 提取版本号
- Linux：按 branch position 范围推断最新构建
- 依赖 `Chromium Dash` 和 `Google Storage` 接口（请自行解决网络问题）

## License

本项目基于 `MIT License` 开源，详见 `LICENSE`。
