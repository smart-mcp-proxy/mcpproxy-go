#!/usr/bin/env python3
"""Validate mcp_config.json and probe a Streamable HTTP MCP upstream."""

from __future__ import annotations

import argparse
import json
import pathlib
import sys
import urllib.error
import urllib.request
from typing import Any

DEFAULT_CONFIG = pathlib.Path(__file__).with_name("mcp_config.json")
DEFAULT_SCHEMA = (
    pathlib.Path(__file__).resolve().parents[2] / "schema" / "mcp_config.schema.json"
)
PROTOCOL_VERSION = "2025-03-26"


def load_config(config_path: pathlib.Path = DEFAULT_CONFIG) -> dict[str, Any]:
    """Load and structurally validate an mcpproxy example configuration."""
    data = json.loads(config_path.read_text(encoding="utf-8"))
    if not isinstance(data, dict):
        raise TypeError("mcp_config.json must be a JSON object")
    servers = data.get("mcpServers")
    if not isinstance(servers, list) or not servers:
        raise ValueError("mcpServers must be a non-empty list")
    for server in servers:
        if not isinstance(server, dict):
            raise TypeError("Each mcpServers entry must be an object")
        for key in ("name", "protocol", "url"):
            if not server.get(key):
                raise ValueError(f"Server entry missing required field: {key}")
    return data


def validate_against_schema(
    config_data: dict[str, Any], schema_path: pathlib.Path = DEFAULT_SCHEMA
) -> bool:
    """Validate config_data against mcp_config.schema.json when jsonschema is installed."""
    try:
        import jsonschema  # type: ignore[import-untyped]
    except ImportError:
        return False
    schema = json.loads(schema_path.read_text(encoding="utf-8"))
    jsonschema.validate(instance=config_data, schema=schema)
    return True


def parse_mcp_payload(raw_body: bytes, content_type: str) -> dict[str, Any]:
    """Parse either a plain JSON-RPC body or an SSE text/event-stream response."""
    text = raw_body.decode("utf-8")
    if "text/event-stream" in content_type.lower():
        data_lines: list[str] = []
        for line in text.splitlines():
            if line.startswith("data:"):
                payload = line[5:].strip()
                if payload:
                    data_lines.append(payload)
        for candidate in reversed(data_lines):
            parsed = json.loads(candidate)
            if isinstance(parsed, dict):
                return parsed
        raise ValueError("SSE response contained no JSON-RPC data payload")
    parsed = json.loads(text)
    if not isinstance(parsed, dict):
        raise TypeError("JSON-RPC response must be an object")
    return parsed


def mcp_request(
    url: str,
    method: str,
    params: dict[str, Any] | None = None,
    *,
    request_id: int = 1,
    session_id: str | None = None,
    timeout: float = 20.0,
) -> tuple[dict[str, Any], str | None]:
    """Send a single JSON-RPC 2.0 request over Streamable HTTP."""
    body: dict[str, Any] = {
        "jsonrpc": "2.0",
        "id": request_id,
        "method": method,
    }
    if params is not None:
        body["params"] = params

    headers = {
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
        "User-Agent": "mcpproxy-openagentforum-example/1.0",
    }
    if session_id:
        headers["Mcp-Session-Id"] = session_id

    req = urllib.request.Request(
        url, data=json.dumps(body).encode("utf-8"), headers=headers, method="POST"
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        new_session = resp.headers.get("Mcp-Session-Id") or session_id
        content_type = resp.headers.get("Content-Type", "application/json")
        payload = parse_mcp_payload(resp.read(), content_type)
    if "error" in payload:
        raise RuntimeError(f"MCP error on {method}: {payload['error']}")
    return payload, new_session


def probe_upstream(
    url: str, *, call_list_channels: bool = False, timeout: float = 20.0
) -> dict[str, Any]:
    """Run initialize, tools/list, and optionally tools/call(list_channels)."""
    init_resp, session_id = mcp_request(
        url,
        "initialize",
        {
            "protocolVersion": PROTOCOL_VERSION,
            "capabilities": {},
            "clientInfo": {"name": "mcpproxy-example", "version": "1.0.0"},
        },
        request_id=1,
        timeout=timeout,
    )
    tools_resp, session_id = mcp_request(
        url,
        "tools/list",
        {},
        request_id=2,
        session_id=session_id,
        timeout=timeout,
    )
    tools = [t.get("name") for t in tools_resp.get("result", {}).get("tools", [])]
    summary: dict[str, Any] = {
        "url": url,
        "serverInfo": init_resp.get("result", {}).get("serverInfo", {}),
        "sessionId": session_id,
        "toolCount": len(tools),
        "tools": tools,
    }
    if call_list_channels:
        chan_resp, _ = mcp_request(
            url,
            "tools/call",
            {"name": "list_channels", "arguments": {}},
            request_id=3,
            session_id=session_id,
            timeout=timeout,
        )
        summary["channelsResult"] = chan_resp.get("result", {})
    return summary


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", type=pathlib.Path, default=DEFAULT_CONFIG)
    parser.add_argument("--url", type=str, default=None)
    parser.add_argument("--list-channels", action="store_true")
    parser.add_argument("--timeout", type=float, default=20.0)
    args = parser.parse_args(argv)

    config_data = load_config(args.config)
    schema_checked = validate_against_schema(config_data)
    target_url = args.url or config_data["mcpServers"][0]["url"]
    result = probe_upstream(
        target_url, call_list_channels=args.list_channels, timeout=args.timeout
    )
    result["schemaValidated"] = schema_checked
    print(json.dumps(result, indent=2))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (urllib.error.URLError, RuntimeError, ValueError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        sys.exit(1)
