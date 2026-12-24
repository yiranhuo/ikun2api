/**
 * Lenient parser for "messy" Claude (Anthropic) subscription account material.
 *
 * Accepts pasted text where session keys, proxy URLs and labels may appear in
 * almost any layout — one per line, pipe/comma separated, prefixed with keys
 * such as `sessionKey=` or `proxy:`, mixed with cookie strings, comments etc.
 *
 * Example inputs it understands:
 *
 *   sk-ant-sid01-AAAA...BBBB
 *   http://user:pass@1.2.3.4:8080
 *
 *   key1 | socks5://u:p@host:1080 | name: 主号
 *   key2 = sk-ant-sid01-CCCC..., proxy = 1.2.3.4:3128, user:pass@host2:8080
 *
 *   proxy: socks5://u:p@host:1080
 *   sk-ant-sid01-AAAA...BBBB   邮箱 a@b.com
 *   sk-ant-sid01-CCCC...DDDD
 *
 * Rules: a line carrying both a key and a proxy forms a self-contained pair
 * and also becomes the default proxy for following key-only lines; a line
 * carrying only a proxy becomes the default for following lines.
 */

import type { CreateAccountRequest, ProxyProtocol } from '@/types'

export interface ClaudeImportEntry {
  /** 1-based line number where the session key was found (for error reporting). */
  line: number
  sessionKey: string
  /** Normalised proxy URL (empty when none was found). */
  proxyUrl: string
  name?: string
  email?: string
  type: 'oauth' | 'setup-token'
}

export interface ParsedClaudeImport {
  entries: ClaudeImportEntry[]
  warnings: string[]
  keyCount: number
  proxyCount: number
}

export interface ParsedProxyUrl {
  protocol: ProxyProtocol
  host: string
  port: number
  username: string
  password: string
}

export interface QuickImportTarget {
  id: number
  protocol?: string | null
  host?: string | null
  port?: number | null
  username?: string | null
}

export interface QuickImportTokenInfo {
  access_token?: string
  org_uuid?: string
  account_uuid?: string
  email_address?: string
  [key: string]: unknown
}

export interface QuickImportOptions {
  type: 'oauth' | 'setup-token'
  groupIds: number[]
  concurrency: number
  priority: number
  tlsFingerprint: boolean
}

/** A session key as issued by claude.ai (`sk-ant-sid01-…`, `sk-ant-ort01-…`, bare `sk-ant-…`). */
const SESSION_KEY_RE = /sk-ant-[A-Za-z0-9_-]{16,}/g
/** Scheme-qualified proxy URL (http/https/socks5/socks5h). */
const PROXY_URL_RE = /\b((?:https?|socks5h?):\/\/[^\s,;|]+)/gi
/** Bare [user:pass@]host:port candidates. */
const BARE_PROXY_RE = /(?:([A-Za-z0-9_.\-%!~*'()]+):([^\s@,;|]+)@)?((?:\d{1,3}\.){3}\d{1,3}|(?:[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?\.)+[A-Za-z]{2,}):(\d{2,5})\b/g

/** Ports commonly used by proxy clients — a bare host:port with one of these is accepted even for public hosts. */
const KNOWN_PROXY_PORTS = [80, 443, 1080, 1081, 3128, 7890, 7891, 8080, 8888, 10808, 10809, 20171, 20172]

function normaliseText(raw: string): string {
  return (raw || '')
    .replace(/\r\n?/g, '\n')
    .replace(/[\u200B-\u200D\uFEFF]/g, '')
    .replace(/\u00A0/g, ' ')
    // full-width punctuation commonly typed by Chinese IMEs
    .replace(/：/g, ':')
    .replace(/，/g, ',')
    .replace(/；/g, ';')
    .replace(/｜/g, '|')
    .replace(/＝/g, '=')
    .replace(/（/g, '(')
    .replace(/）/g, ')')
    .replace(/[“”]/g, '"')
    .replace(/[‘’]/g, "'")
}

/** Parse a proxy URL (scheme optional → defaults to http) into ikun2api proxy fields. */
export function parseProxyUrl(raw: string): ParsedProxyUrl | null {
  let text = (raw || '').trim()
  if (!text) return null
  if (!text.includes('://')) text = 'http://' + text
  let url: URL
  try {
    url = new URL(text)
  } catch {
    return null
  }
  const scheme = url.protocol.replace(/:$/, '').toLowerCase()
  if (!['http', 'https', 'socks5', 'socks5h'].includes(scheme)) return null
  const host = url.hostname
  if (!host) return null
  const port = url.port ? Number(url.port) : scheme === 'https' ? 443 : scheme.startsWith('socks') ? 1080 : 80
  if (!Number.isInteger(port) || port < 1 || port > 65535) return null
  const decode = (value: string) => {
    try {
      return decodeURIComponent(value)
    } catch {
      return value
    }
  }
  return {
    protocol: (scheme === 'socks5h' ? 'socks5' : scheme) as ProxyProtocol,
    host,
    port,
    username: url.username ? decode(url.username) : '',
    password: url.password ? decode(url.password) : ''
  }
}

function isPrivateHost(host: string): boolean {
  if (/^(?:10|127)\./.test(host)) return true
  if (/^192\.168\./.test(host)) return true
  if (/^172\.(?:1[6-9]|2\d|3[01])\./.test(host)) return true
  return host === 'localhost'
}

/** Find a proxy URL (scheme-qualified first, then bare host:port) in a line. */
function findProxyInLine(line: string): { url: string; start: number; end: number } | null {
  PROXY_URL_RE.lastIndex = 0
  const schemeMatch = PROXY_URL_RE.exec(line)
  if (schemeMatch) {
    const cleaned = schemeMatch[1].trim().replace(/[)"'>,.;]+$/g, '')
    const parsed = parseProxyUrl(cleaned)
    if (parsed) {
      return { url: cleaned, start: schemeMatch.index, end: schemeMatch.index + schemeMatch[0].length }
    }
  }
  BARE_PROXY_RE.lastIndex = 0
  let m: RegExpExecArray | null
  while ((m = BARE_PROXY_RE.exec(line)) !== null) {
    const host = m[3]
    const port = Number(m[4])
    if (!Number.isInteger(port) || port < 1 || port > 65535) continue
    const hasCred = Boolean(m[1])
    const knownPort = KNOWN_PROXY_PORTS.includes(port)
    // Require a private host, explicit credentials, or a commonly used proxy port.
    if (!isPrivateHost(host) && !hasCred && !knownPort) continue
    // Skip spans that sit inside an already-parsed scheme URL.
    if (schemeMatch && m.index >= schemeMatch.index && m.index < schemeMatch.index + schemeMatch[0].length) continue
    // Skip matches immediately preceded by a word character or '@' that is part of a larger token (e.g. "x1.2.3.4:80").
    const before = m.index > 0 ? line[m.index - 1] : ''
    if (before && /[A-Za-z0-9_.\-]/.test(before) && !hasCred) continue
    return { url: `http://${hasCred ? `${m[1]}:${m[2]}@` : ''}${host}:${port}`, start: m.index, end: m.index + m[0].length }
  }
  return null
}

function findNameInLine(line: string): { value?: string; email?: string } {
  const result: { value?: string; email?: string } = {}
  const namePatterns = [
    /(?:name|名称|名字|备注|account[_\s-]?name)\s*[:=]\s*["']?([^|,;]+)["']?/i
  ]
  for (const re of namePatterns) {
    const m = re.exec(line)
    if (m && m[1]) {
      result.value = m[1].trim()
      break
    }
  }
  const emailMatch = /([A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,})/.exec(line)
  if (emailMatch) result.email = emailMatch[1]
  if (!result.value && result.email) result.value = result.email
  return result
}

/** Normalise a found session key (strip trailing separators). */
function cleanSessionKey(raw: string): string {
  return raw.replace(/[-_]+$/, '')
}

/** Parse arbitrary pasted text into import entries. */
function parseJsonEntries(text: string, defaultType: 'oauth' | 'setup-token'): ClaudeImportEntry[] | null {
  const trimmed = text.trim()
  if (!trimmed.startsWith('[') && !trimmed.startsWith('{')) return null
  let parsed: unknown
  try {
    parsed = JSON.parse(trimmed)
  } catch {
    return null
  }
  const list = Array.isArray(parsed) ? parsed : [parsed]
  const entries: ClaudeImportEntry[] = []
  for (const item of list) {
    if (!item || typeof item !== 'object') continue
    const obj = item as Record<string, unknown>
    const key = String(obj.session_key ?? obj.sessionKey ?? obj.key ?? obj.code ?? '').trim()
    if (!/^sk-ant-[A-Za-z0-9_-]{24,}$/.test(key)) continue
    const proxyRaw = String(obj.proxy ?? obj.proxy_url ?? obj.proxyUrl ?? '').trim()
    const proxyParsed = proxyRaw ? parseProxyUrl(proxyRaw) : null
    const typeRaw = String(obj.type ?? '').trim().toLowerCase()
    entries.push({
      line: entries.length + 1,
      sessionKey: key,
      proxyUrl: proxyParsed
        ? `${proxyParsed.protocol}://${proxyParsed.username ? `${encodeURIComponent(proxyParsed.username)}${proxyParsed.password ? `:${encodeURIComponent(proxyParsed.password)}` : ''}@` : ''}${proxyParsed.host}:${proxyParsed.port}`
        : '',
      name: obj.name ? String(obj.name) : undefined,
      email: obj.email ? String(obj.email) : undefined,
      type: typeRaw === 'setup-token' || typeRaw === 'setup_token' ? 'setup-token' : typeRaw === 'oauth' ? 'oauth' : defaultType
    })
  }
  return entries
}

export function parseClaudeQuickImport(raw: string, defaultType: 'oauth' | 'setup-token' = 'oauth'): ParsedClaudeImport {
  const text = normaliseText(raw)
  const jsonEntries = parseJsonEntries(text, defaultType)
  if (jsonEntries) {
    const warnings = jsonEntries.filter(e => !e.proxyUrl).map(e => `第 ${e.line} 条: 找到会话密钥但没有代理 URL，已跳过。`)
    return { entries: jsonEntries, warnings, keyCount: jsonEntries.length, proxyCount: jsonEntries.filter(e => e.proxyUrl).length }
  }
  const lines = text.split('\n')
  const entries: ClaudeImportEntry[] = []
  const warnings: string[] = []
  let currentProxy = ''
  let proxyCount = 0
  let keyCount = 0

  for (let i = 0; i < lines.length; i++) {
    let line = lines[i].trim()
    if (!line) continue
    if (/^(?:#|\/\/)/.test(line)) continue

    // Proxy on this line?
    let proxyOnLine = ''
    const proxyHit = findProxyInLine(line)
    if (proxyHit) {
      proxyOnLine = proxyHit.url
      proxyCount++
      // Remove the matched span so its port/username cannot be confused with labels.
      line = line.slice(0, proxyHit.start) + ' ' + line.slice(proxyHit.end)
    }
    if (proxyOnLine) {
      currentProxy = proxyOnLine
      // A proxy-only line pairs with the most recent key that still lacks one.
      if (!/sk-ant-[A-Za-z0-9_-]{16,}/.test(line)) {
        const lastKeyEntry = [...entries].reverse().find(e => !e.proxyUrl)
        if (lastKeyEntry) lastKeyEntry.proxyUrl = proxyOnLine
      }
    }

    // Session keys on this line?
    SESSION_KEY_RE.lastIndex = 0
    const keys: string[] = []
    let km: RegExpExecArray | null
    while ((km = SESSION_KEY_RE.exec(line)) !== null) {
      const key = cleanSessionKey(km[0])
      if (key.length >= 24 && !keys.includes(key)) keys.push(key)
    }
    if (!keys.length) continue
    keyCount += keys.length

    // Explicit type on the line (e.g. "setup-token").
    let lineType: 'oauth' | 'setup-token' | undefined
    if (/setup[-_ ]?token/i.test(lines[i])) lineType = 'setup-token'
    else if (/\boauth\b/i.test(lines[i]) && !/setup/i.test(lines[i])) lineType = 'oauth'

    const labels = findNameInLine(line.replace(SESSION_KEY_RE, ' '))

    for (const key of keys) {
      entries.push({
        line: i + 1,
        sessionKey: key,
        proxyUrl: proxyOnLine || currentProxy,
        name: labels.value,
        email: labels.email,
        type: lineType || defaultType
      })
    }
  }

  // Deduplicate identical keys (keep first occurrence).
  const seen = new Set<string>()
  const deduped: ClaudeImportEntry[] = []
  for (const entry of entries) {
    if (seen.has(entry.sessionKey)) continue
    seen.add(entry.sessionKey)
    deduped.push(entry)
  }
  for (const entry of deduped) {
    if (!entry.proxyUrl) {
      warnings.push(`第 ${entry.line} 行: 找到会话密钥但没有代理 URL，已跳过。`)
    }
  }
  return { entries: deduped, warnings, keyCount, proxyCount }
}

/** Mask a session key for display. */
export function maskSessionKey(key: string): string {
  if (key.length <= 18) return key.slice(0, 4) + '…' + key.slice(-4)
  return `${key.slice(0, 15)}…${key.slice(-4)}`
}

/** Build the CreateProxyRequest payload for a parsed proxy URL. */
export function buildProxyCreatePayload(proxy: ParsedProxyUrl) {
  const credentialPart = proxy.username ? `${proxy.username}@` : ''
  return {
    name: `quick-${proxy.protocol}-${credentialPart}${proxy.host}-${proxy.port}`,
    protocol: proxy.protocol,
    host: proxy.host,
    port: proxy.port,
    username: proxy.username,
    password: proxy.password
  }
}

/** Find an existing proxy that matches protocol/host/port/username. */
export function findMatchingProxy<T extends QuickImportTarget>(proxies: T[], parsed: ParsedProxyUrl): T | undefined {
  return proxies.find(p =>
    String(p.protocol || '').toLowerCase() === parsed.protocol
    && String(p.host || '').toLowerCase() === parsed.host.toLowerCase()
    && Number(p.port || 0) === parsed.port
    && String(p.username || '') === parsed.username
  )
}

/** Build the CreateAccountRequest for a finished token exchange. */
export function buildAccountCreatePayload(
  entry: ClaudeImportEntry,
  tokenInfo: QuickImportTokenInfo,
  proxyId: number | null,
  options: QuickImportOptions,
  fallbackName: string
): CreateAccountRequest {
  const name = (entry.name || tokenInfo.email_address || fallbackName || 'Claude').trim()
  const extra: Record<string, unknown> = {}
  if (tokenInfo.org_uuid) extra.org_uuid = tokenInfo.org_uuid
  if (tokenInfo.account_uuid) extra.account_uuid = tokenInfo.account_uuid
  if (tokenInfo.email_address) extra.email_address = tokenInfo.email_address
  extra.enable_tls_fingerprint = options.tlsFingerprint
  const credentials: Record<string, unknown> = { ...tokenInfo }
  return {
    name,
    platform: 'anthropic',
    type: entry.type || options.type,
    credentials,
    extra,
    proxy_id: proxyId,
    concurrency: options.concurrency,
    priority: options.priority,
    group_ids: options.groupIds
  }
}
