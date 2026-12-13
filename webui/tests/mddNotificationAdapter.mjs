import assert from 'node:assert/strict'
globalThis.window = { location: { pathname: '/' } }
const { notificationSettingsView, notificationSettingsPatch } = await import('../src/mdd/notificationAdapter.js')

const source = { revision:7,timezone:'Asia/Shanghai',supported_events:['incoming_sms','incoming_call'],
  webhook:{enabled:false,events:{incoming_sms:true},url:{configured:true},headers:{configured:true},payload_template:{configured:false}},
  telegram:{enabled:true,events:{incoming_sms:true,incoming_call:true},proxy_mode:'country',proxy_country:'gb',bot_token:{configured:true},chat_id:{configured:true},proxy_url:{configured:false}},
  pushplus:{enabled:false,events:{incoming_sms:true},token:{configured:false},topic:{configured:false}},
}
const draft = notificationSettingsView(source,{gb:{enabled:true}})
const explained=notificationSettingsView({...source,unsupported_reasons:{number_changed:'no_authoritative_ims_number_source'}})
assert.equal(explained.__unsupported_reasons.number_changed,'no_authoritative_ims_number_source')
assert.equal(Object.hasOwn(notificationSettingsPatch(explained),'__unsupported_reasons'),false)
assert.equal(draft.telegram.bot_token,'')
assert.equal(draft.telegram.__configured.bot_token,true)
assert.equal(draft.telegram.__configured.chat_id,true)
const unchanged = notificationSettingsPatch(draft)
assert.equal(unchanged.expected_revision,7)
assert.equal(Object.hasOwn(unchanged.telegram,'bot_token'),false)
assert.equal(Object.hasOwn(unchanged.telegram,'chat_id'),false)
assert.equal(Object.hasOwn(unchanged.webhook,'headers_json'),false)
draft.telegram.bot_token='replacement-fixture'
assert.equal(notificationSettingsPatch(draft).telegram.bot_token,'replacement-fixture')
draft.telegram.__clear.chat_id=true
assert.equal(notificationSettingsPatch(draft).telegram.chat_id,'')
assert.equal(source.telegram.bot_token.configured,true)
const custom = notificationSettingsView(source)
assert.equal(Object.hasOwn(notificationSettingsPatch(custom).webhook,'payload_template'),false)
custom.webhook.__clear.headers_json=true
assert.equal(notificationSettingsPatch(custom).webhook.headers_json,'')
custom.webhook.payload_template='{"text":"fixture"}'
assert.equal(notificationSettingsPatch(custom).webhook.payload_template,'{"text":"fixture"}')
assert.equal(Object.hasOwn(notificationSettingsPatch(custom).webhook,'verify_tls'),false)
const {api:go} = await import('../src/api.js')
const {notificationAPI} = await import('../src/mdd/notificationAdapter.js')
go.notificationConfig=async () => source
go.egressConfig=async () => {throw new Error('egress unavailable')}
const preserved=await notificationAPI.notificationSettings()
assert.equal(preserved.telegram.__configured.bot_token,true)
assert.equal(preserved.telegram.proxy_country,'gb')
assert.equal(preserved.__egress_error,'egress unavailable')
const recoveryView=notificationSettingsView({...source,supported_events:[...source.supported_events,'line_unrecoverable'],telegram:{...source.telegram,events:{...source.telegram.events,line_unrecoverable:false}}})
assert.equal(notificationSettingsPatch(recoveryView).telegram.events.line_unrecoverable,false)
recoveryView.telegram.events.line_unrecoverable=true
assert.equal(notificationSettingsPatch(recoveryView).telegram.events.line_unrecoverable,true)
assert.equal(Object.hasOwn(notificationSettingsPatch(recoveryView).telegram,'bot_token'),false)

const fullSource = {
  ...source,
  telegram: { ...source.telegram, proxy_mode: 'library', proxy_profile_id: 'node-hk' },
  feishu: { enabled: true, events: { incoming_sms: true }, url: { configured: true }, secret: { configured: false }, line_ids: ['line-1', 'line-2'] },
  wecom: { enabled: true, events: { incoming_call: true }, url: { configured: true } },
  bark: { enabled: true, events: { host_alert: true }, url: { configured: true }, group: 'mdd', icon: 'https://example.com/i.png', level: 'timeSensitive' },
  templates: { incoming_sms: { title: 'SMS {{sender}}', content: '{{content}}' } },
}
const fullDraft = notificationSettingsView(fullSource, { gb: { enabled: true } }, { 'node-hk': { name: 'HK Node', type: 'node' } })
assert.equal(fullDraft.telegram.proxy_mode, 'library')
assert.equal(fullDraft.telegram.proxy_profile_id, 'node-hk')
assert.equal(fullDraft.feishu.__configured.url, true)
assert.deepEqual(fullDraft.feishu.line_ids, ['line-1', 'line-2'])
assert.equal(fullDraft.bark.group, 'mdd')
assert.equal(fullDraft.bark.level, 'timeSensitive')
assert.equal(fullDraft.templates.incoming_sms.title, 'SMS {{sender}}')
fullDraft.feishu.secret = 'hmac-secret'
fullDraft.wecom.__clear.url = true
const fullPatch = notificationSettingsPatch(fullDraft)
assert.equal(fullPatch.telegram.proxy_profile_id, 'node-hk')
assert.equal(Object.hasOwn(fullPatch.feishu, 'url'), false)
assert.equal(fullPatch.feishu.secret, 'hmac-secret')
assert.deepEqual(fullPatch.feishu.line_ids, ['line-1', 'line-2'])
assert.equal(fullPatch.wecom.url, '')
assert.equal(fullPatch.bark.group, 'mdd')
assert.equal(fullPatch.templates.incoming_sms.title, 'SMS {{sender}}')
fullDraft.templates.incoming_sms = { title: '', content: '' }
const clearedPatch = notificationSettingsPatch(fullDraft)
assert.deepEqual(clearedPatch.templates, {}, 'clearing all custom templates must emit empty templates object so server clears old templates')
fullDraft.feishu.line_ids = 'line-1, '
assert.deepEqual(notificationSettingsPatch(fullDraft).feishu.line_ids, ['line-1'])
assert.equal(typeof notificationAPI.testFeishu, 'function')
assert.equal(typeof notificationAPI.testWeCom, 'function')
assert.equal(typeof notificationAPI.testBark, 'function')
console.log('Customized MDD notification credential-preservation adapter contracts passed')
