#!/usr/bin/env python3
"""spike_mock.py — local fake Anthropic Messages endpoint for P1-05 stream-json spike.

No egress. Modes:
  text  — every /v1/messages reply is a plain "ok" text SSE
  tool  — every /v1/messages reply is a tool_use SSE (tool name from --tool-name)
  auto  — first /v1/messages reply is tool_use, later ones are text

Records every request (headers + raw body) into --out jsonl and --raw-dir.
"""
import argparse
import json
import os
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

A = None
LOCK = threading.Lock()
N = {"n": 0}


def sse(events):
    return "".join(
        f"event: {n}\ndata: {json.dumps(d, ensure_ascii=False)}\n\n" for n, d in events
    ).encode()


def start(model, msg_id):
    return (
        "message_start",
        {
            "type": "message_start",
            "message": {
                "id": msg_id,
                "type": "message",
                "role": "assistant",
                "content": [],
                "model": model,
                "stop_reason": None,
                "stop_sequence": None,
                "usage": {
                    "input_tokens": 12,
                    "output_tokens": 1,
                    "cache_creation_input_tokens": 0,
                    "cache_read_input_tokens": 0,
                },
            },
        },
    )


def reply(model, msg_id, mode, tool_name, tool_input):
    if mode == "tool":
        args = json.dumps(tool_input)
        return sse(
            [
                start(model, msg_id),
                (
                    "content_block_start",
                    {
                        "type": "content_block_start",
                        "index": 0,
                        "content_block": {
                            "type": "tool_use",
                            "id": "toolu_spike0001",
                            "name": tool_name,
                            "input": {},
                        },
                    },
                ),
                (
                    "content_block_delta",
                    {
                        "type": "content_block_delta",
                        "index": 0,
                        "delta": {"type": "input_json_delta", "partial_json": args},
                    },
                ),
                ("content_block_stop", {"type": "content_block_stop", "index": 0}),
                (
                    "message_delta",
                    {
                        "type": "message_delta",
                        "delta": {"stop_reason": "tool_use", "stop_sequence": None},
                        "usage": {"output_tokens": 12},
                    },
                ),
                ("message_stop", {"type": "message_stop"}),
            ]
        )
    return sse(
        [
            start(model, msg_id),
            (
                "content_block_start",
                {
                    "type": "content_block_start",
                    "index": 0,
                    "content_block": {"type": "text", "text": ""},
                },
            ),
            (
                "content_block_delta",
                {
                    "type": "content_block_delta",
                    "index": 0,
                    "delta": {"type": "text_delta", "text": "ok"},
                },
            ),
            ("content_block_stop", {"type": "content_block_stop", "index": 0}),
            (
                "message_delta",
                {
                    "type": "message_delta",
                    "delta": {"stop_reason": "end_turn", "stop_sequence": None},
                    "usage": {"output_tokens": 3},
                },
            ),
            ("message_stop", {"type": "message_stop"}),
        ]
    )


class H(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "spike-mock/1.0"

    def log_message(self, *a):
        pass

    def _do(self, method):
        n = int(self.headers.get("content-length") or 0)
        body = self.rfile.read(n) if n else b""
        with LOCK:
            N["n"] += 1
            idx = N["n"]
            rec = {
                "seq": idx,
                "time": time.strftime("%Y-%m-%dT%H:%M:%S"),
                "method": method,
                "path": self.path,
                "headers": [(k, v) for k, v in self.headers.items()],
                "body_len": len(body),
            }
            with open(A.out, "a", encoding="utf-8") as f:
                f.write(json.dumps(rec, ensure_ascii=False) + "\n")
            os.makedirs(A.raw_dir, exist_ok=True)
            with open(os.path.join(A.raw_dir, f"{idx:03d}.raw"), "wb") as f:
                f.write(body)
        try:
            parsed = json.loads(body.decode()) if body else {}
        except Exception:
            parsed = {}
        model = parsed.get("model") or "claude-sonnet-4-5"
        msg_id = f"msg_spike{idx:04d}"
        if method == "GET":
            payload = json.dumps({"data": [], "has_more": False}).encode()
            ctype = "application/json"
        else:
            mode = A.mode
            if mode == "auto":
                mode = "tool" if idx == 1 else "text"
            stream = bool(parsed.get("stream"))
            if stream:
                payload = reply(model, msg_id, mode, A.tool_name, json.loads(A.tool_input))
                ctype = "text/event-stream; charset=utf-8"
            else:
                content = (
                    [{"type": "tool_use", "id": "toolu_spike0001", "name": A.tool_name,
                      "input": json.loads(A.tool_input)}]
                    if mode == "tool"
                    else [{"type": "text", "text": "ok"}]
                )
                payload = json.dumps(
                    {
                        "id": msg_id,
                        "type": "message",
                        "role": "assistant",
                        "model": model,
                        "content": content,
                        "stop_reason": "tool_use" if mode == "tool" else "end_turn",
                        "stop_sequence": None,
                        "usage": {"input_tokens": 12, "output_tokens": 3},
                    }
                ).encode()
                ctype = "application/json"
        self.send_response(200)
        self.send_header("content-type", ctype)
        self.send_header("cache-control", "no-cache")
        self.send_header("request-id", f"req_spike{idx:04d}")
        self.send_header("content-length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_POST(self):
        self._do("POST")

    def do_GET(self):
        self._do("GET")


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=18905)
    ap.add_argument("--out", default="spike-mock.jsonl")
    ap.add_argument("--raw-dir", default="spike-raw")
    ap.add_argument("--mode", default="text", choices=["text", "tool", "auto"])
    ap.add_argument("--tool-name", default="t1")
    ap.add_argument("--tool-input", default="{}")
    A = ap.parse_args()
    os.makedirs(A.raw_dir, exist_ok=True)
    ThreadingHTTPServer(("127.0.0.1", A.port), H).serve_forever()
