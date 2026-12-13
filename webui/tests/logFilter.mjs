import assert from 'node:assert/strict'
import { createServer } from 'vite'
import { defaultRoot } from '../scripts/source-graph.mjs'

globalThis.window = { location: { pathname: '/' } }
globalThis.localStorage = { getItem: () => 'zh', setItem() {} }
const server = await createServer({ root: defaultRoot, logLevel: 'silent', server: { middlewareMode: true, hmr: false }, appType: 'custom' })
try {
  const mod = await server.ssrLoadModule('/src/mdd/views/Logs.jsx')
  assert.equal(typeof mod.filterDiagnosticLines, 'function', 'Logs.jsx must export filterDiagnosticLines')

  const sample = [
    '\x1b[32mINFO\x1b[0m[001] 127.0.0.1 "GET /v1/system/status HTTP/1.1" 200 123',
    '\x1b[33mWARN\x1b[0m[002] ePDG retry backoff 5s for line-1',
    '\x1b[31mERROR\x1b[0m[003] sip registration timeout on P-CSCF',
    '2026-12-13T10:00:00Z DEBUG [core] GET /v1/diagnostics 200 2ms',
    '2026-12-13T10:00:01Z INFO ims tunnel ready',
  ].join('\n')

  const noHttp = mod.filterDiagnosticLines(sample, { level: 'all', keyword: '', hideHttpAccess: true })
  assert.equal(noHttp.split('\n').length, 3)
  assert.equal(noHttp.includes('/v1/system/status'), false)
  assert.equal(noHttp.includes('/v1/diagnostics'), false)

  const onlyErrors = mod.filterDiagnosticLines(sample, { level: 'error', keyword: '', hideHttpAccess: true })
  assert.equal(onlyErrors.split('\n').length, 1)
  assert.ok(onlyErrors.includes('sip registration timeout'))

  const keywordMatch = mod.filterDiagnosticLines(sample, { level: 'all', keyword: 'ePDG', hideHttpAccess: true })
  assert.equal(keywordMatch.split('\n').length, 1)
  assert.ok(keywordMatch.includes('ePDG retry backoff'))
} finally {
  await server.close()
}
console.log('Diagnostic log filtering tests passed')
