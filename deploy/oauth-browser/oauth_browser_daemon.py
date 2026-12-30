#!/usr/bin/env python3
"""Host-side remote-browser sessions for the ikun2api admin OAuth dialog.

Runs on the Docker host (never inside the ikun2api container). Each browser
session gets its own Xtigervnc display, websockify port, one-time relay token
and a throwaway Google Chrome profile under <runtime>/<sid>/profile. Chrome is
started with only the necessary flags: --proxy-server, --user-data-dir,
--remote-debugging-port (plus --no-sandbox because the daemon runs as root).
No fingerprint-hardening flags are ever added.

Control API (HTTP, bound to the docker bridge gateway IP, bearer token):
  GET    /health
  POST   /sessions        {proxy_id, proxy_url, start_url} -> session snapshot
  GET    /sessions/<sid>  -> snapshot (status starting|ready|code_found|needs_manual|failed)
  DELETE /sessions/<sid>  -> kill chrome/vnc/websockify and delete the profile

Upstream proxies that carry credentials (proxy rows with username/password) are
supported: Chromium's --proxy-server cannot take user:pass, so each such session
gets a one-off loopback authenticating bridge (ProxyAuthBridge) that injects
Proxy-Authorization (HTTP/HTTPS upstream) or performs the RFC 1928/1929 SOCKS5
handshake against the real upstream. Chrome only ever sees http://127.0.0.1:<port>.

noVNC relay (plain HTTP, fronted by nginx TLS at the gateway origin under
/oauth-browser-client/ob/<one-time-token>/):
  GET /ob/<token>/vnc.html?...   static noVNC
  GET /ob/<token>/websockify     websocket upgrade -> per-session websockify
"""

import base64
import ipaddress
import json
import os
import re
import secrets
import ssl
import shutil
import signal
import socket
import subprocess
import threading
import time
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

RUNTIME = Path(os.environ.get("OAUTH_BROWSER_RUNTIME", "/run/ikun-oauth-browser"))
WEBROOT = os.environ.get("OAUTH_BROWSER_WEBROOT", "/opt/ikun-remote-browser/web")
CHROME = os.environ.get("OAUTH_BROWSER_CHROME", "/usr/bin/google-chrome")
VNC_BIN = os.environ.get("OAUTH_BROWSER_VNC", "/usr/bin/Xtigervnc")
WEBSOCKIFY = os.environ.get("OAUTH_BROWSER_WEBSOCKIFY", "/usr/bin/websockify")
CURL_BIN = os.environ.get("OAUTH_BROWSER_CURL", "/usr/bin/curl")
CONTROL_HOST = os.environ.get("OAUTH_BROWSER_BIND", "172.20.0.1")
CONTROL_PORT = int(os.environ.get("OAUTH_BROWSER_PORT", "9444"))
RELAY_HOST = os.environ.get("OAUTH_BROWSER_RELAY_BIND", "127.0.0.1")
RELAY_PORT = int(os.environ.get("OAUTH_BROWSER_RELAY_PORT", "9445"))
TOKEN_FILE = Path(
    os.environ.get("OAUTH_BROWSER_TOKEN_FILE", "/opt/ikun-remote-browser/oauth-browser-token")
)
SESSION_TTL = float(os.environ.get("OAUTH_BROWSER_SESSION_TTL", "600"))
CODE_TIMEOUT = float(os.environ.get("OAUTH_BROWSER_CODE_TIMEOUT", "45"))
CHALLENGE_TIMEOUT = float(os.environ.get("OAUTH_BROWSER_CHALLENGE_TIMEOUT", "20"))
CALLBACK_HOSTS = ("platform.claude.com", "claude.com", "claude.ai")

SESSIONS = {}
SESSIONS_LOCK = threading.Lock()
DISPLAY_SEQ = [0]
RELAY_PREFIX = "/oauth-browser-client/ob/"
TOKEN = ""


def log(event, **kw):
    payload = {"event": event, "ts": time.time()}
    payload.update(kw)
    print(json.dumps(payload, ensure_ascii=False), flush=True)


def remove_tree(path: Path):
    try:
        if path.is_symlink():
            path.unlink()
        elif path.exists():
            shutil.rmtree(path, ignore_errors=True)
    except OSError:
        pass


def port_free(port: int) -> bool:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            s.bind(("127.0.0.1", port))
            return True
        except OSError:
            return False


def pick_port() -> int:
    for _ in range(200):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
            s.bind(("127.0.0.1", 0))
            p = s.getsockname()[1]
        if port_free(p):
            return p
    raise RuntimeError("no free port")


def pick_display() -> int:
    for _ in range(200):
        DISPLAY_SEQ[0] = DISPLAY_SEQ[0] % 40 + 1
        n = 20 + DISPLAY_SEQ[0]
        if not Path("/tmp/.X11-unix/X%d" % n).exists() and not Path("/tmp/.X%d-lock" % n).exists():
            return n
    raise RuntimeError("no free X display")


def wait_tcp(host: str, port: int, timeout: float) -> bool:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            with socket.create_connection((host, port), timeout=0.5):
                return True
        except OSError:
            time.sleep(0.1)
    return False


def kill_proc(proc, sig=signal.SIGTERM):
    if proc is None or proc.poll() is not None:
        return
    try:
        os.killpg(proc.pid, sig)
    except (ProcessLookupError, PermissionError):
        try:
            proc.terminate()
        except OSError:
            pass
    try:
        proc.wait(timeout=3)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        try:
            proc.wait(timeout=2)
        except subprocess.TimeoutExpired:
            pass


def _curl_config_quote(value: str) -> str:
    """Quote a value for a curl -K config file (double-quoted string)."""
    if any(ch in value for ch in "\r\n\x00"):
        raise ValueError("control characters in proxy value")
    return '"' + value.replace("\\", "\\\\").replace('"', '\\"') + '"'


def parse_upstream_proxy(proxy_url: str):
    """Parse an upstream proxy URL into scheme/host/port/credentials.

    Returns None for an empty URL. Raises ValueError("unsupported_proxy_scheme")
    or ValueError("invalid_proxy_url") for unusable input.
    """
    if not proxy_url:
        return None
    try:
        u = urllib.parse.urlsplit(proxy_url)
        port = u.port
    except ValueError:
        raise ValueError("invalid_proxy_url")
    scheme = (u.scheme or "").lower()
    if scheme not in ("http", "https", "socks5", "socks5h"):
        raise ValueError("unsupported_proxy_scheme")
    host = u.hostname or ""
    if not host or not port:
        raise ValueError("invalid_proxy_url")
    username = urllib.parse.unquote(u.username or "")
    password = urllib.parse.unquote(u.password or "")
    return {
        "scheme": scheme, "host": host, "port": int(port),
        "username": username, "password": password,
        "has_auth": username != "" or password != "",
    }


def _clean_proxy_url(upstream) -> str:
    host = upstream["host"]
    if ":" in host:
        host = "[%s]" % host
    return "%s://%s:%d" % (upstream["scheme"], host, upstream["port"])


def curl_probe(proxy_url: str):
    """B4: check whether claude.ai is challenged from the chosen exit.

    Proxy credentials are handed to curl through a stdin -K config so they never
    appear in the process argv (ps / procfs)."""
    if not proxy_url:
        return {"blocked": False, "status": 0, "challenge": False, "reason": "no_proxy"}
    try:
        upstream = parse_upstream_proxy(proxy_url)
        cfg = "proxy = %s\n" % _curl_config_quote(_clean_proxy_url(upstream))
        if upstream["has_auth"]:
            cfg += "proxy-user = %s\n" % _curl_config_quote(
                "%s:%s" % (upstream["username"], upstream["password"]))
        cfg_bytes = cfg.encode("utf-8")
    except ValueError as exc:
        return {"blocked": False, "status": 0, "challenge": False, "reason": "probe_error: %s" % exc}
    cmd = [CURL_BIN, "-sS", "-o", "/dev/null", "-D", "-", "-K", "-", "--max-time", "15",
           "-A", "Mozilla/5.0", "https://claude.ai/"]
    try:
        out = subprocess.run(cmd, input=cfg_bytes, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=20)
    except Exception as exc:  # noqa: BLE001
        return {"blocked": False, "status": 0, "challenge": False, "reason": "probe_error: %s" % exc}
    headers = out.stdout.decode("utf-8", "replace")
    status = 0
    m = re.search(r"^HTTP/\S+\s+(\d+)", headers, re.M)
    if m:
        status = int(m.group(1))
    challenge = "cf-mitigated: challenge" in headers.lower()
    blocked = status == 403 or challenge
    return {"blocked": blocked, "status": status, "challenge": challenge,
            "reason": "cloudflare_challenge" if blocked else ""}


# Headed Chrome (real X display) passes the Cloudflare "Just a moment..." interstitial
# on its own in a few seconds for exits where plain curl only gets a 403 challenge.
# The curl probe above is therefore informational; the real verdict comes from what
# the browser window actually shows (CDP page titles), observed by poll_session.
CHALLENGE_TITLE_MARKERS = (
    "just a moment",
    "attention required",
    "checking your browser",
    "verify you are human",
    "sorry, you have been blocked",
)


def is_challenge_page(title: str, url: str = "") -> bool:
    t = (title or "").strip().lower()
    if not t:
        return False
    return any(marker in t for marker in CHALLENGE_TITLE_MARKERS)


def _split_hostport(target: str):
    """Split 'host:port' / '[v6]:port' into (host, port)."""
    if target.startswith("["):
        host, _, rest = target[1:].partition("]")
        port = rest.lstrip(":")
    else:
        host, _, port = target.rpartition(":")
    try:
        port_i = int(port)
    except ValueError:
        raise ValueError("bad_host_port")
    if not host or not (0 < port_i < 65536):
        raise ValueError("bad_host_port")
    return host, port_i


def _basic_auth_value(upstream) -> str:
    raw = ("%s:%s" % (upstream["username"], upstream["password"])).encode("utf-8")
    return "Basic " + base64.b64encode(raw).decode("ascii")


def _splice(client, upstream, initial: bytes = b""):
    """Bidirectional byte relay until both sides close."""
    if initial:
        try:
            upstream.sendall(initial)
        except OSError:
            return
    client.settimeout(None)
    upstream.settimeout(None)

    def pipe(src, dst):
        try:
            while True:
                data = src.recv(65536)
                if not data:
                    break
                dst.sendall(data)
        except OSError:
            pass
        finally:
            try:
                dst.shutdown(socket.SHUT_WR)
            except OSError:
                pass

    t = threading.Thread(target=pipe, args=(client, upstream), daemon=True)
    t.start()
    pipe(upstream, client)
    t.join(timeout=2)


def _recv_exact(sock, n: int) -> bytes:
    buf = b""
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise OSError("short read")
        buf += chunk
    return buf


def _socks5_connect(upstream, host: str, port: int):
    """Open a tunnel to host:port through an upstream SOCKS5 proxy (with
    RFC 1929 username/password auth when the proxy row carries credentials)."""
    sock = socket.create_connection((upstream["host"], upstream["port"]), timeout=15)
    try:
        sock.settimeout(15)
        methods = [0x00, 0x02] if upstream["has_auth"] else [0x00]
        sock.sendall(bytes([0x05, len(methods)] + methods))
        ver, chosen = _recv_exact(sock, 2)
        if ver != 0x05:
            raise OSError("socks5: bad version")
        if chosen == 0x02:
            user = upstream["username"].encode("utf-8")
            pwd = upstream["password"].encode("utf-8")
            sock.sendall(bytes([0x01, len(user)]) + user + bytes([len(pwd)]) + pwd)
            _, status = _recv_exact(sock, 2)
            if status != 0x00:
                raise OSError("socks5: authentication failed")
        elif chosen != 0x00:
            raise OSError("socks5: no acceptable auth method")
        try:
            ip = ipaddress.ip_address(host)
            if ip.version == 4:
                addr = b"\x01" + ip.packed
            else:
                addr = b"\x04" + ip.packed
        except ValueError:
            hb = host.encode("idna")
            addr = b"\x03" + bytes([len(hb)]) + hb
        sock.sendall(b"\x05\x01\x00" + addr + port.to_bytes(2, "big"))
        head = _recv_exact(sock, 4)
        if head[0] != 0x05:
            raise OSError("socks5: bad reply version")
        if head[1] != 0x00:
            raise OSError("socks5: connect rejected (%d)" % head[1])
        atyp = head[3]
        if atyp == 0x01:
            _recv_exact(sock, 4 + 2)
        elif atyp == 0x04:
            _recv_exact(sock, 16 + 2)
        elif atyp == 0x03:
            ln = _recv_exact(sock, 1)[0]
            _recv_exact(sock, ln + 2)
        else:
            raise OSError("socks5: bad address type")
        return sock
    except Exception:
        try:
            sock.close()
        except OSError:
            pass
        raise


class ProxyAuthBridge:
    """One-off loopback HTTP proxy that authenticates to a credentialed upstream.

    Chromium's --proxy-server flag cannot carry a username/password. For proxy
    rows that have credentials the daemon starts this bridge on 127.0.0.1:<random>,
    points Chrome's --proxy-server at it, and the bridge adds the credentials on
    the wire:

      * http/https upstream: adds ``Proxy-Authorization: Basic ...`` to the
        CONNECT / absolute-URI request (https upstream is spoken over TLS).
      * socks5/socks5h upstream: performs the RFC 1928 greeting + RFC 1929
        username/password sub-negotiation and a CONNECT request per client
        connection; the client sees a plain credential-free HTTP proxy.

    The bridge lives exactly as long as the browser session and is closed by
    stop_session / launch-failure cleanup. Credentials stay in memory only.
    """

    def __init__(self, upstream, host="127.0.0.1"):
        self.upstream = dict(upstream)
        self._closed = False
        self._lock = threading.Lock()
        self._socks = set()
        self._lsock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._lsock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._lsock.bind((host, 0))
        self._lsock.listen(64)
        self._port = self._lsock.getsockname()[1]
        self._thread = threading.Thread(target=self._serve, daemon=True)
        self._thread.start()

    @property
    def local_url(self) -> str:
        return "http://127.0.0.1:%d" % self._port

    def _serve(self):
        while not self._closed:
            try:
                conn, _ = self._lsock.accept()
            except OSError:
                break
            self._track(conn)
            threading.Thread(target=self._handle, args=(conn,), daemon=True).start()

    def _track(self, sock):
        with self._lock:
            self._socks.add(sock)

    def _untrack(self, sock):
        with self._lock:
            self._socks.discard(sock)

    def close(self):
        self._closed = True
        try:
            self._lsock.close()
        except OSError:
            pass
        with self._lock:
            socks = list(self._socks)
        for sock in socks:
            try:
                sock.close()
            except OSError:
                pass

    def _handle(self, client):
        upstream_sock = None
        try:
            client.settimeout(30)
            head = _read_head(client)
            if head is None:
                return
            first, _, leftover = head.partition(b"\r\n\r\n")
            lines = first.split(b"\r\n")
            m = re.match(rb"^(\S+)\s+(\S+)\s+(HTTP/\d\.\d)$", lines[0])
            if not m:
                _deny(client, 400, "bad request")
                return
            method = m.group(1).decode("latin1")
            target = m.group(2).decode("latin1")
            version = m.group(3).decode("latin1")
            hdrs = []
            for line in lines[1:]:
                name = line.split(b":", 1)[0].strip().lower()
                if name in (b"proxy-authorization", b"proxy-connection"):
                    continue
                hdrs.append(line)
            scheme = self.upstream["scheme"]
            if scheme in ("socks5", "socks5h"):
                if method.upper() == "CONNECT":
                    host, port = _split_hostport(target)
                    upstream_sock = _socks5_connect(self.upstream, host, port)
                    client.sendall(("%s 200 Connection Established\r\n\r\n" % version).encode())
                else:
                    parsed = urllib.parse.urlsplit(target)
                    if parsed.scheme != "http" or not parsed.hostname:
                        _deny(client, 400, "unsupported request target")
                        return
                    port = parsed.port or 80
                    upstream_sock = _socks5_connect(self.upstream, parsed.hostname, port)
                    path = parsed.path or "/"
                    if parsed.query:
                        path += "?" + parsed.query
                    origin_line = ("%s %s %s" % (method, path, version)).encode()
                    has_host = any(h.lower().startswith(b"host:") for h in hdrs)
                    if not has_host:
                        hdrs.append(("Host: %s" % parsed.netloc).encode())
                    upstream_sock.sendall(b"\r\n".join([origin_line] + hdrs) + b"\r\n\r\n")
                self._track(upstream_sock)
                _splice(client, upstream_sock, leftover)
                return
            # http / https upstream proxy: connect (TLS for https) and inject auth.
            raw = socket.create_connection((self.upstream["host"], self.upstream["port"]), timeout=15)
            if scheme == "https":
                ctx = ssl.create_default_context()
                raw = ctx.wrap_socket(raw, server_hostname=self.upstream["host"])
            upstream_sock = raw
            self._track(upstream_sock)
            req_line = ("%s %s %s" % (method, target, version)).encode()
            if self.upstream["has_auth"]:
                hdrs.append(("Proxy-Authorization: " + _basic_auth_value(self.upstream)).encode())
            upstream_sock.sendall(b"\r\n".join([req_line] + hdrs) + b"\r\n\r\n")
            _splice(client, upstream_sock, leftover)
        except Exception:  # noqa: BLE001
            try:
                if client.fileno() != -1 and client.getpeername() is not None:
                    pass
            except OSError:
                pass
            try:
                if upstream_sock is None:
                    _deny(client, 502, "upstream proxy failed")
            except OSError:
                pass
        finally:
            for s in (upstream_sock, client):
                if s is not None:
                    self._untrack(s)
                    try:
                        s.close()
                    except OSError:
                        pass


def close_proxy_bridge(s):
    bridge = getattr(s, "proxy_bridge", None)
    if bridge is not None:
        bridge.close()
        s.proxy_bridge = None


class Session:
    def __init__(self, sid, proxy_id, proxy_url, start_url, root):
        self.id = sid
        self.token = secrets.token_urlsafe(24)
        self.proxy_id = proxy_id
        self.proxy_url = proxy_url
        # What Chrome is actually pointed at: the proxy URL itself for
        # credential-free proxies, or the loopback auth bridge when the proxy
        # row carries a username/password.
        self.chrome_proxy = ""
        self.proxy_bridge = None
        self.start_url = start_url
        self.dir = root
        self.profile = root / "profile"
        self.vnc_proc = None
        self.ws_proc = None
        self.chrome_proc = None
        self.vnc_port = pick_port()
        self.ws_port = pick_port()
        self.cdp_port = pick_port()
        self.display = pick_display()
        self.created_at = time.time()
        self.ready_at = None
        self.challenge_seen_at = None
        self.challenge_cleared_at = None
        self.status = "starting"
        self.error = ""
        self.code = ""
        self.oauth_state = ""
        self.callback_url = ""
        self.code_found_at = None
        self.locked = threading.Lock()

    def alive(self):
        return self.chrome_proc is not None and self.chrome_proc.poll() is None


def start_session(body):
    proxy_url = str(body.get("proxy_url") or "").strip()
    proxy_id = body.get("proxy_id")
    start_url = str(body.get("start_url") or "").strip()
    if not start_url.startswith(("https://", "http://")):
        raise ValueError("start_url required")
    upstream = parse_upstream_proxy(proxy_url)
    sid = "ob-" + secrets.token_hex(8)
    root = RUNTIME / sid
    root.mkdir(parents=True, exist_ok=False, mode=0o700)
    probe = curl_probe(proxy_url)
    s = Session(sid, proxy_id, proxy_url, start_url, root)
    if upstream is not None:
        if upstream["has_auth"]:
            # Chromium cannot do 407/CONNECT auth from --proxy-server; give the
            # session a private loopback bridge and point Chrome at that.
            s.proxy_bridge = ProxyAuthBridge(upstream)
            s.chrome_proxy = s.proxy_bridge.local_url
        else:
            s.chrome_proxy = _clean_proxy_url(upstream)
    with SESSIONS_LOCK:
        SESSIONS[sid] = s
    try:
        launch(s)
    except Exception as exc:  # noqa: BLE001
        s.status = "failed"
        s.error = str(exc)
        close_proxy_bridge(s)
        log("session_failed", sid=sid, error=str(exc))
        raise
    s.ready_at = time.time()
    s.status = "ready"
    log("session_started", sid=sid, proxy_id=proxy_id, display=s.display)
    return s, probe


def launch(s: Session):
    s.profile.mkdir(mode=0o700, exist_ok=True)
    env = dict(os.environ)
    env.pop("DISPLAY", None)
    vnc_cmd = [VNC_BIN, ":%d" % s.display, "-localhost", "yes", "-rfbport", str(s.vnc_port),
               "-SecurityTypes", "None", "-geometry", "1366x900", "-depth", "24",
               "-nolisten", "tcp", "-AcceptSetDesktopSize=0", "-FrameRate", "24"]
    s.vnc_proc = subprocess.Popen(vnc_cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                  start_new_session=True, env=env)
    if not wait_tcp("127.0.0.1", s.vnc_port, 8):
        raise RuntimeError("vnc failed to start")
    ws_cmd = [WEBSOCKIFY, "--web", WEBROOT, "127.0.0.1:%d" % s.ws_port, "127.0.0.1:%d" % s.vnc_port]
    s.ws_proc = subprocess.Popen(ws_cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                 start_new_session=True, env=env)
    if not wait_tcp("127.0.0.1", s.ws_port, 8):
        raise RuntimeError("websockify failed to start")
    cenv = dict(os.environ)
    cenv["HOME"] = str(s.dir)
    cenv["XDG_CONFIG_HOME"] = str(s.dir / "config")
    cenv["XDG_CACHE_HOME"] = str(s.dir / "cache")
    cenv["XDG_DATA_HOME"] = str(s.dir / "data")
    cenv["TMPDIR"] = str(s.dir)
    cenv["DISPLAY"] = ":%d" % s.display
    cmd = [CHROME, "--no-sandbox", "--no-first-run", "--no-default-browser-check",
           "--disable-dev-shm-usage", "--user-data-dir=" + str(s.profile),
           "--remote-debugging-port=%d" % s.cdp_port,
           "--remote-debugging-address=127.0.0.1",
           "--window-size=1366,900", "--window-position=0,0", "--lang=zh-CN"]
    if s.chrome_proxy:
        cmd.append("--proxy-server=" + s.chrome_proxy)
    cmd.append(s.start_url)
    s.chrome_proc = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                     start_new_session=True, env=cenv)
    if not wait_tcp("127.0.0.1", s.cdp_port, 12):
        raise RuntimeError("chrome remote debugging failed to start")


def cdp_targets(port: int):
    try:
        with urllib.request.urlopen("http://127.0.0.1:%d/json/list" % port, timeout=1.5) as r:
            data = json.loads(r.read().decode("utf-8"))
            return data if isinstance(data, list) else []
    except Exception:  # noqa: BLE001
        return []


def extract_oauth_code(url: str):
    try:
        u = urllib.parse.urlsplit(url)
    except ValueError:
        return None
    host = (u.hostname or "").lower()
    if host not in CALLBACK_HOSTS:
        return None
    if "/oauth/code/callback" not in u.path:
        return None
    q = urllib.parse.parse_qs(u.query)
    code = (q.get("code") or [""])[0]
    state = (q.get("state") or [""])[0]
    if not code:
        return None
    if "#" in code:
        code, _, state2 = code.partition("#")
        state = state or state2
    if not code:
        return None
    return code, state


def poll_session(s: Session):
    with s.locked:
        now = time.time()
        if s.code_found_at is None and s.alive():
            for t in cdp_targets(s.cdp_port):
                found = extract_oauth_code(str(t.get("url") or ""))
                if found:
                    s.code, s.oauth_state = found
                    s.callback_url = str(t.get("url"))
                    s.code_found_at = now
                    s.status = "code_found"
                    log("oauth_code_found", sid=s.id)
                    break
        if not s.alive() and s.code_found_at is None and s.status == "ready":
            s.status = "failed"
            s.error = "chrome_exited"
        if s.status == "ready" and s.alive():
            pages = [t for t in cdp_targets(s.cdp_port) if t.get("type") == "page"]
            if pages:
                challenged = any(
                    is_challenge_page(str(t.get("title") or ""), str(t.get("url") or ""))
                    for t in pages
                )
                if challenged:
                    if s.challenge_seen_at is None:
                        s.challenge_seen_at = now
                        log("challenge_seen", sid=s.id)
                    elif now - s.challenge_seen_at > CHALLENGE_TIMEOUT:
                        s.status = "blocked_by_exit"
                        s.error = "cloudflare_challenge"
                        log("challenge_blocked", sid=s.id,
                            elapsed=round(now - s.challenge_seen_at, 1))
                elif s.challenge_seen_at is not None:
                    if s.challenge_cleared_at is None:
                        s.challenge_cleared_at = now
                        # Give the user a full CODE_TIMEOUT from the moment the real
                        # login page became visible, not from process launch.
                        s.ready_at = now
                        log("challenge_cleared", sid=s.id,
                            elapsed=round(now - s.challenge_seen_at, 1))
                    else:
                        # Re-arm: a second interstitial later must get its own full
                        # CHALLENGE_TIMEOUT instead of tripping the stale first stamp.
                        s.challenge_seen_at = None
        if s.status == "ready" and s.ready_at and now - s.ready_at > CODE_TIMEOUT:
            s.status = "needs_manual"


def snapshot(s: Session):
    # Filled by ControlHandler once the public origin is known from the request.
    return s


def snapshot_dict(s: Session, origin: str):
    with s.locked:
        return {
            "session_id": s.id, "status": s.status, "code": s.code,
            "oauth_state": s.oauth_state, "error": s.error,
            "novnc_url": "%s%s%s/vnc.html?autoconnect=1&resize=remote&path=websockify"
                         % (origin, RELAY_PREFIX, s.token),
            "ws_url": "%s%s%s/websockify" % (origin.replace("https://", "wss://").replace("http://", "ws://"),
                                             RELAY_PREFIX, s.token),
            "proxy_id": s.proxy_id, "display": s.display, "created_at": s.created_at,
            "proxy_auth_bridge": getattr(s, "proxy_bridge", None) is not None,
        }


def stop_session(sid: str):
    with SESSIONS_LOCK:
        s = SESSIONS.pop(sid, None)
    if s is None:
        return False
    kill_proc(s.chrome_proc)
    kill_proc(s.ws_proc)
    kill_proc(s.vnc_proc)
    close_proxy_bridge(s)
    remove_tree(s.dir)
    log("session_stopped", sid=sid)
    return True


def reaper():
    while True:
        time.sleep(1.5)
        now = time.time()
        with SESSIONS_LOCK:
            ids = list(SESSIONS.keys())
        for sid in ids:
            with SESSIONS_LOCK:
                s = SESSIONS.get(sid)
            if s is None:
                continue
            try:
                poll_session(s)
            except Exception as exc:  # noqa: BLE001
                with s.locked:
                    s.error = str(exc)
            if s.created_at + SESSION_TTL < now:
                log("session_expired", sid=sid)
                stop_session(sid)


def _deny(conn, code, msg):
    reason = {400: "Bad Request", 403: "Forbidden", 404: "Not Found"}.get(code, "Error")
    body = json.dumps({"error": msg}).encode()
    head = ("HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n"
            "Cache-Control: no-store\r\nConnection: close\r\n\r\n"
            % (code, reason, len(body))).encode()
    try:
        conn.sendall(head + body)
    except OSError:
        pass


def _read_head(sock):
    raw = b""
    while b"\r\n\r\n" not in raw:
        try:
            chunk = sock.recv(65536)
        except OSError:
            return None
        if not chunk:
            return None
        raw += chunk
        if len(raw) > 65536:
            return None
    return raw


def _resolve_relay_target(path: str):
    if not path.startswith(RELAY_PREFIX):
        return None, None, 404
    rest = path[len(RELAY_PREFIX):]
    token, _, tail = rest.partition("/")
    with SESSIONS_LOCK:
        target = None
        for s in SESSIONS.values():
            if secrets.compare_digest(s.token, token):
                target = s
                break
    if target is None:
        return None, None, 403
    tail = "/" + tail
    if tail.startswith("/websockify"):
        return target, tail, 200
    if tail in ("/", ""):
        tail = "/vnc.html"
    return target, tail, 200


def relay_connection(sock, addr):
    try:
        sock.settimeout(30)
        first = _read_head(sock)
        if first is None:
            return
        m = re.match(rb"^(\S+)\s+(\S+)\s+(HTTP/\d\.\d)\r\n", first)
        if not m:
            _deny(sock, 400, "bad request")
            return
        method = m.group(1).decode("latin1")
        path = m.group(2).decode("latin1")
        version = m.group(3).decode("latin1")
        target, tail, code = _resolve_relay_target(path)
        if target is None:
            _deny(sock, code, "invalid or expired relay token")
            return
        head, _, leftover = first.partition(b"\r\n\r\n")
        lines = head.split(b"\r\n")
        lines[0] = ("%s %s %s" % (method, tail, version)).encode()
        rewritten = b"\r\n".join(lines) + b"\r\n\r\n" + leftover
        upstream = socket.create_connection(("127.0.0.1", target.ws_port), timeout=10)
        upstream.sendall(rewritten)
        sock.settimeout(None)
        upstream.settimeout(None)

        def c2u():
            try:
                while True:
                    data = sock.recv(65536)
                    if not data:
                        break
                    upstream.sendall(data)
            except OSError:
                pass
            finally:
                try:
                    upstream.shutdown(socket.SHUT_WR)
                except OSError:
                    pass

        t = threading.Thread(target=c2u, daemon=True)
        t.start()
        try:
            while True:
                data = upstream.recv(65536)
                if not data:
                    break
                sock.sendall(data)
        except OSError:
            pass
        finally:
            t.join(timeout=2)
            try:
                upstream.close()
            except OSError:
                pass
    except Exception:  # noqa: BLE001
        pass
    finally:
        try:
            sock.close()
        except OSError:
            pass


def serve_relay():
    lsock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    lsock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    lsock.bind((RELAY_HOST, RELAY_PORT))
    lsock.listen(64)
    while True:
        try:
            conn, addr = lsock.accept()
        except OSError:
            continue
        threading.Thread(target=relay_connection, args=(conn, addr), daemon=True).start()


class ControlHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "oauth-browser-control"
    sys_version = ""

    def log_message(self, fmt, *args):
        pass

    def _send(self, code, obj):
        body = json.dumps(obj, ensure_ascii=False).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(body)

    def _auth(self):
        if self.path == "/health":
            return True
        hdr = self.headers.get("Authorization", "")
        if not hdr.startswith("Bearer ") or not secrets.compare_digest(hdr[7:].strip(), TOKEN):
            self._send(401, {"error": "unauthorized"})
            return False
        return True

    def _body(self):
        n = int(self.headers.get("Content-Length") or 0)
        if n <= 0 or n > 1 << 20:
            return {}
        try:
            return json.loads(self.rfile.read(n).decode("utf-8"))
        except ValueError:
            return {}

    def _origin(self):
        origin = (self.headers.get("X-OAuth-Origin") or "").strip().rstrip("/")
        if origin.startswith(("https://", "http://")):
            return origin
        return "https://%s" % self.headers.get("Host", "127.0.0.1")

    def do_GET(self):
        if not self._auth():
            return
        if self.path == "/health":
            with SESSIONS_LOCK:
                n = len(SESSIONS)
            self._send(200, {"ok": True, "sessions": n})
            return
        m = re.match(r"^/sessions/([A-Za-z0-9_-]+)$", self.path)
        if m:
            with SESSIONS_LOCK:
                s = SESSIONS.get(m.group(1))
            if s is None:
                self._send(404, {"error": "session_not_found"})
                return
            self._send(200, snapshot_dict(s, self._origin()))
            return
        self._send(404, {"error": "not_found"})

    def do_POST(self):
        if not self._auth():
            return
        if self.path == "/sessions":
            body = self._body()
            try:
                s, probe = start_session(body)
            except ValueError as exc:
                self._send(400, {"error": str(exc)})
                return
            except Exception as exc:  # noqa: BLE001
                self._send(500, {"error": "launch_failed: %s" % exc})
                return
            snap = snapshot_dict(s, self._origin())
            # The verdict is asynchronous: curl's 403 challenge is informational only.
            # poll_session watches the real headed browser and flips status to
            # blocked_by_exit if the interstitial never clears within CHALLENGE_TIMEOUT.
            snap["blocked_by_exit"] = False
            snap["probe"] = probe
            snap["hint"] = ""
            self._send(200, snap)
            return
        self._send(404, {"error": "not_found"})

    def do_DELETE(self):
        if not self._auth():
            return
        m = re.match(r"^/sessions/([A-Za-z0-9_-]+)$", self.path)
        if m:
            ok = stop_session(m.group(1))
            self._send(200 if ok else 404, {"stopped": ok})
            return
        self._send(404, {"error": "not_found"})


def load_token():
    if os.environ.get("OAUTH_BROWSER_TOKEN"):
        return os.environ["OAUTH_BROWSER_TOKEN"].strip()
    if TOKEN_FILE.exists():
        tok = TOKEN_FILE.read_text(encoding="utf-8").strip()
        if tok:
            return tok
    tok = secrets.token_urlsafe(32)
    TOKEN_FILE.parent.mkdir(parents=True, exist_ok=True)
    fd = os.open(str(TOKEN_FILE), os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as fh:
        fh.write(tok + "\n")
    return tok


def main():
    global TOKEN
    RUNTIME.mkdir(parents=True, exist_ok=True, mode=0o700)
    os.chmod(RUNTIME, 0o700)
    TOKEN = load_token()
    threading.Thread(target=reaper, daemon=True).start()
    threading.Thread(target=serve_relay, daemon=True).start()
    srv = ThreadingHTTPServer((CONTROL_HOST, CONTROL_PORT), ControlHandler)
    srv.daemon_threads = True
    log("daemon_listening", control="%s:%d" % (CONTROL_HOST, CONTROL_PORT),
        relay="%s:%d" % (RELAY_HOST, RELAY_PORT))
    srv.serve_forever()


if __name__ == "__main__":
    main()
