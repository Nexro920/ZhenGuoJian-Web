# AGENTS.md

本文档供 AI 编程助手快速定位代码边界与并发约束，减少无效检索。

## 1. 架构边界

本项目为纯 Go（`CGO_ENABLED=0`）单文件自托管 Web 服务，内嵌原生 ES Module 前端，无 Node/打包工具链。

- **`core/`（站源与核心引擎，单包 `duanjuapp/native/core`）**
  - `app_runtime.go`：统一 JSON 分派入口 `NativeRequest(json) -> json`，管理单例 `nativeState.engine`。
  - `web_bridge.go`：向 `web/` 暴露的进程内桥接函数（`LoadCoverFile`、`PrepareHEICCover`、`ExtractHEICWebFrame`、`CompletedDownloadFile`、`LocalEpisodeFile`、`ShutdownEngine`）。
  - `provider_*.go`：11 个内置站源的请求、签名、目录解析与取流（含 `core/hgsign` 红果 V5 签名与 `ttEncrypt` 匿名注册、`provider_huangguo_ai.go` 公开 JSON 与镜像自动发现、`network_dial.go` IPv4 优先拨号；**Go `regexp` 基于 RE2，不支持 `(?=...)` 等前瞻语法**，多线路截断须用显式字符串定位）。
  - `app_stream.go` / `app_downloads.go`：核心内部回环流代理与分集下载调度。
  - 新增站源需同步接入：`provider_huangguo.go`、`provider_media.go`、`app_categories.go`、`app_cover_metadata.go`、`app_runtime.go` 及 `web/store.go`（`allKnownSources`）。
- **`web/`（HTTP 服务端、实时解密重封装与多用户存储，`package main`）**
  - `main.go`：CLI 参数解析、单实例探测（`probeExistingInstance`）与端口自动顺延回退（`listenWithFallback`）、默认同级 `data/` 目录定位（`defaultDataDirectory`）、默认自动打开浏览器（`defaultAutoOpen`，支持 `ZGJ_OPEN`/`ZGJ_NO_OPEN`）、核心初始化（`action: "initialize"`）与优雅退出。
  - `server.go` / `server_test.go`：HTTP 路由（`/api/*` 与内嵌静态资源）、流会话管理、站源并发连通性探测（`POST /api/sources/check`、`handleSourcesCheck`）、预加载缓存、可拖动 H.264 实时转码（`serveH264Transcode` + `beginTranscodeSession` 同令牌进程抢占与 `transcodeSlots` 上限 2 路并发控制）、静态资源热覆盖（`-ui-dir`）及服务端单元测试。
  - `cenc.go` / `hls_mux.go` / `converter.go`：纯 Go ISO/IEC 23001-7 `cenc-aes-ctr` MP4 HTTP Range 实时流解密（含 `moov` 预热与首段明文缓存）、HLS 同源重写与伪装 `.ts` 头剥离、离线下载转封装标准 MP4，以及 `findFFmpegBinary()`（优先查找同级 `bin/ffmpeg.exe`，再回退系统 `PATH`）。
  - `heic_cover.go`：HEIC 封面纯 Go HEVC 帧提取、单帧 MP4 封装与可选宿主机 FFmpeg 转码缓存。
  - `store.go`：多用户权限、密码校验、追剧/历史记录按用户分文件存储（`users/<id>/*.json`）；`allKnownSources` 默认全部站源 `Restricted: false`，并通过 `blockedSourceIDs` 屏蔽 `huangdou` 与 `cloudfront`（对外开放 9 个活跃站源）；备份格式（`schema: 1`）与移动端客户端严格互通，修改字段须保持向后兼容。
- **`web/ui/`（内嵌响应式 PWA 前端，通过 `embed` 打包）**
  - `api.js`（接口封装与令牌管理）、`vendor/hls.min.js`（内嵌本地 HLS 运行时，优先同源加载）、`player.js`（双 `<video>` 预缓冲与 `videoWidth > 0` 有效画面门控、同剧可用线路记忆、`hls.js`、编码探测与 `videoWidth === 0` 自动切换 H.264 转码流、弹幕与移动端触控手势）、`app.js`（手机/平板/电脑/电视自适应视图状态机，探索/搜索分页通过 `_updateGridPaginationDOM` 增量追加卡片并保持滚动位置，设置页含站源并发检测）、`styles.css`。开发时可用 `-ui-dir web/ui` 免重编调试；直接修改后须重编根目录 `zhenguojian-web.exe` 才能在嵌入式发布版中生效。

## 2. 线程与并发约束

- **禁止持锁执行阻塞 I/O**：`net/http` 每个请求运行在独立 goroutine。`webStore.mu`、`webAppServer` 会话锁及 `core` 内 `engine.mu` / `downloads.mu` 仅保护内存状态与短临界区；**严禁在持锁期间调用 `core.NativeRequest`、发起上游网络请求、解析大文件或执行转码**。
- **锁顺序与状态隔离**：`web/store.go`（`ws.mu`）与 `core` 内部锁相互独立，禁止在 `core` 回调或持锁路径中反向调用 `webStore`，避免死锁。磁盘持久化统一采用「写同目录临时文件 + `os.Rename` 原子替换」。
- **流媒体与封面并发控制**：
  - `cenc.go` 的解密流须支持浏览器并发多分片 HTTP `Range` 读取，只读共享解析后的 `moov` 采样表，底层文件读取使用 `io.ReaderAt`（`ReadAt`）而非共享游标的 `Seek+Read`。
  - `heic_cover.go` 与封面拉取须保持并发信号量限流与同 Key 合并，防止首屏大量卡片触发上游限流或内存峰值。
- **后台协程生命周期**：`converter.run(ctx)` 与 `store.runBackgroundFollowChecker(ctx)` 必须监听 `ctx.Done()` 及时退出；进程退出顺序固定为 `httpServer.Shutdown` -> 后台任务停止 -> `core.ShutdownEngine()` -> 清理 `web_tmp`。
- **前端异步竞态防护**：
  - `player.js` 切集与双 `<video>` 预缓冲必须校验递增请求序号，丢弃过期异步结果；清空备用 `<video>` 的 `src` 时需屏蔽空源触发的 `error` 事件，避免误触发线路降级。
  - 移动端播放手势需隔离 `pointerup` 与浏览器合成 `mousemove` / `dblclick` 的二次触发竞态。

## 3. 构建与校验方式

- **默认配置与运行时**：`core/app_build.go` 默认 `buildAllSources = "true"`，`web/store.go` 通过 `blockedSourceIDs` 屏蔽已失效的 `huangdou` 与 `cloudfront`，对外开放其余 9 个活跃站源；Windows 开箱版本依赖根目录预编译的 `zhenguojian-web.exe`、一键脚本（`一键启动.bat` / `后台启动.bat` / `停止服务.bat` / `重新编译并启动.bat`）及 `bin/` 下的 FFmpeg 组件。自动化测试与无头验证一律开启 `DISABLE_REMOTE_IMAGES=true`（或 `-disable-images`），不要下载或读取真实站源图片。
- **静态检查与单元测试**：
  ```bash
  gofmt -s -w ./core ./web
  go vet ./...
  # Windows / CGO_ENABLED=0 环境：
  DISABLE_REMOTE_IMAGES=true go test ./...
  # 支持 CGO 的环境可加 -race：
  DISABLE_REMOTE_IMAGES=true go test -race ./...
  ```
- **本地运行、重编译与跨平台构建**：
  ```bash
  # 开发运行（前端热调试可加 -ui-dir web/ui -disable-images -open=false）
  go run ./web

  # 修改 Go 或 web/ui/ 后重建根目录 Windows 可执行文件（或双击 重新编译并启动.bat）
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.appVersion=1.0.13+113" -o ./zhenguojian-web.exe ./web

  # 构建当前主机单文件二进制（输出至 dist/，不含 bin/）
  python scripts/build.py

  # 交叉编译全部平台二进制（Windows / Linux amd64+arm64 / macOS arm64+amd64）
  python scripts/build.py --os all
  ```
- **发布版本更新**：同步更新根目录 `VERSION` 与 `web/main.go` 中的默认 `appVersion`（保持 `x.y.z+build` 格式以兼容更新校验正则）。
