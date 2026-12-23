// Pure, testable card lifecycle state derivation for Windows Desktop Agent
// (SimHubX / MDD / VoCat / VoHive guided setup & live readiness telemetry).

const OVERSEAS_ICCID_PREFIXES = [
  ['8944', '英国 (UK)'],
  ['8901', '美国 (US)'],
  ['891', '北美 (US/CA)'],
  ['89852', '中国香港 (HK)'],
  ['89853', '中国澳门 (MO)'],
  ['89886', '中国台湾 (TW)'],
  ['8981', '日本 (JP)'],
  ['8982', '韩国 (KR)'],
  ['8965', '新加坡 (SG)'],
  ['8949', '德国 (DE)'],
  ['8933', '法国 (FR)'],
  ['8961', '澳大利亚 (AU)'],
  ['8931', '荷兰 (NL)'],
  ['8939', '意大利 (IT)'],
  ['8934', '西班牙 (ES)'],
  ['8941', '瑞士 (CH)'],
  ['8966', '泰国 (TH)'],
  ['8960', '马来西亚 (MY)'],
]

const OVERSEAS_IMSI_MCC = {
  '234': '英国 (UK)',
  '235': '英国 (UK)',
  '310': '美国 (US)',
  '311': '美国 (US)',
  '312': '美国 (US)',
  '313': '美国 (US)',
  '302': '加拿大 (CA)',
  '454': '中国香港 (HK)',
  '455': '中国澳门 (MO)',
  '466': '中国台湾 (TW)',
  '440': '日本 (JP)',
  '441': '日本 (JP)',
  '450': '韩国 (KR)',
  '525': '新加坡 (SG)',
  '262': '德国 (DE)',
  '208': '法国 (FR)',
  '505': '澳大利亚 (AU)',
  '204': '荷兰 (NL)',
}

const ERROR_LAYER_META = {
  sim: {
    label: 'SIM 卡 / PIN 层',
    suggestion: '请确认 SIM 卡接触良好、未被其他程序占用，若已开启 PIN 锁请先完成 PIN 解锁。',
  },
  proxy: {
    label: '代理出口层',
    suggestion: '请前往「本地代理池 & 订阅」测试所绑节点的 UDP 连通性，或切换至支持 UDP 转发的目标地区节点。',
  },
  epdg_ike: {
    label: 'ePDG / IKEv2 隧道层',
    suggestion: '请检查所选代理是否支持 UDP 500/4500 且出口国家/IP 符合运营商要求，或检查运营商高级覆盖中的 ePDG FQDN。',
  },
  eap_aka: {
    label: 'SIM EAP-AKA 鉴权层',
    suggestion: '请确认 SIM 卡未停机、读卡器连接稳定且 IMEI 为合法 15 位号码；若持续被拒请勿高频重试。',
  },
  ims_sip: {
    label: 'IMS / SIP 注册层',
    suggestion: '隧道已通但 IMS 拒绝或超时，请核实该 SIM 卡运营商已开通 Wi-Fi Calling，或尝试更换出口节点 / PDN 地址族。',
  },
  call_lease: {
    label: '通话保护锁',
    suggestion: '检测到未核销的通话状态，系统已暂停重连以防止重复计费；请先在通话页核销状态。',
  },
  system: {
    label: '本地运行时层',
    suggestion: '请检查本机服务与辅助进程状态，必要时点击「重新扫描读卡器」或「立即重试连接」。',
  },
}

export function isLikelyOverseasCard(cardID = '', imsi = '') {
  const cleanIMSI = String(imsi || '').replace(/\D+/g, '')
  if (cleanIMSI.length >= 3) {
    const mcc = cleanIMSI.slice(0, 3)
    if (mcc === '460') {
      return { overseas: false, regionHint: '中国大陆 (CN)' }
    }
    return { overseas: true, regionHint: OVERSEAS_IMSI_MCC[mcc] || `海外运营商 (MCC ${mcc})` }
  }
  const cleanICCID = String(cardID || '').replace(/\D+/g, '')
  if (cleanICCID.startsWith('8986')) {
    return { overseas: false, regionHint: '中国大陆 (CN)' }
  }
  for (const [prefix, label] of OVERSEAS_ICCID_PREFIXES) {
    if (cleanICCID.startsWith(prefix)) {
      return { overseas: true, regionHint: label }
    }
  }
  if (cleanICCID.startsWith('89') && cleanICCID.length >= 6) {
    return { overseas: true, regionHint: '海外运营商' }
  }
  return { overseas: false, regionHint: '' }
}

export function signalPercentToBars(percent) {
  if (percent === null || percent === undefined || Number.isNaN(Number(percent))) return 0
  const n = Number(percent)
  if (n <= 0) return 0
  if (n <= 20) return 1
  if (n <= 40) return 2
  if (n <= 60) return 3
  if (n <= 80) return 4
  return 5
}

export function humanizeCoreBlockedSummary(summary = '') {
  const raw = String(summary || '').trim()
  if (!raw) return ''
  const map = {
    card_not_present: '未检测到 SIM 卡',
    no_card: '未检测到 SIM 卡',
    vowifi_disabled: 'VoWiFi 未启用（点击右侧“启动”）',
    vowifi_stopped: 'VoWiFi 已停止（点击右侧“启动”）',
    pin_required: 'SIM 需输入 PIN 解锁',
    sim_pin_required: 'SIM 需输入 PIN 解锁',
    egress_not_ready: '出口代理未就绪',
    proxy_not_ready: '出口代理未就绪',
    hardware_not_found: '关联硬件未在线',
    agent_offline: '关联 Agent 已离线',
    permanent_rejection: '运营商已永久拒绝注册',
    carrier_retry_after: '遵循运营商退避窗口等待中',
  }
  const parts = raw.split(/[,;]+/).map(s => s.trim()).filter(Boolean)
  if (parts.length === 0) return raw
  return parts.map(p => map[p.toLowerCase()] || p).join(' · ')
}

export function deriveLocalReaderGuide(reader = {}, proxyPool = {}, core = {}, lines = []) {
  const mode = String(reader.sharing_mode || '').toLowerCase() === 'local' ? 'local' : 'shared'
  const cardID = String(reader.effective_card_id || '').trim()
  const imsi = String(reader.observed_imsi || '').trim()
  const cardPresent = Boolean(reader.card_present)

  if (mode === 'shared') {
    const coreConnected = Boolean(core?.authenticated)
    const matchedCoreLine = cardID
      ? (lines || []).find(l => l.source === 'core' && String(l.card_id || '').trim() === cardID)
      : null
    const coreLineReady = Boolean(matchedCoreLine?.vowifi_ready || matchedCoreLine?.cellular_call)

    const steps = [
      {
        key: 'sim',
        label: '1. 插卡检测',
        status: cardPresent ? 'done' : 'err',
        caption: cardPresent ? (cardID ? 'SIM 已识别' : '卡已插入') : '未插卡',
      },
      {
        key: 'core',
        label: '2. 共享给 Core',
        status: !cardPresent ? 'pending' : (coreConnected || reader.sharing_state === 'shared' ? 'done' : 'warn'),
        caption: coreConnected ? '已接入 Core' : (reader.sharing_state === 'shared' ? '服务已共享' : '未登录 Core'),
      },
      {
        key: 'vowifi',
        label: '3. 远端注册',
        status: !cardPresent
          ? 'pending'
          : matchedCoreLine
            ? (coreLineReady ? 'done' : 'warn')
            : (coreConnected ? 'active' : 'pending'),
        caption: matchedCoreLine
          ? (coreLineReady ? 'Core 线路就绪' : (humanizeCoreBlockedSummary(matchedCoreLine.blocked_summary) || 'Core 待注册'))
          : (coreConnected ? '由 Core 托管' : '可切本地独占'),
      },
    ]

    if (!cardPresent) {
      return {
        mode,
        overallTone: 'idle',
        pillLabel: '无卡（共享模式）',
        headline: '读卡器当前未检测到 SIM 卡',
        subline: '插入 SIM 卡后将自动上报至 Core，或切换为「本机独占」在本地直接注册 VoWiFi。',
        diagnosis: null,
        steps,
        primaryAction: { id: 'rescan', label: '重新扫描读卡器', tone: 'ghost' },
        secondaryAction: null,
        needsAttention: false,
      }
    }

    if (matchedCoreLine && coreLineReady) {
      return {
        mode,
        overallTone: 'ok',
        pillLabel: 'Core 托管已就绪',
        headline: `已由远程 Core 注册就绪（${matchedCoreLine.name || matchedCoreLine.line_id}）`,
        subline: '可直接在「通话」「短信」页使用该线路；如需改用本机代理注册，可随时切换为本机独占。',
        diagnosis: null,
        steps,
        primaryAction: { id: 'go_calls', label: '去拨号 / 短信', tone: 'primary' },
        secondaryAction: { id: 'switch_local', label: '切为本机独占' },
        needsAttention: false,
      }
    }

    if (!coreConnected) {
      return {
        mode,
        overallTone: 'warn',
        pillLabel: '共享模式（未登 Core）',
        headline: 'SIM 卡当前共享给 Core，若需在本机直接注册 VoWiFi 请切换为「本机独占」',
        subline: '本机独占模式支持直接绑定本地代理池与 15 位 IMEI，无需依赖远程 Core。',
        diagnosis: null,
        steps,
        primaryAction: { id: 'switch_local', label: '切换为本机独占 (Local)', tone: 'primary' },
        secondaryAction: { id: 'open_login', label: '登录远程 Core' },
        needsAttention: true,
      }
    }

    return {
      mode,
      overallTone: matchedCoreLine && !coreLineReady ? 'warn' : 'ok',
      pillLabel: matchedCoreLine ? 'Core 待就绪' : '已共享给 Core',
      headline: matchedCoreLine
        ? `Core 已识别线路，状态：${humanizeCoreBlockedSummary(matchedCoreLine.blocked_summary) || '等待 VoWiFi 注册'}`
        : '读卡器已共享给 Core 托管（可在「设备 · 4G · 车队」扫描纳管或切为本机独占）',
      subline: '如需改用本机独立代理与本地 VoWiFi 注册，请点击右上角「本机独占 (Local)」。',
      diagnosis: null,
      steps,
      primaryAction: { id: 'switch_local', label: '切换为本机独占', tone: 'ghost' },
      secondaryAction: null,
      needsAttention: Boolean(matchedCoreLine && !coreLineReady),
    }
  }

  // --- Local-exclusive VoWiFi 5-stage lifecycle ---
  const vwState = String(reader.vowifi_state || '').toLowerCase() || 'stopped'
  const vwStage = String(reader.vowifi_stage || '').toLowerCase()
  const errLayer = String(reader.vowifi_error_layer || '').toLowerCase()
  const vwCode = String(reader.vowifi_code || '').trim()
  const vwDetail = String(reader.vowifi_detail || '').trim()
  const sipCode = Number(reader.vowifi_sip_code || 0)
  const tunnelIP = String(reader.vowifi_tunnel_ip || '').trim()
  const pdnFamily = String(reader.vowifi_pdn_family || '').trim()
  const pinRequired = String(reader.observed_pin_state || '').toLowerCase() === 'pin_required' || vwState === 'pin_required'
  const boundProxyID = String(reader.bound_proxy_id || '').trim()
  const isDirect = !boundProxyID || boundProxyID === 'direct'
  const proxyLabel = String(reader.effective_proxy_label || '直连（本机网络/VPN）')
  const hasPoolNodes = (proxyPool?.profiles || []).length > 0
  const overseasInfo = isLikelyOverseasCard(cardID, imsi)

  // Step 1: SIM & PIN
  let step1Status = 'done'
  let step1Caption = cardID ? 'ICCID 已就绪' : '读取中…'
  if (!cardPresent) {
    step1Status = 'err'
    step1Caption = '未检测到 SIM'
  } else if (pinRequired) {
    step1Status = 'err'
    step1Caption = '需要 PIN 解锁'
  } else if (!cardID) {
    step1Status = 'active'
    step1Caption = '待读取 ICCID'
  }

  // Step 2: Egress Proxy & IMEI
  let step2Status = 'pending'
  let step2Caption = isDirect ? '直连' : proxyLabel
  if (cardPresent && !pinRequired && cardID) {
    if (errLayer === 'proxy' || vwCode === 'proxy_pool_unreadable') {
      step2Status = 'err'
      step2Caption = '代理异常'
    } else if (vwState === 'registered') {
      step2Status = 'done'
      step2Caption = isDirect ? '直连 · IMEI 就绪' : `${proxyLabel}`
    } else if (isDirect && overseasInfo.overseas && (vwState === 'stopped' || vwState === 'retrying' || vwState === 'permanent_failed')) {
      step2Status = 'warn'
      step2Caption = '直连（建议选代理/VPN）'
    } else {
      step2Status = 'done'
      step2Caption = isDirect ? '直连 · IMEI 就绪' : `${proxyLabel}`
    }
  }

  // Step 3: ePDG / SWu Tunnel
  const staleSwitching = vwCode === 'stale_runtime_switching'
  const staleBlocked = staleSwitching && (
    errLayer === 'call_lease'
    || vwDetail.includes('尚未释放')
    || vwDetail.includes('通话')
    || vwDetail.includes('租约')
    || vwDetail.toLowerCase().includes('lease')
    || vwDetail.toLowerCase().includes('call')
  )
  let step3Status = 'pending'
  let step3Caption = '待建连'
  if (staleSwitching) {
    step3Status = staleBlocked ? 'err' : 'active'
    step3Caption = staleBlocked ? '旧卡会话阻塞' : '释放旧卡会话中…'
  } else if (vwState === 'registered' || vwStage === 'tunnel_up' || vwStage === 'ims_registering' || vwStage === 'ready') {
    step3Status = 'done'
    step3Caption = tunnelIP ? tunnelIP : 'SWu 已建立'
  } else if (vwState === 'starting') {
    if (vwStage === 'aka_auth') {
      step3Status = 'active'
      step3Caption = 'EAP-AKA 鉴权中…'
    } else if (vwStage === 'epdg_connecting' || vwStage === '') {
      step3Status = 'active'
      step3Caption = '连接 ePDG 中…'
    } else if (vwStage === 'sim_check') {
      step3Status = 'pending'
      step3Caption = '校验 SIM 中…'
    }
  } else if (vwState === 'retrying' || vwState === 'permanent_failed') {
    if (errLayer === 'ims_sip') {
      step3Status = 'done'
      step3Caption = tunnelIP || '隧道已通'
    } else if (errLayer === 'proxy' || errLayer === 'epdg_ike' || errLayer === 'eap_aka' || errLayer === 'sim' || errLayer === 'system') {
      step3Status = vwState === 'permanent_failed' ? 'err' : 'warn'
      step3Caption = errLayer === 'eap_aka' ? 'AKA 鉴权受阻' : errLayer === 'proxy' ? '代理不通' : '隧道受阻'
    } else {
      step3Status = vwState === 'permanent_failed' ? 'err' : 'warn'
      step3Caption = '建连失败'
    }
  }

  // Step 4: IMS Registration
  let step4Status = 'pending'
  let step4Caption = '待注册'
  if (vwState === 'registered' || vwStage === 'ready') {
    step4Status = 'done'
    step4Caption = sipCode > 0 ? `SIP ${sipCode} OK` : 'SIP 200 OK'
  } else if (vwStage === 'ims_registering') {
    step4Status = 'active'
    step4Caption = 'IMS 注册中…'
  } else if ((vwState === 'retrying' || vwState === 'permanent_failed') && errLayer === 'ims_sip') {
    step4Status = vwState === 'permanent_failed' ? 'err' : 'warn'
    step4Caption = sipCode > 0 ? `SIP ${sipCode}` : 'IMS 失败'
  }

  // Step 5: Voice & SMS Ready
  const step5Status = vwState === 'registered' ? 'done' : 'pending'
  const step5Caption = vwState === 'registered' ? '可拨号 / 收发短信' : '等待注册完成'

  const steps = [
    { key: 'sim', label: '1. 插卡与解锁', status: step1Status, caption: step1Caption },
    { key: 'egress', label: '2. 出口与 IMEI', status: step2Status, caption: step2Caption },
    { key: 'tunnel', label: '3. ePDG 隧道', status: step3Status, caption: step3Caption },
    { key: 'ims', label: '4. IMS 注册', status: step4Status, caption: step4Caption },
    { key: 'service', label: '5. 通话与短信', status: step5Status, caption: step5Caption },
  ]

  // Derive top-level summary, diagnosis & actions
  if (!cardPresent) {
    return {
      mode,
      overallTone: 'idle',
      pillLabel: '未插卡',
      headline: '请插入实体 SIM / eSIM 读卡芯片',
      subline: '插入 SIM 卡后系统会自动识别 ICCID 与归属运营商，随后即可绑定出口并启动 VoWiFi。',
      diagnosis: null,
      steps,
      primaryAction: { id: 'rescan', label: '重新扫描读卡器', tone: 'ghost' },
      secondaryAction: null,
      needsAttention: false,
    }
  }

  if (staleBlocked) {
    const replacementHint = pinRequired
      ? '同时检测到当前在位新卡需要 PIN 解锁；请先前往「通话」页释放旧卡会话，再解锁新卡 PIN。'
      : (!cardID
        ? '同时正在识别当前在位新卡 ICCID；请先前往「通话」页释放旧卡会话。'
        : '检测到旧卡存在进行中通话或未核销的通话锁，请先前往「通话」页处理')
    return {
      mode,
      overallTone: 'err',
      pillLabel: '旧卡会话阻塞切换',
      headline: '上一张 SIM 卡的 VoWiFi 会话尚未释放，新卡暂不能启动',
      subline: replacementHint,
      diagnosis: {
        tone: 'err',
        layerLabel: ERROR_LAYER_META[errLayer]?.label || ERROR_LAYER_META.call_lease.label,
        detail: vwDetail || '旧 SIM 卡 VoWiFi 会话释放被拒绝',
        suggestion: '前往「通话」页结束旧卡进行中通话或点击“核对状态 / 重试确认租约”；旧卡会话释放后新卡即可继续解锁或启动 VoWiFi。',
      },
      steps,
      primaryAction: { id: 'go_calls', label: '前往通话页核销/挂断', tone: 'warn' },
      secondaryAction: pinRequired ? { id: 'unlock_pin', label: '去输入新卡 PIN' } : (!cardID ? { id: 'read_sim', label: '读取新卡身份' } : null),
      needsAttention: true,
    }
  }

  if (pinRequired) {
    return {
      mode,
      overallTone: 'err',
      pillLabel: 'SIM PIN 待解锁',
      headline: '该 SIM 卡已启用 PIN 保护，请先解锁后再启动 VoWiFi',
      subline: staleSwitching
        ? `正在清理上一张 SIM 卡的旧 VoWiFi 会话；同时请在下方输入 4-8 位 PIN 解锁当前新卡。`
        : '在下方输入 4-8 位 SIM PIN 完成解锁（连续输错可能导致锁卡，请仔细核对）。',
      diagnosis: {
        tone: 'err',
        layerLabel: ERROR_LAYER_META.sim.label,
        detail: vwDetail || 'SIM 卡返回 PIN_REQUIRED 状态',
        suggestion: '解锁成功后将自动读取 ICCID 并允许建立本地 VoWiFi 注册。',
      },
      steps,
      primaryAction: { id: 'unlock_pin', label: '去输入 SIM PIN', tone: 'warn' },
      secondaryAction: staleSwitching ? { id: 'go_calls', label: '查看旧卡通话状态' } : null,
      needsAttention: true,
    }
  }

  if (!cardID) {
    return {
      mode,
      overallTone: 'busy',
      pillLabel: staleSwitching ? '释放旧卡并读新卡中' : '读取 SIM 身份中',
      headline: staleSwitching
        ? '正在释放上一张 SIM 卡的旧 VoWiFi 会话，并读取新卡 ICCID 与号码…'
        : '已检测到 SIM 卡，正在读取 ICCID 与号码…',
      subline: '读取完成后将自动匹配您保存的 ICCID 代理出口与 15 位注册 IMEI。',
      diagnosis: staleSwitching
        ? {
          tone: 'warn',
          layerLabel: '换卡会话切换',
          detail: vwDetail || '正在清理上一张 SIM 卡的旧 VoWiFi 会话…',
          suggestion: '请稍候片刻；如旧卡长时间未释放，可前往「通话」页核查是否有未核销的通话锁。',
        }
        : null,
      steps,
      primaryAction: { id: 'read_sim', label: '立即读取 SIM 身份', tone: 'primary' },
      secondaryAction: staleSwitching ? { id: 'go_calls', label: '查看通话状态' } : null,
      needsAttention: true,
    }
  }

  if (vwState === 'registered') {
    const meta = [
      `出口：${proxyLabel}`,
      tunnelIP ? `隧道 IP ${tunnelIP}` : '',
      pdnFamily ? pdnFamily.toUpperCase() : '',
      reader.observed_msisdn ? `号码 ${reader.observed_msisdn}` : '',
    ].filter(Boolean).join(' · ')
    return {
      mode,
      overallTone: 'ok',
      pillLabel: 'VoWiFi 已就绪',
      headline: '本机 VoWiFi 注册完成，可正常拨打接听电话与收发短信',
      subline: meta,
      diagnosis: null,
      steps,
      primaryAction: { id: 'go_calls', label: '去拨号 / 短信', tone: 'primary' },
      secondaryAction: null,
      needsAttention: false,
    }
  }

  if (vwState === 'starting') {
    const stagePill = {
      sim_check: '1/5 校验 SIM…',
      epdg_connecting: '3/5 连接 ePDG…',
      aka_auth: '3/5 EAP-AKA 鉴权…',
      tunnel_up: '3/5 隧道已建立…',
      ims_registering: '4/5 IMS 注册中…',
      ready: '5/5 完成注册…',
    }[vwStage] || '正在注册 VoWiFi…'
    return {
      mode,
      overallTone: 'busy',
      pillLabel: stagePill,
      headline: vwDetail || '正在通过所选出口建立 ePDG 隧道并注册 IMS…',
      subline: `当前出口：${proxyLabel} · 注册 IMEI ${reader.effective_imei || '默认预置'}`,
      diagnosis: null,
      steps,
      primaryAction: null,
      secondaryAction: null,
      needsAttention: true,
    }
  }

  if (vwState === 'retrying') {
    const layerInfo = ERROR_LAYER_META[errLayer] || ERROR_LAYER_META.system
    const leaseBlocked = vwCode === 'call_lease_uncertain'
    return {
      mode,
      overallTone: 'warn',
      pillLabel: `退避重试中 (第 ${reader.vowifi_attempt || 1} 次)`,
      headline: leaseBlocked
        ? '存在未核销的通话锁，已暂停自动重连以防重复计费'
        : `VoWiFi 注册受阻（${layerInfo.label}），正按指数退避自动重连`,
      subline: `当前出口：${proxyLabel}${sipCode ? ` · SIP ${sipCode}` : ''}`,
      diagnosis: {
        tone: 'warn',
        layerLabel: layerInfo.label,
        detail: vwDetail || vwCode || '注册尝试失败',
        suggestion: layerInfo.suggestion,
      },
      steps,
      primaryAction: leaseBlocked ? { id: 'go_calls', label: '前往通话页核销', tone: 'warn' } : { id: 'reconnect_vowifi', label: '立即重试连接', tone: 'warn' },
      secondaryAction: (errLayer === 'proxy' || errLayer === 'epdg_ike') ? { id: 'open_proxypool', label: '检查/切换代理节点' } : null,
      needsAttention: true,
    }
  }

  if (vwState === 'permanent_failed') {
    const layerInfo = ERROR_LAYER_META[errLayer] || ERROR_LAYER_META.system
    return {
      mode,
      overallTone: 'err',
      pillLabel: '注册受阻（已停机保护）',
      headline: `VoWiFi 注册已被停止（${layerInfo.label}），修正配置后可手动重试`,
      subline: `当前出口：${proxyLabel}${sipCode ? ` · SIP ${sipCode}` : ''}`,
      diagnosis: {
        tone: 'err',
        layerLabel: layerInfo.label,
        detail: vwDetail || vwCode || '运营商拒绝或代理池不可用',
        suggestion: layerInfo.suggestion,
      },
      steps,
      primaryAction: { id: 'reconnect_vowifi', label: '修正后重新启动', tone: 'warn' },
      secondaryAction: (errLayer === 'proxy' || errLayer === 'epdg_ike') ? { id: 'open_proxypool', label: '管理代理池' } : null,
      needsAttention: true,
    }
  }

  if (staleSwitching) {
    return {
      mode,
      overallTone: 'busy',
      pillLabel: '正在释放旧卡会话',
      headline: vwDetail || '正在清理上一张 SIM 卡的旧 VoWiFi 会话…',
      subline: '旧卡会话释放完成后将按当前在位 SIM 卡配置启动本机 VoWiFi。',
      diagnosis: {
        tone: 'warn',
        layerLabel: '换卡会话切换',
        detail: vwDetail || '正在停止旧 SIM 卡 VoWiFi 辅助进程',
        suggestion: '请稍候片刻；若长时间未完成切换，可前往「通话」页核查是否有未核销的通话锁。',
      },
      steps,
      primaryAction: { id: 'go_calls', label: '查看通话状态', tone: 'ghost' },
      secondaryAction: null,
      needsAttention: true,
    }
  }

  // Default: stopped / idle with card present and unlocked
  const hasCustomProxy = !isDirect
  let headline = 'SIM 卡已就绪，点击右侧按钮启动本机 VoWiFi 注册'
  let diagnosis = null
  let secondaryAction = null

  if (vwCode === 'autostart_refused' && vwDetail) {
    headline = '自动启动 VoWiFi 暂未成功，可查看下方原因或手动点击启动'
    diagnosis = {
      tone: 'warn',
      layerLabel: '自动启动受阻',
      detail: vwDetail,
      suggestion: '检查读卡器与通话租约状态后，可点击右侧按钮手动启动本机 VoWiFi。',
    }
  } else if (hasCustomProxy) {
    headline = `已绑定代理出口「${proxyLabel}」与 15 位 IMEI，点击启动即可注册 VoWiFi`
  } else if (overseasInfo.overseas) {
    headline = hasPoolNodes
      ? `检测到 ${overseasInfo.regionHint} SIM 卡（当前直连），可先绑定代理出口或直接启动 VoWiFi`
      : `检测到 ${overseasInfo.regionHint} SIM 卡（当前直连），若未开本机 VPN 建议先配置代理再启动`
    diagnosis = {
      tone: 'warn',
      layerLabel: '海外卡直连提示',
      detail: `该卡归属 ${overseasInfo.regionHint}，目前出口为「直连（本机网络/VPN）」。`,
      suggestion: hasPoolNodes
        ? '若本机未开启对应地区系统 VPN，请先在下方代理下拉框选择已添加的节点再点「保存并启动 VoWiFi」；若已开系统 VPN 可直接启动。'
        : '若本机未开启对应地区系统 VPN，建议先前往「本地代理池 & 订阅」添加支持 UDP 的代理节点；若已开系统 VPN 可直接启动。',
    }
    secondaryAction = { id: 'open_proxypool', label: '去配置代理池' }
  }

  return {
    mode,
    overallTone: 'warn',
    pillLabel: '待启动 VoWiFi',
    headline,
    subline: `出口：${proxyLabel} · IMEI ${reader.effective_imei || '默认预置'}（亦可勾选上方“独占模式自动启动 VoWiFi”）`,
    diagnosis,
    steps,
    primaryAction: { id: 'start_vowifi', label: '启动本机 VoWiFi', tone: 'primary' },
    secondaryAction,
    needsAttention: true,
  }
}

export function deriveLocalModemGuide(modem = {}) {
  const rawActive = Boolean(modem.raw_source_active)
  const guardError = String(modem.data_guard?.last_error || '').trim()
  const wfpHealthy = Boolean(modem.data_guard?.wfp_enforced && modem.data_guard?.quarantine_active && !guardError)
  const condition = String(modem.condition || '').toLowerCase()
  const swRadio = String(modem.software_radio || '').toLowerCase()
  const hwRadio = String(modem.hardware_radio || '').toLowerCase()
  const simState = String(modem.sim_state || '').toLowerCase()
  const pinState = String(modem.pin_state || '').toLowerCase()
  const reg = String(modem.registration || '').toLowerCase()
  const opName = String(modem.operator_name || modem.operator_id || '').trim()
  const sigPct = modem.signal_percent !== null && modem.signal_percent !== undefined ? Number(modem.signal_percent) : null
  const bars = signalPercentToBars(sigPct)

  if (rawActive) {
    const isolationStepStatus = wfpHealthy ? 'done' : (guardError ? 'err' : 'warn')
    const isolationStepCaption = wfpHealthy ? 'WFP 隔离已核验' : (guardError ? 'WFP 隔离异常' : 'WFP 待核验')
    return {
      overallTone: wfpHealthy ? 'ok' : (guardError ? 'err' : 'warn'),
      pillLabel: wfpHealthy ? 'USB/IP 透传中' : (guardError ? 'USB/IP 透传 · WFP 异常' : 'USB/IP 透传 · WFP 待核验'),
      headline: wfpHealthy
        ? '当前调制解调器正通过 USB/IP 原始透传交由远程 Core 接管，宿主 WFP 隔离正常'
        : `当前调制解调器处于 USB/IP 原始透传，但宿主 WFP 隔离${guardError ? `核验失败 (${guardError})` : '待核验'}`,
      subline: wfpHealthy
        ? '透传期间本机不直接读写调制解调器，如需归还本机可点击「释放 USB/IP 透传」。'
        : '透传所有权与宿主 WFP 隔离为独立状态：请点击「重对账 WFP 隔离」以维持 Fail-Closed 保护。',
      signalBars: 0,
      signalPercent: null,
      operatorLabel: 'USB/IP Raw',
      wfpEnforced: wfpHealthy,
      wfpHealthy,
      guardError,
      steps: [
        { key: 'radio', label: '1. 模块识别', status: 'done', caption: '已挂载' },
        { key: 'sim', label: '2. 原始透传', status: 'done', caption: 'USB/IP 运行中' },
        { key: 'cellular', label: '3. 远端驻网', status: 'done', caption: '由 Core 托管' },
        { key: 'service', label: '4. 隔离保护', status: isolationStepStatus, caption: isolationStepCaption },
      ],
      needsAttention: !wfpHealthy,
    }
  }

  const radioOff = hwRadio === 'off' || swRadio === 'off'
  const radioReady = !radioOff && condition !== 'disabled' && condition !== 'recovering' && condition !== 'degraded'
  const pinLocked = simState === 'locked' || pinState === 'pin_required' || pinState === 'puk_required' || pinState === 'other_lock'
  const simAbsent = simState === 'absent' || simState === 'not_inserted' || simState === 'removed'
  const simReady = simState === 'ready' && !pinLocked
  const isRegistered = reg === 'home' || reg === 'roaming' || reg === 'registered'
  const isSearching = reg === 'searching'
  const isDenied = reg === 'denied'

  const regCaption = isRegistered
    ? `${reg === 'roaming' ? '漫游 · ' : ''}${opName || '已驻网'}${sigPct !== null ? ` (${sigPct}%)` : ''}`
    : isSearching
      ? '搜网中…'
      : isDenied
        ? '注册被拒绝'
        : '未驻网'

  const serviceParts = [
    modem.voice_ready ? '通话就绪' : '',
    modem.sms_ready ? '短信就绪' : (modem.sms_capable ? '短信待 AT 就绪' : ''),
    wfpHealthy ? 'WFP 已隔离' : (guardError ? 'WFP 隔离异常' : 'WFP 待核验'),
  ].filter(Boolean)

  const steps = [
    {
      key: 'radio',
      label: '1. 模块与射频',
      status: radioOff ? 'err' : (radioReady ? 'done' : 'warn'),
      caption: radioOff ? '射频关闭' : (condition === 'recovering' ? '恢复中' : condition === 'degraded' ? '模块降级' : '射频正常'),
    },
    {
      key: 'sim',
      label: '2. SIM 与解锁',
      status: simAbsent || pinLocked ? 'err' : (simReady ? 'done' : 'active'),
      caption: simAbsent ? '未插卡' : pinLocked ? (pinState === 'puk_required' ? 'PUK 已锁定' : 'PIN 已锁定') : (simReady ? 'SIM 就绪' : (simState || '检测中')),
    },
    {
      key: 'cellular',
      label: '3. 蜂窝信号驻网',
      status: !simReady ? 'pending' : isRegistered ? 'done' : isDenied ? 'err' : isSearching ? 'active' : 'warn',
      caption: !simReady ? '等待 SIM 就绪' : regCaption,
    },
    {
      key: 'service',
      label: '4. 语音/短信与隔离',
      status: isRegistered ? (wfpHealthy ? 'done' : (guardError ? 'err' : 'warn')) : 'pending',
      caption: isRegistered ? (serviceParts.join(' · ') || '已驻网') : '等待驻网完成',
    },
  ]

  let overallTone = 'ok'
  let pillLabel = '蜂窝信号已注册'
  let headline = `蜂窝网络已驻网（${opName || '运营商已识别'}），WFP 4G 数据隔离生效中`
  let subline = `信号 ${sigPct !== null ? `${sigPct}%` : '未知'} · ${serviceParts.join(' · ')}（按安全策略默认不自动启用 4G 上网数据）`
  let needsAttention = false

  if (radioOff) {
    overallTone = 'err'
    pillLabel = '射频已关闭'
    headline = '调制解调器硬件或软件射频处于关闭状态，无法搜网'
    subline = '请检查设备飞行模式或物理射频开关，开启后将自动重新搜网。'
    needsAttention = true
  } else if (simAbsent) {
    overallTone = 'idle'
    pillLabel = '调制解调器无卡'
    headline = '本机 4G 模块未检测到 SIM 卡'
    subline = '插入 SIM 卡后将自动读取并搜索蜂窝网络信号。'
    needsAttention = false
  } else if (pinLocked) {
    overallTone = 'err'
    pillLabel = pinState === 'puk_required' ? 'SIM PUK 已锁定' : 'SIM PIN 待解锁'
    headline = '调制解调器内的 SIM 卡已被锁定，需解锁后方可驻网'
    subline = '解锁后将自动完成运营商信号注册。'
    needsAttention = true
  } else if (isDenied) {
    overallTone = 'err'
    pillLabel = '蜂窝注册被拒'
    headline = '运营商拒绝了该 SIM 卡的蜂窝网络注册'
    subline = '请检查卡状态、漫游权限或本地网络制式覆盖。'
    needsAttention = true
  } else if (!isRegistered) {
    overallTone = isSearching ? 'busy' : 'warn'
    pillLabel = isSearching ? '蜂窝搜网中…' : '等待蜂窝驻网'
    headline = isSearching ? '正在搜索附近蜂窝基站并尝试注册运营商信号…' : 'SIM 已就绪，尚未注册到蜂窝网络'
    subline = `信号 ${sigPct !== null ? `${sigPct}%` : '检测中'} · 请确认天线已连接且所在位置有信号覆盖。`
    needsAttention = true
  } else if (!wfpHealthy) {
    overallTone = guardError ? 'err' : 'warn'
    pillLabel = guardError ? '已驻网 · WFP 隔离异常' : '已驻网 · WFP 待加固'
    headline = `蜂窝网络已驻网（${opName || '已连接'}），但本机 WFP 4G 隔离规则${guardError ? `核验失败 (${guardError})` : '需要重新对账'}`
    subline = '请点击右侧「重对账 WFP 隔离」以保持 Fail-Closed 隔离。'
    needsAttention = true
  }

  return {
    overallTone,
    pillLabel,
    headline,
    subline,
    signalBars: bars,
    signalPercent: sigPct,
    operatorLabel: opName || (isSearching ? '搜网中' : '—'),
    wfpEnforced: wfpHealthy,
    wfpHealthy,
    guardError,
    steps,
    needsAttention,
  }
}
