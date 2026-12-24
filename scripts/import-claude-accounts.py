#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""One-click import of Anthropic (Claude) subscription accounts into ikun2api.

Given a Claude session key (sk-ant-sid01-... / sessionKey from claude.ai cookie)
and a proxy URL, this script does the full flow the admin UI does by hand:

  1. ensure the proxy exists      POST /api/v1/admin/proxies   (or reuse by protocol/host/port/username)
  2. exchange the session key     POST /api/v1/admin/accounts/cookie-auth
                                     (or /setup-token-cookie-auth for --type setup-token)
  3. create the account           POST /api/v1/admin/accounts   (platform=anthropic,
                                     type=oauth|setup-token, credentials=<TokenInfo>, extra=<org/email>,
                                     proxy_id=<proxy>, group_ids=<...>)
  4. verify (default on)          GET  /api/v1/admin/accounts/:id  -> proxy/platform/type/status check

Stdlib only (Python 3.8+). Never prints the session key or the exchanged tokens.

Input file (--input), either plain lines:

    SESSION_KEY
    SESSION_KEY|PROXY_URL
    SESSION_KEY|PROXY_URL|ACCOUNT_NAME
    SESSION_KEY|PROXY_URL|ACCOUNT_NAME|GROUP_IDS(comma) | 3 (type: oauth|setup-token)

or a JSON array of objects:

    [{"session_key": "...", "proxy": "http://user:pass@1.2.3.4:8080",
      "name": "Claude-1", "group_ids": [2], "type": "oauth"}]

PROXY_URL scheme selects the ikun2api proxy protocol: http, https, socks5, socks5h.
Credentials in the URL (user:pass) are sent to ikun2api once and never echoed.

Examples:
  # single account, proxy on the command line
  python3 scripts/import-claude-accounts.py \
      --gateway http://127.0.0.1:8080 --email admin@example.com --password '***' \
      --key 'sk-ant-sid01-...' --proxy 'socks5://user:pass@203.0.113.10:1080' \
      --name 'Claude-1' --group-id 2

  # batch from a file (secrets stay in the file, not in argv)
  python3 scripts/import-claude-accounts.py \
      --gateway http://127.0.0.1:8080 --email admin@example.com --password '***' \
      --input accounts.txt --group-id 2 --tls-fingerprint

  # use a pre-issued admin token instead of email/password
  IKUN2API_TOKEN='...' python3 scripts/import-claude-accounts.py --gateway ... --input accounts.txt

Environment fallbacks: IKUN2API_GATEWAY, IKUN2API_EMAIL, IKUN2API_PASSWORD, IKUN2API_TOKEN.
Exit code: 0 when every entry succeeded, 1 otherwise.
"""

import argparse
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request
import uuid

TIMEOUT = 120


# ----------------------------------------------------------------------------- http

class ApiError(Exception):
    def __init__(self, status, message, body=None):
        super().__init__("HTTP %s: %s" % (status, message))
        self.status = status
        self.message = message
        self.body = body


class Client:
    def __init__(self, gateway, token=None):
        self.base = gateway.rstrip("/")
        self.token = token
        self.last_response_headers = {}

    def _opener(self):
        # Respect an explicit egress proxy for the admin API itself if set (HTTPS_PROXY etc).
        return urllib.request.build_opener(urllib.request.ProxyHandler())

    def call(self, method, path, payload=None, auth=True, idem=False):
        url = self.base + path
        data = None
        headers = {"Accept": "application/json"}
        if payload is not None:
            data = json.dumps(payload).encode("utf-8")
            headers["Content-Type"] = "application/json"
        if auth and self.token:
            headers["Authorization"] = "Bearer " + self.token
        if idem:
            headers["Idempotency-Key"] = "import-claude-" + str(uuid.uuid4())
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with self._opener().open(req, timeout=TIMEOUT) as resp:
                raw = resp.read()
                self.last_response_headers = dict(resp.headers.items())
                status = resp.status
        except urllib.error.HTTPError as e:
            raw = e.read()
            status = e.code
        text = raw.decode("utf-8", "replace")
        parsed = None
        if text:
            try:
                parsed = json.loads(text)
            except ValueError:
                parsed = None
        if status >= 400:
            msg = text[:300]
            if isinstance(parsed, dict):
                msg = parsed.get("message") or parsed.get("detail") or msg
                err = parsed.get("error")
                if isinstance(err, dict) and err.get("message"):
                    msg = err["message"]
            raise ApiError(status, msg, parsed)
        return parsed if parsed is not None else {"raw": text}

    def data(self, method, path, payload=None, idem=False):
        body = self.call(method, path, payload, idem=idem)
        if isinstance(body, dict) and "data" in body:
            return body["data"]
        return body


def login(client, email, password):
    data = client.data("POST", "/api/v1/auth/login", {"email": email, "password": password})
    token = data.get("access_token") if isinstance(data, dict) else None
    if not token:
        raise ApiError(0, "login response carries no access_token")
    client.token = token


# ----------------------------------------------------------------------------- parsing

def parse_proxy_url(raw):
    """http://user:pass@host:port -> {protocol, host, port, username, password}."""
    raw = (raw or "").strip()
    if not raw:
        raise ValueError("empty proxy url")
    if "://" not in raw:
        raw = "http://" + raw
    u = urllib.parse.urlsplit(raw)
    proto = u.scheme.lower()
    if proto not in ("http", "https", "socks5", "socks5h"):
        raise ValueError("unsupported proxy scheme: %s" % proto)
    host = u.hostname
    if not host:
        raise ValueError("proxy url has no host")
    try:
        port = u.port
    except ValueError:
        raise ValueError("proxy url has an invalid port")
    if not port:
        port = 443 if proto == "https" else 1080 if proto.startswith("socks") else 80
    if not (1 <= port <= 65535):
        raise ValueError("proxy port out of range")
    username = urllib.parse.unquote(u.username) if u.username else ""
    password = urllib.parse.unquote(u.password) if u.password else ""
    return {"protocol": "socks5" if proto == "socks5h" else proto,
            "host": host, "port": port, "username": username, "password": password}


def parse_group_ids(value):
    if value is None:
        return []
    if isinstance(value, (list, tuple)):
        return [int(x) for x in value]
    out = []
    for part in str(value).replace(" ", ",").split(","):
        if part.strip():
            out.append(int(part.strip()))
    return out


def load_entries(args):
    entries = []
    if args.key:
        entries.append({"session_key": args.key, "proxy": args.proxy, "name": args.name,
                        "group_ids": parse_group_ids(args.group_id), "type": args.type})
    if args.input:
        with open(args.input, "r", encoding="utf-8") as fh:
            text = fh.read().strip()
        if not text:
            raise ValueError("input file is empty")
        if text[0] in "[{":
            obj = json.loads(text)
            if isinstance(obj, dict):
                obj = [obj]
            for i, item in enumerate(obj):
                if not isinstance(item, dict):
                    raise ValueError("input JSON entry #%d is not an object" % (i + 1))
                entries.append({
                    "session_key": item.get("session_key") or item.get("sessionKey") or item.get("key") or "",
                    "proxy": item.get("proxy") or item.get("proxy_url") or args.proxy,
                    "name": item.get("name") or args.name,
                    "group_ids": parse_group_ids(item.get("group_ids", args.group_id)),
                    "type": item.get("type") or args.type,
                })
        else:
            for lineno, line in enumerate(text.splitlines(), 1):
                line = line.strip()
                if not line or line.startswith("#"):
                    continue
                parts = [p.strip() for p in line.split("|")]
                parts += [""] * (5 - len(parts))
                sk, proxy, name, gids, typ = parts[:5]
                entries.append({
                    "session_key": sk,
                    "proxy": proxy or args.proxy,
                    "name": name or args.name,
                    "group_ids": parse_group_ids(gids) if gids else parse_group_ids(args.group_id),
                    "type": typ or args.type,
                })
    return entries


# ----------------------------------------------------------------------------- flow

def find_proxy(client, spec):
    """Reuse an existing proxy with the same protocol/host/port/username; else None."""
    all_proxies = client.data("GET", "/api/v1/admin/proxies/all?with_count=true")
    if not isinstance(all_proxies, list):
        all_proxies = (all_proxies or {}).get("items") or (all_proxies or {}).get("proxies") or []
    for p in all_proxies:
        if (str(p.get("protocol", "")).lower() == spec["protocol"]
                and str(p.get("host", "")).lower() == spec["host"].lower()
                and int(p.get("port", 0) or 0) == spec["port"]
                and str(p.get("username", "") or "") == spec["username"]):
            return p
    return None


def ensure_proxy(client, raw_url, name_hint, dry_run, log):
    spec = parse_proxy_url(raw_url)
    existing = find_proxy(client, spec)
    if existing:
        log("  proxy: reuse #%s %s://%s:%s" % (existing.get("id"), spec["protocol"], spec["host"], spec["port"]))
        return int(existing["id"])
    if dry_run:
        log("  proxy: would create %s://%s:%s (user=%s)" % (spec["protocol"], spec["host"], spec["port"], spec["username"] or "-"))
        return -1
    name = name_hint or ("auto-%s-%s-%s" % (spec["protocol"], spec["host"], spec["port"]))
    payload = {
        "name": name,
        "protocol": spec["protocol"],
        "host": spec["host"],
        "port": spec["port"],
        "username": spec["username"],
        "password": spec["password"],
    }
    created = client.data("POST", "/api/v1/admin/proxies", payload, idem=True)
    pid = int(created["id"])
    log("  proxy: created #%d %s://%s:%s" % (pid, spec["protocol"], spec["host"], spec["port"]))
    return pid


def exchange_session_key(client, session_key, proxy_id, acc_type):
    endpoint = "/api/v1/admin/accounts/cookie-auth" if acc_type == "oauth" else "/api/v1/admin/accounts/setup-token-cookie-auth"
    payload = {"session_id": "", "code": session_key}
    if proxy_id and proxy_id > 0:
        payload["proxy_id"] = proxy_id
    token_info = client.data("POST", endpoint, payload)
    if not isinstance(token_info, dict) or not token_info.get("access_token"):
        raise ApiError(0, "cookie-auth returned no access_token")
    return token_info


def build_account_payload(args, entry, token_info, proxy_id):
    acc_type = entry.get("type") or "oauth"
    name = entry.get("name") or token_info.get("email_address") or "Claude"
    credentials = dict(token_info)
    extra = {}
    for k in ("org_uuid", "account_uuid", "email_address"):
        if token_info.get(k):
            extra[k] = token_info[k]
    if args.tls_fingerprint:
        extra["enable_tls_fingerprint"] = True
    if args.custom_base_url:
        extra["custom_base_url_enabled"] = True
        extra["custom_base_url"] = args.custom_base_url.strip()
    payload = {
        "name": name,
        "platform": "anthropic",
        "type": acc_type,
        "credentials": credentials,
        "extra": extra,
        "proxy_id": proxy_id,
        "concurrency": args.concurrency,
        "priority": args.priority,
        "group_ids": entry.get("group_ids") or [],
    }
    if args.rate_multiplier is not None:
        payload["rate_multiplier"] = args.rate_multiplier
    if args.load_factor is not None:
        payload["load_factor"] = args.load_factor
    if args.notes:
        payload["notes"] = args.notes
    return payload


def verify_account(client, account_id, proxy_id, acc_type):
    acc = client.data("GET", "/api/v1/admin/accounts/%s" % account_id)
    problems = []
    if acc.get("platform") != "anthropic":
        problems.append("platform=%r" % acc.get("platform"))
    if acc.get("type") != acc_type:
        problems.append("type=%r" % acc.get("type"))
    if proxy_id > 0 and acc.get("proxy_id") != proxy_id:
        problems.append("proxy_id=%r want %r" % (acc.get("proxy_id"), proxy_id))
    status = acc.get("status")
    if status and status not in ("active", "enabled", ""):
        problems.append("status=%r" % status)
    return acc, problems


def main(argv=None):
    ap = argparse.ArgumentParser(description="One-click import of Anthropic OAuth/setup-token accounts into ikun2api")
    ap.add_argument("--gateway", default=os.environ.get("IKUN2API_GATEWAY", "http://127.0.0.1:8080"),
                    help="gateway base URL (default env IKUN2API_GATEWAY or http://127.0.0.1:8080)")
    ap.add_argument("--email", default=os.environ.get("IKUN2API_EMAIL", ""), help="admin email")
    ap.add_argument("--password", default=os.environ.get("IKUN2API_PASSWORD", ""), help="admin password")
    ap.add_argument("--token", default=os.environ.get("IKUN2API_TOKEN", ""), help="admin bearer token instead of email/password")
    ap.add_argument("--input", help="accounts file (lines SESSION_KEY|PROXY_URL|NAME|GROUP_IDS|TYPE or JSON array)")
    ap.add_argument("--key", help="single Claude session key (sk-ant-sid01-... or sessionKey)")
    ap.add_argument("--proxy", help="proxy URL for single key / default for input lines: http(s):// or socks5(h)://[user:pass@]host:port")
    ap.add_argument("--name", default="", help="account name (single key or prefix for lines without a name)")
    ap.add_argument("--group-id", action="append", default=[], help="group id to bind (repeatable or comma separated)")
    ap.add_argument("--type", choices=("oauth", "setup-token"), default="oauth",
                    help="account type: oauth (full, refreshable) or setup-token (inference only)")
    ap.add_argument("--concurrency", type=int, default=1, help="account concurrency (default 1)")
    ap.add_argument("--priority", type=int, default=0, help="account priority (default 0)")
    ap.add_argument("--rate-multiplier", type=float, default=None, help="billing multiplier (optional)")
    ap.add_argument("--load-factor", type=int, default=None, help="load factor (optional)")
    ap.add_argument("--notes", default="", help="account notes (optional)")
    ap.add_argument("--tls-fingerprint", action="store_true", help="extra.enable_tls_fingerprint=true")
    ap.add_argument("--custom-base-url", default="", help="extra.custom_base_url (only for relay setups)")
    ap.add_argument("--verify", action="store_true", default=True, help="verify created account via GET (default on)")
    ap.add_argument("--no-verify", dest="verify", action="store_false")
    ap.add_argument("--dry-run", action="store_true", help="print the plan without writing anything")
    ap.add_argument("--json-out", default="", help="write result summary JSON to this path")
    args = ap.parse_args(argv)

    # normalize group ids gathered through repeated flags
    if args.group_id:
        merged = []
        for g in args.group_id:
            merged.extend(parse_group_ids(g))
        args.group_id = merged

    def log(msg):
        print(msg, flush=True)

    entries = load_entries(args)
    if not entries:
        log("no input: pass --key ... --proxy ... or --input FILE")
        return 2

    client = Client(args.gateway)
    if not args.token:
        if not args.email or not args.password:
            log("need --token (or IKUN2API_TOKEN) or --email/--password (or env IKUN2API_EMAIL/IKUN2API_PASSWORD)")
            return 2
        login(client, args.email, args.password)
    else:
        client.token = args.token

    results = []
    failed = 0
    for idx, entry in enumerate(entries, 1):
        sk = (entry.get("session_key") or "").strip()
        label = entry.get("name") or ("entry #%d" % idx)
        rec = {"index": idx, "name": label, "ok": False}
        try:
            if not sk:
                raise ValueError("empty session key")
            if not entry.get("proxy"):
                raise ValueError("no proxy url (--proxy or line column 2)")
            acc_type = entry.get("type") or "oauth"
            log("[%d/%d] %s (%s)" % (idx, len(entries), label, acc_type))
            proxy_id = ensure_proxy(client, entry["proxy"], args.name or None, args.dry_run, log)
            rec["proxy_id"] = proxy_id
            if args.dry_run:
                rec["ok"] = True
                rec["dry_run"] = True
                log("  dry-run: would exchange session key and create anthropic/%s account" % acc_type)
                results.append(rec)
                continue
            token_info = exchange_session_key(client, sk, proxy_id, acc_type)
            log("  token: exchanged ok (scope=%s org=%s)" % (token_info.get("scope") or "?", (token_info.get("org_uuid") or "?")[:8]))
            payload = build_account_payload(args, entry, token_info, proxy_id)
            created = client.data("POST", "/api/v1/admin/accounts", payload, idem=True)
            account_id = int(created["id"])
            rec["account_id"] = account_id
            rec["name"] = created.get("name") or payload["name"]
            rec["type"] = acc_type
            log("  account: created #%d %s" % (account_id, rec["name"]))
            if args.verify:
                acc, problems = verify_account(client, account_id, proxy_id, acc_type)
                rec["status"] = acc.get("status")
                if problems:
                    raise RuntimeError("verify failed: " + ", ".join(problems))
                log("  verify: ok (proxy_id=%s status=%s)" % (acc.get("proxy_id"), acc.get("status")))
            rec["ok"] = True
        except ApiError as e:
            rec["error"] = "HTTP %s: %s" % (e.status, e.message)
            log("  FAILED: " + rec["error"])
        except Exception as e:  # noqa: BLE001
            rec["error"] = str(e)
            log("  FAILED: " + rec["error"])
        if not rec["ok"]:
            failed += 1
        results.append(rec)

    summary = {"ok": failed == 0, "total": len(entries), "failed": failed, "results": results}
    log("summary: %d/%d succeeded" % (len(entries) - failed, len(entries)))
    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as fh:
            json.dump(summary, fh, ensure_ascii=False, indent=2)
    return 0 if failed == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
