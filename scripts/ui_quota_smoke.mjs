import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const html = fs.readFileSync(new URL("../web/index.html", import.meta.url), "utf8");
const code = html.slice(html.indexOf("function renderQuotaStatus("), html.indexOf("async function startManual("));
const names = html.slice(html.indexOf("function accountAlias("), html.indexOf("function credentialName("));
const configIO = html.slice(html.indexOf("async function readPluginConfig()"), html.indexOf("function table("));
class Element {
  constructor(tag = "div") { this.tagName = tag; this.children = []; this.dataset = {}; this.listeners = {}; this.checked = false; this.value = ""; }
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this.children = nodes; }
  addEventListener(event, fn) { this.listeners[event] = fn; }
  setAttribute(name, value) { this[name] = value; }
  querySelectorAll(selector) {
    const field = selector.match(/data-field="([^"]+)"/)?.[1];
    return this.children.flatMap(child => child instanceof Element ? [...(field ? child.dataset.field === field : child.tagName === selector) ? [child] : [], ...child.querySelectorAll(selector)] : []);
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0]; }
}
const nodes = new Map(), saved = [], tables = [];
let pending;
const original = {enabled: true, priority: 7, model: "existing-model", warmup_quota_check: false, token_refresh_enabled: true, quota_guard_enabled: true, quota_guard_accounts: {a: {five_hour_min_remaining: 20, weekly_min_remaining: 10}, disconnected: {five_hour_min_remaining: 0, weekly_min_remaining: 15}}};
const context = vm.createContext({
  configPath: "/v8/management/config/plugins/configs/codex-5h-reset", configSaving: false, configETag: '"0"',
  accounts: [{id: "a", label: "账号 A"}, {id: "b", label: "账号 B"}], connected: true, quotaSettingsDirty: false,
  currentStatus: {configuration: {timezone: "Asia/Singapore"}}, configuration: original, base: "/plugin",
  $: id => { if (!nodes.has(id)) nodes.set(id, new Element()); return nodes.get(id); },
  document: {createElement: tag => new Element(tag), createTextNode: text => text},
  table: (...args) => tables.push(args), formatTime: value => value,
  action: (_button, _message, fn) => { pending = fn(); }, notice() {}, refreshStatus: async () => {},
  request: async (path, options) => {
    assert.equal(path, "/v8/management/config/plugins/configs/codex-5h-reset");
    assert.equal(options.method, "PUT"); assert.equal(options.headers["If-Match"], JSON.stringify(String(saved.length)));
    saved.push(JSON.parse(options.body));
    return {data: {status: "ok"}, etag: JSON.stringify(String(saved.length))};
  },
});
vm.runInContext(configIO + names + code, context);
context.$("configConflict").hidden = true;
context.accounts.push({id: "key", account_type: "api_key"});
context.renderQuotaStatus({enabled: true, accounts: [
  {id: "a", paused: true, error_kind: "authorization", reason: "认证失败", error: "认证失败"},
  {id: "b", paused: true, error_kind: "management_auth"},
  {id: "c", paused: true, error_kind: "quota_query"},
  {id: "d", paused: true},
]});
assert.deepEqual(Array.from(tables.at(-1)[2], row => row[3]), ["认证失败", "管理认证失败", "额度查询失败", "保护中"]);
assert.equal(tables.at(-1)[2][0][5], "认证失败", "同一错误说明不得重复展示");
context.renderQuotaStatus({enabled: true, accounts: [
  {id: "a", paused: true, error_kind: "quota_query", reason: "上游额度查询超时（HTTP 504），等待复查", consecutive_failures: 2, next_check: "09:15:30", weekly: {remaining: 92}},
  {id: "b", paused: true, error_kind: "disabled"},
]});
const retry = tables.at(-1)[2][0];
assert.equal(retry[2], "92.00%（上次）");
assert.match(retry[5], /HTTP 504.*连续失败 2 次.*下次复查 09:15:30/);
assert.doesNotMatch(retry[5], /401|令牌/);
assert.equal(tables.at(-1)[2][1][3], "已停用");
const resultCode = html.slice(html.indexOf("function resultName("), html.indexOf("function renderControls("));
vm.runInContext(resultCode, context);
assert.equal(context.resultName({status: "failed", error_kind: "authorization"}), "认证失败");
assert.equal(context.resultName({status: "failed", error_kind: "management_auth"}), "管理认证失败");
assert.equal(context.resultName({status: "failed", error_kind: "quota_query"}), "额度查询失败");
assert.equal(context.resultName({status: "skipped", error_kind: "quota_guard"}), "额度保护跳过");
context.fillQuotaConfig(original);
const rows = nodes.get("quotaRules").children;
assert.deepEqual(rows.map(row => row.dataset.id), ["a", "b", "disconnected"], "暂未连接的已有规则必须保留");
for (const row of rows) for (const input of row.querySelectorAll("input")) if (input.type === "number") input.value = String(input.value);
assert.equal(rows[0].querySelector('[data-field="enabled"]').checked, true);
assert.equal(rows[1].querySelectorAll("input").filter(input => input.type === "number").every(input => input.disabled), true);
nodes.get("quotaSettings").listeners.submit({preventDefault() {}}); await pending;
assert.deepEqual(saved.at(-1), original, "额度保护保存不得修改预热开关或令牌刷新设置");
const input = rows[0].querySelector('[data-field="five_hour_min_remaining"]');
input.value = "25"; nodes.get("quotaSettings").listeners.input();
const withNames = {...original, account_names: {a: "主用", b: "备用", disconnected: "离线凭证"}};
context.configuration = withNames;
context.renderQuotaRuleNames();
assert.deepEqual(rows.map(row => row.querySelector("h3").textContent), ["主用", "备用", "离线凭证 · 未连接"]);
assert.equal(input.value, "25", "改名保留未保存的保护下限");
assert.equal(context.readQuotaRules().a.five_hour_min_remaining, 25, "按原凭证 ID 提交规则");
context.renderQuotaStatus({enabled: true, accounts: [{id: "b"}, {id: "a", paused: true}, {id: "disconnected"}]});
assert.deepEqual(Array.from(tables.at(-1)[2], row => row[0]), ["备用", "主用", "离线凭证"]);
context.configuration = original;
context.fillQuotaConfig(original); assert.equal(input.value, "25", "刷新时保留未保存的额度草稿");
assert.equal(rows[0].querySelector("h3").textContent, "账号 A", "清空名称应恢复原名");
nodes.get("quotaSettings").listeners.submit({preventDefault() {}}); await pending;
assert.equal(saved.at(-1).quota_guard_accounts.a.five_hour_min_remaining, 25);
input.value = ""; assert.throws(() => context.readQuotaRules(), /额度下限/);
input.value = "NaN"; assert.throws(() => context.readQuotaRules(), /额度下限/);
input.value = "0"; rows[0].querySelector('[data-field="weekly_min_remaining"]').value = "0";
assert.throws(() => context.readQuotaRules(), /非零下限/);
context.renderQuotaStatus({enabled: true, accounts: [{id: "a", paused: true, five_hour: {remaining: 15}, weekly: {remaining: 50}, reason: "5 小时到达下限", checked_at: "2026-11-26T00:00:00Z"}]});
assert.equal(tables.at(-1)[2][0][0], "账号 A"); assert.equal(tables.at(-1)[2][0][3], "保护中");
assert.match(tables.at(-1)[2][0][5], /5 小时/);
context.accounts.push({id: "disconnected", account_type: "api_key"});
context.fillQuotaConfig(original);
const apiRule = nodes.get("quotaRules").children.find(row => row.dataset.id === "disconnected");
assert.ok(apiRule, "保留已设置的 API Key 规则，允许用户手动取消");
assert.equal(nodes.get("quotaRules").children.some(row => row.dataset.id === "key"), false);
for (const row of nodes.get("quotaRules").children) for (const field of row.querySelectorAll("input")) field.value = String(field.value);
apiRule.querySelector('[data-field="enabled"]').checked = false;
nodes.get("quotaSettings").listeners.submit({preventDefault() {}}); await pending;
assert.deepEqual(saved.at(-1).quota_guard_accounts, {a: original.quota_guard_accounts.a}, "PUT 必须能删除原有规则");
console.log("额度页验证通过：账号规则、断开保留、输入校验、草稿与独立保存。");
