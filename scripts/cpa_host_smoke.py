#!/usr/bin/env python3
"""用真实 CPA 宿主检查加载、管理路由和重配置；隔离账号与配置，不发送模型请求。"""
import argparse
import json
import os
import platform
import shutil
import signal
import socket
import subprocess
import tempfile
import time
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("cpa", type=Path)
parser.add_argument("library", type=Path)
parser.add_argument("expected_version")
args = parser.parse_args()
cpa, library = args.cpa.resolve(strict=True), args.library.resolve(strict=True)
system = platform.system().lower()
arch = {"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[platform.machine()]

with tempfile.TemporaryDirectory(prefix="codex-5h-reset-cpa-") as temp:
    root = Path(temp)
    plugins = root / "plugins" / system / arch
    plugins.mkdir(parents=True)
    shutil.copy2(library, plugins / library.name)
    (root / "auths").mkdir()
    with socket.socket() as reservation:
        reservation.bind(("127.0.0.1", 0))
        port = reservation.getsockname()[1]
    config = {
        "host": "127.0.0.1", "port": port, "auth-dir": str(root / "auths"),
        "remote-management": {"allow-remote": False, "secret-key": "local-host-smoke-key", "disable-control-panel": True},
        "api-keys": ["local-host-smoke-client-key"],
        "plugins": {"enabled": True, "dir": str(root / "plugins"), "configs": {
            "codex-5h-reset": {"enabled": True, "quota_guard_enabled": True, "quota_guard_accounts": {},
                               "token_refresh_enabled": False, "schedules": [], "state_file": str(root / "history.json")}
        }},
    }
    config_file = root / "config.yaml"
    config_file.write_text(json.dumps(config), encoding="utf-8")
    config_file.chmod(0o600)
    log_file = root / "server.log"
    with log_file.open("w") as log:
        environment = {k: v for k, v in os.environ.items() if k in ("PATH", "HOME", "TMPDIR", "LANG", "LC_ALL")}
        process = subprocess.Popen([str(cpa), "--config", str(config_file), "--local-model"],
                                   cwd=root, env=environment, stdout=log, stderr=subprocess.STDOUT)
        try:
            base = f"http://127.0.0.1:{port}"
            api = "/v0/management/plugins/codex-5h-reset"
            config_path = "/v8/management/config/plugins/configs/codex-5h-reset"

            def call(path, body=None, method=None, authenticated=True, if_match=None):
                headers = {"Content-Type": "application/json"}
                if if_match:
                    headers["If-Match"] = if_match
                if authenticated:
                    headers["Authorization"] = "Bearer local-host-smoke-key"
                request = Request(base + path, data=json.dumps(body).encode() if body is not None else None,
                                  headers=headers, method=method)
                try:
                    with urlopen(request, timeout=3) as response:
                        return response.status, response.read(), response.headers.get("ETag")
                except HTTPError as error:
                    return error.code, error.read(), error.headers.get("ETag")

            deadline = time.monotonic() + 20
            while True:
                try:
                    code, raw, _ = call(api + "/status")
                    if code == 200:
                        break
                except (URLError, TimeoutError):
                    pass
                assert process.poll() is None, "CPA 提前退出"
                assert time.monotonic() < deadline, "真实 CPA 未成功加载插件"
                time.sleep(0.1)

            status = json.loads(raw)
            assert status["version"] == args.expected_version, status
            assert status["quota_guard"]["enabled"] and not status["running"], status
            assert not status["history"].get("last_run"), "启动不得补发预热"
            assert call(api + "/status", authenticated=False)[0] == 401
            missing = {"auth_id": "missing.json", "model": "mock-model"}
            assert call(api + "/test-model", missing, authenticated=False)[0] == 401
            assert call(api + "/test-model", missing)[0] == 409
            code, resource, _ = call("/v0/resource/plugins/codex-5h-reset/status", authenticated=False)
            assert code == 200 and b"<html" in resource and config_path.encode() in resource
            for path, field in (("/accounts", "accounts"), ("/token-refresh", "accounts"), ("/logs", "logs")):
                code, raw, _ = call(api + path)
                assert code == 200 and isinstance(json.loads(raw)[field], list), (path, code)
            code, raw, _ = call("/v8/management/config/server")
            assert code == 200 and json.loads(raw)["port"] == port
            # 空凭证目录中只能命中缺失账号分支，区分路由缺失和凭证缺失。
            code, raw, _ = call("/v8/management/credentials/refresh", {"name": "missing.json", "auth_index": "missing"}, "POST")
            assert code == 404 and json.loads(raw)["error"] == "auth file not found"
            deadline = time.monotonic() + 20
            # HTTP 监听早于配置监听器就绪，等待宿主完整启动后再保存。
            while "file watcher started for config" not in log_file.read_text():
                assert process.poll() is None and time.monotonic() < deadline, "CPA 配置监听器未就绪"
                time.sleep(0.1)
            code, raw, etag = call(config_path)
            assert code == 200 and etag and etag.startswith('"')
            plugin_config = json.loads(raw)
            assert plugin_config["enabled"] and plugin_config["schedules"] == []
            for enabled in (False, True):
                old_etag = etag
                plugin_config["quota_guard_enabled"] = enabled
                if not enabled:
                    same_email = "user@example.com-team.json"
                    plugin_config["account_names"] = {"codex-a-" + same_email: "主账号", "codex-b-" + same_email: "备用账号"}
                else:
                    del plugin_config["account_names"]
                code, raw, etag = call(config_path, plugin_config, "PUT", if_match=old_etag)
                assert code == 200 and json.loads(raw)["status"] == "ok" and etag and etag != old_etag, (code, raw)
                stale = {**plugin_config, "quota_guard_enabled": not enabled}
                assert call(config_path, stale, "PUT", if_match=old_etag)[0] == 412
                code, raw, current_etag = call(config_path)
                assert code == 200 and current_etag == etag and json.loads(raw) == plugin_config
                deadline = time.monotonic() + 10
                while True:
                    code, raw, _ = call(api + "/status")
                    if code == 200 and json.loads(raw)["quota_guard"]["enabled"] == enabled:
                        break
                    assert time.monotonic() < deadline, "CPA 热重配置未生效"
                    time.sleep(0.1)
            print("真实 CPA 宿主验证通过：加载、鉴权、插件路由、v8 凭证接口、条件写入与额度保护热重配置。")
        except BaseException:
            print(log_file.read_text()[-6000:])
            raise
        finally:
            if process.poll() is None:
                process.send_signal(signal.SIGINT)
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
