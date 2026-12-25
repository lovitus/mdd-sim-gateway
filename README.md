# MDD VoWiFi SIM Gateway (企业级多卡 VoWiFi / VoLTE 网关)

[![Release](https://img.shields.io/github/v/release/lovitus/mdd-sim-gateway)](https://github.com/lovitus/mdd-sim-gateway/releases/latest)
[![Platform](https://img.shields.io/badge/platform-Linux%20%7C%20Windows%20%7C%20macOS-green.svg)](https://github.com/lovitus/mdd-sim-gateway)
[![License](https://img.shields.io/badge/license-GPL--3.0--only-blue.svg)](LICENSE)

MDD VoWiFi SIM Gateway 是以 **Go Core、Go VoWiFi Provider 和跨平台统一 Agent** 为唯一生产运行时的智能卡与蜂窝网关。浏览器与远程 Agent 通过单一 HTTPS/WSS 入口连接 Core；线路配置、硬件会话、国家出口和通话生命周期分别由唯一权威 owner 管理，不再依赖旧版 Python Control、Docker 容器或 Asterisk。

---

## 🌟 核心特性与架构亮点

1. **不可变 Go 服务端发布与平滑在线更新**：
   - 经严格 `manifest.json` 与 SHA-256 校验后独立于调用方 `umask` 原子安装到版本化目录（预检强制校验 Linux `systemd >= 240`）；`install`、`start`、`restart` 严格分离。
   - `mdd-core`、`mdd-provider-apply`、`mdd-egress` 与单线路 `mdd-vowifi@<line>` 进程边界独立；支持语义化版本号对比、Core 受控更新维护，以及宿主机网络/链路抖动异常检测与防抖 `host_alert` 告警推送。
2. **解耦的国家出口与蜂窝借用中继**：
   - 每个蜂窝借用出口在 `mdd-egress` 内拥有固定回环 SOCKS5 中继端口（持久化于 `cellular-relays.json`）；借用租约续期、切换或回收仅切换中继上游，不会重启共享 `sing-box` 进程或中断无关国家的 VoWiFi 隧道。
3. **跨平台统一 Agent（Windows / macOS / Linux）与集群批量运维**：
   - 统一 `mdd-agent` 覆盖 **Linux amd64、Linux ARM64（含 systemd managed 与无 systemd reader 手动模式）、Windows amd64、macOS 15+ arm64 及 Universal**，支持无交互管道注册（`mdd-agent config enroll -stdin`）、终端可读自检（`mdd-agent doctor` / `status -summary`）及 Core 侧标签/区域/备注（`label`/`region`/`notes`）元数据管理。
   - Windows 支持同一 `MDDAgent` 服务下的显式授权普通用户连接与硬件管理（`mdd-agent service-access` 命令行及图形化授权/撤销卡片）与无读卡器主机按需 `SCardSvr` 空库存感知；`MDD Agent.exe` 桌面端采用**纯 Win32 原生托盘 + 按需加载/关闭自动销毁 Edge WebView2** 架构（内置 `/desktop` 8 视图工作台：`概览` / `通话` / `短信` / `读卡器与本地模式` / `本地代理池 & 订阅` / `eSIM (双源)` / `设备 · 4G · 车队` / `系统 · 通知 · 诊断`，并保留 `-ui=fyne` 回退开关），最小化或关闭至托盘后彻底释放全部 `msedgewebview2.exe` 子进程与临时回环端口（`0` 残留 WebView2 进程、`0` 监听端口）并保持已启动的本机 VoWiFi helper 后台常驻，在完整保留入网/4G WFP Fail-Closed 独占隔离/USB-IP 释放能力的同时全面对齐 Android 端体验：新增 **SimHubX/MDD 风格的分阶段 SIM / 蜂窝就绪引导管线**（本机独占 5 阶段 VoWiFi 进度条、共享模式 3 阶段 Core 托管进度条与蜂窝 Modem 4 阶段含 5 格信号强度进度条，按插卡→代理/IMEI→ePDG 隧道→IMS 注册→通话/短信逐阶段显式展示故障层级与一键修复动作，支持独占模式自动启动 VoWiFi、保存并立即启动/重连生效与 `ICCID 绑定` 页实时在位/VoWiFi 状态联动）、独立改造的远程 Core 操作员登录（零凭据 TLS 叶证书探测、TOFU 指纹确认固定、连接包/URL 剪贴板粘贴、DPAPI v2 会话/受信任指纹分离与吊销标记失败关闭、实时流暂停/恢复及 Core 账号切换）、本机独立 VoWiFi 引擎（静态链接 `AMR-WB/AMR-NB/G.711` 编解码与 framed stdio IPC、运营商预设与覆盖参数、1 秒重连倒计时及 `立即重试`、`自动注册` 开关）、双源 eSIM 工作台（本机离线 LPAd 与远程 Core 全网 `/v1/euiccs` 托管统一管理，严格执行 `ESIM_FINAL` 物理删除/删除通知永久留存/多重确认手动重放与跨模式常驻本机离线审计归档）、单读卡器 `Shared <-> Local` 独占交接、远程 Core 全网主机/线路目录与历史记录分页/删除管理、未截断 3×4 拨号盘与双行 `RichSelect` 软电话（接听/挂断/多来电列表/WASAPI 双向音频与 500ms 音频自检）、会话气泡短信页与一键验证码芯片、当前用户 DPAPI 加密持久化的**完整客户端本地代理池（单节点编辑、多行 URI/Base64/Clash YAML 批量导入、Clash YAML/Base64 订阅链接拉取同步、一键并发 UDP + 出口 IP/国家测速，以及按 SIM ICCID 绑定出口与必填 15 位 Luhn 注册 IMEI［未配置时自动应用预置默认 IMEI，出口默认直连，共享读卡器保持服务端路由不变］）**、本机 Telegram/SMTP 出站通知转发、未接来电与未读短信角标及纯 Go RE2 验证码提取、`%APPDATA%\MDD\desktop-prefs.json` 偏好持久化、单实例锁、版本偏差提示、脱敏内存滚动日志（`internal/redactedlog`）及一键 `.zip` 诊断包导出（`CGO_ENABLED=0` CLI/服务零音频与零 `sing-box` 依赖）；Linux 支持静态 IPv4、Ethernet ModemManager DHCPv4 蜂窝租约、`/dev/wwan*at*` 非 termios 串口容错及语音/数据借用共存；三大桌面/服务器平台启用 4G 时均强制独占隔离且 fail-closed。
   - macOS 严格限定于 Agent 接入（注册、Core 连接、PC/SC 读卡器共享与只读脱敏 `.zip` 诊断导出，默认 **PC/SC-only**），保留 Developer ID 签名（`8WPJLUNLY8`，本轮不公证）。
   - **Android 9+ 原生预览客户端**独立发布，采用 Material 3 DayNight Fragment 架构统一**登录态（全量远程线路/通话/短信/eSIM 协同）**与**离线本地模式（`libmddmobile.so` 驱动本地 eSIM `EUICCInfo2`/多厂商 ISD-R AID/无图标列表/改名/LPA `$` 预览/失败取消会话与物理删除/通知留存重放，以及本地 VoWiFi 通话/短信、5 阶段本机 VoWiFi / 3 阶段 Core 共享 `CardLifecycleGuide` 分阶段就绪引导［覆盖 `Home`/`Readers`/`Calls`/`Messages`/`Settings`，提供海外卡直连提醒、故障分层诊断、内联快捷配置卡 `保存并启动/重连 VoWiFi` 即时生效、新装默认 `autoRegisterOnLocal=false` 防漏 IP、手动 `停止 VoWiFi` 跨刷新持久化及崩溃安全 `Retry-After`/永久拒绝 WAL 账本］、内置 `sing-box` 完整本地代理池［单节点、多行 URI/Base64/Clash YAML 批量导入、HTTPS 订阅源同步与 URL 脱敏、并发 UDP + 出口国家一键测速、以及按 SIM (ICCID) 绑定出口与必填 15 位注册 IMEI（未自定义时自动使用预置默认 IMEI，出口默认直连/本机 VPN，代理模式下隔离宿主机 Fake-IP DNS 且失败关闭，共享读卡器保持服务端出口不变）］、EncryptedJsonStore 加密历史、启动时主动申请通知与后台保活权限及主页缺失提示、`CallStyle` 富通话/未接来电提醒/1-tap OTP 通知、底栏通话与短信红点未读数字角标、安卓本地 Telegram 与 SMTP 邮件外部通知转发［支持直连或走本地代理池节点并默认不重复转发远端 Core 事件］、Quick Settings 磁贴、EF_SPN/GID1/GID2 运营商预设与 `AMR-WB`）**，支持 USB CCID 读卡器默认自动连接、`CardTransport` BLE/USB 抽象与单所有者双模仲裁（本地 eSIM/VoWiFi ↔ 远程共享，含 `EUICC_WRITE` 互斥屏障）。最新增量提交已推进至 `8058f5ae`（PR #78，跨 Go Core / Linux·Windows·macOS PC/SC Agent / WebUI / Windows 桌面端 / Android 端统一 4 态资源生命周期 `active` / `migrated` / `offline` / `confirmed_removed`、主机瞬时读卡器槽位与 `device-presentation.db` schema v2 自动迁移消除重复离线幽灵读卡器，以及 4 平台 USB 物理端口拓扑与 Core 全网 `USBSerialVerified` 去重）与 `bdb394f5`（PR #79，加固 Android `AgentService.onStartCommand` 重入前台服务 `startForeground()` 提权；Hosted CI 行为先红后绿 `51848702122` → `51849157107`，145/145 单元测试 + `lintDebug` + R8/NDK + API 28/35 模拟器全绿，签名构建 `51851025939` `versionCode=366`，独立 Codex 复审 `APPROVE`），并在 Linux amd64 网关、Windows amd64 主机与 Android 13 实体机完成 3 端受控升级与只读核验（详见 [DEPLOYMENT.md](DEPLOYMENT.md) 与 [docs/status/README.md](docs/status/README.md)；`0` 通付费通话/`0` 条付费短信/`0` 次 eSIM 写操作，锁屏受限场景恢复与新正式发布标签仍在台账中单独跟踪）。
4. **同源浏览器软电话、双行富信息选择器、多通道通知与可观测性**：
   - 内置 WebUI 全站采用双行富信息选择器 `RichSelect`（显示线路昵称、手机号、首尾保留中间省略 ICCID、实时状态与即时检索），提供多区域/多系统 Agent 矩阵（关联已注册离线主机、版本对齐筛选与分系统一键部署命令）、特异性评分 VoWiFi 运营商模板引擎（完整保留 PR #59 英/法参数一致性、`P-Associated-URI`、RFC 7383 IKEv2 SKF 分片、混合 TCP/UDP `port-us` 监听、EDNS0 ECS 代理隔离解析、入站 `Session-Expires` 刷新与 `AMR-WB/16000`）、eSIM（标准物理删除 + 通知留存 + 多重确认手动重放）、飞书/Lark・企业微信・Bark 通知渠道与安全模板、`/readyz`・无 PII `/metrics`・`/v1/openapi.json`、脱敏诊断包与手动出口公网 IP 校验、日志级别/关键字过滤及可选[浏览器本地双声道录音](docs/features/local-recording.md)。

---

## 🚀 快速开始

### 1. 发行包下载（v2.3.0）

下载对应平台归档及同版本 `SHA256SUMS`，安装前请先校验 SHA-256 摘要（Linux：`sha256sum`，macOS：`shasum -a 256`，Windows：`Get-FileHash -Algorithm SHA256`）。`RELEASE.json` 记录精确源码 commit、tree 与资产摘要。

| 用途 | 固定下载入口 | 前提与部署说明 |
| --- | --- | --- |
| Linux amd64 服务端与 Agent | [mdd-2.3.0-linux-amd64.tar](https://github.com/lovitus/mdd-sim-gateway/releases/download/v2.3.0/mdd-2.3.0-linux-amd64.tar) | 服务端需 `systemd >= 240`，按下节安装；Agent 可独立按需启用 |
| Linux ARM64 Agent | [MDD-Agent-Linux-arm64.tar.gz](https://github.com/lovitus/mdd-sim-gateway/releases/download/v2.3.0/MDD-Agent-Linux-arm64.tar.gz) | glibc >=2.39、PC/SC、音频 helper；支持 [systemd managed 首装](agent/MODEM_AGENT.md#arm64-独立-managed-agent-首装) 与 [嵌入式手动部署](agent/MODEM_AGENT.md#嵌入式设备手动部署) |
| Windows amd64 Agent | [MDD-Agent-Windows-amd64.tar.gz](https://github.com/lovitus/mdd-sim-gateway/releases/download/v2.3.0/MDD-Agent-Windows-amd64.tar.gz) | [服务安装、升级与普通用户连接授权](agent/MODEM_AGENT.md#windows)；未做 Authenticode 签名 |
| macOS arm64 Agent | [MDD-Agent-macOS-arm64.tar.gz](https://github.com/lovitus/mdd-sim-gateway/releases/download/v2.3.0/MDD-Agent-macOS-arm64.tar.gz) | macOS 15+ Apple Silicon；Developer ID 签名，未公证；默认 PC/SC-only |
| macOS Universal Agent | [MDD-Agent-macOS-universal.tar.gz](https://github.com/lovitus/mdd-sim-gateway/releases/download/v2.3.0/MDD-Agent-macOS-universal.tar.gz) | macOS 15+ arm64/x86_64；Developer ID 签名，未公证；Intel 实体硬件验收单列 |
| Android 9+ 原生客户端（预览） | [android-preview-v2.3.0](https://github.com/lovitus/mdd-sim-gateway/releases/tag/android-preview-v2.3.0) | 稳定 preview 签名与包名，支持覆盖升级兼容预览版；读卡器可选 |

### 2. Linux 服务端首次安装与受控升级

目标主机需具备 Linux `systemd >= 240`、`realpath`、`curl`、`openssl`、`timeout` 及标准 `useradd`/`groupadd`/`nologin` 工具，无需 Git、Python 或 Docker：

```bash
mkdir mdd-install
tar -xf mdd-2.3.0-linux-amd64.tar -C mdd-install
cd mdd-install
# 将 <revision> 替换为解压出的 mdd-* 目录后缀：
sudo ./install-release.sh install "$PWD/mdd-<revision>"
sudo ./install-release.sh start
sudo ./install-release.sh status
```

- **首次安装**：从 TTY（自动隐藏回显）或权限受控文件经 `stdin` 输入初始管理员密码，切勿写入命令行参数或环境变量。首次 bootstrap 自动生成 P-256 自签 TLS 证书（含 `localhost`、当前 hostname、`127.0.0.1`、`::1` SAN），兼容现代 Chrome/NSS 导入。
- **已有 Go 部署升级**：先备份配置与状态，确认无活跃通话/维护租约后执行 `install` 与显式受控切换，或通过 WebUI「系统设置 → 系统更新」确认目标版本后执行受控升级。旧 Python/Docker `1.x` 部署不支持原地覆盖升级。

### 3. 统一 Agent 客户端接入

Windows、macOS 与 Linux 统一使用 `mdd-agent`（macOS 同时提供 `MDD Agent.app`）。首次运行无配置文件时可进入交互配置向导，也可在 WebUI「设备 / 安全 → 添加 Agent」复制分系统一键部署命令，通过 `mdd-agent config enroll -config <path> -stdin` 从 `stdin` 无交互导入一次性 `mdd-agent-connection` 配置包（完成后可用 `mdd-agent doctor` 自检）。Agent 固定服务端叶证书 DER 的 SHA-256 指纹（`tls_sha256`）。各平台安装、服务托管与隔离细则见：

- [完整部署与维护手册 (DEPLOYMENT.md)](DEPLOYMENT.md)
- [统一 Agent 手册 (agent/MODEM_AGENT.md)](agent/MODEM_AGENT.md)
- [Android 原生预览端说明 (android-agent/README.md)](android-agent/README.md)
- [开发、测试与版本台账指南 (DEVELOPMENT.md)](DEVELOPMENT.md)

---

## 📋 实现与验收状态

- [docs/status/README.md](docs/status/README.md) 与 [docs/status/acceptance.json](docs/status/acceptance.json) 是仓库唯一的版本化需求与验收台账；根目录 [TODO.md](TODO.md)、[TODO_MACOS_AGENT.md](TODO_MACOS_AGENT.md) 与 [postponed-tasks.md](postponed-tasks.md) 均由 `node tools/repository-check.mjs --write` 自动生成。
- 代码实现、CI 验证、正式发布与现场硬件/资费验收严格区分记录；台账中的待验项表示证据边界而非代码缺陷。历史批次演进与旧部署回执统一归档于 [`docs/archive/`](docs/archive/)。
