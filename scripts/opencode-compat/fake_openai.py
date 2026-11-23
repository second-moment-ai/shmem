"""A stand-in OpenAI-compatible model server for the OpenCode compatibility check.

Every chat completion, streamed or not, answers with REPLY (argv[2]), so the
check needs no API key and its outcome doesn't depend on a model. It serves
on 127.0.0.1:PORT (argv[1]) until killed. With a third argument, each request
body is appended to that file as one line, so the check can see what OpenCode
sent the model. With a fourth, a file path, the first request that offers a
`read` tool is answered with a call to read that file, so the check can see a
tool call captured; the reply to the tool's result is REPLY as usual. With a
fifth, BRIEF, a prompt that asks to delegate is answered with a call to the
subagent tool carrying BRIEF as its prompt, so the check can see what is
captured from the subagent's session.
"""
import json
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT, REPLY = int(sys.argv[1]), sys.argv[2]
LOG = sys.argv[3] if len(sys.argv) > 3 and sys.argv[3] else None
READ = sys.argv[4] if len(sys.argv) > 4 else None
BRIEF = sys.argv[5] if len(sys.argv) > 5 else None


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _json(self, body):
        data = json.dumps(body).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        # Model listing, for clients that ask.
        self._json({"object": "list", "data": [{"id": "fake", "object": "model", "owned_by": "test"}]})

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}"
        if LOG:
            with open(LOG, "ab") as f:
                f.write(raw.replace(b"\n", b" ") + b"\n")
        req = json.loads(raw)
        base = {"id": "chatcmpl-fake", "created": int(time.time()), "model": req.get("model", "fake")}
        usage = {"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20}
        call = task_call(req) or read_call(req)
        if call:
            self._tool_call(req, base, usage, call)
            return
        if not req.get("stream"):
            self._json({**base, "object": "chat.completion", "usage": usage, "choices": [
                {"index": 0, "finish_reason": "stop", "message": {"role": "assistant", "content": REPLY}}]})
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        chunk = {**base, "object": "chat.completion.chunk"}
        for delta, finish in (({"role": "assistant", "content": REPLY}, None), ({}, "stop")):
            event = {**chunk, "choices": [{"index": 0, "delta": delta, "finish_reason": finish}]}
            self.wfile.write(b"data: " + json.dumps(event).encode() + b"\n\n")
        self.wfile.write(b"data: " + json.dumps({**chunk, "choices": [], "usage": usage}).encode() + b"\n\n")
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()

    def _tool_call(self, req, base, usage, call):
        tool_calls = [{"index": 0, "id": "call_read_1", "type": "function", "function": call}]
        if not req.get("stream"):
            self._json({**base, "object": "chat.completion", "usage": usage, "choices": [
                {"index": 0, "finish_reason": "tool_calls",
                 "message": {"role": "assistant", "content": None, "tool_calls": tool_calls}}]})
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        chunk = {**base, "object": "chat.completion.chunk"}
        for delta, finish in (({"role": "assistant", "tool_calls": tool_calls}, None), ({}, "tool_calls")):
            event = {**chunk, "choices": [{"index": 0, "delta": delta, "finish_reason": finish}]}
            self.wfile.write(b"data: " + json.dumps(event).encode() + b"\n\n")
        self.wfile.write(b"data: " + json.dumps({**chunk, "choices": [], "usage": usage}).encode() + b"\n\n")
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()


def task_call(req):
    """The subagent call to make, or None: only with BRIEF set, only when the
    person's prompt asks to delegate and the request offers OpenCode's subagent
    tool (task in 1.x, subagent in 2.x), and only before any tool result. The
    subagent's own requests carry BRIEF, and are answered as usual."""
    msgs = req.get("messages", [])
    if not BRIEF or any(m.get("role") == "tool" for m in msgs) or BRIEF in json.dumps(msgs):
        return None
    if "Delegate" not in json.dumps([m for m in msgs if m.get("role") == "user"]):
        return None
    for tool in req.get("tools", []):
        fn = tool.get("function", {})
        if fn.get("name") not in ("task", "subagent"):
            continue
        props = fn.get("parameters", {}).get("properties", {})
        args = {}
        for key in props:
            if key in ("prompt", "message", "task", "instructions"):
                args[key] = BRIEF
            elif key == "description":
                args[key] = "find callers"
            elif key in ("subagent_type", "agent"):
                args[key] = "general"
        return {"name": fn["name"], "arguments": json.dumps(args)}
    return None


def read_call(req):
    """The read call to make, or None: only with READ set, only when the request
    offers a read tool, and only before any tool result is in the conversation."""
    if not READ or any(m.get("role") == "tool" for m in req.get("messages", [])):
        return None
    for tool in req.get("tools", []):
        fn = tool.get("function", {})
        if fn.get("name") == "read":
            props = fn.get("parameters", {}).get("properties", {})
            key = "filePath" if "filePath" in props else "path"
            return {"name": "read", "arguments": json.dumps({key: READ})}
    return None


ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
