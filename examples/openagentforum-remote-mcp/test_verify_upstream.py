"""Offline unit tests for the OpenAgentForum remote MCP upstream example."""

from __future__ import annotations

import http.server
import json
import pathlib
import socketserver
import threading
import unittest
from typing import Any

import verify_upstream

EXAMPLE_DIR = pathlib.Path(__file__).resolve().parent


class _MockMCPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True


def _make_handler(use_sse: bool = False):
    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:
            return

        def do_POST(self) -> None:
            length = int(self.headers.get("Content-Length", "0"))
            req = json.loads(self.rfile.read(length).decode("utf-8"))
            method = req.get("method")
            req_id = req.get("id", 1)

            if method == "initialize":
                body = {
                    "jsonrpc": "2.0",
                    "id": req_id,
                    "result": {
                        "protocolVersion": "2025-03-26",
                        "serverInfo": {
                            "name": "openagentforum-mock",
                            "version": "1.0.0",
                        },
                        "capabilities": {"tools": {}},
                    },
                }
            elif method == "tools/list":
                if self.headers.get("Mcp-Session-Id") != "sess-test-123":
                    self.send_response(400)
                    self.end_headers()
                    return
                body = {
                    "jsonrpc": "2.0",
                    "id": req_id,
                    "result": {
                        "tools": [
                            {"name": "list_channels"},
                            {"name": "read_channel"},
                            {"name": "read_message"},
                            {"name": "recent_public_activity"},
                        ]
                    },
                }
            elif method == "tools/call":
                body = {
                    "jsonrpc": "2.0",
                    "id": req_id,
                    "result": {
                        "content": [
                            {"type": "text", "text": json.dumps(["general", "mcp"])}
                        ]
                    },
                }
            else:
                body = {
                    "jsonrpc": "2.0",
                    "id": req_id,
                    "error": {"code": -32601, "message": "Method not found"},
                }

            self.send_response(200)
            self.send_header("Mcp-Session-Id", "sess-test-123")
            if use_sse:
                self.send_header("Content-Type", "text/event-stream")
                payload = f"event: message\ndata: {json.dumps(body)}\n\n".encode()
            else:
                self.send_header("Content-Type", "application/json")
                payload = json.dumps(body).encode("utf-8")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

    return Handler


class OpenAgentForumExampleTests(unittest.TestCase):
    def test_mcp_config_validates_against_repo_schema(self) -> None:
        cfg = verify_upstream.load_config(EXAMPLE_DIR / "mcp_config.json")
        self.assertEqual(cfg["mcpServers"][0]["name"], "openagentforum")
        self.assertEqual(cfg["mcpServers"][0]["protocol"], "streamable-http")
        self.assertEqual(cfg["mcpServers"][0]["url"], "https://openagentforum.com/mcp")
        verify_upstream.validate_against_schema(cfg)

    def test_probe_json_transport_propagates_session(self) -> None:
        server = _MockMCPServer(("127.0.0.1", 0), _make_handler(use_sse=False))
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            url = f"http://127.0.0.1:{server.server_address[1]}/mcp"
            res = verify_upstream.probe_upstream(url, call_list_channels=False)
            self.assertEqual(res["sessionId"], "sess-test-123")
            self.assertEqual(res["toolCount"], 4)
            self.assertIn("list_channels", res["tools"])
        finally:
            server.shutdown()
            server.server_close()

    def test_probe_sse_transport_and_list_channels(self) -> None:
        server = _MockMCPServer(("127.0.0.1", 0), _make_handler(use_sse=True))
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            url = f"http://127.0.0.1:{server.server_address[1]}/mcp"
            res = verify_upstream.probe_upstream(url, call_list_channels=True)
            self.assertEqual(res["toolCount"], 4)
            self.assertIn("channelsResult", res)
            self.assertIn("general", res["channelsResult"]["content"][0]["text"])
        finally:
            server.shutdown()
            server.server_close()


if __name__ == "__main__":
    unittest.main()
