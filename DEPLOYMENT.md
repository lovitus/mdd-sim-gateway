# MDD VoWiFi Gateway - 完整部署与维护手册

## 当前范围与发布基线

- **当前发布基线与线上状态**：当前正式发布与生产在运版本为 Go `v2.3.0`（`Latest`）与同源 `android-preview-v2.3.0`（`versionCode=259`，见第七节生产回执）。
- **关键范围决定**：
  - eSIM 删除固定采用 **标准物理删除 + 删除通知留存 + 多重确认手动重放**，不恢复软删除方案。
  - Windows、macOS、Linux 远程统一 Agent 为正式产品目标；三大平台启用 4G 数据时强制独占隔离且 fail-closed，绝不回落宿主机默认网络或覆盖用户保存的开关意图。
  - macOS 发布保留原 Developer ID（Team `8WPJLUNLY8`）签名，本轮不做公证；Android 原生预览里程碑按 [ANDROID_PREVIEW_CLOSE](docs/decisions/2026-09-21-android-agent.md) 边界维护。
  - 完整范围决议见 [当前范围](docs/decisions/2026-09-20-current-scope.md)，当前需求与硬件验收状态见 [验收台账](docs/status/README.md)，2026 年 9–10 月各批次详细部署回执与哈希归档于 [deployment-rollouts-2026-09-to-10.md](docs/archive/2026-11-27/deployment-rollouts-2026-09-to-10.md)。
- **费用说明**：VoWiFi 连接运营商 ePDG/IMS，蜂窝通话/短信经远程 Agent 物理模块执行，资费均按运营商套餐与漫游规则计费。

## 目录
1. [系统架构与原理](#一系统架构与原理)
2. [服务端部署指南](#二服务端部署指南)
   - [方案 A：不可变 Go artifact 安装（推荐）](#方案-a不可变-go-artifact-安装推荐)
   - [方案 B：离线安装同一 Go artifact](#方案-b离线安装同一-go-artifact)
   - [方案 C：Nginx 反向代理默认 Go 入口](#方案-cnginx-反向代理默认-go-入口)
3. [客户端部署与支持边界](#三客户端部署与支持边界)
   - [Windows 客户端](#1-windows-客户端)
   - [macOS 客户端](#2-macos-客户端)
   - [Linux / 树莓派 / NAS 客户端](#3-linux--树莓派--nas-客户端)
   - [Agent 本地 SIM PIN](#4-agent-本地-sim-pin)
4. [语音通话与软电话使用](#四语音通话与软电话使用)
5. [线路诊断与支持包](#五线路诊断与支持包)
6. [版本升级、回滚与历史版本清理](#六版本升级回滚与历史版本清理)

---

## 一、系统架构与原理

```text
+-------------------------------------------------------------------------------+
|               客户端 (Windows / macOS / Linux / Android Preview)              |
|  - 插卡设备: USB CCID 读卡器 / ESTKme / 9e 卡槽 / 受支持的蜂窝模块             |
|  - 统一 Agent: mdd-agent；能力按平台与硬件资格门禁开放                        |
+-------------------------------------------------------------------------------+
                                      │ 统一认证 HTTPS/WSS
                                      ▼
+-------------------------------------------------------------------------------+
|                    服务端宿主机 (Linux systemd 服务器)                         |
|                                                                               |
|  mdd-core                 配置、鉴权、WebUI、状态事实、Agent 与浏览器 WSS      |
|  mdd-provider-apply       受控的线路 Provider 配置应用与排空恢复               |
|  mdd-vowifi@<line>        每线路独立的 Go VoWiFi Provider (SWu + netstack)    |
|  mdd-egress               共享国家出口与持久化蜂窝回环 SOCKS5 中继            |
|  mdd-updater              受控系统升级校验、原子切换与状态回报                 |
|                                                                               |
|  默认公开入口: HTTPS/WSS 8443；无需暴露额外 RTP/SIP 端口                       |
+-------------------------------------------------------------------------------+
                                      │ IPsec (ESP / UDP 4500)
                                      ▼
                       运营商 VoWiFi 核心网 (ePDG / IMS)
```

---

## 二、服务端部署指南

### 端口开放要求

- **Web 控制台、浏览器音频与统一 Agent**：默认复用单一 `8443/tcp`（HTTPS/WSS），外部反向代理可映射为 `443/tcp`。
- **VoWiFi 出站**：服务端（或配置的上游国家出口）需允许访问目标运营商 ePDG 的 `UDP 500/4500`。无需在服务端入站开放 RTP 或 SIP 端口。

### 多网卡 / VPN 与同源浏览器媒体

浏览器音频固定走当前页面同源的 WS/WSS（浏览器 → Core 同源 WSS relay → Go Provider 原生 SIP/RTP bridge，或蜂窝路径 → Agent PCM）。无需配置公网媒体 IP 或 TURN；SIM 的国家出口完全由该线路绑定的出口策略决定。每通电话由唯一会话 owner 仲裁，提交前校验双向媒体流与新鲜挑战，断线或关闭页面自动进入受保护挂断流程。

### 受限网络中的下载代理

生产主机需通过代理拉取 GitHub Release 或系统更新时，必须将“主机下载代理”与“SIM 业务国家出口”严格分离：

- 主机下载代理仅配置于受控环境文件、APT 或 `mdd-updater` 下载链路，`NO_PROXY` 必须包含 `localhost`、`127.0.0.1`、`::1` 及内网管理网段。
- 若上游仅提供 SOCKS5，可在回环地址运行独立的本地 HTTP CONNECT 转换入口，切勿监听公网或局域网接口，且代理失效时必须 fail-closed，不静默回退直连。

---

### 方案 A：不可变 Go artifact 安装（推荐）

目标主机需提供 Linux `systemd >= 240`（`Type=exec` 服务单元支持，安装器预检强制校验）、`realpath`、`curl`、`openssl`、coreutils `timeout` 及标准 `/usr/sbin/useradd`、`/usr/sbin/groupadd`、`/usr/sbin/nologin`：

```bash
mkdir mdd-release && tar -xf mdd-2.3.0-linux-amd64.tar -C mdd-release
cd mdd-release
# 将 <revision> 替换为解压目录内的实际 mdd-<revision> 目录名：
sudo ./install-release.sh install "$PWD/mdd-<revision>"
sudo ./install-release.sh start
sudo ./install-release.sh status
```

`install-release.sh`（默认设置 `umask 022`，且 `releaseinstall` 显式校验并 `Chmod` 目录与文件权限，不受调用者私有 `umask` 影响）六个子命令职责明确：

- `install RELEASE_DIR`：校验完整 manifest 与文件权限/哈希，原子安装并切换 `/usr/lib/mdd/current`；仅在全新主机初始化 `/etc/mdd` 认证、P-256 自签 TLS 证书与默认配置，已有配置与运行中进程保持不变。
- `start`：启用并启动 `mdd-core`、`mdd-provider-apply`、`mdd-egress`（均为 `Type=exec`），已启用的 `mdd-vowifi@` 实例在 Core 就绪后恢复；不自动启用宿主机 endpoint `mdd-agent`。
- `restart`：显式维护动作，重启上述三个核心服务。
- `stop`：按序停止 apply helper、托管 Provider、Core 与 egress，不禁用开机自启，不触碰独立 `mdd-agent`。
- `uninstall`：确认所有托管服务已停止后移除程序与 systemd unit，保留 `/etc/mdd` 与 `/var/lib/mdd*` 数据以便重装恢复。
- `status`：检查核心服务状态，并使用 `/etc/mdd/tls/server.crt` 完成 CA 与 SPKI pin 双向校验后探测 `/healthz`（可通过 `MDD_STATUS_PORT` 指定非默认端口）。

> **注意区分两种证书指纹**：`install-release.sh status` 核对服务端公钥 SPKI pin；远程 `mdd-agent` 配置项 `tls_sha256` 固定的是服务端叶证书完整 DER 的 SHA-256（与 WebUI「安全 → 添加 Agent」导出的指纹一致）。

### 方案 B：离线安装同一 Go artifact

在线与离线共享同一套安装包与安装器。将校验无误的 `.tar` 复制到目标机后执行：

```bash
sudo ./offline-install.sh install /absolute/path/mdd-2.3.0-linux-amd64.tar
sudo ./offline-install.sh start
sudo ./offline-install.sh status
```

### 方案 C：Nginx 反向代理默认 Go 入口

Go Core 使用根路径（`/`、`/assets`、`/api`、`/v1`），建议分配独立域名整站反代并保留原始 `Host` 与长连接升级头：

```nginx
server {
    listen 443 ssl http2;
    server_name your-domain.com;

    ssl_certificate /path/to/fullchain.pem;
    ssl_certificate_key /path/to/privkey.pem;

    location / {
        proxy_pass https://127.0.0.1:8443;
        proxy_ssl_verify on;
        proxy_ssl_trusted_certificate /path/to/gateway-trust.pem;
        proxy_ssl_server_name on;
        proxy_ssl_name gateway.internal; # 替换为上游证书 SAN 中的主机名
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 86400s;
        proxy_send_timeout 86400s;
    }
}
```

---

## 三、客户端部署与支持边界

所有桌面与服务器客户端统一使用对应平台的 `mdd-agent` 发布包，详细命令见 [`agent/MODEM_AGENT.md`](agent/MODEM_AGENT.md)。支持通过 WebUI 分系统部署向导导出一次性 `mdd-agent-connection` JSON 并由 `mdd-agent config enroll -config <path> -stdin` 无交互注册（`mdd-agent doctor` / `status -summary` 提供终端可读自检），以及在控制台为在线与离线已注册主机维护 `label` / `region` / `notes` 元数据与批量受控运维。Agent 通过 `agent-host-health-v1` 在现有 WSS 控制链路上报平台、架构、精确版本、宿主模式与磁盘余量；网关宿主机同时监测网络/链路频繁抖动并经防抖后触发 `host_alert` 通知。

### 1. Windows 客户端
- 通过管理员权限运行 `install-windows-agent.ps1` 或 `mdd-agent service-install` 安装单一 `MDDAgent`（或既有 `MddAgent`）Windows 服务，统一管理本机允许的蜂窝模块与全部 PC/SC 读卡器。
- 无读卡器接入时 Windows 按需停止 `SCardSvr` 属于系统正常节能行为，`mdd-agent` 会在确认 `SCardSvr` 未被禁用且当前零读卡器 PnP 设备时正常上报空读卡器就绪，并在插入读卡器后自动建立 PC/SC 会话。
- 如需允许指定普通桌面用户在不持有管理员或 SCM 启停权限的前提下查看服务状态并修改 Core 连接参数，可由管理员显式执行：
  ```powershell
  mdd-agent.exe service-access -operator-sid <SID> -confirm-connection-authority
  ```
  保存后的新连接参数经现有 Core 受控维护重启生效；执行 `mdd-agent.exe service-access -revoke` 可随时即时撤销该授权且不中断硬件服务。

### 2. macOS 客户端
- 提供 `MDD-Agent-macOS-arm64.tar.gz` 与 `MDD-Agent-macOS-universal.tar.gz`（均要求 macOS 15+，原 Developer ID 签名，未公证），支持当前用户 LaunchAgent（GUI / CLI 模式）安装。
- 默认 `modem_enabled=false`（PC/SC-only），管理多读卡器与 eUICC；配置文件位于 `~/Library/Application Support/MDD Agent/config.json`（目录 `0700`、文件 `0600`）。

### 3. Linux / 树莓派 / NAS 客户端
- **systemd 托管安装**：配置 `/var/lib/mdd-agent/config.json`（`0600`）后启用 `mdd-agent.service`；ARM64 独立包自带 `install-linux-agent.sh` 支持完整预检与受隔离托管首装。
- **嵌入式无 systemd 手动部署**：仅需读卡器能力时可按 [`agent/MODEM_AGENT.md`](agent/MODEM_AGENT.md#嵌入式设备手动部署) 手动放置二进制并配合 crontab 保活。
- **蜂窝数据、隔离与无头 Wi-Fi 保活建议**：Linux 原生支持 ModemManager / AT 适配、受隔离静态 IPv4 与 Ethernet ModemManager DHCPv4 租约，以及同一模块上的语音/短信与数据借用共存（PPP/IPv6 保持 fail-closed）；隔离依赖 `nftables`、设备组、cgroup 与策略路由/`mdd-cellular-guard.service`。对于使用 NetworkManager Wi-Fi 上联的无桌面 Linux 宿主机或树莓派/ARM64 节点，建议持久配置 `wifi.powersave=2`（关闭省电休眠）、`connection.autoconnect-retries=0`（无限重连）与 `wifi-sec.psk-flags=0`（系统级保存密钥，避免无桌面 secret-agent 导致 `no-secrets` 断连锁死）。

### 4. Agent 本地 SIM PIN
- WebUI 在卡片剩余尝试次数 `> 2` 时开放一次性验证或“验证并保存到当前 Agent”。PIN 仅保存在对应 Agent 本机 `0600` 配置中，Core 绝不落盘存储 PIN；任何 `unknown` 结果禁止自动重试。

---

## 四、语音通话与软电话使用

1. **网页端软电话**：在控制台点击 **软电话 (Softphone)**，在 HTTPS 或 `localhost` 安全上下文下使用浏览器麦克风直接拨打/接听；支持每次显式授权的本地双声道录音。
2. **Android 原生预览客户端**：安装 `android-preview-v2.3.0` APK（兼容覆盖升级既有 `v2.2.0` 预览版），登录或一键粘贴接入配置包后即可通过双行富信息线路选择器使用服务端线路收发短信与通话，也可按需共享手机 OTG 连接的 USB CCID 读卡器。
3. **第三方独立 SIP 客户端**：当前不支持；旧版 Asterisk WebRTC / 8089 端点已永久移除。

---

## 五、线路诊断与支持包

- **线路诊断**：选择已保存线路后手动刷新，最多展示最近 500 条类型化状态事件，不暴露系统日志或原始 SIP/AT/APDU 载荷。
- **脱敏支持包**：支持一键导出有界脱敏 JSON 摘要，自动剥离 ICCID、电话号码、设备序列号、凭据、IP 地址与本机路径。
- **回收站永久删除**：仅在禁用线路、Provider 退出且无活跃租约时允许执行，仅清理 MDD 控制面记录，绝不擦除物理 SIM/eSIM profile。

---

## 六、版本升级、回滚与历史版本清理

1. **受控升级与回滚**：
   - 升级前记录当前 `/usr/lib/mdd/current` 目标目录与 `/etc/mdd`、`/var/lib/mdd*` 备份摘要，确认通话、短信、eUICC 操作与数据借用处于空闲或维护排空状态。
   - WebUI 在线更新（`mdd-updater`）或命令行 `install-release.sh install` + `restart` 切换后，核对 `/v1/system/runtime` 的 `build_version` / `vcs_revision`、国家出口 `ready` 状态及在线 Agent 重连代际。
   - 如需回滚，将 `/usr/lib/mdd/current` 指回上一已验证 release 目录并执行受控重启（注意若跨越出口中继持久化契约边界，需按维护计划核对一次共享出口配置收敛）。
2. **历史版本目录清理**：
   - `/usr/lib/mdd/releases/` 下建议始终保留 **当前运行版本** 与 **紧邻上一可回滚版本** 两个不可变目录；更早的历史解包目录与临时构建缓存可在核对软链接与运行进程映像路径后安全清理以释放磁盘空间。

---

## 七、当前已发布版本与生产部署回执（v2.3.0 发布基线 + 2026-12-21 至 2026-12-29 定向升级与候选实机验证回执）

- **边缘托管语音网格与 PhoneLink 伴侣终期实机闭环回执（2026-12-29，Draft PR #80 终期收尾 — 覆盖 `A.2-a`/`A.2-b`/`C.2`/`D.2` 与厂商 ROM 短信检测引导；未合并 `main`、未打发布标签、既有回滚指针完整保留）**：
  - 源码与签名构建（公开 `Latest` 发布基线维持 `v2.3.0` / `android-preview-v2.3.0` 不变；`mdd-egress` 进程全程零中断）：
    - **Linux Core 候选包**（Hosted CI `go-runtime.yml` `52450953972`，`mdd-969348d5e2af-linux-amd64.tar`）：`628fc8f4b8b64e8045674d2e657a1f2b8e9a23018bf1da4a2215cc19423c75ed`
    - **Windows Agent 候选包**（`7c680e71f579`，`MDD-Agent-Windows-amd64.tar.gz`）：`19398936ea69a48525a9c0b05148377cfb5c5c7929a89f9637524e62b4e9086b`
    - **Android 签名预览包与伴侣包**（Hosted CI `android-agent.yml` 签名构建 `52450951977` 全绿，固定签名证书 SHA-256 `8b5e818fccfa6f6738cd53658b2df9ab57a014f9a5269decc4104d91894dd5e2`，非 debuggable）：
      - `mdd-agent-preview.apk`（`targetSdk=36`）：`55cf1270741c5135fe62dcc1d84e41062f62e02af55865bbaef44d7a5d71237d`
      - `mdd-phonelink-companion.apk`（`minSdk=29` / `targetSdk=32` / `INTERNET=0`，含 SMS 权限声明与可选 `telephony` feature）：`85512c2e30e32538b2c2b0531d33889dc7dc27d089a1707c094e23971440235f`
  - **经 owner 明确授权的终期实机闭环核验摘要**：
    1. **`C.2` `events.db` 心跳去重、滚动保留、原子压缩与在线整包备份**：Linux 网关 `/var/lib/mdd/events.db` 经心跳写入抑制、滚动清理与原子 bbolt 压缩从 `2.39 GB`（`2,387,607,552 B`）缩减至 `8.0 MiB`（`8,388,608 B`，缩减 `284.6×`，权限 `0600`），关键审计/可用性/元数据桶完整保留；15 秒稳态观测 `records` 增量 `0`（同时 `vowifi_runtime` 在线时间戳持续刷新）；现网 `POST /v1/system/backups` 在 `0.43 s` 内返回 `HTTP 200 application/zip`（`676,533 B`，含 `manifest.json` v2、压缩后 `events.db`、`usage-ledger.db` 与脱敏 `access-control.json`，`HAS_SECRET_HASH=False`）。
    2. **`A.2-a` Windows 本机控制台物理麦克风 `webrtc_direct` 通话**：在 Windows 物理控制台 Session 1 使用真实耳机/麦克风 WASAPI（`8000 Hz 1ch/1ch`）经 Android 13 宿主外置 USB VoWiFi 拨打英国公开免费 IVR 约 12 秒，走 `webrtc_direct`（`host <-> prflx`），`sip_code=200`、物理麦上行 `1,132/1,134` 非零帧、IVR 下行 `366` 语音帧（`540` RTP 包）、宿主 `0` 麦克风前台服务，挂断 `200 hung_up` 且 CDR 结算 `ended`。
    3. **`A.2-b` 内置 TURN 两层自环 SSRF 隔离与 `member` `relay_only`（`webrtc_turn`）加密通话**：启用 Core 内置 `turnrelay`（`UDP+TCP 3478`、局域网 `turn.allowed_peer_prefixes` 与单 IP 同通话发卡端口隔离）：① 负向 SSRF 探针实证回环、基础设施网段与未授权 RFC1918 返回 `403`，白名单局域网放行，且在同通话发卡激活状态下向 TURN 宿主机非对端本地监听 UDP 端口发送 `5` 个探测包实收 `0` 包（`PORT_SSRF_BLOCKED=True`）；② 创建临时 `member` 账号授予 `relay_only` + `GB` 呼出权限，在 Windows Session 1 物理音频下经 `webrtc_turn` 拨打免费 IVR 约 12 秒，本端 `2/2` 与远端 `4/4` 候选全部为 `typ relay raddr 0.0.0.0 rport 9`（零真实 IP 泄露），`selected_local_type=relay` / `selected_remote_type=relay`，物理麦上行 `1,254/1,256` 帧、IVR 下行 `501` 语音帧（`659` DTLS-SRTP RTP 包），挂断 `200 hung_up` 且 CDR 结算 `ended`，临时账号随即删除（`HTTP 200`）。
    4. **`D.2` 可选 Tier-3 Root 卡槽内可插拔 eSIM 本地 LPA 实机写入与 `ESIM_FINAL` 物理删除**：在严格离线（`0` 通话、`0` 短信）的已 Root Android 16 双白卡测试机上，开启 opt-in Root 开关后经 `RootEsimHelper`（`IccLogicalChannelRequest`，零 `StkProfileSwitcher`/飞行模式）完整读取 `SIM 1`/`SIM 2` 双槽 `EID`/`EUICCInfo2`/库存，向卡槽 1 无损下载公开测试 Profile（保持禁用，NVM `472 -> 425 kB`）并执行二次确认 `ESIM_FINAL` 物理删除（NVM 恢复 `425 -> 472 kB`），留存安装/删除通知入队且双槽既有 Profile 完整无损。
    5. **Android 13 厂商 ROM（MIUI V14 CN）短信权限引导与 CTA 实证边界**：`:phonelink-companion` 补齐 SMS 权限声明（严格保持 `INTERNET=0`）并内置 `OemSmsPermissionAdvisor` 与 `CompanionStatusActivity` 一键跳转引导；在 `SEND_SMS`/`RUN_ANY_IN_BACKGROUND`/MIUI `10008`/`10017`/`10021`/`10039` 全放行后，伴侣状态页告警横幅彻底消除；同时实机无线电日志如实记录 Xiaomi MIUI V14 中国区 ROM（`ro.miui.region=CN`）对非默认短信应用仍会每次触发 `SendSmsVerificationActivity` CTA 弹窗（未点击时按预期 `202 sms_sent_ack_timeout` 触发引导提示；点击发送后系统会将副卡 Slot 1 请求重路由至默认短信卡 Slot 0），无该 CTA 限制的原生/非 CN ROM（如 Android 11 宿主）保持双卡无弹窗精确路由。

- **边缘托管语音网格、Option A 双卡隔离与卡槽内可插拔 eSIM 本地 LPA 4 机候选实机回归回执（2026-12-28，Draft PR #80 增量 — 未合并 `main`、未打发布标签、未重启现网 Core）**：
  - 源码与签名构建（公开 `Latest` 发布基线维持 `v2.3.0` / `android-preview-v2.3.0` 不变，现网 Linux Core 保持 `e209e965` 零重启）：
    - **Android Option A 签名预览包与伴侣包**（`05f943fa15dae8b197ede87dde1b304c6fa8280b`，Hosted CI `android-agent.yml` 签名构建 `52353559750` 全绿，固定签名证书 SHA-256 `8b5e818fccfa6f6738cd53658b2df9ab57a014f9a5269decc4104d91894dd5e2`，均非 debuggable）：
      - `mdd-agent-preview.apk`（`versionCode=394` / `2.3.0-preview` / `targetSdk=36`）：`53d26e95901d3edd19388b68f8a2c232f3099751594385cef118cc546b3f232d`
      - `mdd-phonelink-companion.apk`（`versionCode=394` / `2.3.0-companion` / `minSdk=29` / `targetSdk=32` / `INTERNET=0`）：`4dc89a93fb2cdbc16bb64f6118aef5cd9c9205502c4792f4cb67e212d4e845df`
  - **经 owner 明确授权的 4 台 Android 实机回归核验摘要**（双卡 Android 13 宿主 + 外置 USB VoWiFi、双卡 Android 11 宿主、仅装 `:app` 的 Android 15 访问端、严格离线 `publish_local_lines=false` 的 Android 16 双白卡 eSIM 测试机；全程 `0` 漫游操作、`0` 个人号码打扰、`0` eSIM 写操作）：
    1. **双卡并发收敛与 Android 11 `voice_tx` 如实硬件降级**：Android 13 宿主 `3/3`（1 路外置 USB VoWiFi + 2 路卡槽国内 SIM）`voice_ready=true / sms_ready=true`；Android 11 宿主在经频谱实测证实其音频策略 `Sink: Telephony Tx` 仅挂接 `voice_tx`（无 `incall_music` 路由、调制解调器上行丢弃 PCM）后，启动即如实上报 `sms_ready=true / voice_ready=false / blocking_reason=incall_music_unavailable`，远端预拨号被 `HTTP 503 host_voice_offline` 拦截（`0` 运营商拨号、`ledger_delta=0`）；访问端收敛于 `Gateway online · 8/8`（`6 call-ready · 8 SMS-ready`，`0` 隔离）。
    2. **首击接听与双端并发抢答/本机优先竞态（`A.4`）**：`WebRtcCallerAudio` 与 WebUI 补齐 `localPreflightReady && hostPreflightReady` 双栅栏后首击接听全程 `0` 次 `412`；`R3` 双客户端 `Barrier(2)` 并发 `Commit(answer)` 抢答 Android 13 卡槽 2（卡槽 1 保持 `mCallState=0`），胜出方 `200 active`（`104.5 ms`）、败者 `409 incoming_call_already_claimed`（`84.1 ms`），败者 `stop_media` 触发 `0` 次 `endCall()` / `0` 次 `stopCallAudio()`，通话持续 `9.68 s`（`121,280` 帧 `INCALL_MUSIC` 音频）后由胜出方正常挂断回落 `mCallState=0`；`R4` 本机接听优先触发 `answered_elsewhere=true`、远端 `409 answered_elsewhere` 且 `0` 次 MDD `endCall()`。
    3. **四卡全向国内短信（`S1`–`S4`）、`ACTION_SMS_SENT` 确认门禁与跨通道零重复**：出站同步等待 `ACTION_SMS_SENT` 无线确认（实测瞬时 IMS 重注期间被 fail-closed 拒收返回 `HTTP 422 failed` 并释放账本 `seq=21`，不提前错误结算）；Android 11 宿主通过 `content://sms` `ContentObserver` 实时入站采集 `S1`/`S3`（精确 `(subId, ICCID)`、`origin_event_id=pl-sms-...`）；Android 13 宿主双通道（`pdu` + `content_sms`）跨 3 秒轮询仍保持精确 `in_cnt=1` 零重复、零回声、零串卡（注：Android 13 宿主厂商短信安全拦截窗 `SendSmsVerificationActivity` 会将副卡发信改路由至默认短信卡，而原生 Android 11 宿主严格按指定 `subId` 发送）。
    4. **1 秒 Wi-Fi 抖动无重启自动自愈**：对 Android 11 宿主执行独立 1 秒断网重连，验证 `Link.java` 不再将瞬态 `1008 "Agent admission changed"` 锁死为永久 `terminal`，在未重启现网 Core 的条件下于 `+32.7 s` 经退避自动重连并恢复 `5/5` 托管线路（`8/8` SMS 就绪）。
    5. **卡槽内可插拔 eSIM 白卡只读探测（`D.1`）**：在严格离线的 Android 16 双白卡测试机完成只读探测，Tier-1 OMAPI → Tier-2 Companion `MODIFY_PHONE_STATE` 逻辑通道桥正常降级（零 `StkProfileSwitcher` / 飞行模式），因白卡 ARA-M 证书白名单与 Android 16 `PhoneInterfaceManager` ISD-R 过滤如实返回 `isdr_restricted` 且零写操作。

- **边缘托管语音网格、多用户隔离与可选 PhoneLink 伴侣 4 端候选实机验证回执（2026-12-26 至 2026-12-27，Draft PR #80 — 未合并 `main`、未打发布标签）**：
  - 源码与质量门禁（公开 `Latest` 发布基线维持 `v2.3.0` / `android-preview-v2.3.0` 不变，不合并 `main`、不推送 release tag）：
    - **Go Core / Windows 候选包**（`e209e9654975e59e8467ae8593e24b9e79683cc2`，Hosted CI `go-runtime.yml` 触发运行 `51970943528` 12/12 全绿；`go-runtime/**` 与 `webui/**` 子树同最终 PR 提交 `449170c17ff1ca44369979adcf375ac3923a8880` 字节级一致）：
      - `mdd-e209e9654975-linux-amd64.tar`：`80adc7aea1723af54023b09216bc2edb011a03e856baa86a9c13a91b375630ff`
      - `MDD-Agent-Windows-amd64.tar.gz`：`dffbbe36c52f92f32e1424f0d5a6a4ca829784b28603d1aa924719b5ca7224d9`
    - **Android 签名预览包与伴侣包**（`449170c17ff1ca44369979adcf375ac3923a8880`，Hosted CI `android-agent.yml` 签名构建 `51978915898` 与 PR 四项门禁 `51978840722` / `51978840736` / `51978840753` / `51978840822` 全绿；固定签名证书 SHA-256 `8b5e818fccfa6f6738cd53658b2df9ab57a014f9a5269decc4104d91894dd5e2`，均非 debuggable）：
      - `mdd-agent-preview.apk`（`versionCode=382` / `2.3.0-preview` / `targetSdk=36`）：`987d451fc9800e1bfe260591c14ce312236d2097e882e034759f4000be728077`
      - `mdd-phonelink-companion.apk`（`versionCode=382` / `2.3.0-companion` / `targetSdk=32` / `INTERNET=0`）：`508c837e0b77d78d6531df3995053ff5991502242622484a49a0bfbd66063a56`
  - **经 owner 明确授权的 4 端候选安装与实网核验摘要**（全部保留既有回滚指针：Linux 网关保留 `mdd-8058f5ae6ac2` 与升级前数据库备份且 `mdd-egress` 进程零中断，Windows 主机保留 `8058f5ae...` 回滚目录；核验结束后 4 端均稳定收敛于 `Gateway online · 5/5`）：
    1. **托管目录与 `host_only` 共存（`A.1`）**：Windows 与 Android 13 宿主均完成 `Hosted · <HostLabel>` 发布，REST/WS `0` 重复卡片，休眠 `core_managed` 与在线 `agent_hosted` 共存无损，8/8 远端变更接口返回 `403 host_only`。
    2. **断连看门狗与有界自愈（`A.3`）**：实网主叫 WS 突发断开后，Android 宿主在 `11.14 s`（≤15 s）自主发送物理 `SIP BYE` 止损，并在 `14.19 s`（≤45 s）完成有界隔离自愈回到 `5/5 Ready` 并结算语音 CDR（`seq=2`）。
    3. **跨网段全双工语音与无宿主麦克风 FGS（`A.2` 部分通过）**：远端 Android 15 客户端经 Android 13 宿主本机 VoWiFi 拨打英国公开免费 IVR，完成跨网段 WebRTC 10 s 超时 → 零重拨 `fallback_wss` → 双向金丝雀 → `Commit`（`Invalid media handshake = 0`），持续全双工 8 kHz 语音 10.26 s（下行 `AudioTrack` 交付 `81,760` 采样、`0` underruns，上行 `AudioRecord` 非静音信号，宿主端 `0` 麦克风前台服务），客户端正常挂断后宿主发出 `SIP BYE` 并结算语音 CDR（`seq=3`）；Windows 端复验 `WM_CLOSE` 释放 WebView2（`6 -> 0`）而托盘与 helper 存活。
    4. **PhoneLink 伴侣激活、免界面自动重绑与内部卡短信（`B.1` / `B.2` / `B.3` 通过、`B.4` 部分通过）**：Android 13 宿主安装签名 `:app` + `:phonelink-companion`（访问端 Android 15 仅装 `:app`、零伴侣包），非阻塞 ADB 激活达成 `VOICE_READY`；强杀伴侣后仅掉线内部卡（`5/5 -> 4/4`、外置 USB VoWiFi 不受影响），`+5.06 s` 自动重绑 `CompanionService` 并在零触碰设置界面下回放缓存语音配置自动恢复 `VOICE_READY`（`5/5`）；完成 1 条授权出站短信 + 3GPP 送达回执（`seq=1`）+ 1 条真实入站回复单通知防回声；硬件确认 `CAPTURE_AUDIO_OUTPUT=granted`、`INCALL_MUSIC` 路由与 11.5 s 跨网段 `fallback_wss` 双向 PCM 金丝雀（预提交 `DELETE 204`，`0` 运营商拨号）。
    5. **多用户 `member` 隔离与 CDR 账本（`C.1` 通过、`C.2` 部分通过）**：临时 `member` 账号 9/9 管理接口返回 `403`，真实无头 Chromium 仅呈现 3 个通信标签且入站短信/OTP 可见数为 `0`，8/8 违禁号段/短号/MMI 被 `destination_rejected` 预拦截（`0` 计费），`relay_only` 排除 `webrtc_direct`，撤销授权即时推送 `0` 条线路并完成清理；`usage-ledger.db` 已持久落盘 `seq=1..3` 结算记录。
  - **边界声明与待闭环项**：工作项 `EDGE_HOSTED_TELEPHONY_AND_PHONELINK_COMPANION` 继续诚实维持 `needs_verification`，公开 `Latest` 标签仍为 `v2.3.0` / `android-preview-v2.3.0`。剩余待白天/后续关闭项：物理本机控制台 Windows 麦克风实网通话（RDP 会话 1 暴露 `0` 个 WASAPI 采集设备并已预提交 fail-closed）、同局域网或公网 TURN 直连 WebRTC 通话、实网 `A.4` 并发接听/本机优先竞态、白天内部 SIM 卡实网摘机通话（`B.4` 夜间礼仪暂缓），以及现网 `2.2 GB` `events.db` 触发 `POST /v1/system/backups` 既有 `128 MiB` 单文件上限（`503 backup_source_too_large`）后的实网整包导出核验。

- **跨平台资源生命周期标准化、USB 物理拓扑去重与 Android 重入前台服务加固 3 端定向升级回执（2026-12-26，PR #78 + PR #79）**：
  - 源码与质量门禁：
    - **PR #78**（`8058f5ae6ac299202b6b11a1180cde58b19a38fe`，tree `c1c0423be3b1fb0ca6eee6c79f2b5c41b56a6149`）：在 Go Core、Linux/Windows/macOS PC/SC Agent、WebUI（同步将 `webui/tests/desktopAppContracts.mjs` 与 `webui/tests/resourceLifecycle.mjs` 接入 `webui/package.json` `test:all`）、Windows 桌面端与 Android 端落地 4 态资源生命周期（`active` / `migrated` / `offline` / `confirmed_removed`，受 `ResourceLifecycleGuard` fail-closed 护栏保护、仅控制展示不删底层配置）、主机瞬时 USB 读卡器槽位与 `device-presentation.db` schema v2 自动迁移（彻底消除同名读卡器跨主机拔插产生的离线幽灵条目），以及 4 平台 USB 物理端口拓扑与 Core 全网唯一性校验的 `USBSerialVerified`。同树 Hosted CI 4 条流水线全绿（`go-runtime.yml` `51841820520` 与 `main` `51844914400`、`android-agent.yml` `51841820366`、`review-regressions.yml` `51841820456`、`review-liveness.yml` `51841820485`），固定项目 Codex 独立复审（`01a2aeb7-75c6-7dc1-85d8-086e6f991d3a`，第 1–4 轮）返回 `APPROVE`。
    - **PR #79**（`bdb394f51f4f4834b52baad9a3e24451af635751`，tree `41a2f43102f96f50c86e0da6d66dd809ade7689a`，仅改动 `android-agent/**`，`go-runtime/**` 与 `webui/**` 同 `8058f5ae` 字节一致）：修复 `AgentService.onStartCommand` 在已处于前台状态下收到并发 `START`/`RESTORE`/`null`/`ACTION_LOCAL_VOWIFI_KEEPALIVE` 时跳过 `Service.startForeground()` 导致的 `ForegroundServiceDidNotStartInTimeException`，同时保留稳态通知去重。Hosted CI 行为先红后绿验证通过（`android-agent.yml` 红 `51848702122` → 绿 `51849157107`，145/145 单元测试 + `lintDebug` + R8/NDK + API 28/35 模拟器全绿），Codex 复审第 5 轮 `APPROVE`，`main` 签名构建 `51851025939` 通过。
  - 定向部署校验产物 SHA-256（公开 `Latest` 标签保持 `v2.3.0` / `android-preview-v2.3.0` 不变）：
    - `mdd-8058f5ae6ac2-linux-amd64.tar`（工作流 `51844914400`）：`d8b3300fc8e46170fe136d1ca5a0abdbc7d2ce1facf4e67c63870fe17b1ac58b`（`mdd-core`：`27db4241ce48746f7fcb17bd28205dfbba35230471e5114b434f02462a0bb0a4`，`mdd-agent`：`eaa57281489a38cf1a7bdccfce14dca5db93464a7e6751281c420373a70e4fc4`）
    - `MDD-Agent-Windows-amd64.tar.gz`（工作流 `51844914400`）：`89b723536ef183dc259c7b23bfa0ef9d1b9b23d45f75ee3882cb6c63c95851b2`（`mdd-agent.exe`：`9f527f9c1151bf7173cf9b6bbc9cde15d7c057a438d1dfe7b4cc6aca2f48d4af`，`MDD Agent.exe`：`db68b2542a0b4c542a20018585767151b27c096352705e939dd955e97f63a46a`）
    - `mdd-agent-preview.apk`（工作流 `51851025939`，`com.lovitus.mddagent.preview`，`versionCode=366` / `versionName=2.3.0-preview`）：`6e1ac20ef849e7247bbf0f2287024abb77b02f174177f89d78ef2316d9d9e211`（固定预览签名证书 SHA-256 `8b5e818fccfa6f6738cd53658b2df9ab57a014f9a5269decc4104d91894dd5e2`）
  - **3 端实机升级与只读/可逆核验（2026-12-26）**：
    1. **Linux amd64 网关**：切换至 `/usr/lib/mdd/releases/mdd-8058f5ae6ac2`（保留上一回滚目录 `mdd-f88b413fed7a` 与升级前 `device-presentation.db` 备份），`mdd-egress` 零中断，`vcs_revision=8058f5ae...`，`3/3` 活跃线路就绪；实测 schema v2 自动迁移将 `8` 个历史离线幽灵读卡器条目归零（`0` 残留空读卡器），同时完整保留 `9` 张离线已配置 SIM、`3` 张严格只读离线 eUICC、`5` 个历史 Agent 与 `4` 个在线 Agent，验证 Linux PC/SC USB 物理端口拓扑上报及 `GET /v1/resources/lifecycle`、`confirm_remove` → 校验隐藏且目录版本不变 → `restore` 可逆闭环。
    2. **Windows amd64 主机**：升级至 `8058f5ae6ac299202b6b11a1180cde58b19a38fe`（保留回滚目录 `f88b413f...`），Session 0 `MDDAgent` 服务、Session 1 提权 `MDD Agent.exe` 托盘与 `mdd-local-vowifi-helper.exe` 全部正常运行并在 Core 侧重连上报 `8058f5ae`，实测 Session 1 WebView2 唤醒及 `WM_CLOSE` 关闭后 `msedgewebview2.exe=0` 与 UI 回环监听端口归零（同时保持托盘与 helper 存活）。
    3. **Android 13 实体机**：就地覆盖升级至签名预览版 `versionCode=366`（`bdb394f5`），首次升级进程连续存活超过 2 小时 42 分钟且解锁后自动重入（`lastStartId=2`、`startForegroundCount=1`、`0` 崩溃）并收敛至 `Gateway online · 3/3 (10 offline)` + `Local VoWiFi Ready`；解锁态 UI 巡检核验 `Home`（`Gateway online · 3/3`、`4 active (10 offline)`、真实 `Migrated` 状态标签、USB 物理端口拓扑）、`Gateway Hub` 弹窗（`Remote lines: 3/3 ready · 10 offline` 与 `Confirmed Removed SIMs` 入口）与 `Readers`（在位读卡器 1、`need action: 0`、`VoWiFi Ready`）；随后在解锁态复测 `adb install -r` + 立即拉起 `MainActivity`，触发 3 次重入 `onStartCommand`（`lastStartId=3`、`startForegroundCount=1`）并持续存活超过 70 秒（PID 不变、`ForegroundServiceDidNotStartInTimeException=0`、致命崩溃 `0` 次），自动双恢复 `Gateway online · 3/3 (10 offline)` 与 `Local VoWiFi Ready`。
  - **边界声明**：本批全程 `0` 通付费通话、`0` 条付费短信、`0` 次实网 eSIM 写/删/重放操作。本轮未执行 macOS 与 Linux ARM64 实体机远端 Agent 升级（4 平台 USB 拓扑均已通过 Hosted CI 编译与测试）；公开 `Latest` 标签保持 `v2.3.0` / `android-preview-v2.3.0` 不变。

- **Android 原生端分阶段 SIM 就绪引导、安全本机 VoWiFi 即时生效与完整本地代理池定向升级回执（2026-12-23，客户端增量批次）**：
  - 源码：`66bec5e00eae6083087741fdef3afd69d7533cdb`（tree `b9384c3b24284dbb224122710da13827706b447c`；Hosted CI `android-agent.yml` 运行 `51327241343` 全绿，覆盖 `build` 全部 119/119 单元测试、`lintDebug`、R8 混淆与 NDK 构建、`core` 全量 Go `-race` 测试及 `device` API 28/35 双模拟器全量交互测试与 14 张日/夜截屏；`go-runtime.yml` 运行 `51327251314` 全部 10/10 已执行 Linux/Windows/Core/VoWiFi/Recovery 作业全绿，仅 `Build macOS arm64 and Universal Agents` 因 GitHub Hosted `macos-15` 队列容量未分配 runner［check-run `158758507360` 标注 `The job was not acquired by Runner of type hosted even after multiple attempts`］且本次改动未触及 macOS Agent 代码、macOS arm64 本机 `go test -race ./clientproxy/...` 全绿；固定独立 Codex 评审第 15 轮终审返回 `APPROVE`、`0` 残余项）。本批仅更新 Android 原生端与共享 `clientproxy` 订阅模块，Linux amd64 网关服务端保持 `1bc137130351` 零改动零重启，公开 `Latest` 发布基线仍为 `v2.3.0` / `android-preview-v2.3.0`。
  - 定向测试安装产物 SHA-256（工作流 `51327241343`，包名 `com.lovitus.mddagent.preview.qa`，`versionCode=339` / `versionName=2.3.0-preview`）：
    - `app-debug.apk`：`d550dbe9ce5c67b62728961ececf82c000ad60e55d39113f20f6b27b73cc7f2f`
  - **Android 13 实体机 + 外置 USB CCID 读卡器 + 英国 eSIM 实机全链路核验（2026-12-23）**：经 owner 明确授权卸载旧版临时调试签名 `.preview.qa`（`v314`）并安装本次 CI 产物 `v339` 后完成全链路实机核验：① MIUI 无限制后台保活与前台服务授权引导正常流转，未授权 USB 前主页与 `Readers` 页正确展示 1 阶段 `USB Permission Needed` 引导及底栏红点角标；② 勾选 `Always open` 授予外置 USB CCID 读卡器权限后，确认新装默认关闭自动注册（`autoRegisterOnLocal=false`，零未走代理直连运营商漏 IP），`Readers` 页 5 阶段 `CardLifecycleGuideView` 准确识别英国 SIM 并展示 `Overseas SIM Direct Hint` 与内联 `Local VoWiFi Egress & Registration IMEI` 快捷配置卡；③ `Settings -> Local Proxy Pool` 实测 `+ Batch Import` 批量导入英国 Shadowsocks 节点并通过 `Speed Test All` 完成并发 UDP + 出口国家实测（`Tested 1/1 nodes UDP ready`，`Exit: GB`）；④ 在 `Readers` 内联快捷配置卡绑定英国节点并点击 `Save & Start / Reconnect VoWiFi` 后，完成真实运营商 ePDG IPv6 隧道建链与 IMS `SIP 200 OK` 注册，逐页截屏核验 `Readers`（5/5 全绿阶段 `VoWiFi Ready` / `SIP 200 OK` / `Calls & SMS ready`）、`Home`（`Local VoWiFi Registered` + 紧凑 5 段全绿进度条）与 `Settings`（`Saved SIM (ICCID) Bindings` 实时 `VoWiFi Ready` 徽标与 `Reconnect` 按钮）；⑤ 开启 `Auto-register` 开关后点击 `Stop VoWiFi`，切换标签页确认手动停止持久生效不被自动重启覆盖，随后恢复默认关闭自动注册并单次点击 `Save & Start / Reconnect VoWiFi` 正常恢复 `VoWiFi Ready`。
  - **边界声明**：本增量核验全程 `0` 通付费通话、`0` 条付费短信、`0` 次 eSIM profile 写/删/重放操作、`0` 次 Linux Core 重启；付费主叫/短信媒体链路与正式固定签名 `android-preview-v*` 公开标签发布仍在台账边界中单独跟踪。

- **Windows 桌面端分阶段 SIM/蜂窝就绪引导与本机 VoWiFi 自动启动/生效修复定向升级回执（2026-12-23，客户端增量批次）**：
  - 源码：`2e783c96b6f663441e0f7ae6f5d3e09779029eb1`（tree `eba52883ec303ba6a4a72981dcd7db0460f82f2c`；Hosted CI `go-runtime.yml` 运行 `51251391593` 12/12 全绿，覆盖 Linux Core 全量 `-race` 测试与 Windows GUI/bridge/auto-start/apply/stale-runtime 全部 21 组回归验证；固定独立 Codex 评审第 10 轮终审返回 `APPROVE`、`0` 残余项）。本批仅升级 Windows AMD64 客户端与本机 VoWiFi helper，Linux amd64 网关服务端保持 `1bc137130351` 零改动零重启，公开 `Latest` 发布基线仍为 `v2.3.0`。
  - 定向部署校验产物 SHA-256（工作流 `51251391593`，`version=2.3.0` / `build=785` / `source_tree=clean`）：
    - `MDD-Agent-Windows-amd64.tar.gz`：`4650cd4ac53ed8d44acac045ef3a876e450fe16e947f0e2d562983359f84e898`
    - `mdd-agent.exe`：`b4549182f7e60d40887af16e6c71d50ed0acad58ff407d5c5b64c9e30004096c`
    - `MDD Agent.exe`：`be5acfb4f439a2f98cb6d39c1c6a3f6390439b05ea9c8bbe8aebb9a7c03a4b31`
    - `mdd-local-vowifi-helper.exe`：`dedb71c55d680b319e0d865d3f930eca1ded9f2a3ba36de3afff6e629f5fd180`
  - **Windows AMD64 主机升级、本机 VoWiFi 自动启动实网 IMS 注册与分阶段引导实机核验（2026-12-23）**：通过 `install-windows-agent.ps1` 预检并升级至 `2e783c96b6f663441e0f7ae6f5d3e09779029eb1`（保留回滚指针指向 `76652be14bbf7d36536a50205810a60b8934d983`，全部 6 份用户既有配置与 DPAPI 加密状态文件在升级前后及实机运行后经 SHA-256 逐一核对字节级零改动）；`MDDAgent` 服务正常运行，实机复验 `mdd-local-vowifi-helper.exe -selftest-codecs` 4/4（`AMR-WB`/`AMR`/`PCMA`/`PCMU`）与 `mdd-agent.exe capabilities` 6/6 全部通过。在交互会话（Session 1）完成全链路实机核验：① 托盘最小化冷启动（`gui -minimized`）在 `0` 个 `msedgewebview2.exe` 子进程、`0` 个 UI 回环监听端口状态下，自动拉起本机 `mdd-local-vowifi-helper.exe` 并读取用户既有已绑定的代理出口与 15 位自定义 IMEI，完成 ePDG IPsec 隧道建链与运营商 IMS 注册（`SIP 200 OK`、`VoWiFi 已就绪`，并自动收到未读入站短信角标提示）；② `1280×860` 截屏视觉核验 `概览`（`可用通话/短信线路 1/1` 与 `SIM / 硬件就绪引导` 5 阶段全绿管线）、`读卡器与本地模式`（`独占模式自动启动 VoWiFi` 开关、5 阶段 VoWiFi 管线、当前生效代理+IMEI 摘要及 `保存并重连应用`/`仅保存绑定`/`立即重连`/`停止 VoWiFi` 操作组）与 `本地代理池 & 订阅 -> ICCID 绑定`（`在位状态 / VoWiFi` 实时显示 `VoWiFi 已就绪`、在位读卡器名称及内联 `重连` 操作）；③ 点击 `释放界面内存（退回托盘）` 后，`MDD Agent.exe` 常驻 Session 1 托盘且 `msedgewebview2.exe` 与 UI 回环监听端口双双归零，同时本机 `mdd-local-vowifi-helper.exe` 继续后台运行保持 VoWiFi 在线；全部临时暂存目录与计划任务均已清理。
  - **边界声明**：本增量核验全程 `0` 通付费通话、`0` 条付费短信、`0` 次 eSIM profile 写/删/重放操作、`0` 次 Linux Core 重启，未修改或覆盖任何用户既有代理/IMEI/覆盖配置；Windows 独立本机 VoWiFi 实网运营商 IMS 注册已于本次核验通过，实体蜂窝 Modem 4 阶段实网驻网（该 Windows 主机未插物理蜂窝模块，已由单元测试与前端契约测试覆盖）、付费主叫/短信媒体链路及非 Windows 远端 Agent 升级仍在台账边界中单独跟踪。

- **Windows 桌面端纯 Win32 托盘 + 按需 WebView2 重构与完整本地代理池定向升级回执（2026-12-22，客户端增量批次）**：
  - 源码：`76652be14bbf7d36536a50205810a60b8934d983`（tree `33d23d66f9bda79a23d81716ecba9fd78864267c`；Hosted CI `go-runtime.yml` 运行 `51041403085` 12/12 全绿，并在 `windows-latest` 强制开启 `MDD_REQUIRE_WEBVIEW2_LIFECYCLE_TEST=1` 实跑 WebView2 打开/释放/重开与桥接/全流程测试；固定独立 Codex 评审第 6 轮终审返回 `APPROVE`、`0` 残余项）。本批仅升级 Windows AMD64 客户端与本机 VoWiFi helper，Linux amd64 网关服务端保持 `1bc137130351` 零改动零重启，公开 `Latest` 发布基线仍为 `v2.3.0`。
  - 定向部署校验产物 SHA-256（工作流 `51041403085`，`version=2.3.0` / `build=781` / `source_tree=clean`）：
    - `MDD-Agent-Windows-amd64.tar.gz`：`d36c79e8a42ac1dcda7a01544e3ee7d97d9d4edf055bcb6857c8c5bc6321cf8d`
    - `mdd-agent.exe`：`a42dabb6168d30a925cea737b6bb66d2b019262d7658c397078e8ffe489267a4`
    - `MDD Agent.exe`：`a8d0fd2a78303b68470c7e7beebc527b8995aa0a21c200b792828b4e14e97e72`
    - `mdd-local-vowifi-helper.exe`：`6310d1ff782e3990d5689af9f1cdf52a9c035540c3051cecd04303f21a4189ef`
  - **Windows AMD64 主机升级、零残留 WebView2 生命周期与解锁桌面 8 视图全链路实机核验（2026-12-22 / 2026-12-23）**：通过 `install-windows-agent.ps1` 预检并升级至 `76652be14bbf7d36536a50205810a60b8934d983`（保留回滚指针指向 `694c2e38de107789b65c7489ae9643e968196dec`，既有 `config.json` SHA-256、`%APPDATA%\MDD\` DPAPI 文件及用户升级前已持久化的 `reader-modes.json` 本机模式保持不变）；`MDDAgent` 服务正常运行并重连至 Core（`/v1/agents` 回读 `build_version=76652be14bbf7d36536a50205810a60b8934d983`、`reader_condition=ready`、`modem_condition=ready`，本机 `mdd-agent status` 识别在位读卡器与 SIM，Core 侧其余 2 条在线共享英国 VoWiFi 线路保持 `ims_registered=true` / `200 OK`、`0` 活跃通话）；实机复验 `mdd-local-vowifi-helper.exe -selftest-codecs` 4/4 通过、`mdd-agent.exe capabilities` 6/6 为 `true`。在交互会话（Session 1）先后完成全链路零进程按需释放与解锁桌面逐页真机交互实测：① 零进程内存生命周期：冷启动 `-minimized` 驻留工作集 `38.8 MB`（较旧版 Fyne 隐藏托盘 `219.5 MB` 降低约 `82%`，跨夜静默 14 小时稳定在 `24.5 MB`），`0` 个子 `msedgewebview2.exe` 进程、`0` 个回环监听端口；唤醒后创建 `MDDAgentWebView2Window` 与临时回环桥接，`WM_CLOSE` 与界面侧栏点击 `释放界面内存（退回托盘）` 均将子 `msedgewebview2.exe` 与回环监听端口彻底归零（`24.5–49.7 MB` 宿主常驻托盘、`0` 残留进程、`0` 监听端口），二次唤醒于全新临时回环端口正常重建；② 解锁桌面全 8 视图实机交互与截屏视觉核验（`1280×860`）：改造后的远程 Core 操作员登录弹窗自动预填 Core 地址、匹配固定 TLS 指纹并自动识别 Core 实际操作员账号，不勾选持久化顺利 `200 OK` 登录且无 `HTTP 401`；逐页核验 `概览`（合并显示在线线路与本机读卡器/WFP Fail-Closed）、`通话`（未截断 3×4 拨号盘、双行 `RichSelect` 与 WASAPI 语音控件及 Core 历史记录）、`短信`（24 组左侧会话列表与气泡对话）、`读卡器与本地模式`（在 UI 内点击完成 `Local -> Shared` 交接并实测 Core 全部 `3/3` 英国 VoWiFi 线路恢复 `ims=ready`，随后点击 `本机独占 (Local)` 验证 `reader-detach-v1` 排空与自动读回 SIM ICCID/号码/直连代理与预置默认 15 位 IMEI，恢复用户原有 `local` 意图）、`本地代理池 & 订阅`（节点/订阅源/ICCID 绑定三标签、批量导入与一键测速入口）、`eSIM (双源)`（同时实机只读刷新远程 Core `/v1/euiccs` 与本机读卡器直连 eUICC，读回物理 EID、已启用 Profile 与留存通知归档且受 `ESIM_FINAL` 保护）、`设备 · 4G · 车队`（WFP Fail-Closed 与 14 条 Core 托管线路控制）、`系统 · 通知 · 诊断`（WebView2 `Runtime 159.0.4402.78` 按需释放控制台、免提权授权、本地 Telegram/SMTP 转发与深色/自动主题切换），登出测试会话并经界面内按钮退回托盘后核实 `%APPDATA%\MDD\` 无残留测试会话文件，临时计划任务与暂存目录已全部清理。
  - **边界声明**：本增量核验全程 `0` 通付费通话、`0` 条付费短信、`0` 次 eSIM profile 写/删/重放操作、`0` 次 Linux Core 重启，未持久化测试操作员会话至磁盘；Windows 独立本机 VoWiFi 实网运营商 IMS 注册与非 Windows 远端 Agent 升级仍维持既有边界声明。

- **Windows 桌面端 Android 全能力对齐与 Core 登录重构定向升级回执（2026-12-21，客户端增量批次）**：
  - 源码：`694c2e38de107789b65c7489ae9643e968196dec`（tree `63d5a36d68de1a349a53615f799a6437ff8e5f1d`，构建于 `3d4dd86f404cf4c1755eae7a5a8d025d631799ad` 之上；Hosted CI `go-runtime.yml` 运行 `50786023710` 与 `50806741184` 均 12/12 全绿、固定独立评审会话最终返回 `APPROVE`）。本批仅升级 Windows AMD64 桌面端与本机 VoWiFi helper，Linux amd64 网关服务端保持 `1bc137130351` 零改动零重启，公开 `Latest` 发布基线仍为 `v2.3.0`。
  - 定向部署校验产物 SHA-256（工作流 `50806741184`，`version=2.3.0` / `build=777` / `source_tree=clean`）：
    - `MDD-Agent-Windows-amd64.tar.gz`：`e2cc020132b05bff9dd83fb64f6a809dc7050214434bcc109df02e9a8904b087`
    - `mdd-agent.exe`：`e7cc2e4400884ce40b610d946d5d4dafe88e2b9348f5598d7c51685a2c219b62`
    - `MDD Agent.exe`：`c48aed8912ec4f279bba6f1965b1861387ab670045b34599c55308d353a0f46c`
    - `mdd-local-vowifi-helper.exe`：`73c9af6658101d5014b9ff1a0b28291aaa64f69afec90664d27a06a8fe943a83`
  - **Windows AMD64 主机升级与交互桌面 6 标签页只读核验**：通过 `install-windows-agent.ps1` 预检并升级至 `694c2e38de107789b65c7489ae9643e968196dec`（保留回滚指针指向 `1bc137130351a2b5431834d120046767ee2b0b5e`，既有 `config.json` SHA-256 保持不变），`MddAgent` 服务正常运行并重连至 Core，在位读卡器保持 `identified` 且对应英国 VoWiFi 线路恢复 `ims=ready`。在交互桌面会话实测验证：① 非提权普通令牌启动按 fail-closed 展示受限提示与提权引导；② 管理员交互会话下逐页截屏视觉核验未登录 `概览`、改造后的 `登录远程 Core 网关` 弹窗（预填 Core 地址/证书模式/固定指纹、完整操作栏与 DPAPI 勾选框）以及只读登录后的全部 6 个标签页（`概览`、`通信`、`eSIM`［同时核验「远程 Core 托管 eSIM」实机读回已启用 Profile 与卡内通知、以及「本机独占 eSIM」单主保护与离线归档区］、`设备与4G`［实机渲染含 `Topology.Host == nil` 在内的在线远端 Agent 矩阵、本地代理池与 4G WFP 隔离］、`连接与服务`［操作员会话暂停/切换、普通桌面账户免提权 Named Pipe 授权入口、本机 Telegram/SMTP 转发］、`诊断`［`build_version` 与在运服务一致且无版本偏差警告、`unread_sms_count=0`］）；窄屏下窗口宽度稳定收敛在视口内无横向撑破、首次历史短信回填不产生虚假未读角标、零 panic；核验结束后已关闭临时 GUI 进程并彻底清理测试暂存目录。
  - **边界声明**：本增量核验全程 `0` 通付费通话、`0` 条付费短信、`0` 次 eSIM profile 写操作、未保存测试操作员登录会话至磁盘，未改动或重启 Linux Core 网关；Windows 独立本机 VoWiFi 实网运营商 IMS 注册与非 Windows 远端 Agent 升级仍维持既有边界声明。

- **Windows 桌面端 Android 能力对齐首次定向升级与只读核验回执（2026-12-21）**：
  - 源码：`1bc137130351a2b5431834d120046767ee2b0b5e`（tree `bbf7f65c0dadf62e97c48a76b3bc5f5e3c805e2c`，PR #72 `298177f6` Hosted CI `50721286679` 12/12 全绿、`main` Hosted CI `50724507491` 全绿、独立评审 `APPROVE`）。本批尚未新打正式发布 tag，公开 `Latest` 发布基线仍为 `v2.3.0`。
  - 定向部署校验产物 SHA-256：
    - `mdd-1bc137130351-linux-amd64.tar`：`9aabda3615e11c37a2a75cf81b46857fee479d21197c55e3add421747fd0ee61`
    - `MDD-Agent-Windows-amd64.tar.gz`：`42f1b5b7ce534a1fa6b338a6dc53bbcbb870a4719d85a7c3fb0c8038922ef2dd`（`mdd-agent.exe`：`cee31a4faa754dff17fbb627cc20f3192a963110d471371966ac3e5cabfd81f0`）
  - **Linux amd64 网关定向升级**：按 owner 授权在维护排空保护下切换至 `/usr/lib/mdd/releases/mdd-1bc137130351` 并同步重启全部 12 个运行中 `mdd-vowifi@` 实例以消除混版窗口（保留紧邻上一版本 `mdd-57c0265a806b`，清理临时解包文件）；Core、Egress、Provider-Apply、Agent 及全部 12 个运行中 Provider 进程映像哈希与 `manifest.json` 零失配，5 份受保护配置与证书指纹不变（`/v1/notifications/config` 仅增量扩展字段），`mdd-cellular-guard.service` 与 `mdd-updater.path` 保持 `active`，`fr`/`gb`/`hk` 三个国家出口均为 `ready=true`，3 条在线英国 VoWiFi 线路恢复并保持 `ims=ready`（`200 OK`）、`0` 活跃通话。
  - **Windows AMD64 主机定向升级与只读核验**：通过 `install-windows-agent.ps1` 预检并升级至 `1bc137130351`，既有 `config.json` SHA-256 保持不变；实机核验 `mdd-local-vowifi-helper.exe -selftest-codecs` 返回 `{"codecs":["AMR-WB","AMR","PCMA","PCMU"],"ok":true}`、`mdd-agent.exe capabilities` 全部 6 项为 `true`；经 owner 显式授权清理该主机 `C:\ProgramData` 非标准 `Everyone` ACE 并恢复默认受保护继承后，`\\.\pipe\MDD.Agent.Management.v1` 正常就绪。通过本地管理管道完成单读卡器只读交接闭环：`Shared -> Local`（真实 Core `reader-detach-v1` + Provider 排空 `released_confirmed` + 独占 WinSCard）→ 只读 `sim/identity`、`esim/inventory` 与 `esim/notifications` 列表核验 → `Local -> Shared` 归还，Core 侧对应英国 VoWiFi 线路自动恢复 `ims=ready`（`200 OK`）。在交互桌面会话启动 `MDD Agent.exe` 并逐页视觉核验全部 5 个标签页（`通信`、`本机 eSIM`、`设备与4G`、`连接与服务`、`诊断`），确认渲染无重叠截断、共享模式单主保护提示、ICCID 绑定出口/IMEI 配置、`WFP 隔离已强制生效 (Fail-Closed)` 及脱敏诊断版本均与在运服务一致；全部临时暂存目录已清理且无残留 GUI/helper 进程。
  - **边界声明与延期项**：全程 `0` 通付费通话、`0` 条付费短信、`0` 次 eSIM profile 写操作；该 Windows 主机未配置本地英国代理，Windows 独立本机 VoWiFi 实网运营商 IMS 注册未宣称实机验收；其余远端 Agent（Linux ARM64、macOS ARM64）本轮未升级。owner 批准将两项低概率滚动升级可用性残余（混版 Core/Provider `reader-detach-v2-` 前缀窗口与未部署候选 `BeginDrain` 丢包保守 pending 状态）记入 `docs/status/acceptance.json` 与 `postponed-tasks.md` 延期跟踪。

- **同源发布摘要（v2.3.0，2026-12-02）**：源码 `57c0265a806b117ed1a8b559a2996768022e6a07`，tree `6f5a0983f6d5b32f3d9ad79e0430a832bbe8f720`（主干预检 Go 工作流 `46903108045`，同 Android 子树工作流 `46894956009`）。
  - `android-preview-v2.3.0`（工作流 `46906719875`，`versionCode=259`，7 项资产全部通过 `SHA256SUMS` 校验）：`mdd-agent-preview.apk` SHA-256 `c24e0fa67140c382f42b34d05a62cfd70f53c7192fefd3b88c0f64d86e609fe1`，保留稳定预览签名（证书 SHA-256 `8b5e818fccfa6f6738cd53658b2df9ab57a014f9a5269decc4104d91894dd5e2`）与 `com.lovitus.mddagent.preview` 包名。
  - `v2.3.0` `Latest`（工作流 `46909318834`，8 项资产全部通过 `SHA256SUMS` 校验，Linux 版本归档与 revision 归档字节级一致）：
    - `mdd-2.3.0-linux-amd64.tar` / `mdd-57c0265a806b-linux-amd64.tar`：`09578ccaa138ad1ca2a6b287baced74111696c5fa068ee31f801219d9f672ead`
    - `MDD-Agent-Linux-arm64.tar.gz`：`1c29ff03eba38e9862b4ed9750a3e6a4e42d9c883245c71e13245633156311a5`
    - `MDD-Agent-Windows-amd64.tar.gz`：`eb250dd430c98c07f8d24ce3971f4cceaa749427debf8f8ffe12447b4d2ecc95`
    - `MDD-Agent-macOS-arm64.tar.gz`：`190b337d78ca7f018208a2222344c919d0b83aa25f6ef454e2a0f4513f80281c`
    - `MDD-Agent-macOS-universal.tar.gz`：`1e181df643ca1f2ac94d4dc0231f8059a9d958a29ba3d8addebca53f77a35542`
- **受控生产升级与校验边界（2026-12-02）**：
  - Linux amd64 网关主机在维护排空保护下切换至 `/usr/lib/mdd/releases/mdd-57c0265a806b`（保留紧邻上一版本 `mdd-ccfd0b6db555` 作为回滚目录，清理更早历史目录与解包暂存文件），运行中的 `mdd-core`、`mdd-egress`、`mdd-provider-apply`（`48e49f183485f2f16dd087e1b18024299624599d271d38e2a85bdd9f8feca5bf`）、`mdd-agent`（`ea247e4217b9d42bfcd101680c80e8989cffe36361db80cffbb1b6eb0ab3a7a7`）、11 个运行中 `mdd-vowifi@` 实例（`955e8b0697352c6306b41d072c4dc5d0ae02fc31795b482cbe796910baf17925`）及 `mdd-updater`（`b3888503600197310c90e38b32effc2662bd03ad75adc3df63e9801cf7ccd89c`）进程映像 SHA-256 全部匹配 `manifest.json`；配置哈希、TLS 指纹与 `mdd-cellular-guard.service`（`active`）保持不变。
  - `/v1/system/update/check?force=true` 返回 `current="2.3.0"`、`latest="2.3.0"`、`comparison_known=true`、`update_available=false`；`/v1/system/status` 新增 `uplink` 段返回 `status_code="healthy"`（`link_flaps_10m=0`、`packet_loss_percent=0`）；历史重复 VoWiFi 短信通知 outbox 记录自动排空确认（升级后 `mdd-core` 日志 `notification_sms_source_failed` 为 `0` 条、`messages.db` 未确认记录为 `0` 条，且未触发任何历史 Telegram 补发）；`fr`/`gb`/`hk` 三个国家出口均 `ready=true`，蜂窝借用 Donor 会话 `ready`，3 条在线英国 VoWiFi 线路保持 `ims=ready`（`200 OK`）。
  - 三台 SSH 可达远端 Agent（Linux ARM64 进程 `e8810694d683fede6567e1d8164e0f755d71fdf044bbe02edf9dcc98d6f615d2`、Windows AMD64 服务进程 `ca96e76105afc89bbef0921e603036edb035816a370a5d7f361e37bd0aa42e41`、macOS ARM64 进程 `6d4b5ac332d037b1560ef2d3ea69832db384f9a1405bfca5d4d9492f3f0c3b52`）于 2026-12-02 升级至同源 `v2.3.0`、收敛各自 `releases` 目录仅保留 `{当前版本, 紧邻回滚版本}`，经 `mdd-agent doctor` 核验后全部重连并上报 `agent-host-health-v1` 主机与存储健康事实；第四台 macOS ARM64 GUI 双读卡器主机于 2026-12-07 同步切换 `modem_enabled=false` 并升级至同源 `v2.3.0`（CLI `6d4b5ac332d037b1560ef2d3ea69832db384f9a1405bfca5d4d9492f3f0c3b52`、GUI App `81fd60d673bb4e5563de0ab848076b3a00da7a438ee3a3c031a8d75bf88d1fc3`），消除空载蜂窝策略轮询导致的 `32 KiB/s` 写放大（10s `proc_pid_rusage` 实测写入速率 `0.0 B/s`），双读卡器（2 张在位 SIM）在线重连且既有 3 条在线英国 VoWiFi 线路保持 `ims=ready`。
  - 受隔离测试 Android 15 手机就地覆盖升级（`install -r`，`appId` 与连接配置保留，清理临时 `.testbed` 调试包）至 `android-preview-v2.3.0`（`versionCode=259`，回读 APK SHA-256 与发布资产一致），启动核验 Material 3 首页 `Gateway online` 及线路通话/短信就绪摘要；外接物理读卡器手机实测仍按 owner 决议跳过，全程未执行任何付费通话/短信、SIM PIN 或 eSIM profile 写操作。
  - 2026-12-02 同日宿主机无线链路加固（零服务重启）：网关宿主机持久禁用 NetworkManager Wi-Fi 省电（`wifi.powersave=2`）与无线网卡驱动深层 LPS（`disable_lps_deep=Y`），Linux ARM64 读卡器主机同步持久配置无桌面 Wi-Fi 无限重连与禁用省电（`connection.autoconnect-retries=0`、`psk-flags=0`、`wifi.powersave=2`）；实测 `Power save: off`。
- **上一正式版本回执摘要（v2.2.0，2026-11-27）**：源码 `c805d1164f64e78bcd979f98f6b334f195e4be3d`，tree `19348a841458a6150bdab7a3bd69585659371ee3`（`android-preview-v2.2.0` 工作流 `46001913107` / `versionCode=253`，`v2.2.0` 工作流 `46003552438`），标签与资产保留不可变归档。
