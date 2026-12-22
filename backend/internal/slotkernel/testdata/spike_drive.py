#!/usr/bin/env python3
"""spike_drive.py — P1-05 stream-json driver.

Starts the local fake Messages endpoint (spike_mock.py), then starts the real
`claude` CLI with the same argv/env shape the slot kernel uses, sends ONE
stream-json user frame on stdin and records stdout/stderr until `result` (or
timeout).  No egress: the fake endpoint only listens on 127.0.0.1.

Outputs (under --out-dir):
  CASE.stdout.ndjson   claude stdout (one JSON object per line)
  CASE.stderr.txt      claude stderr
  CASE.mock.jsonl      fake endpoint request records
  CASE.raw/            raw request bodies
  CASE.summary.json    parsed event table + timings (best effort)
"""
import argparse
import json
import os
import shutil
import select
import signal
import subprocess
import sys
import time
import uuid

# Same set as slotkernel.TelemetryOffEnv (11 keys).
TELEMETRY_OFF = {
    "CLAUDE_CODE_DISABLE_TELEMETRY": "1",
    "DISABLE_TELEMETRY": "1",
    "DO_NOT_TRACK": "1",
    "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
    "DISABLE_ERROR_REPORTING": "1",
    "DISABLE_GROWTHBOOK": "1",
    "CLAUDE_CODE_DISABLE_GIT_INSTRUCTIONS": "1",
    "OTEL_SDK_DISABLED": "true",
    "OTEL_METRICS_EXPORTER": "none",
    "OTEL_LOGS_EXPORTER": "none",
    "OTEL_TRACES_EXPORTER": "none",
}
TELEMETRY_MINIMAL = {"CLAUDE_CODE_DISABLE_TELEMETRY": "1"}


def wait_port(port, timeout=5.0):
    import socket

    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.3):
                return True
        except OSError:
            time.sleep(0.05)
    return False


def summarize(stdout_path):
    types = {}
    first_by_type = {}
    partial = {}
    result_obj = None
    lines = 0
    for line in open(stdout_path, "r", encoding="utf-8", errors="replace"):
        line = line.strip()
        if not line:
            continue
        lines += 1
        try:
            j = json.loads(line)
        except Exception:
            continue
        t = j.get("type") or "?"
        st = j.get("subtype")
        key = t + ("/" + str(st) if st else "")
        types[key] = types.get(key, 0) + 1
        if t == "stream_event":
            ev = (j.get("event") or {}).get("type")
            partial[ev] = partial.get(ev, 0) + 1
        if key not in first_by_type:
            first_by_type[key] = sorted(j.keys())
        if t == "result":
            result_obj = {
                "subtype": j.get("subtype"),
                "is_error": j.get("is_error"),
                "num_turns": j.get("num_turns"),
                "duration_ms": j.get("duration_ms"),
                "result": (j.get("result") or "")[:300],
            }
    return {
        "lines": lines,
        "types": types,
        "first_keys_by_type": first_by_type,
        "stream_event_inner_types": partial,
        "result": result_obj,
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--cli", required=True)
    ap.add_argument("--case", required=True)
    ap.add_argument("--mock", required=True)
    ap.add_argument("--mock-mode", default="text", choices=["text", "tool", "auto"])
    ap.add_argument("--tool-name", default="t1")
    ap.add_argument("--tool-input", default="{}")
    ap.add_argument("--tool-input-file", default="")
    ap.add_argument("--tools-arg", default="none", choices=["none", "default"])
    ap.add_argument("--out-dir", required=True)
    ap.add_argument("--port", type=int, default=18905)
    ap.add_argument("--timeout", type=int, default=90)
    ap.add_argument("--model", default="claude-opus-4-5")
    ap.add_argument("--prompt", default="hi spike")
    ap.add_argument("--telemetry", default="off", choices=["off", "minimal", "default"])
    ap.add_argument("--ca-bundle", default="")
    ap.add_argument("--proxy-port", type=int, default=0)
    ap.add_argument("--permission-mode", default="bypassPermissions")
    args = ap.parse_args()

    out = os.path.abspath(args.out_dir)
    os.makedirs(out, exist_ok=True)
    slot = os.path.join(out, args.case + ".slot")
    for d in ("home", "claude-config", "tmp", "logs"):
        os.makedirs(os.path.join(slot, d), exist_ok=True)

    if args.tool_input_file:
        with open(args.tool_input_file, "r", encoding="utf-8") as f:
            args.tool_input = f.read().strip()

    mock_out = os.path.join(out, args.case + ".mock.jsonl")
    mock_raw = os.path.join(out, args.case + ".raw")
    for p in (mock_out,):
        if os.path.exists(p):
            os.remove(p)
    if os.path.isdir(mock_raw):
        shutil.rmtree(mock_raw)
    os.makedirs(mock_raw, exist_ok=True)

    mock_cmd = [
        sys.executable, args.mock,
        "--port", str(args.port),
        "--out", mock_out,
        "--raw-dir", mock_raw,
        "--mode", args.mock_mode,
        "--tool-name", args.tool_name,
        "--tool-input", args.tool_input,
    ]
    mock_log = open(os.path.join(out, args.case + ".mock.log"), "w")
    mock = subprocess.Popen(mock_cmd, stdout=mock_log, stderr=subprocess.STDOUT)
    try:
        if not wait_port(args.port, 8.0):
            raise SystemExit("mock did not start on port %d" % args.port)

        env = {
            "HOME": os.path.join(slot, "home"),
            "CLAUDE_CONFIG_DIR": os.path.join(slot, "claude-config"),
            "TMPDIR": os.path.join(slot, "tmp"),
            "TZ": "UTC",
            "TERM": "dumb",
            "LANG": "C.UTF-8",
            "PATH": os.environ.get("PATH", "/usr/local/bin:/usr/bin:/bin"),
            "ANTHROPIC_BASE_URL": "http://127.0.0.1:%d" % args.port,
            "_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL": "1",
            "ANTHROPIC_AUTH_TOKEN": "sk-ant-oat01-mocktoken",
        }
        if args.proxy_port:
            env["HTTPS_PROXY"] = "http://127.0.0.1:%d" % args.proxy_port
            env["HTTP_PROXY"] = "http://127.0.0.1:%d" % args.proxy_port
            env["https_proxy"] = env["HTTPS_PROXY"]
            env["http_proxy"] = env["HTTPS_PROXY"]
        if args.ca_bundle:
            env["NODE_EXTRA_CA_CERTS"] = args.ca_bundle
            env["SSL_CERT_FILE"] = args.ca_bundle
        env["CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP"] = "1"
        if args.telemetry == "off":
            env.update(TELEMETRY_OFF)
        elif args.telemetry == "minimal":
            env.update(TELEMETRY_MINIMAL)

        argv = [args.cli, "-p", "--input-format", "stream-json",
                "--output-format", "stream-json", "--include-partial-messages",
                "--verbose", "--model", args.model,
                "--permission-mode", args.permission_mode,
                "--session-id", str(uuid.uuid4())]
        if args.tools_arg == "none":
            argv += ["--tools", ""]

        stdout_path = os.path.join(out, args.case + ".stdout.ndjson")
        stderr_path = os.path.join(out, args.case + ".stderr.txt")
        so = open(stdout_path, "w", encoding="utf-8")
        se = open(stderr_path, "w", encoding="utf-8")
        t0 = time.time()
        proc = subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                stderr=se, env=env, cwd=slot, text=True, bufsize=1)
        frame = {"type": "user", "message": {"role": "user", "content": args.prompt}}
        proc.stdin.write(json.dumps(frame) + "\n")
        proc.stdin.flush()

        result_seen = False
        deadline = t0 + args.timeout
        while time.time() < deadline:
            if proc.poll() is not None:
                # drain remaining
                for line in proc.stdout:
                    so.write(line)
                break
            r, _, _ = select.select([proc.stdout], [], [], 0.2)
            if r:
                line = proc.stdout.readline()
                if not line:
                    continue
                so.write(line)
                so.flush()
                try:
                    j = json.loads(line)
                except Exception:
                    continue
                if j.get("type") == "result":
                    result_seen = True
                    break
        # give the process a short moment to exit after result, then close stdin
        time.sleep(0.3)
        try:
            proc.stdin.close()
        except Exception:
            pass
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.send_signal(signal.SIGTERM)
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
        # drain whatever is left in stdout
        try:
            rest = proc.stdout.read()
            if rest:
                so.write(rest)
        except Exception:
            pass
        so.close()
        se.close()
        elapsed = round(time.time() - t0, 2)
        summary = summarize(stdout_path)
        summary.update({"case": args.case, "exit": proc.returncode, "elapsed_s": elapsed,
                        "result_seen": result_seen, "argv": argv,
                        "mock_records": sum(1 for _ in open(mock_out)) if os.path.exists(mock_out) else 0})
        with open(os.path.join(out, args.case + ".summary.json"), "w") as f:
            json.dump(summary, f, ensure_ascii=False, indent=1)
        print(json.dumps({"case": args.case, "exit": proc.returncode, "elapsed_s": elapsed,
                          "types": summary["types"], "stream_event_inner": summary["stream_event_inner_types"],
                          "result": summary["result"], "mock_records": summary["mock_records"]},
                         ensure_ascii=False))
    finally:
        mock.poll()
        if mock.poll() is None:
            mock.terminate()
            try:
                mock.wait(timeout=3)
            except subprocess.TimeoutExpired:
                mock.kill()
        mock_log.close()


if __name__ == "__main__":
    main()
