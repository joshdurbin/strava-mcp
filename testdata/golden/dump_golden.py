#!/usr/bin/env python3
"""Dump golden MCP tool contract: tools/list schemas + sample call outputs.

Usage: golden-dump.py <binary> <db-path> <out-json>
Deterministic: same DB => byte-identical output text per tool.
"""
import json, subprocess, sys, time

binary, db, out_path = sys.argv[1], sys.argv[2], sys.argv[3]

CALLS = {
    "analyze_progress":     {"type": "Ride", "metric": "distance", "timeframe": "year"},
    "analyze_zones":        {"type": "Ride", "zone_type": "heartrate", "start_date": "2023-01-01", "end_date": "2026-04-18"},
    "check_training_load":  {"type": "Ride", "weeks": 8},
    "compare_periods":      {"period1_start": "2025-01-01", "period1_end": "2025-04-18",
                             "period2_start": "2026-01-01", "period2_end": "2026-04-18", "type": "Ride"},
    "count_activities":     {"type": "Ride", "group_by": "month", "start_date": "2025-01-01", "end_date": "2026-04-18"},
    "find_activities":      {"type": "Ride", "sort_by": "distance", "limit": 5},
    "get_activity_zones":   {"activity_id": 8633573326},
    "get_metrics_summary":  {"type": "Ride", "start_date": "2025-01-01", "end_date": "2026-04-18"},
    "get_personal_records": {"type": "Ride"},
    "get_training_summary": {"type": "Ride", "start_date": "2025-01-01", "end_date": "2026-04-18"},
    # NOTE: get_week_summary only supports "current"/"last"; ISO YYYY-Www silently
    # falls back to a relative last-7-days window (baseline quirk, documented in
    # PLAN.md). Output is relative to run date.
    "get_week_summary":     {"type": "Ride", "week": "last"},
}

requests = [
    {"jsonrpc": "2.0", "id": 1, "method": "initialize",
     "params": {"protocolVersion": "2024-11-05", "capabilities": {},
                "clientInfo": {"name": "golden-dump", "version": "1.0"}}},
    {"jsonrpc": "2.0", "method": "notifications/initialized"},
    {"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}},
]
next_id = 100
for name in sorted(CALLS):
    next_id += 1
    requests.append({"jsonrpc": "2.0", "id": next_id, "method": "tools/call",
                     "params": {"name": name, "arguments": CALLS[name]}})

expected_ids = [r["id"] for r in requests if "id" in r]

repo_root = "/Users/jdurbin/go/src/github.com/joshdurbin/strava-mcp"
proc = subprocess.Popen([binary, "serve", "--port", "0", "--no-sync",
                         "--db-driver", "sqlite", "--db", db],
                        stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                        stderr=subprocess.DEVNULL, text=True, cwd=repo_root)

# Send initialize first, wait for its response, then the rest paced.
def send(msg):
    proc.stdin.write(json.dumps(msg) + "\n")
    proc.stdin.flush()

def recv(msg_id, timeout=30.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        line = proc.stdout.readline()
        if not line:
            raise SystemExit(f"server closed stdout waiting for id {msg_id}")
        line = line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
        except json.JSONDecodeError:
            continue
        if msg.get("id") == msg_id:
            return msg
    raise SystemExit(f"timeout waiting for id {msg_id}")

responses = {}
send(requests[0])  # initialize
responses[1] = recv(1)
for req in requests[1:]:
    send(req)
    if "id" in req:
        responses[req["id"]] = recv(req["id"])

try:
    proc.stdin.close()
    proc.wait(timeout=10)
except Exception:
    proc.kill()

init = responses.get(1)
tools_list = responses.get(2, {}).get("result", {}).get("tools", [])
tools_list = sorted(tools_list, key=lambda t: t["name"])

golden = {
    "_meta": {
        "binary": binary,
        "server_info": (init or {}).get("result", {}).get("serverInfo"),
        "tool_count": len(tools_list),
        "db_sha256": None,
    },
    "tools_list": tools_list,
    "call_samples": {},
}

import hashlib
golden["_meta"]["db_sha256"] = hashlib.sha256(open(db, "rb").read()).hexdigest()

call_id = 100
for name in sorted(CALLS):
    call_id += 1
    resp = responses.get(call_id)
    if resp is None or "error" in resp:
        golden["call_samples"][name] = {"args": CALLS[name], "error": resp}
        continue
    result = resp.get("result", {})
    entry = {"args": CALLS[name], "isError": result.get("isError", False)}
    for i, c in enumerate(result.get("content", [])):
        # store the text payload verbatim (byte-exact for golden diff)
        entry["content_text"] = c.get("text")
    if "structuredContent" in result:
        entry["structuredContent"] = result["structuredContent"]
    golden["call_samples"][name] = entry

with open(out_path, "w") as f:
    json.dump(golden, f, indent=2, sort_keys=False)
    f.write("\n")

print(f"wrote {out_path}: {len(tools_list)} tools, {len(golden['call_samples'])} call samples")
for name, e in golden["call_samples"].items():
    if e.get("isError") or "error" in e:
        print(f"  WARNING {name}: error result -> {json.dumps(e)[:200]}")