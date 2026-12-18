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

// 使用管理页的实际编辑事件和 v8 条件写入，模拟重复邮箱、离线规则和并发修改。
omitTag = false;
const tab = page(), selected = new Set(["b.json"]);
const element = () => ({
  children: [], events: {}, dataset: {}, scrollTop: 0,
  addEventListener(event, fn) { this.events[event] = fn; },
  append(...items) { this.children.push(...items); },
  replaceChildren() { this.children = []; },
  focus() {}, setAttribute() {}, querySelector() { return null; }, querySelectorAll() { return []; },
});
const nodes = new Map();
tab.$ = id => {
  if (!nodes.has(id)) nodes.set(id, {...element(), value: id === "key" ? "fake-test" : "", hidden: true});
  return nodes.get(id);
};
const tables = new Map(), quotaTitle = {};
tab.$("quotaRules").append({dataset: {id: "b.json"}, querySelector: () => quotaTitle});
Object.assign(tab, {
  selected, currentStatus: {configuration: {}}, renderModelOptions() {}, renderControls() {}, notice() {},
  table: (target, headings, rows) => tables.set(target, rows), formatTime: value => value, expandable: value => JSON.parse(value),
  eventNames: {}, fieldNames: {auth_id: "账号 ID", label: "账号名称"}, logsSignature: "",
  tokenStatus: {enabled: true, accounts, next_account: accounts[0].label, next_account_id: "b.json"},
  action: (_button, _message, fn) => fn(),
});
tab.document.createElement = element;
vm.runInContext(segment("function canWarm(", "function renderModelHint(")
  + segment("function accountAlias(", "function addSchedule(")
  + segment("function renderTokenRefresh(", "async function loadTokenRefresh(")
  + segment("function renderQuotaRuleNames(", "function fillQuotaConfig("), tab);
const cards = () => tab.$("accounts").children;
const control = index => cards()[index].children[0].children[0];
const edit = (index, value) => { control(index).value = value; control(index).events.input(); };
const click = id => tab.$(id).events.click();
await tab.loadAll();
assert.deepEqual(cards().map(card => card.children[1].textContent),
  ["codex-12345678-same@example.com-team", "codex-87654321-same@example.com-team", "filename.backup"]);
assert.equal(control(2).disabled, true);
click("editAccountNames");
edit(0, " 团队一 "); edit(1, "团队二");
assert.equal(tab.hasDraft(), true);
await tab.loadAll();
assert.equal(control(1).value, "团队二");
const logs = [
  {fields: {auth_id: "a.json", label: accounts[0].label}, event: "warmup.credential", level: "info"},
  {fields: {auth_id: "b.json"}, event: "quota_guard.query_failed", level: "warn"},
];
const rawLogs = JSON.stringify(logs);
tab.logEntries = logs;
tab.$("logDay").value = "2026-12-14";
tab.renderLogs();
assert.equal(tables.get("logs")[0][3], "b.json", "草稿不应影响日志显示");
await click("saveAccountNames");
assert.deepEqual(saved, {...original, account_names: {...original.account_names, "a.json": "团队一", "b.json": "团队二"}});
assert.equal(quotaTitle.textContent, "团队二", "保存时应立即同步额度规则标题");
assert.equal(tab.$("nextTokenAccount").textContent, "团队二", "同邮箱下次刷新必须按凭证 ID 匹配");
assert.deepEqual(Array.from(tables.get("tokenRefreshAccounts"), row => row[0]), ["团队一", "团队二", "旧凭证"]);
assert.deepEqual(Array.from(tables.get("logs"), row => row[3]), ["团队二", "团队一"], "改名应更新已载入的归档");
assert.equal(tables.get("logs")[0][5]["账号 ID"], "b.json");
assert.equal(tables.get("logs")[0][5]["自定义名称"], "团队二");
for (const term of ["团队二", "B.json"]) {
  tab.$("logSearch").value = term;
  assert.deepEqual(tab.filteredLogs(), [logs[1]], "支持按别名和原始 ID 筛选，导出内容保持原值");
}
assert.equal(JSON.stringify(logs), rawLogs);
tab.$("logDay").value = tab.$("logSearch").value = "";
assert.equal(control(1).checked, true, "编辑名称不得改变勾选");
assert.equal(control(0).checked, false);
assert.equal(control(0).dataset.authId, "a.json");
await tab.loadAll();
assert.equal(cards()[0].children[0].children[1].textContent, "团队一");
click("editAccountNames"); edit(0, "临时草稿"); click("cancelAccountNames");
assert.equal(tab.hasDraft(), false);
assert.equal(tab.accountAlias("a.json"), "团队一");
click("editAccountNames"); edit(0, "  ");
await click("saveAccountNames");
assert.equal(cards()[0].children[0].children[1].textContent, accounts[0].label);
assert.equal(tables.get("tokenRefreshAccounts")[0][0], accounts[0].label);
assert.equal(tables.get("tokenRefreshAccounts")[1][0], "团队二");
assert.deepEqual(saved.account_names, {"offline.json": "离线账号", "b.json": "团队二"});
click("editAccountNames"); edit(1, "未保存"); revision++;
await assert.rejects(click("saveAccountNames"), /未覆盖/);
assert.equal(control(1).value, "未保存");
await assert.rejects(tab.loadAll(), /未覆盖/);
await tab.loadAll(true);
assert.equal(tab.hasDraft(), false);
assert.equal(tab.accountAlias("b.json"), "团队二");
console.log("账号名称验证通过：同邮箱分开保存、凭证名、勾选、离线保留、取消、清空和冲突保护。");

// 从真实账号卡片打开测试窗口。与勾选、配置草稿和管理页的认证状态隔离。
const testCalls = [], beforeTest = JSON.stringify(saved);
let copied = "", pendingTest;
tab.currentStatus = {configuration: {enabled: true, model: "configured"}, quota_guard: {enabled: true, accounts: []}};
tab.$("testDialog").showModal = function () { this.open = true; };
tab.$("testDialog").close = function () { this.open = false; };
tab.$("testModel").select = () => {};
tab.$("testModels").replaceChildren = function (...items) { this.children = items; };
tab.navigator = {clipboard: {writeText: async text => { copied = text; }}};
tab.fetch = async (path, options) => {
  assert.equal(path, api + "/test-model");
  assert.equal(options.method, "POST");
  const input = JSON.parse(options.body);
  testCalls.push(input);
  if (!input.confirm_quota) return response({error: "quota_confirmation_required"}, 409);
  return new Promise(resolve => {
    pendingTest = data => resolve(response({auth_id: input.auth_id, model: input.model, duration_ms: 123, ...data}));
  });
};
vm.runInContext(segment("function duration(", "function sourceName(")
  + segment("let testAccount =", "async function startManual("), tab);
const submitTest = () => tab.$("testForm").events.submit({preventDefault() {}});
const testButton = index => cards()[index].children.find(child => child.className === "test-model");
tab.accounts[1].auth_index = "index-b";
tab.accounts[1].models = ["only-b", "only-b"];
tab.renderAccounts();
assert.equal(testButton(2).disabled, true);
testButton(1).events.click();
assert.equal(tab.$("testAccount").textContent, "团队二");
assert.equal(tab.$("testModel").value, "configured");
assert.deepEqual(tab.$("testModels").children.map(item => item.value), ["only-b"]);
tab.$("testModel").value = " different-model ";
tab.$("testModel").events.input();
await submitTest();
assert.equal(tab.$("testApproval").hidden, false, "提交时额度状态变化也需要确认");
assert.equal(tab.$("submitTest").disabled, true);
tab.$("testConfirm").checked = true;
const inflight = submitTest();
assert.equal(tab.$("testModel").disabled, true);
await submitTest();
assert.equal(testCalls.length, 2, "等待验证时不能重复提交");
assert.deepEqual(testCalls[1], {auth_id: "b.json", auth_index: "index-b", model: "different-model", confirm_quota: true});
pendingTest({success: false, status_code: 401, error: "账号认证失败"});
await inflight;
assert.equal(tab.connected, true);
assert.equal(tab.$("submitTest").disabled, true, "重新测试前重新确认保护提示");
await click("copyTestError");
assert.equal(copied, "团队二 · different-model · HTTP 401 · 123 ms · 账号认证失败");
tab.$("testConfirm").checked = true;
const retry = submitTest();
pendingTest({success: true, status_code: 200});
await retry;
assert.equal(tab.$("testVerdict").textContent, "测试成功");
assert.equal(tab.$("copyTestError").hidden, true);
click("closeTest");
testButton(0).events.click();
assert.equal(tab.$("testFeedback").hidden, true);
assert.equal(tab.$("testModel").value, "configured");
assert.equal(tab.$("testGuard").hidden, true);
assert.equal(tab.currentStatus.configuration.model, "configured");
assert.equal(JSON.stringify(saved), beforeTest);
assert.deepEqual([...selected], ["b.json"]);
console.log("模型测试通过，账号和模型绑定、额度确认、重复提交、401、复制错误和独立重试均已验证。");
