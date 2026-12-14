import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const html = fs.readFileSync(new URL("../web/index.html", import.meta.url), "utf8");
const segment = (start, end) => html.slice(html.indexOf(start), html.indexOf(end, html.indexOf(start)));
const code = segment("const base =", "const storageKey =")
  + segment("async function request(", "function table(")
  + segment("async function loadAll(", "async function action(");
const configPath = "/v8/management/config/plugins/configs/codex-5h-reset";
const api = "/v0/management/plugins/codex-5h-reset";
const original = {enabled: true, priority: 8, store: {version: "example"}, extra: {custom: true}, account_names: {"offline.json": "离线账号"}};
const accounts = [
  {id: "a.json", label: "same@example.com", name: "codex-12345678-same@example.com-team.json"},
  {id: "b.json", label: "same@example.com", name: "codex-87654321-same@example.com-team.json"},
  {id: "nested/filename.backup.JSON", label: "旧凭证", disabled: true},
];
let saved = original, revision = 1, conflict = 412, writes = 0, omitTag = false, onServerRead, failRead;
const tag = () => '"' + revision + '"';
const response = (data, status = 200) => Response.json(data, {status, headers: omitTag ? {} : {ETag: tag()}});
async function fetch(path, options) {
  const headers = options.headers;
  assert.equal(headers.get("Authorization"), "Bearer fake-test");
  if (options.method === "PUT") {
    assert.equal(path, configPath);
    assert.equal(headers.get("Content-Type"), "application/json");
    writes++;
    if (headers.get("If-Match") !== tag()) return response({error: "precondition_failed"}, conflict);
    saved = JSON.parse(options.body);
    revision++;
    return response({status: "ok"});
  }
  assert.equal(headers.has("If-Match"), false);
  if (path === configPath) {
    if (failRead) return response({error: failRead}, 404);
    return saved ? response(saved) : Response.json({error: "not_found"}, {status: 404});
  }
  if (path === "/v8/management/config/server") {
    const snapshot = response({port: 8317});
    onServerRead?.();
    return snapshot;
  }
  assert.ok([api + "/status", api + "/accounts", api + "/logs"].includes(path), path);
  return response({configuration: {}, accounts, logs: []});
}

function page() {
  const nodes = new Map();
  const context = vm.createContext({
    fetch, Headers, AbortController, setTimeout, clearTimeout, activeView: "logs",
    configuration: null, connected: false, settingsDirty: false, tokenSettingsDirty: false, quotaSettingsDirty: false,
    $: id => {
      if (!nodes.has(id)) nodes.set(id, {hidden: true, value: id === "key" ? "fake-test" : ""});
      return nodes.get(id);
    },
    document: {querySelectorAll: () => []},
    fillConfig: cfg => { context.configuration = cfg; },
    rememberKey() {}, renderStatus() {}, fillQuotaConfig() {}, renderAccounts() {}, renderLogs() {}, schedulePoll() {},
  });
  vm.runInContext(code, context);
  return context;
}

for (conflict of [409, 412]) {
  const a = page(), b = page();
  await Promise.all([a.loadAll(), b.loadAll()]);
  b.tokenSettingsDirty = true;
  const old = b.configuration;
  await a.savePluginConfig({...a.configuration, model: "changed"});
  await a.savePluginConfig({...a.configuration, quota_guard_enabled: true});
  const count = writes;
  await assert.rejects(b.savePluginConfig({...old, token_refresh_enabled: true}), /未覆盖/);
  await assert.rejects(b.loadAll(), /未覆盖/, "普通刷新不得给旧草稿换上新版本号");
  assert.equal(b.configuration, old);
  assert.equal(b.tokenSettingsDirty, true);
  assert.equal(b.$("configConflict").hidden, false);
  await assert.rejects(b.savePluginConfig(old), /未覆盖/);
  assert.equal(writes, count + 1, "冲突禁止自动重试或覆盖");
  await b.loadAll(true);
  assert.equal(b.tokenSettingsDirty, false);
  assert.equal(b.$("configConflict").hidden, true);
  assert.equal(b.configuration.model, "changed");
  await b.savePluginConfig({...b.configuration, token_refresh_enabled: true});
  assert.deepEqual(saved, {...original, model: "changed", quota_guard_enabled: true, token_refresh_enabled: true});
}

saved = undefined;
const fresh = page();
await fresh.loadAll();
assert.equal(Object.keys(fresh.configuration).length, 0);
await fresh.savePluginConfig(original);
assert.deepEqual(saved, original);
saved = undefined;
onServerRead = () => { saved = original; revision++; };
await fresh.loadAll();
assert.equal(fresh.configuration.priority, 8, "首次建立配置期间并发创建的数据必须重新读取");
onServerRead = undefined;
failRead = "route_not_found";
await assert.rejects(fresh.readPluginConfig(), /route_not_found/, "不能把其他 404 当成空配置");
failRead = undefined;
omitTag = true;
const count = writes;
await fresh.loadAll();
await assert.rejects(fresh.savePluginConfig({}), /ETag/);
assert.equal(writes, count, "代理未传递 ETag 时不能无条件写入");
console.log("v8 配置验证通过：条件写入、两页并发、草稿、首次配置、异常响应和版本缺失。");
