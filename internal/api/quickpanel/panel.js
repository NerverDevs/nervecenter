"use strict";

(() => {
  const el = (id) => document.getElementById(id);
  const apiRoot = "/v8/management";
  const pool = "/routing/amazonquick/proxy-pool";
  const quick = "?provider=amazonquick";
  const workspace = el("workspace");
  let key = "";
  let login = null;
  let busy = false;
  let probe = null;

  function message(id, text, error = false) {
    const node = el(id);
    node.textContent = text;
    node.dataset.error = String(error);
    node.hidden = !text;
  }

  async function request(path, method = "GET", body, options = {}) {
    const headers = { Authorization: `Bearer ${key}` };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const response = await fetch(apiRoot + path, {
      method, headers, body: body === undefined ? undefined : JSON.stringify(body),
      mode: "same-origin", redirect: "error", credentials: "omit", cache: "no-store", signal: options.signal,
    });
    if (options.download && response.ok) return response.blob();
    const data = await response.json().catch(() => null);
    if (response.status === 401) throw new Error("管理密钥无效，请检查密钥后重试。");
    if (response.status === 403) throw new Error("管理访问被拒绝。请检查远程管理设置，稍后再试。");
    if (!response.ok || !data) throw new Error(data?.error || `管理请求失败（HTTP ${response.status}）。`);
    return data;
  }

  async function operate(status, pending, action) {
    if (busy) return;
    const controls = [workspace, el("lock"), el("key"), el("unlock").querySelector("button")];
    busy = true;
    controls.forEach((control) => { control.disabled = true; });
    message(status, pending);
    try {
      await action();
    } catch (error) {
      message(status, error.name === "AbortError" ? "已取消测活。" : error.message, true);
    } finally {
      busy = false;
      controls.forEach((control) => { control.disabled = false; });
    }
  }

  function submit(id, status, pending, action) {
    el(id).addEventListener("submit", (event) => {
      event.preventDefault();
      void operate(status, pending, action);
    });
  }

  function button(id, pending, action) {
    el(id).addEventListener("click", () => void operate("status", pending, action));
  }

  function row(tbody, ...values) {
    const tr = el(tbody).insertRow();
    for (const value of values) tr.insertCell().textContent = value;
  }

  function options(id, placeholder, entries) {
    const select = el(id);
    const selected = select.value;
    select.replaceChildren(new Option(placeholder, ""));
    for (const [value, name] of entries) select.add(new Option(name, value));
    select.value = entries.some(([value]) => value === selected) ? selected : "";
  }

  function showPool(data) {
    const statuses = { ready: "可用", unreachable: "不可达", untested: "未测活" };
    el("pool-summary").textContent = `${data.total} 个代理 · ${data.ready} 个可用`;
    el("pool-rows").replaceChildren();
    const ready = [];
    data.proxies.forEach((item, index) => {
      const label = `${index + 1}. ${item.url}`;
      const latency = item.status === "ready" ? `${item.latency_ms ?? 0} ms` : "—";
      row("pool-rows", label, statuses[item.status] || "未知", latency, item.last_tested || "—");
      if (item.status === "ready" && item.id) ready.push([item.id, label]);
    });
    options("pool-choice", "请选择", ready);
    if (data.settings) el("auto-assign").checked = data.settings.auto_assign;
  }

  function showAccounts(data) {
    el("account-rows").replaceChildren();
    el("account-summary").textContent = `${data.accounts.length} 个 Quick 账号`;
    const entries = data.accounts.map((account) => {
      const name = account.file || account.auth_index;
      row("account-rows", name, account.proxy_url || "继承全局设置");
      return [account.auth_index, name];
    });
    options("account", "请选择", entries);
    options("login-account", "添加新账号", entries);
  }

  async function refresh() {
    const results = await Promise.allSettled([
      request(pool).then(showPool),
      request(pool + "/accounts").then(showAccounts),
    ]);
    const failed = results.find((result) => result.status === "rejected");
    if (failed) throw failed.reason;
  }

  async function refreshAfter(text, warning = false) {
    try {
      await refresh();
    } catch {
      text += " 刷新列表失败，请手动刷新。";
      warning = true;
    }
    message("status", text, warning);
  }

  function showLogin(next) {
    if (!next.state || !["discovery", "authorize"].includes(next.stage)) throw new Error("登录阶段无效。");
    const url = new URL(next.url);
    if (url.protocol !== "https:" || url.username || url.password) throw new Error("登录链接无效。");
    login = { state: next.state, stage: next.stage };
    const discovery = login.stage === "discovery";
    el("step-title").textContent = discovery ? "查找 AWS 租户" : "授权并保存凭据";
    el("submit-callback").textContent = discovery ? "提交回调，生成授权链接" : "完成登录";
    el("aws-link").href = url.href;
    el("login-start").hidden = true;
    el("login-step").hidden = false;
  }

  function clearLogin() {
    login = null;
    el("callback").value = "";
    el("aws-link").removeAttribute("href");
    el("login-step").hidden = true;
    el("login-start").hidden = false;
  }

  async function cancelLogin() {
    if (!login) return false;
    const result = await request(`/oauth/session?state=${encodeURIComponent(login.state)}`, "DELETE");
    clearLogin();
    return result.cancelled;
  }

  function clearQuota() {
    el("quota-result").hidden = true;
    el("quota-details").replaceChildren();
  }

  function clearPanel() {
    key = "";
    clearLogin();
    clearQuota();
    for (const form of document.forms) form.reset();
    el("replace").checked = false;
    showPool({ proxies: [], total: 0, ready: 0, settings: { auto_assign: false } });
    showAccounts({ accounts: [] });
    updateModes();
    el("panel").hidden = true;
    el("access").hidden = false;
  }

  const local = ["localhost", "127.0.0.1", "[::1]"].includes(location.hostname);
  if (location.protocol !== "https:" && !local) {
    message("access-status", "请通过 HTTPS 或本机回环地址打开此页面。", true);
    return;
  }
  el("unlock").hidden = false;
  submit("unlock", "access-status", "正在验证管理密钥…", async () => {
    key = el("key").value.trim();
    el("key").value = "";
    try {
      showAccounts(await request(pool + "/accounts"));
    } catch (error) {
      key = "";
      throw error;
    }
    el("access").hidden = true;
    el("panel").hidden = false;
    message("access-status", "");
    message("status", "已连接管理 API。正在加载代理池…");
    try {
      showPool(await request(pool));
      message("status", "已连接管理 API。");
    } catch (error) {
      message("status", `已连接，加载代理池失败：${error.message}`, true);
    }
  });

  el("lock").addEventListener("click", () => void operate("status", "正在锁定…", async () => {
    try {
      await cancelLogin();
    } catch {
      message("access-status", "未能取消 AWS 登录会话，未完成的会话会自动过期。", true);
    } finally {
      clearPanel();
    }
  }));
  window.addEventListener("pagehide", clearPanel);
  window.addEventListener("pageshow", (event) => { if (event.persisted) location.reload(); });

  submit("login-start", "status", "正在生成 AWS 链接…", async () => {
    const target = el("login-account").value;
    const data = await request("/oauth/auth-url" + quick, "POST", target ? { auth_index: target } : {});
    showLogin(data);
    message("status", "请在 AWS 页面继续登录。");
  });

  submit("login-step", "status", "正在处理回调…", async () => {
    if (!login) return;
    const callback = el("callback").value.trim();
    el("callback").value = "";
    const { state, stage } = login;
    if (stage === "discovery") {
      showLogin(await request("/oauth/amazonquick/discovery", "POST", { state, callback_url: callback }));
      message("status", "已识别 AWS 租户，请打开新的授权链接。");
    } else {
      const data = await request("/oauth/amazonquick/complete", "POST", { state, redirect_url: callback });
      clearLogin();
      const result = data.saved ? "凭据已保存，但尚未被运行时加载。" : "登录未确认保存凭据。";
      await refreshAfter(data.adopted ? "登录完成，运行时已加载凭据。" : result, !data.adopted);
    }
  });

  button("cancel-login", "正在取消登录…", async () => {
    message("status", await cancelLogin() ? "已取消登录。" : "该登录会话已结束或过期。");
  });

  function modeField(id, visible) {
    el(id + "-label").hidden = !visible;
    const field = el(id);
    field.required = visible;
    if (!visible) field.value = "";
  }

  function updateModes() {
    modeField("import-proxy", el("import-mode").value === "manual");
    modeField("assign-proxy", el("assign-mode").value === "manual");
    modeField("pool-choice", el("assign-mode").value === "pool");
  }
  el("import-mode").addEventListener("change", updateModes);
  el("assign-mode").addEventListener("change", updateModes);
  el("account").addEventListener("change", clearQuota);

  submit("account-import", "status", "正在导入账号…", async () => {
    const body = { text: el("account-json").value, proxy_mode: el("import-mode").value };
    if (body.proxy_mode === "manual") body.proxy_url = el("import-proxy").value.trim();
    const data = await request("/oauth/import" + quick, "POST", body);
    el("account-json").value = el("import-proxy").value = "";
    const failures = data.failed || [];
    const details = failures.map(({ account, error }) => `第 ${account} 条：${error}`).join("；");
    await refreshAfter(`已保存 ${data.imported} 个账号。${details ? `有 ${failures.length} 条未完整导入：${details}` : ""}`, failures.length > 0);
  });

  async function importProxies() {
    const text = el("proxy-text").value;
    if (!text.trim()) throw new Error("请先填写代理列表。");
    const data = await request(pool + "/import", "POST", { text });
    el("proxy-text").value = "";
    showPool(data);
    return data.added;
  }

  async function testProxies() {
    probe = new AbortController();
    el("cancel-probe").hidden = false;
    try {
      const data = await request(pool + "/test", "POST", undefined, { signal: probe.signal });
      showPool(data);
      return data;
    } finally {
      el("cancel-probe").hidden = true;
      probe = null;
    }
  }

  async function applyProxies(input, prefix = "") {
    const data = await request(pool + "/apply", "POST", input);
    el("assign-proxy").value = "";
    el("replace").checked = false;
    const failures = data.failed || [];
    const details = [...new Set(failures.map(({ error }) => error))].join("；");
    await refreshAfter(`${prefix}已更新 ${data.updated} 个账号，跳过 ${data.skipped} 个。${details ? `有 ${failures.length} 条异常：${details}` : ""}`, failures.length > 0);
  }

  function confirmBulk(replace) {
    return confirm(replace ? "将为所有 Quick 账号分配代理，并可能覆盖已有账号代理。是否继续？" : "为未设置代理的 Quick 账号批量分配已验证的代理？");
  }

  submit("proxy-import", "status", "正在导入代理…", async () => {
    message("status", `新增 ${await importProxies()} 个代理。`);
  });
  button("probe", "正在测活…", async () => {
    const data = await testProxies();
    message("status", `测活完成：${data.ready} / ${data.total} 个代理可用。`);
  });
  el("cancel-probe").addEventListener("click", () => probe?.abort());
  button("bulk-apply", "准备批量分配…", async () => {
    const replace = el("replace").checked;
    if (!confirmBulk(replace)) return message("status", "未执行分配。");
    await applyProxies({ all: true, replace });
  });
  button("auto-proxies", "准备导入、测活并分配…", async () => {
    const replace = el("replace").checked;
    if (!confirmBulk(replace)) return message("status", "未执行操作。");
    const added = await importProxies();
    try {
      message("status", `已新增 ${added} 个代理，正在测活…`);
      const data = await testProxies();
      if (!data.ready) return message("status", `已新增 ${added} 个代理。没有可用代理，未执行分配。`, true);
      message("status", `有 ${data.ready} 个可用代理，正在分配…`);
      await applyProxies({ all: true, replace }, `已新增 ${added} 个代理。`);
    } catch (error) {
      message("status", `已新增 ${added} 个代理。${error.name === "AbortError" ? "已取消测活，未执行分配。" : error.message}`, true);
    }
  });
  button("refresh", "正在刷新…", async () => {
    await refresh();
    message("status", "已刷新代理和账号。");
  });
  submit("pool-settings", "status", "正在保存设置…", async () => {
    const data = await request(pool + "/settings", "PATCH", { auto_assign: el("auto-assign").checked });
    el("auto-assign").checked = data.settings.auto_assign;
    message("status", "已保存自动分配设置。");
  });
  button("export", "准备导出…", async () => {
    if (!confirm("导出的文件包含代理用户名和密码。确认下载？")) return message("status", "未导出代理。");
    const blob = await request(pool + "/export", "GET", undefined, { download: true });
    const link = document.createElement("a");
    link.href = URL.createObjectURL(blob);
    link.download = "amazonquick-proxies.txt";
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 1000);
    message("status", "已发起下载。请妥善保管导出文件。");
  });
  submit("assignment", "status", "正在保存账号代理…", async () => {
    const mode = el("assign-mode").value;
    const input = { auth_index: el("account").value, mode: mode === "pool" ? "manual" : mode };
    if (mode === "pool") input.proxy_id = el("pool-choice").value;
    if (mode === "manual") input.proxy_url = el("assign-proxy").value.trim();
    await applyProxies(input);
  });

  button("quota", "正在读取额度…", async () => {
    clearQuota();
    const account = el("account").value;
    if (!account) throw new Error("请先选择账号。");
    const data = await request(`/credentials/quota?auth_index=${encodeURIComponent(account)}`);
    const plan = data.subscription?.plan || data.subscription?.tierName;
    const lines = plan ? [`套餐：${plan}`] : [];
    for (const metric of data.summary || []) lines.push(`${metric.label || metric.key}：${metric.value}${metric.unit ? ` ${metric.unit}` : ""}`);
    for (const group of data.groups || []) {
      for (const bucket of group.buckets || []) {
        const fraction = bucket.remainingFraction;
        const remaining = typeof fraction === "number" ? `${Number((fraction * 100).toFixed(2))}%` : "未知";
        lines.push(`${group.displayName} · ${bucket.window}：剩余 ${remaining}${bucket.resetTime ? `；重置 ${bucket.resetTime}（UTC）` : ""}`);
      }
    }
    for (const text of lines.length ? lines : ["上游未提供额度详情。"]) {
      const item = document.createElement("li");
      item.textContent = text;
      el("quota-details").append(item);
    }
    el("quota-result").hidden = false;
    message("status", "已读取额度，未刷新凭据。");
  });
})();
