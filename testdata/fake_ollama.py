"""A tiny stand-in for the Ollama API, for smoke tests. Usage: fake_ollama.py HOST PORT"""
import json
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def send(self, body, ctype="application/json", status=200):
        data = body.encode()
        self.send_response(status)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/":
            return self.send("Ollama is running", "text/plain")
        if self.path == "/api/version":
            return self.send('{"version":"0.0.0-fake"}')
        if self.path == "/api/tags":
            return self.send('{"models":[{"name":"llama3.2:latest"},{"name":"qwen2.5:7b"}]}')
        self.send("not found", "text/plain", 404)

    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        req = json.loads(self.rfile.read(n) or b"{}")
        model = req.get("model", "")
        if self.path in ("/api/pull", "/api/delete"):
            return self.send('{"status":"success"}')
        self.send_response(200)
        self.send_header("Content-Type", "application/x-ndjson")
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()

        def chunk(obj):
            line = (json.dumps(obj) + "\n").encode()
            self.wfile.write(b"%x\r\n%s\r\n" % (len(line), line))
            self.wfile.flush()

        for word in ["The ", "sky ", "is ", "blue."]:
            chunk({"model": model, "message": {"role": "assistant", "content": word}, "done": False})
            time.sleep(0.02)
        chunk({"model": model, "done": True, "prompt_eval_count": 31, "eval_count": 4})
        self.wfile.write(b"0\r\n\r\n")


ThreadingHTTPServer((sys.argv[1], int(sys.argv[2])), Handler).serve_forever()
