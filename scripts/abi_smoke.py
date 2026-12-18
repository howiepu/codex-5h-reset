#!/usr/bin/env python3
"""用模拟 CPA 回调加载真实共享库；不会访问网络或真实账号。"""
import argparse
import base64
import ctypes as C
import json
import re
import tempfile
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path


class Buffer(C.Structure):
    _fields_ = [("ptr", C.c_void_p), ("len", C.c_size_t)]


HostCall = C.CFUNCTYPE(C.c_int, C.c_void_p, C.c_char_p, C.c_void_p, C.c_size_t, C.POINTER(Buffer))
Free = C.CFUNCTYPE(None, C.c_void_p, C.c_size_t)
PluginCall = C.CFUNCTYPE(C.c_int, C.c_char_p, C.c_void_p, C.c_size_t, C.POINTER(Buffer))
Shutdown = C.CFUNCTYPE(None)


class HostAPI(C.Structure):
    _fields_ = [("abi_version", C.c_uint32), ("host_ctx", C.c_void_p), ("call", HostCall), ("free_buffer", Free)]


class PluginAPI(C.Structure):
    _fields_ = [("abi_version", C.c_uint32), ("call", PluginCall), ("free_buffer", Free), ("shutdown", Shutdown)]


class FakeCPA:
    def __init__(self, path):
        self.buffers, self.requests, self.errors = {}, [], []
        self.allocations = self.frees = 0
        self.model_delay = 0
        self.status_codes = {"a": 200, "b": 204}
        now = datetime.now(timezone.utc)
        self.credentials = {id_: {"type": "codex", "access_token": "fake-access-" + id_, "refresh_token": "fake-refresh-" + id_, "expired": (now + timedelta(days=days)).isoformat(), "last_refresh": (now - timedelta(days=2)).isoformat()} for id_, days in [("a", 7), ("b", 4)]}
        for id_, credential in self.credentials.items():
            credential["account_id"] = "fake-account-" + id_
        self.callback = HostCall(self.host_call)
        self.free_callback = Free(self.host_free)
        self.host = HostAPI(1, None, self.callback, self.free_callback)
        self.api = PluginAPI()
        self.library = C.CDLL(str(Path(path).resolve()))
        init = self.library.cliproxy_plugin_init
        init.argtypes, init.restype = [C.POINTER(HostAPI), C.POINTER(PluginAPI)], C.c_int
        assert init(None, C.byref(self.api)) != 0
        assert init(C.byref(self.host), C.byref(self.api)) == 0
        assert self.api.abi_version == 1

    def host_call(self, _, method, raw, length, out):
        try:
            method = method.decode()
            request = json.loads(C.string_at(raw, length))
            if method == "host.auth.list":
                result = {"files": [{"id": "b", "name": "b.json", "auth_index": "b", "label": "模拟账号 B", "provider": "codex", "unavailable": True, "status": "cooldown"}, {"id": "a", "name": "a.json", "auth_index": "a", "label": "模拟账号 A", "provider": "codex", "status": "active"}, {"id": "disabled", "label": "已停用模拟账号", "provider": "codex", "disabled": True}, {"id": "other", "provider": "gemini"}]}
            elif method == "host.auth.get":
                result = {"json": self.credentials[request["auth_index"]]}
            elif method == "host.auth.models":
                result = {"credentials": [{"id": "a", "provider": "codex", "models": ["gpt-5.6-luna", "gpt-6-luna"]}, {"id": "b", "provider": "codex", "models": ["gpt-6-luna"]}, {"id": "disabled", "provider": "codex", "models": []}]}
            elif method == "host.model.execute":
                picked = self.call("scheduler.pick", {"Candidates": [{"ID": request["auth_id"], "Provider": "codex"}], "Options": {"Metadata": {"caller_scope": request.get("caller_scope", "")}}})
                if request["auth_id"] in picked["exclude_candidates"]:
                    result = {"status_code": 429}
                else:
                    self.requests.append(request)
                    time.sleep(self.model_delay)
                    result = {"status_code": self.status_codes[request["auth_id"]], "body": base64.b64encode(b"not a generated completion").decode()}
            elif method == "host.log":
                result = {}
            else:
                raise AssertionError("不应增加其他宿主调用：" + method)
            response = {"ok": True, "result": result}
        except Exception as exc:
            self.errors.append(str(exc))
            response = {"ok": False, "error": {"code": "mock_error", "message": "模拟 CPA 错误"}}
        buffer = C.create_string_buffer(json.dumps(response).encode())
        ptr = C.addressof(buffer)
        self.buffers[ptr] = buffer
        self.allocations += 1
        out[0].ptr, out[0].len = ptr, len(buffer.value)
        return 0

    def host_free(self, ptr, _):
        if ptr not in self.buffers:
            self.errors.append("宿主缓冲区被重复释放")
        else:
            del self.buffers[ptr]
            self.frees += 1

    def call(self, method, request=None):
        payload = json.dumps(request or {}).encode()
        raw, response = C.create_string_buffer(payload), Buffer()
        code = self.api.call(method.encode(), raw, len(payload), C.byref(response))
        try:
            envelope = json.loads(C.string_at(response.ptr, response.len))
        finally:
            self.api.free_buffer(response.ptr, response.len)
        assert code == 0 and envelope["ok"], envelope
        assert not self.errors, self.errors
        return envelope["result"]

    def management(self, method, path, body=None, query=None, headers=None):
        request = {"Method": method, "Path": path, "Query": query or {}, "Headers": headers or {}}
        if body is not None:
            request["Body"] = base64.b64encode(body).decode()
        response = self.call("management.handle", request)
        body = base64.b64decode(response["Body"])
        return response["StatusCode"], body


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("library", type=Path)
    parser.add_argument("expected_version", nargs="?")
    args = parser.parse_args()
    cpa = FakeCPA(args.library)
    with tempfile.TemporaryDirectory(prefix="codex-5h-reset-abi-") as temp:
        state = Path(temp) / "history.json"
        config = "enabled: true\nmodel: gpt-5.6-luna\nprompt: ABI-smoke-only\nstate_file: " + json.dumps(str(state)) + "\n"
        lifecycle = {"config_yaml": base64.b64encode(config.encode()).decode()}
        metadata = cpa.call("plugin.register", lifecycle)["metadata"]
        assert metadata["Name"] == "Codex 5H Reset"
        if args.expected_version:
            assert metadata["Version"] == args.expected_version, metadata
        routes = cpa.call("management.register")
        assert len(routes["routes"]) == 9 and len(routes["resources"]) == 1
        assert {"Method": "POST", "Path": "/plugins/codex-5h-reset/test-model"} in routes["routes"]
        base = "/v0/management/plugins/codex-5h-reset"
        code, html = cpa.management("GET", "/v0/resource/plugins/codex-5h-reset/status")
        assert code == 200 and b"<html" in html and b"ABI-smoke-only" not in html
        assert not cpa.requests, "注册插件时不得自动预热"
        code, raw = cpa.management("POST", base + "/connection", b'{"url":"http://127.0.0.1:8317"}', headers={"Authorization": ["Bearer fake-cache-key"]})
        assert code == 200 and json.loads(raw)["cached"]
        assert Path(str(state) + ".connection.json").stat().st_mode & 0o777 == 0o600
        _, status = cpa.management("GET", base + "/status")
        assert json.loads(status)["connection"]["cached"] and b"fake-cache-key" not in status
        assert cpa.management("POST", base + "/test-notification", b"{}")[0] == 400
        assert not cpa.requests, "测试通知不得执行模型"
        code, raw = cpa.management("GET", base + "/token-refresh")
        plan = json.loads(raw)
        assert code == 200 and plan["enabled"] is False and plan["lead_hours"] == 120
        assert len(plan["accounts"]) == 3 and all(row.get("expires_at") and row.get("planned_at") for row in plan["accounts"] if row["id"] != "disabled")
        assert all(row.get("last_refresh") and row.get("refresh_source") == "cpa" and not row.get("last_attempt") for row in plan["accounts"] if row["id"] != "disabled")
        assert b"fake-access" not in raw and b"fake-refresh" not in raw, "刷新计划不得输出账号令牌"
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            if "a" in json.loads(state.read_text()).get("token_refresh", {}).get("observed", {}):
                break
            time.sleep(0.01)
        else:
            raise AssertionError("后台观察未建立基线")
        now = datetime.now(timezone.utc)
        cpa.credentials["a"] = {**cpa.credentials["a"], "access_token": "fake-external-update", "last_refresh": now.isoformat(), "expired": (now + timedelta(days=10)).isoformat()}
        assert cpa.management("POST", base + "/connection", b'{"url":"http://127.0.0.1:8317"}', headers={"Authorization": ["Bearer fake-cache-key"]})[0] == 200
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            _, raw_logs = cpa.management("GET", base + "/logs")
            observed = [row for row in json.loads(raw_logs)["logs"] if row["event"] == "token_refresh.observed"]
            if observed:
                break
            time.sleep(0.01)
        else:
            raise AssertionError("CPA 更新未写入插件运行日志")
        assert len(observed) == 1 and observed[0]["fields"]["refresh_source"] == "cpa" and not cpa.requests
        assert "fake-external-update" not in raw_logs.decode(), "插件运行日志不得输出令牌"
        code, raw = cpa.management("GET", base + "/accounts")
        accounts = json.loads(raw)["accounts"]
        assert code == 200 and [a["id"] for a in accounts] == ["a", "b", "disabled"]
        assert accounts[0]["models"] == ["gpt-5.6-luna", "gpt-6-luna"] and accounts[2]["models"] == []
        assert "gpt-5.6-luna" not in accounts[1]["models"], "未注册模型的账号仍应保留并交给 CPA 执行"
        code, raw = cpa.management("POST", base + "/run")
        data = json.loads(raw)
        assert code == 200 and len(data["results"]) == 2, data
        assert all(row["success"] for row in data["results"]), data
        assert [req["auth_id"] for req in cpa.requests] == ["a", "b"]
        for req in cpa.requests:
            assert req["entry_protocol"] == req["exit_protocol"] == "openai"
            assert req["forced_provider"] == "codex" and req["stream"] is False
            assert req["model"] == "gpt-5.6-luna"
            assert req["headers"] == {"Content-Type": ["application/json"]}
            body = json.loads(base64.b64decode(req["body"]))
            assert body == {"model": "gpt-5.6-luna", "stream": False, "messages": [{"role": "user", "content": "ABI-smoke-only"}]}, body
        code, raw = cpa.management("POST", base + "/run", b'{"request_id":"abi-selected-once","auth_ids":["b"]}')
        assert code == 200 and [r["auth_id"] for r in json.loads(raw)["results"]] == ["b"]
        before = len(cpa.requests)
        code, raw = cpa.management("POST", base + "/run", b'{"request_id":"abi-selected-once","auth_ids":["b"]}')
        assert code == 200 and json.loads(raw)["duplicate"] and len(cpa.requests) == before
        stored = json.loads(state.read_text())
        assert stored["schema_version"] == 1 and len(stored["last_results"]) == 1
        assert len(list((state.parent / "logs").glob("*.jsonl"))) == 1
        random_config = config.replace("prompt: ABI-smoke-only", "prompt: ''") + "random_arithmetic: true\n"
        cpa.call("plugin.reconfigure", {"config_yaml": base64.b64encode(random_config.encode()).decode()})
        before = len(cpa.requests)
        assert cpa.management("POST", base + "/run")[0] == 200
        assert len(cpa.requests) == before + 2
        for req in cpa.requests[before:]:
            assert req["entry_protocol"] == req["exit_protocol"] == "openai-response"
            assert req["auth_id"] in {"a", "b"} and req["forced_provider"] == "codex" and req["stream"] is False
            assert req["headers"]["X-Openai-Internal-Codex-Responses-Lite"] == ["true"]
            body = json.loads(base64.b64decode(req["body"]))
            assert re.fullmatch(r"[1-9][+*/-][1-9]|[1-9] [+*/-] [1-9]", body["input"]), body
            assert body["reasoning"] == {"effort": "low", "context": "all_turns"}
            assert body["text"] == {"verbosity": "low"} and body["tool_choice"] == "none" and body["tools"] == []
            assert body["store"] is False and body["stream"] is False and "messages" not in body
        cpa.call("plugin.quiesce")
        assert cpa.management("POST", base + "/run")[0] == 409
        cpa.call("plugin.reconfigure", lifecycle)
        assert json.loads(cpa.management("GET", base + "/status")[1])["history"]["last_run"]
        cpa.call("plugin.quiesce")
        Path(str(state) + ".connection.json").unlink()
        protected = config + "quota_guard_enabled: true\nquota_guard_accounts: {a: {five_hour_min_remaining: 20, weekly_min_remaining: 10}}\n"
        registration = cpa.call("plugin.reconfigure", {"config_yaml": base64.b64encode(protected.encode()).decode()})
        assert registration["capabilities"]["scheduler"] and registration["capabilities"]["usage_plugin"]
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            quota = json.loads(cpa.management("GET", base + "/status")[1])["quota_guard"]["accounts"][0]
            if quota.get("error_kind") == "quota_query":
                break
            time.sleep(0.01)
        else:
            raise AssertionError("缺少后台连接时应展示额度查询错误")
        before = len(cpa.requests)
        code, raw = cpa.management("POST", base + "/run", b'{"auth_ids":["a"]}')
        row = json.loads(raw)["results"][0]
        assert code == 200 and row["status"] == "failed" and row["error_kind"] == "quota_query" and len(cpa.requests) == before
        cpa.call("plugin.reconfigure", {"config_yaml": base64.b64encode((protected + "warmup_quota_check: false\n").encode()).decode()})
        code, raw = cpa.management("POST", base + "/run", b'{"auth_ids":["a"]}')
        assert code == 200 and json.loads(raw)["results"][0]["success"] and len(cpa.requests) == before + 1
        scope = cpa.requests[-1]["caller_scope"]
        assert scope and "X-Codex-5H-Reset-Quota-Bypass" not in cpa.requests[-1]["headers"]
        for replay in ["", scope, "forged-warmup"]:
            selection = cpa.call("scheduler.pick", {"Candidates": [{"ID": "a", "Provider": "codex"}], "Options": {"Metadata": {"caller_scope": replay}}})
            assert selection == {"handled": False, "exclude_candidates": ["a"]}, selection
        cpa.call("plugin.shutdown")
        cpa.api.shutdown()
        assert not cpa.buffers and cpa.allocations == cpa.frees and not cpa.errors, cpa.errors
    print("ABI 验证通过：共享库、管理路由、预热额度开关、内部临时授权与普通请求保护、持久化与停止。")


if __name__ == "__main__":
    main()
