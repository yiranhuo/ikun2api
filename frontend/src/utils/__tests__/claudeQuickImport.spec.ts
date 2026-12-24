import { describe, expect, it } from 'vitest'
import {
  buildAccountCreatePayload,
  buildProxyCreatePayload,
  findMatchingProxy,
  maskSessionKey,
  parseClaudeQuickImport,
  parseProxyUrl
} from '@/utils/claudeQuickImport'

const KEY_A = 'sk-ant-sid01-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'
const KEY_B = 'sk-ant-ort01-BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB'
const KEY_C = 'sk-ant-sid01-CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC'

describe('parseProxyUrl', () => {
  it('parses scheme, credentials, host and port', () => {
    expect(parseProxyUrl('socks5://user:p%40ss@1.2.3.4:1080')).toEqual({
      protocol: 'socks5', host: '1.2.3.4', port: 1080, username: 'user', password: 'p@ss'
    })
  })
  it('normalises socks5h to socks5 and defaults ports', () => {
    expect(parseProxyUrl('socks5h://h.example.com')).toMatchObject({ protocol: 'socks5', host: 'h.example.com', port: 1080 })
    expect(parseProxyUrl('https://h.example.com')).toMatchObject({ protocol: 'https', port: 443 })
    expect(parseProxyUrl('1.2.3.4:3128')).toMatchObject({ protocol: 'http', host: '1.2.3.4', port: 3128 })
  })
  it('rejects unsupported schemes and invalid ports', () => {
    expect(parseProxyUrl('ftp://1.2.3.4:21')).toBeNull()
    expect(parseProxyUrl('http://1.2.3.4:99999')).toBeNull()
    expect(parseProxyUrl('')).toBeNull()
  })
})

describe('parseClaudeQuickImport', () => {
  it('pairs key-only lines with the following default proxy line', () => {
    const text = `${KEY_A}\n${KEY_B}\nhttp://user:pass@5.6.7.8:8080`
    const parsed = parseClaudeQuickImport(text)
    expect(parsed.entries).toHaveLength(2)
    // A proxy-only line binds to the most recent key still lacking a proxy,
    // and becomes the default for the next lines.
    expect(parsed.entries[0].proxyUrl).toBe('')
    expect(parsed.entries[1]).toMatchObject({ sessionKey: KEY_B, proxyUrl: 'http://user:pass@5.6.7.8:8080' })
    expect(parsed.warnings.some(w => w.includes('没有代理'))).toBe(true)
  })

  it('parses pipe separated lines with labels and per-line proxies', () => {
    const text = `${KEY_A} | socks5://u:p@9.9.9.9:1080 | name: 主号\n${KEY_B} | http://10.0.0.2:3128 | name: 备用`
    const parsed = parseClaudeQuickImport(text)
    expect(parsed.entries).toHaveLength(2)
    expect(parsed.entries[0]).toMatchObject({ sessionKey: KEY_A, name: '主号', proxyUrl: 'socks5://u:p@9.9.9.9:1080', type: 'oauth' })
    expect(parsed.entries[1]).toMatchObject({ sessionKey: KEY_B, name: '备用', proxyUrl: 'http://10.0.0.2:3128' })
    expect(parsed.proxyCount).toBe(2)
  })

  it('reuses the running default proxy for following key-only lines', () => {
    const text = `proxy: socks5://u:p@8.8.8.8:1080\n${KEY_A}\n${KEY_B}`
    const parsed = parseClaudeQuickImport(text)
    expect(parsed.entries.map(e => e.proxyUrl)).toEqual([
      'socks5://u:p@8.8.8.8:1080',
      'socks5://u:p@8.8.8.8:1080'
    ])
  })

  it('accepts one-line comma format with setup-token hint and full-width punctuation', () => {
    const text = `sessionKey：${KEY_A}，proxy：http://1.2.3.4:8080，setup-token`
    const parsed = parseClaudeQuickImport(text)
    expect(parsed.entries).toHaveLength(1)
    expect(parsed.entries[0]).toMatchObject({ sessionKey: KEY_A, type: 'setup-token', proxyUrl: 'http://1.2.3.4:8080' })
  })

  it('deduplicates repeated keys and ignores comments and noise', () => {
    const text = `# header\n这是说明文字 123.45.67.89:12345\n${KEY_A}\n${KEY_A}\n${KEY_C}`
    const parsed = parseClaudeQuickImport(text)
    expect(parsed.entries.map(e => e.sessionKey)).toEqual([KEY_A, KEY_C])
    expect(parsed.entries[0].proxyUrl).toBe('')
  })

  it('accepts JSON arrays with session_key/proxy/name', () => {
    const json = JSON.stringify([{ session_key: KEY_A, proxy: 'http://u:p@1.2.3.4:8080', name: 'json-a', type: 'setup-token' }, { key: KEY_B, proxy_url: 'socks5://2.3.4.5:1080' }])
    const parsed = parseClaudeQuickImport(json)
    expect(parsed.entries).toHaveLength(2)
    expect(parsed.entries[0]).toMatchObject({ sessionKey: KEY_A, name: 'json-a', type: 'setup-token' })
    expect(parsed.entries[1]).toMatchObject({ sessionKey: KEY_B, proxyUrl: 'socks5://2.3.4.5:1080', type: 'oauth' })
  })

  it('returns no entries for plain prose and empty input', () => {
    expect(parseClaudeQuickImport('').entries).toEqual([])
    expect(parseClaudeQuickImport('hello world, no keys here').entries).toEqual([])
  })

  it('masks keys without revealing the body', () => {
    const masked = maskSessionKey(KEY_A)
    expect(masked).not.toBe(KEY_A)
    expect(masked.length).toBeLessThan(30)
    expect(masked.endsWith(KEY_A.slice(-4))).toBe(true)
  })

  it('builds proxy create payload and matches an existing proxy', () => {
    const parsed = parseProxyUrl('socks5://u:p@1.2.3.4:1080')!
    expect(buildProxyCreatePayload(parsed)).toEqual({
      name: 'quick-socks5-u@1.2.3.4-1080', protocol: 'socks5', host: '1.2.3.4', port: 1080, username: 'u', password: 'p'
    })
    const existing = [{ id: 7, protocol: 'SOCKS5', host: '1.2.3.4', port: 1080, username: 'u' }, { id: 8, protocol: 'http', host: '1.2.3.4', port: 1080, username: 'u' }]
    expect(findMatchingProxy(existing, parsed)?.id).toBe(7)
    expect(findMatchingProxy([existing[1]], parsed)).toBeUndefined()
  })

  it('builds account create payload with token fields and options', () => {
    const entry = { line: 1, sessionKey: KEY_A, proxyUrl: 'http://1.2.3.4:8080', name: '', type: 'oauth' as const }
    const token = { access_token: 'tok', org_uuid: 'org', account_uuid: 'acc', email_address: 'a@b.com' }
    const payload = buildAccountCreatePayload(entry, token, 9, { type: 'oauth', groupIds: [2], concurrency: 3, priority: 5, tlsFingerprint: true }, 'Claude 1/1')
    expect(payload).toEqual({
      name: 'a@b.com',
      platform: 'anthropic',
      type: 'oauth',
      credentials: token,
      extra: { org_uuid: 'org', account_uuid: 'acc', email_address: 'a@b.com', enable_tls_fingerprint: true },
      proxy_id: 9,
      concurrency: 3,
      priority: 5,
      group_ids: [2]
    })
  })
})
