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
  const PAGE_SIZE = 20;
  let poolData = { proxies: [], total: 0, ready: 0, settings: { auto_assign: false } };
  let accountData = { accounts: [] };
  let poolPage = 1;
  let accountPage = 1;
  let quotaPage = 1;
  const quotaByIndex = new Map();
  const quotaDataByIndex = new Map();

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

  const POOL_STATUS = { ready: "可用", unreachable: "不可达", untested: "未测活" };

  function showPool(data) {
    poolData = data;
    poolPage = 1;
    const ready = [];
    data.proxies.forEach((item, index) => {
      if (item.status === "ready" && item.id) ready.push([item.id, `${index + 1}. ${item.url}`]);
    });
    options("pool-choice", "请选择", ready);
    if (data.settings) {
      el("auto-assign").checked = data.settings.auto_assign;
      el("first-byte-delay").value = ((data.settings.first_byte_delay_ms || 0) / 1000).toString();
      el("thinking-cap").value = data.settings.thinking_effort_cap || "high";
      el("web-search").checked = data.settings.web_search !== false;
    }
    renderPoolPage();
  }

  function renderPoolPage() {
    el("pool-summary").textContent = `${poolData.total} 个代理 · ${poolData.ready} 个可用`;
    el("pool-rows").replaceChildren();
    const pages = Math.max(1, Math.ceil(poolData.proxies.length / PAGE_SIZE));
    if (poolPage > pages) poolPage = pages;
    const start = (poolPage - 1) * PAGE_SIZE;
    poolData.proxies.slice(start, start + PAGE_SIZE).forEach((item, offset) => {
      const index = start + offset;
      const latency = item.status === "ready" ? `${item.latency_ms ?? 0} ms` : "—";
      row("pool-rows", `${index + 1}. ${item.url}`, POOL_STATUS[item.status] || "未知", latency, item.last_tested || "—");
    });
    renderPager("pool", poolData.proxies.length, poolPage, pages);
  }

  function showAccounts(data) {
    accountData = data;
    accountPage = 1;
    quotaPage = 1;
    const valid = new Set(data.accounts.map((account) => account.auth_index));
    for (const index of [...quotaByIndex.keys()]) if (!valid.has(index)) quotaByIndex.delete(index);
    for (const index of [...quotaDataByIndex.keys()]) if (!valid.has(index)) quotaDataByIndex.delete(index);
    const entries = data.accounts.map((account) => [account.auth_index, account.file || account.auth_index]);
    options("account", "请选择", entries);
    options("login-account", "添加新账号", entries);
    renderAccountPage();
    renderQuotaCards();
  }

  function renderAccountPage() {
    el("account-summary").textContent = `${accountData.accounts.length} 个 Quick 账号`;
    el("account-rows").replaceChildren();
    const pages = Math.max(1, Math.ceil(accountData.accounts.length / PAGE_SIZE));
    if (accountPage > pages) accountPage = pages;
    const start = (accountPage - 1) * PAGE_SIZE;
    accountData.accounts.slice(start, start + PAGE_SIZE).forEach((account) => {
      row("account-rows", account.file || account.auth_index, account.proxy_url || "继承全局设置",
        quotaByIndex.get(account.auth_index) || "未查询");
    });
    renderPager("account", accountData.accounts.length, accountPage, pages);
  }

  function renderPager(prefix, total, page, pages) {
    const pager = el(prefix + "-pager");
    if (total <= PAGE_SIZE) { pager.hidden = true; return; }
    pager.hidden = false;
    el(prefix + "-page").textContent = `第 ${page} / ${pages} 页 · 共 ${total} 条`;
    el(prefix + "-prev").disabled = page <= 1;
    el(prefix + "-next").disabled = page >= pages;
  }

  function formatQuotaShort(data) {
    const plan = data.subscription?.plan || data.subscription?.tierName || "";
    const map = {};
    for (const metric of data.summary || []) map[metric.key] = metric.value;
    const parts = [];
    if (map.monthly != null && map.monthly_limit != null) parts.push(`月 ${map.monthly}/${map.monthly_limit}`);
    if (map.session != null && map.session_limit != null) parts.push(`会话 ${map.session}/${map.session_limit}`);
    if (!parts.length) {
      for (const group of data.groups || []) {
        for (const bucket of group.buckets || []) {
          if (typeof bucket.remainingFraction === "number") {
            parts.push(`${bucket.window} 剩 ${Number((bucket.remainingFraction * 100).toFixed(0))}%`);
          }
        }
      }
    }
    const detail = parts.join(" · ");
    return plan ? (detail ? `${plan}｜${detail}` : plan) : (detail || "无额度详情");
  }

  function metersFromQuota(data) {
    const meters = [];
    const map = {};
    for (const metric of data.summary || []) map[metric.key] = metric.value;
    const pair = (label, used, limit) => {
      if (used == null || limit == null || limit <= 0) return;
      const remaining = Math.max(0, Math.min(1, (limit - used) / limit));
      meters.push({ label, text: `${used} / ${limit}`, remaining });
    };
    pair("月度", map.monthly, map.monthly_limit);
    pair("会话", map.session, map.session_limit);
    if (!meters.length) {
      for (const group of data.groups || []) {
        for (const bucket of group.buckets || []) {
          if (typeof bucket.remainingFraction === "number") {
            meters.push({
              label: `${group.displayName} · ${bucket.window}`,
              text: bucket.description || "",
              remaining: Math.max(0, Math.min(1, bucket.remainingFraction)),
            });
          }
        }
      }
    }
    return meters;
  }

  function quotaCard(account) {
    const card = document.createElement("article");
    card.className = "quota-card";
    const title = document.createElement("h3");
    title.textContent = account.file || account.auth_index;
    card.append(title);
    const data = quotaDataByIndex.get(account.auth_index);
    const note = document.createElement("p");
    note.className = "plan";
    if (!data) {
      note.textContent = "未查询";
      card.append(note);
      return card;
    }
    if (data.error) {
      note.textContent = "查询失败";
      card.append(note);
      return card;
    }
    note.textContent = data.subscription?.plan || data.subscription?.tierName || "（无套餐信息）";
    card.append(note);
    const meters = metersFromQuota(data);
    if (!meters.length) {
      const empty = document.createElement("p");
      empty.className = "plan";
      empty.textContent = "无额度详情";
      card.append(empty);
      return card;
    }
    for (const meter of meters) {
      const pct = Math.round(meter.remaining * 100);
      const wrap = document.createElement("div");
      wrap.className = "meter";
      const labelRow = document.createElement("div");
      labelRow.className = "meter-label";
      const left = document.createElement("span");
      left.textContent = meter.label;
      const right = document.createElement("span");
      right.textContent = `${meter.text}${meter.text ? " · " : ""}剩 ${pct}%`;
      labelRow.append(left, right);
      const bar = document.createElement("div");
      bar.className = "bar";
      const fill = document.createElement("div");
      fill.className = "bar-fill";
      fill.style.width = `${pct}%`;
      fill.dataset.level = pct <= 20 ? "low" : pct <= 50 ? "warn" : "ok";
      bar.append(fill);
      wrap.append(labelRow, bar);
      card.append(wrap);
    }
    return card;
  }

  function renderQuotaCards() {
    const container = el("quota-cards");
    container.replaceChildren();
    const accounts = accountData.accounts;
    if (!accounts.length) {
      const empty = document.createElement("p");
      empty.className = "quota-card empty";
      empty.textContent = "暂无账号。";
      container.append(empty);
      renderPager("quota", 0, 1, 1);
      return;
    }
    const pages = Math.max(1, Math.ceil(accounts.length / PAGE_SIZE));
    if (quotaPage > pages) quotaPage = pages;
    const start = (quotaPage - 1) * PAGE_SIZE;
    for (const account of accounts.slice(start, start + PAGE_SIZE)) container.append(quotaCard(account));
    renderPager("quota", accounts.length, quotaPage, pages);
  }

  async function loadAllQuota() {
    const accounts = accountData.accounts;
    if (!accounts.length) throw new Error("暂无账号。");
    let done = 0;
    let failed = 0;
    for (const account of accounts) {
      try {
        const data = await request(`/credentials/quota?auth_index=${encodeURIComponent(account.auth_index)}`);
        quotaDataByIndex.set(account.auth_index, data);
        quotaByIndex.set(account.auth_index, formatQuotaShort(data));
      } catch {
        failed++;
        quotaDataByIndex.set(account.auth_index, { error: true });
        quotaByIndex.set(account.auth_index, "查询失败");
      }
      done++;
      renderAccountPage();
      renderQuotaCards();
      el("quota-progress").textContent = `${done} / ${accounts.length}`;
      message("status", `正在查询额度… ${done} / ${accounts.length}`);
    }
    el("quota-progress").textContent = `完成：成功 ${accounts.length - failed}${failed ? ` · 失败 ${failed}` : ""}`;
    message("status", `额度查询完成：成功 ${accounts.length - failed} 个${failed ? `，失败 ${failed} 个` : ""}。`, failed > 0);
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
    quotaByIndex.clear();
    quotaDataByIndex.clear();
    poolPage = 1;
    accountPage = 1;
    quotaPage = 1;
    for (const form of document.forms) form.reset();
    fileHint("");
    el("quota-progress").textContent = "";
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

  el("pool-prev").addEventListener("click", () => { if (poolPage > 1) { poolPage--; renderPoolPage(); } });
  el("pool-next").addEventListener("click", () => { poolPage++; renderPoolPage(); });
  el("account-prev").addEventListener("click", () => { if (accountPage > 1) { accountPage--; renderAccountPage(); } });
  el("account-next").addEventListener("click", () => { accountPage++; renderAccountPage(); });
  el("quota-prev").addEventListener("click", () => { if (quotaPage > 1) { quotaPage--; renderQuotaCards(); } });
  el("quota-next").addEventListener("click", () => { quotaPage++; renderQuotaCards(); });

  function fileHint(text, error = false) {
    const hint = el("import-files-hint");
    hint.textContent = text;
    hint.dataset.error = String(error);
    hint.hidden = !text;
  }
  el("account-files").addEventListener("change", async () => {
    const files = [...el("account-files").files];
    if (!files.length) return;
    try {
      const merged = [];
      for (const file of files) {
        const parsed = JSON.parse(await file.text());
        if (Array.isArray(parsed)) merged.push(...parsed);
        else if (parsed && Array.isArray(parsed.accounts)) merged.push(...parsed.accounts);
        else if (parsed && typeof parsed === "object") merged.push(parsed);
        else throw new Error(`${file.name} 不是有效的账号 JSON。`);
      }
      el("account-json").value = JSON.stringify(merged, null, 2);
      fileHint(`已从 ${files.length} 个文件载入 ${merged.length} 个账号，请在下方检查后点击“导入账号”。`);
    } catch (error) {
      fileHint(error instanceof SyntaxError ? "选择的文件中有无法解析的 JSON。" : error.message, true);
    } finally {
      el("account-files").value = "";
    }
  });

  submit("account-import", "status", "正在导入账号…", async () => {
    const body = { text: el("account-json").value, proxy_mode: el("import-mode").value };
    if (body.proxy_mode === "manual") body.proxy_url = el("import-proxy").value.trim();
    const data = await request("/oauth/import" + quick, "POST", body);
    el("account-json").value = el("import-proxy").value = "";
    fileHint("");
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
    const seconds = Math.max(0, Math.min(60, Number(el("first-byte-delay").value) || 0));
    const data = await request(pool + "/settings", "PATCH", {
      auto_assign: el("auto-assign").checked,
      first_byte_delay_ms: Math.round(seconds * 1000),
      thinking_effort_cap: el("thinking-cap").value,
      web_search: el("web-search").checked,
    });
    el("auto-assign").checked = data.settings.auto_assign;
    el("first-byte-delay").value = ((data.settings.first_byte_delay_ms || 0) / 1000).toString();
    el("thinking-cap").value = data.settings.thinking_effort_cap || "high";
    el("web-search").checked = data.settings.web_search !== false;
    message("status", "已保存设置。");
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
    quotaDataByIndex.set(account, data);
    quotaByIndex.set(account, formatQuotaShort(data));
    renderAccountPage();
    renderQuotaCards();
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

  button("quota-all", "正在查询全部额度…", loadAllQuota);
  button("quota-refresh-all", "正在刷新全部额度…", loadAllQuota);
})();
