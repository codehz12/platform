package localconsole

// consoleHTML is the inline local administrator console page. It contains no
// secrets, no external resources and no inline event handlers. The {{NONCE}}
// placeholder is replaced per response with the CSP nonce; all dynamic data is
// placed through DOM textContent by the inline script.
const consoleHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Platform Console</title>
<style nonce="{{NONCE}}">
:root { color-scheme: light; }
* { box-sizing: border-box; }
body { font-family: system-ui, -apple-system, "Segoe UI", sans-serif; margin: 0; padding: 1rem; background: #f5f6f8; color: #1c2430; line-height: 1.4; }
header { display: flex; flex-wrap: wrap; gap: .75rem; align-items: baseline; justify-content: space-between; margin-bottom: 1rem; }
h1 { font-size: 1.3rem; margin: 0; }
h2 { font-size: 1.05rem; margin: 0 0 .5rem; }
h3 { font-size: .95rem; margin: .75rem 0 .35rem; }
main { display: grid; gap: 1rem; max-width: 1200px; margin: 0 auto; }
section { background: #fff; border: 1px solid #d7dce3; border-radius: 8px; padding: .85rem; overflow-x: auto; }
button, input, select { font: inherit; }
button { padding: .3rem .6rem; margin: .15rem; border: 1px solid #8a97a8; border-radius: 5px; background: #f8fafc; cursor: pointer; }
button:hover { background: #eaf1fb; }
input, select { padding: .25rem .4rem; border: 1px solid #aab4c0; border-radius: 4px; max-width: 100%; }
label { display: inline-flex; flex-direction: column; gap: .2rem; margin: .25rem .5rem .25rem 0; font-size: .88rem; }
fieldset { border: 1px solid #d7dce3; border-radius: 6px; margin: .6rem 0 0; padding: .5rem .65rem; }
legend { font-size: .88rem; padding: 0 .25rem; }
form { margin-top: .5rem; }
.row { display: flex; flex-wrap: wrap; align-items: center; gap: .25rem; }
.checkbox-label { flex-direction: row; align-items: center; gap: .35rem; }
table { border-collapse: collapse; width: 100%; font-size: .84rem; margin: .4rem 0; }
th, td { border: 1px solid #d7dce3; padding: .28rem .4rem; text-align: left; vertical-align: top; word-break: break-word; }
th { background: #eef2f7; }
pre { margin: .35rem 0 0; padding: .55rem; background: #111827; color: #e5e7eb; border-radius: 6px; overflow: auto; max-height: 26rem; white-space: pre-wrap; word-break: break-word; font-size: .8rem; }
#auth-state { font-size: .85rem; color: #334155; }
#error-panel { margin-top: .5rem; padding: .5rem .6rem; border: 1px solid #d14343; border-radius: 6px; background: #fff1f1; color: #8a1414; white-space: pre-wrap; }
#error-panel[hidden] { display: none; }
#pair-result { background: #f8fafc; color: #1c2430; border: 1px solid #d7dce3; max-height: 14rem; }
.muted { color: #64748b; font-size: .82rem; }
.plugin-warning { margin: .5rem 0; padding: .55rem .65rem; border: 1px solid #d7a84b; border-radius: 6px; background: #fffaf0; color: #5c4308; font-size: .86rem; }
#plugin-error-panel { margin: .5rem 0; padding: .5rem .6rem; border: 1px solid #d14343; border-radius: 6px; background: #fff1f1; color: #8a1414; white-space: pre-wrap; }
#plugin-error-panel[hidden] { display: none; }
.plugin-operation { margin: .4rem 0; padding: .35rem .5rem; border: 1px solid #d7dce3; border-radius: 5px; background: #f8fafc; font-size: .86rem; white-space: pre-wrap; }
.plugin-operation[data-state="failed"] { border-color: #d14343; color: #8a1414; background: #fff1f1; }
.plugin-reconnect { margin: .4rem 0; padding: .35rem .5rem; border: 1px solid #6b8fbd; border-radius: 5px; background: #eef5ff; color: #24425f; font-size: .86rem; }
.plugin-reconnect[hidden] { display: none; }
.plugin-card { border: 1px solid #d7dce3; border-radius: 6px; padding: .55rem .65rem; margin: .5rem 0; background: #fbfcfe; }
.plugin-card-title { font-weight: 600; margin-bottom: .2rem; }
.plugin-meta { color: #475569; font-size: .82rem; margin: .2rem 0; white-space: pre-wrap; }
.plugin-actions { display: flex; flex-wrap: wrap; align-items: center; gap: .25rem; margin-top: .35rem; }
.plugin-badge { display: inline-block; padding: .05rem .35rem; border: 1px solid #cbd5e1; border-radius: 999px; background: #f1f5f9; color: #334155; font-size: .78rem; margin: .1rem .25rem .1rem 0; }
.plugin-version { border-top: 1px dashed #d7dce3; margin-top: .35rem; padding-top: .35rem; }
.plugin-disabled { margin: .6rem 0; padding: .55rem .65rem; border: 1px dashed #aab4c0; border-radius: 6px; background: #f1f5f9; color: #475569; font-size: .86rem; }
.plugin-details { margin-top: .35rem; font-size: .82rem; }
</style>
</head>
<body>
<header>
  <h1>Platform Console（本机回环管理台）</h1>
  <span id="auth-state">未认证</span>
</header>
<main>
  <section id="status-section">
    <h2>状态</h2>
    <div class="row">
      <button type="button" id="refresh-status">刷新状态 (status.get)</button>
    </div>
    <div id="status-summary"></div>
    <div id="error-panel" role="alert" hidden></div>
    <h3>操作输出 (operation output)</h3>
    <pre id="operation-output"></pre>
  </section>

  <section id="workspaces-section">
    <h2>工作区</h2>
    <div class="row">
      <button type="button" id="load-workspaces">加载工作区 (workspaces.list)</button>
      <label class="checkbox-label"><input type="checkbox" id="workspace-force"> force（强制重载/移除，会中断活跃实例与流）</label>
    </div>
    <div id="workspaces-table"></div>
    <form id="workspace-create-form">
      <fieldset>
        <legend>创建工作区 (workspaces.create)</legend>
        <div class="row">
          <label>workspaceId <input name="workspaceId" required placeholder="例如 ws-home"></label>
          <label>label <input name="label" required></label>
          <label>root（本机绝对路径） <input name="root" required></label>
          <label>scopes（逗号/空格分隔，留空为默认 fs.read） <input name="scopes"></label>
        </div>
        <button type="submit" id="workspace-create-submit">创建工作区</button>
      </fieldset>
    </form>
    <form id="workspace-update-form">
      <fieldset>
        <legend>更新工作区 (workspaces.update)</legend>
        <div class="row">
          <label>workspaceId <input name="workspaceId" required></label>
          <label>label（留空不修改） <input name="label"></label>
          <label>enabled <select name="enabled">
            <option value="">保持不变</option>
            <option value="true">启用</option>
            <option value="false">禁用</option>
          </select></label>
          <label class="checkbox-label"><input type="checkbox" name="setScopes"> 设置 scopes（勾选后空值表示清空）</label>
          <label>scopes（逗号/空格分隔） <input name="scopes"></label>
        </div>
        <button type="submit" id="workspace-update-submit">更新工作区</button>
      </fieldset>
    </form>
    <p class="muted">表格行内“编辑”会填入更新表单；“删除”和“设为默认”使用上方 force 复选框。</p>
  </section>

  <section id="grants-section">
    <h2>插件授权</h2>
    <div class="row">
      <button type="button" id="load-grants">加载授权 (pluginGrants.list)</button>
    </div>
    <div id="grants-table"></div>
    <form id="grants-set-form">
      <fieldset>
        <legend>设置插件授权 (pluginGrants.set)</legend>
        <div class="row">
          <label>pluginId <input name="pluginId" required></label>
          <label>workspaceId <input name="workspaceId" required></label>
          <label>scopes（逗号/空格分隔；留空表示清空该授权） <input name="scopes"></label>
          <label class="checkbox-label"><input type="checkbox" name="force"> force（允许重载插件并中断活跃实例/流）</label>
        </div>
        <button type="submit" id="grants-set-submit">设置授权</button>
      </fieldset>
    </form>
  </section>

  <section id="devices-section">
    <h2>设备与配对</h2>
    <div class="row">
      <button type="button" id="load-devices">加载设备 (devices.list)</button>
      <button type="button" id="pair-operator">生成 operator 配对码 (pair)</button>
      <button type="button" id="pair-admin">生成 admin 配对码 (pair)</button>
    </div>
    <pre id="pair-result"></pre>
    <div id="devices-table"></div>
  </section>

  <section id="plugins-section" tabindex="-1" data-role="console-plugins-section">
    <h2>插件管理（本机管理员）</h2>
    <div id="plugin-trust-banner" class="plugin-warning" role="note">
      仅使用本机配置的受信任 curated 签名仓库；P1 插件与 platformd 同 UID 运行，无 OS 沙箱，manifest 权限仅为声明、不等于系统限制；公共插件市场未开放（需要 OS 沙箱/独立 UID）。仓库 URL/公钥只能在本机配置文件中管理，本页面不接收 URL/公钥输入。
    </div>
    <div class="row">
      <button type="button" id="refresh-plugins">刷新插件 (status/list/available/jobs)</button>
      <button type="button" id="load-plugins">加载已安装插件 (plugins.list)</button>
      <button type="button" id="load-plugin-available">加载受信任仓库 (plugins.available)</button>
      <button type="button" id="load-plugin-jobs">加载任务 (jobs.list)</button>
    </div>
    <div id="plugin-error-panel" role="alert" hidden></div>
    <div id="plugin-operation" class="plugin-operation" data-state="idle">操作：空闲</div>
    <div id="plugin-reconnect-hint" class="plugin-reconnect" role="status" hidden>插件变更需重新连接/刷新后对当前 PWA 连接生效（welcome capabilities 是连接时的快照）。</div>
    <h3>已安装 / 内置</h3>
    <div id="plugins-table"></div>
    <h3>受信任插件仓库（本机配置）</h3>
    <p class="muted">这是本机配置的受信任仓库目录，不是公共插件市场；不自动更新，不提供仓库 URL/公钥编辑。安装/更新前请核对权限并接受同 UID、无 OS 沙箱的风险。</p>
    <div class="row">
      <label>搜索插件 <input id="plugin-market-search" type="search" placeholder="按 pluginId / name / summary 过滤"></label>
      <label>仓库 <select id="plugin-market-repo"><option value="">全部仓库</option></select></label>
      <span id="plugin-market-count" class="muted"></span>
    </div>
    <div id="plugin-market-list"></div>
    <div id="plugin-public-market" class="plugin-disabled" data-role="console-plugin-public-market">公共插件市场未开放（需要 OS 沙箱/独立 UID）；当前仅支持本机配置的受信任签名仓库。</div>
    <h3>任务与健康</h3>
    <div id="plugin-jobs"></div>
  </section>
</main>
<script nonce="{{NONCE}}">
(function () {
  'use strict';
  var csrfToken = '';
  var lastAdminError = '';
  var pluginState = {
    installed: [],
    available: [],
    jobs: [],
    search: '',
    repo: '',
    busy: false,
    initialSection: ''
  };

  function byId(id) {
    return document.getElementById(id);
  }

  function make(tag, text, className) {
    var node = document.createElement(tag);
    if (text !== undefined && text !== null) {
      node.textContent = String(text);
    }
    if (className) {
      node.className = className;
    }
    return node;
  }

  function clearNode(node) {
    while (node && node.firstChild) {
      node.removeChild(node.firstChild);
    }
  }

  function valueText(value) {
    if (value === undefined || value === null) {
      return '';
    }
    if (Array.isArray(value)) {
      return value.join(', ');
    }
    if (typeof value === 'object') {
      try {
        return JSON.stringify(value);
      } catch (err) {
        return String(value);
      }
    }
    return String(value);
  }

  function showError(message) {
    var panel = byId('error-panel');
    if (!panel) {
      return;
    }
    if (!message) {
      panel.hidden = true;
      panel.textContent = '';
      return;
    }
    panel.hidden = false;
    panel.textContent = String(message);
  }

  function showOutput(value) {
    var output = byId('operation-output');
    if (!output) {
      return;
    }
    if (value === undefined) {
      output.textContent = 'null';
      return;
    }
    try {
      output.textContent = JSON.stringify(value, null, 2);
    } catch (err) {
      output.textContent = String(value);
    }
  }

  function setAuthState(text) {
    var node = byId('auth-state');
    if (node) {
      node.textContent = String(text);
    }
  }

  function buildTable(headers, rows) {
    var table = make('table');
    var head = make('thead');
    var headRow = make('tr');
    headers.forEach(function (header) {
      headRow.appendChild(make('th', header));
    });
    head.appendChild(headRow);
    table.appendChild(head);
    var body = make('tbody');
    if (!rows || rows.length === 0) {
      var emptyRow = make('tr');
      var emptyCell = make('td', '（无数据）');
      emptyCell.colSpan = headers.length;
      emptyRow.appendChild(emptyCell);
      body.appendChild(emptyRow);
    } else {
      rows.forEach(function (cells) {
        var row = make('tr');
        cells.forEach(function (cell) {
          var td = make('td');
          if (cell && typeof cell === 'object' && cell.nodeType === 1) {
            td.appendChild(cell);
          } else {
            td.textContent = valueText(cell);
          }
          row.appendChild(td);
        });
        body.appendChild(row);
      });
    }
    table.appendChild(body);
    return table;
  }

  function renderTable(container, headers, rows) {
    if (!container) {
      return;
    }
    clearNode(container);
    container.appendChild(buildTable(headers, rows));
  }

  function scopesText(scopes) {
    return Array.isArray(scopes) ? scopes.join(', ') : '';
  }

  function parseScopes(raw) {
    return String(raw || '').split(/[\s,]+/).filter(function (item) {
      return item.length > 0;
    });
  }

  function inputValue(form, name) {
    var input = form.querySelector('[name="' + name + '"]');
    return input ? String(input.value || '') : '';
  }

  function inputChecked(form, name) {
    var input = form.querySelector('[name="' + name + '"]');
    return Boolean(input && input.checked);
  }

  function setInputValue(form, name, value) {
    var input = form.querySelector('[name="' + name + '"]');
    if (input) {
      input.value = value === undefined || value === null ? '' : String(value);
    }
  }

  function setInputChecked(form, name, checked) {
    var input = form.querySelector('[name="' + name + '"]');
    if (input) {
      input.checked = Boolean(checked);
    }
  }

  function forceChecked() {
    var checkbox = byId('workspace-force');
    return Boolean(checkbox && checkbox.checked);
  }

  async function adminCall(op, params, quiet) {
    lastAdminError = '';
    showError('');
    var response;
    try {
      response = await fetch('/api/admin', {
        method: 'POST',
        credentials: 'same-origin',
        cache: 'no-store',
        headers: {
          'Content-Type': 'application/json',
          'X-CSRF-Token': csrfToken
        },
        body: JSON.stringify({ op: op, params: params === undefined ? {} : params })
      });
    } catch (err) {
      showError('console: ' + String(err));
      return null;
    }
    var data = null;
    try {
      data = await response.json();
    } catch (err) {
      data = null;
    }
    if (!response.ok || !data || data.ok !== true) {
      var info = data && data.error ? data.error : { code: 'console.http_' + String(response.status), message: 'request failed' };
      lastAdminError = String(info.code || 'console.error') + ': ' + String(info.message || 'request failed');
      showError(lastAdminError);
      showOutput({ ok: false, error: { code: info.code, message: info.message } });
      if (response.status === 401 || response.status === 403) {
        setAuthState('会话无效、过期或 CSRF 校验失败，请重新启动 console');
      }
      return null;
    }
    if (!quiet) {
      showOutput(data.result);
    }
    return data.result;
  }

  function addPair(dl, label, value) {
    dl.appendChild(make('dt', label));
    dl.appendChild(make('dd', valueText(value)));
  }

  function renderStatus(result) {
    var box = byId('status-summary');
    if (!box) {
      return;
    }
    clearNode(box);
    var data = result && typeof result === 'object' ? result : {};
    var workspaces = Array.isArray(data.workspaces) ? data.workspaces : [];
    var plugins = Array.isArray(data.plugins) ? data.plugins : [];
    var devices = data.devices && typeof data.devices === 'object' ? data.devices : {};
    var instances = data.instances && typeof data.instances === 'object' ? data.instances : {};
    var dl = make('dl');
    addPair(dl, 'ready', data.ready);
    addPair(dl, 'session', data.sessionId);
    addPair(dl, 'revision', data.revision);
    addPair(dl, 'defaultWorkspaceId', data.defaultWorkspaceId);
    addPair(dl, 'workspaces', workspaces.length);
    addPair(dl, 'instances total', instances.total);
    addPair(dl, 'plugins', plugins.length);
    addPair(dl, 'devices', 'total=' + valueText(devices.total) + ', admin=' + valueText(devices.admin) + ', revoked=' + valueText(devices.revoked) + ', activeConnections=' + valueText(devices.activeConnections));
    box.appendChild(dl);

    box.appendChild(make('h3', '工作区状态（本机投影含 hostRoot）'));
    box.appendChild(buildTable(
      ['workspaceId', 'label', 'state', 'enabled', 'default', 'scopes', 'hostRoot (local)'],
      workspaces.map(function (ws) {
        return [ws.workspaceId, ws.label, ws.state, ws.enabled, ws.default, scopesText(ws.scopes), ws.hostRoot];
      })
    ));
    box.appendChild(make('h3', '插件状态'));
    box.appendChild(buildTable(
      ['pluginId', 'version', 'state', 'healthy', 'capabilities', 'code'],
      plugins.map(function (plugin) {
        return [plugin.pluginId, plugin.version, plugin.state, plugin.healthy, plugin.capabilities, plugin.code];
      })
    ));
  }

  async function loadStatus(quiet) {
    var result = await adminCall('status.get', {}, quiet);
    if (result) {
      renderStatus(result);
    }
    return result;
  }

  function fillUpdateForm(workspace) {
    var form = byId('workspace-update-form');
    if (!form) {
      return;
    }
    setInputValue(form, 'workspaceId', workspace.workspaceId);
    setInputValue(form, 'label', workspace.label || '');
    setInputValue(form, 'enabled', '');
    setInputChecked(form, 'setScopes', false);
    setInputValue(form, 'scopes', scopesText(workspace.scopes));
  }

  async function setDefaultWorkspace(workspaceId) {
    var params = { workspaceId: workspaceId };
    if (forceChecked()) {
      params.force = true;
    }
    var result = await adminCall('workspaces.setDefault', params);
    if (result) {
      await loadWorkspaces(true);
      await loadStatus(true);
      await loadPluginGrants(true);
      showOutput(result);
    }
  }

  async function removeWorkspace(workspaceId) {
    var params = { workspaceId: workspaceId };
    if (forceChecked()) {
      params.force = true;
    }
    var result = await adminCall('workspaces.remove', params);
    if (result) {
      await loadWorkspaces(true);
      await loadStatus(true);
      await loadPluginGrants(true);
      showOutput(result);
    }
  }

  function renderWorkspaces(result) {
    var container = byId('workspaces-table');
    var data = result && typeof result === 'object' ? result : {};
    var list = Array.isArray(data.workspaces) ? data.workspaces : [];
    var rows = list.map(function (ws) {
      var actions = make('div');
      var edit = make('button', '编辑');
      edit.type = 'button';
      edit.addEventListener('click', function () {
        fillUpdateForm(ws);
      });
      var def = make('button', '设为默认');
      def.type = 'button';
      def.addEventListener('click', function () {
        void setDefaultWorkspace(ws.workspaceId);
      });
      var del = make('button', '删除');
      del.type = 'button';
      del.addEventListener('click', function () {
        void removeWorkspace(ws.workspaceId);
      });
      actions.appendChild(edit);
      actions.appendChild(def);
      actions.appendChild(del);
      return [ws.workspaceId, ws.label, ws.enabled, ws.default, ws.state, scopesText(ws.scopes), ws.hostRoot, actions];
    });
    renderTable(container, ['workspaceId', 'label', 'enabled', 'default', 'state', 'scopes', 'hostRoot (local)', '操作'], rows);
  }

  async function loadWorkspaces(quiet) {
    var result = await adminCall('workspaces.list', {}, quiet);
    if (result) {
      renderWorkspaces(result);
    }
    return result;
  }

  function renderGrants(result) {
    var data = result && typeof result === 'object' ? result : {};
    var list = Array.isArray(data.grants) ? data.grants : [];
    renderTable(
      byId('grants-table'),
      ['pluginId', 'workspaceId', 'scopes', 'effectiveScopes'],
      list.map(function (grant) {
        return [grant.pluginId, grant.workspaceId, scopesText(grant.scopes), scopesText(grant.effectiveScopes)];
      })
    );
  }

  async function loadPluginGrants(quiet) {
    var result = await adminCall('pluginGrants.list', {}, quiet);
    if (result) {
      renderGrants(result);
    }
    return result;
  }

  function renderDevices(result) {
    var data = result && typeof result === 'object' ? result : {};
    var list = Array.isArray(data.devices) ? data.devices : [];
    var rows = list.map(function (device) {
      var actions = make('div');
      ['admin', 'operator'].forEach(function (role) {
        var button = make('button', '设为 ' + role);
        button.type = 'button';
        button.addEventListener('click', function () {
          void setDeviceRole(device.deviceId, role);
        });
        actions.appendChild(button);
      });
      return [device.deviceId, device.name, device.role, device.createdAtMs, device.lastSeenMs, device.revokedAtMs, actions];
    });
    renderTable(byId('devices-table'), ['deviceId', 'name', 'role', 'createdAtMs', 'lastSeenMs', 'revokedAtMs', '操作'], rows);
  }

  async function loadDevices(quiet) {
    var result = await adminCall('devices.list', { includeRevoked: true }, quiet);
    if (result) {
      renderDevices(result);
    }
    return result;
  }

  async function setDeviceRole(deviceId, role) {
    var result = await adminCall('devices.role', { deviceId: deviceId, role: role });
    if (result) {
      await loadDevices(true);
      await loadStatus(true);
      showOutput(result);
    }
  }

  async function pairDevice(role) {
    var result = await adminCall('pair', { role: role });
    if (!result) {
      return;
    }
    var box = byId('pair-result');
    if (box) {
      box.textContent = [
        'role: ' + valueText(result.role),
        'code: ' + valueText(result.code),
        'url: ' + valueText(result.url),
        'expiresAtMs: ' + valueText(result.expiresAtMs)
      ].join('\n');
    }
  }

  function showPluginError(message) {
    var panel = byId('plugin-error-panel');
    if (!panel) {
      return;
    }
    if (!message) {
      panel.hidden = true;
      panel.textContent = '';
      return;
    }
    panel.hidden = false;
    panel.textContent = String(message);
  }

  function setPluginOperation(state, text) {
    var node = byId('plugin-operation');
    if (!node) {
      return;
    }
    node.setAttribute('data-state', state || 'idle');
    node.textContent = '操作：' + String(text || state || '空闲');
  }

  function showPluginReconnectHint(visible) {
    var node = byId('plugin-reconnect-hint');
    if (node) {
      node.hidden = !visible;
    }
  }

  function pluginErrorText(fallback) {
    return lastAdminError || fallback || 'plugin operation failed';
  }

  function sleep(ms) {
    return new Promise(function (resolve) {
      window.setTimeout(resolve, ms);
    });
  }

  function compareVersions(a, b) {
    function parts(value) {
      return String(value || '').replace(/^[^0-9]*/, '').split(/[.+-]/).slice(0, 3).map(function (part) {
        var n = parseInt(part, 10);
        return isNaN(n) ? 0 : n;
      });
    }
    var pa = parts(a);
    var pb = parts(b);
    for (var i = 0; i < 3; i += 1) {
      if ((pa[i] || 0) > (pb[i] || 0)) {
        return 1;
      }
      if ((pa[i] || 0) < (pb[i] || 0)) {
        return -1;
      }
    }
    return 0;
  }

  function operationFromResult(result) {
    if (!result || typeof result !== 'object') {
      return null;
    }
    if (result.operation && typeof result.operation === 'object') {
      return result.operation;
    }
    return result;
  }

  function describeOperation(op) {
    if (!op || typeof op !== 'object') {
      return '';
    }
    var parts = [];
    if (op.operationId) {
      parts.push('operation=' + op.operationId);
    }
    if (op.op) {
      parts.push('op=' + op.op);
    }
    if (op.pluginId) {
      parts.push('plugin=' + op.pluginId);
    }
    if (op.version) {
      parts.push('version=' + op.version);
    }
    if (op.state) {
      parts.push('state=' + op.state);
    }
    if (op.phase) {
      parts.push('phase=' + op.phase);
    }
    if (op.errorCode) {
      parts.push('error=' + op.errorCode + (op.errorMessage ? ': ' + op.errorMessage : ''));
    }
    return parts.join(' · ');
  }

  function setPluginButtonsDisabled(disabled) {
    var buttons = document.querySelectorAll('#plugins-section button[data-action]');
    for (var i = 0; i < buttons.length; i += 1) {
      buttons[i].disabled = Boolean(disabled);
    }
  }

  function setPluginData(node, data) {
    if (!node || !data) {
      return;
    }
    Object.keys(data).forEach(function (key) {
      var value = data[key];
      if (value !== undefined && value !== null && String(value).length > 0) {
        node.setAttribute('data-' + key.replace(/[A-Z]/g, function (m) { return '-' + m.toLowerCase(); }), String(value));
      }
    });
  }

  function makePluginButton(label, action, adminOp, params, data, disabled, onClick) {
    var button = make('button', label);
    button.type = 'button';
    button.setAttribute('data-action', action);
    setPluginData(button, data);
    button.disabled = Boolean(disabled || pluginState.busy);
    button.addEventListener('click', function () {
      if (onClick) {
        onClick();
        return;
      }
      void runPluginMutation(adminOp, params);
    });
    return button;
  }

  function activeVersionOf(plugin) {
    return valueText(plugin && (plugin.activeVersion || plugin.version));
  }

  function installedPluginById(pluginId) {
    for (var i = 0; i < pluginState.installed.length; i += 1) {
      if (pluginState.installed[i] && pluginState.installed[i].pluginId === pluginId) {
        return pluginState.installed[i];
      }
    }
    return null;
  }

  function pluginUpdateFor(installed) {
    if (!installed || !installed.pluginId) {
      return null;
    }
    var active = activeVersionOf(installed);
    var best = null;
    pluginState.available.forEach(function (card) {
      if (!card || card.pluginId !== installed.pluginId) {
        return;
      }
      var versions = Array.isArray(card.versions) ? card.versions : [];
      versions.forEach(function (version) {
        if (!version || !version.version || version.compatible === false || version.version === active) {
          return;
        }
        if (!best || compareVersions(version.version, best.version) > 0) {
          best = { version: version.version, repoId: card.repoId || '', pluginId: installed.pluginId };
        }
      });
    });
    return best;
  }

  function renderPluginDetails(plugin) {
    var details = make('details', null, 'plugin-details');
    details.appendChild(make('summary', '详情'));
    var safe = {
      pluginId: plugin.pluginId,
      builtin: plugin.builtin,
      managed: plugin.managed,
      source: plugin.source,
      enabled: plugin.enabled,
      activeVersion: plugin.activeVersion,
      version: plugin.version,
      previousVersion: plugin.previousVersion,
      healthy: plugin.healthy,
      state: plugin.state,
      code: plugin.code,
      capabilities: plugin.capabilities,
      hostApi: plugin.hostApi,
      permissions: plugin.permissions,
      clientExtension: plugin.clientExtension
    };
    details.appendChild(make('pre', JSON.stringify(safe, null, 2)));
    return details;
  }

  function renderPlugins() {
    var container = byId('plugins-table');
    if (!container) {
      return;
    }
    clearNode(container);
    if (pluginState.installed.length === 0) {
      container.appendChild(make('p', '没有已安装插件', 'muted'));
      return;
    }
    var table = make('table');
    var head = make('thead');
    var headRow = make('tr');
    ['pluginId', '来源/版本', '状态', '能力/健康', '详情', '操作'].forEach(function (header) {
      headRow.appendChild(make('th', header));
    });
    head.appendChild(headRow);
    table.appendChild(head);
    var body = make('tbody');
    pluginState.installed.forEach(function (plugin) {
      if (!plugin || typeof plugin !== 'object') {
        return;
      }
      var row = make('tr', null, 'plugin-row');
      row.setAttribute('data-plugin-id', valueText(plugin.pluginId));
      row.appendChild(make('td', valueText(plugin.pluginId)));
      row.appendChild(make('td', valueText(plugin.source || (plugin.builtin ? 'builtin' : '')) + (activeVersionOf(plugin) ? ' @ ' + activeVersionOf(plugin) : '')));
      row.appendChild(make('td', 'enabled=' + valueText(plugin.enabled) + ' · state=' + valueText(plugin.state) + ' · healthy=' + valueText(plugin.healthy)));
      row.appendChild(make('td', 'capabilities=' + valueText(plugin.capabilities) + (plugin.code ? ' · code=' + valueText(plugin.code) : '')));
      var detailCell = make('td');
      detailCell.appendChild(renderPluginDetails(plugin));
      row.appendChild(detailCell);

      var actions = make('div', null, 'plugin-actions');
      var builtin = plugin.builtin === true || plugin.source === 'builtin';
      var managed = builtin && plugin.managed === true;
      if (builtin && !managed) {
        actions.appendChild(make('span', '内置（只读）', 'muted'));
      } else {
        var pluginId = valueText(plugin.pluginId);
        if (plugin.enabled === true) {
          actions.appendChild(makePluginButton('禁用', 'plugin-disable', 'plugins.disable', { pluginId: pluginId }, { pluginId: pluginId }, false));
        } else {
          var enableParams = { pluginId: pluginId };
          var enableData = { pluginId: pluginId };
          if (activeVersionOf(plugin) !== '') {
            enableParams.version = activeVersionOf(plugin);
            enableData.version = activeVersionOf(plugin);
          }
          actions.appendChild(makePluginButton('启用', 'plugin-enable', 'plugins.enable', enableParams, enableData, false));
        }
        if (managed) {
          actions.appendChild(make('span', '禁用会撤销平台内该应用视图；launch 模式会停止平台托管的 DSH 进程，attach 模式不会停止桌面已有 DSH。', 'muted'));
        } else {
          if (plugin.previousVersion) {
            var rollbackVersion = valueText(plugin.previousVersion);
            actions.appendChild(makePluginButton('回滚到 ' + rollbackVersion, 'plugin-rollback', 'plugins.rollback', { pluginId: pluginId, version: rollbackVersion }, { pluginId: pluginId, version: rollbackVersion }, false));
          }
          var update = pluginUpdateFor(plugin);
          if (update) {
            var updateParams = { pluginId: pluginId, version: update.version };
            var updateData = { pluginId: pluginId, version: update.version };
            if (update.repoId) {
              updateParams.repoId = update.repoId;
              updateData.repoId = update.repoId;
            }
            actions.appendChild(makePluginButton('更新到 ' + update.version, 'plugin-update', 'plugins.update', updateParams, updateData, false));
          }
          actions.appendChild(makePluginButton('移除', 'plugin-remove', 'plugins.remove', { pluginId: pluginId }, { pluginId: pluginId }, false));
        }
      }
      var actionsCell = make('td');
      actionsCell.appendChild(actions);
      row.appendChild(actionsCell);
      body.appendChild(row);
    });
    table.appendChild(body);
    container.appendChild(table);
  }

  async function loadPlugins(quiet) {
    var result = await adminCall('plugins.list', {}, quiet);
    if (result) {
      pluginState.installed = Array.isArray(result.plugins) ? result.plugins : [];
      renderPlugins();
      showPluginError('');
    } else {
      showPluginError(pluginErrorText('plugins.list failed'));
    }
    return result;
  }

  function renderPluginJobs(result) {
    var data = result && typeof result === 'object' ? result : {};
    var jobs = Array.isArray(data.jobs) ? data.jobs : [];
    var container = byId('plugin-jobs');
    if (!container) {
      return;
    }
    clearNode(container);
    if (jobs.length === 0) {
      container.appendChild(make('p', '暂无插件操作任务', 'muted'));
      return;
    }
    var table = make('table');
    var head = make('thead');
    var headRow = make('tr');
    ['operationId', 'op', 'pluginId', 'version', 'state', 'phase', 'createdAtMs', 'startedAtMs', 'finishedAtMs', 'error'].forEach(function (header) {
      headRow.appendChild(make('th', header));
    });
    head.appendChild(headRow);
    table.appendChild(head);
    var body = make('tbody');
    jobs.forEach(function (job) {
      if (!job || typeof job !== 'object') {
        return;
      }
      var row = make('tr', null, 'plugin-job-row');
      setPluginData(row, { operationId: job.operationId, state: job.state });
      var error = job.errorCode ? job.errorCode + (job.errorMessage ? ': ' + job.errorMessage : '') : '';
      [job.operationId, job.op, job.pluginId, job.version, job.state, job.phase, job.createdAtMs, job.startedAtMs, job.finishedAtMs, error].forEach(function (value) {
        row.appendChild(make('td', value));
      });
      body.appendChild(row);
    });
    table.appendChild(body);
    container.appendChild(table);
  }

  async function loadPluginJobs(quiet) {
    var result = await adminCall('jobs.list', {}, quiet);
    if (result) {
      pluginState.jobs = Array.isArray(result.jobs) ? result.jobs : [];
      renderPluginJobs(result);
      showPluginError('');
    } else {
      showPluginError(pluginErrorText('jobs.list failed'));
    }
    return result;
  }

  function availableRepositoryIDs() {
    var seen = {};
    pluginState.available.forEach(function (card) {
      if (card && card.repoId) {
        seen[card.repoId] = true;
      }
    });
    return Object.keys(seen).sort();
  }

  function updateMarketRepoSelect() {
    var select = byId('plugin-market-repo');
    if (!select) {
      return;
    }
    var current = String(select.value || pluginState.repo || '');
    var repos = availableRepositoryIDs();
    clearNode(select);
    var all = make('option', '全部仓库');
    all.value = '';
    select.appendChild(all);
    repos.forEach(function (repoId) {
      var option = make('option', repoId);
      option.value = repoId;
      select.appendChild(option);
    });
    if (repos.indexOf(current) === -1) {
      current = '';
    }
    select.value = current;
    pluginState.repo = current;
  }

  function pluginMarketFiltered() {
    var search = String(pluginState.search || '').toLowerCase();
    var repo = pluginState.repo || '';
    return pluginState.available.filter(function (card) {
      if (!card || typeof card !== 'object') {
        return false;
      }
      if (repo && card.repoId !== repo) {
        return false;
      }
      if (!search) {
        return true;
      }
      return [card.pluginId, card.name, card.summary].some(function (value) {
        return String(value || '').toLowerCase().indexOf(search) !== -1;
      });
    });
  }

  function renderPluginMarketplace() {
    updateMarketRepoSelect();
    var list = byId('plugin-market-list');
    var count = byId('plugin-market-count');
    if (!list) {
      return;
    }
    clearNode(list);
    var filtered = pluginMarketFiltered();
    if (count) {
      count.textContent = '显示 ' + filtered.length + ' / ' + pluginState.available.length + ' 个插件';
    }
    if (filtered.length === 0) {
      list.appendChild(make('p', '没有匹配的插件（检查本机 [[pluginRepos]] 配置或搜索条件）', 'muted'));
      return;
    }
    filtered.forEach(function (card) {
      var cardNode = make('div', null, 'plugin-card');
      setPluginData(cardNode, { pluginId: card.pluginId, repoId: card.repoId });
      var title = card.name ? card.name + ' · ' + card.pluginId : valueText(card.pluginId);
      cardNode.appendChild(make('div', title, 'plugin-card-title'));
      if (card.summary) {
        cardNode.appendChild(make('div', card.summary, 'plugin-meta'));
      }
      var badges = make('div');
      badges.appendChild(make('span', 'repo: ' + valueText(card.repoId), 'plugin-badge'));
      var installed = installedPluginById(card.pluginId);
      if (installed) {
        badges.appendChild(make('span', '已安装 @ ' + activeVersionOf(installed), 'plugin-badge'));
      }
      cardNode.appendChild(badges);

      var details = make('details', null, 'plugin-details');
      details.setAttribute('data-role', 'console-plugin-details');
      details.appendChild(make('summary', '详情'));
      details.appendChild(make('pre', JSON.stringify(card, null, 2)));
      cardNode.appendChild(details);

      var versions = Array.isArray(card.versions) ? card.versions.slice() : [];
      versions.sort(function (x, y) { return compareVersions(y && y.version, x && x.version); });
      if (versions.length === 0) {
        cardNode.appendChild(make('div', '没有可用版本', 'plugin-meta'));
      }
      versions.forEach(function (version) {
        if (!version || typeof version !== 'object') {
          return;
        }
        var vNode = make('div', null, 'plugin-version');
        var meta = [
          'version=' + valueText(version.version),
          'serverApi=' + valueText(version.serverApi),
          'capabilities=' + valueText(version.capabilities),
          'hostApi=' + valueText(version.hostApi),
          'permissions=' + valueText(version.permissions),
          'compatible=' + valueText(version.compatible === undefined ? true : version.compatible)
        ];
        if (version.clientExtension) {
          meta.push('clientExtension=' + valueText(version.clientExtension));
        }
        if (version.sha256) {
          meta.push('sha256=' + valueText(version.sha256));
        }
        if (version.size !== undefined) {
          meta.push('size=' + valueText(version.size));
        }
        vNode.appendChild(make('div', meta.join(' · '), 'plugin-meta'));
        var actions = make('div', null, 'plugin-actions');
        var compatible = version.compatible !== false;
        var pluginId = valueText(card.pluginId);
        var versionValue = valueText(version.version);
        var repoId = valueText(card.repoId);
        var active = activeVersionOf(installed);
        var data = { pluginId: pluginId, version: versionValue, repoId: repoId };
        if (installed && (installed.builtin === true || installed.source === 'builtin')) {
          actions.appendChild(make('span', '内置（只读），不可安装/覆盖', 'muted'));
        } else if (!installed) {
          var enableLabel = make('label', null, 'checkbox-label plugin-install-enable-label');
          var enable = make('input');
          enable.type = 'checkbox';
          enable.checked = true;
          enable.className = 'plugin-install-enable';
          enable.disabled = Boolean(!compatible || pluginState.busy);
          setPluginData(enable, data);
          enableLabel.appendChild(enable);
          enableLabel.appendChild(make('span', '安装后启用'));
          actions.appendChild(enableLabel);
          actions.appendChild(makePluginButton('安装', 'plugin-install', 'plugins.install', { repoId: repoId, pluginId: pluginId, version: versionValue, enable: true }, data, !compatible, function () {
            void runPluginMutation('plugins.install', { repoId: repoId, pluginId: pluginId, version: versionValue, enable: Boolean(enable.checked) });
          }));
          if (!compatible) {
            actions.appendChild(make('span', 'serverApi 不兼容', 'muted'));
          }
        } else if (active !== versionValue) {
          var updateParams = { repoId: repoId, pluginId: pluginId, version: versionValue };
          actions.appendChild(makePluginButton('更新到 ' + versionValue, 'plugin-update', 'plugins.update', updateParams, data, !compatible));
          if (!compatible) {
            actions.appendChild(make('span', 'serverApi 不兼容', 'muted'));
          }
        } else {
          actions.appendChild(make('span', '当前版本 @ ' + versionValue, 'muted'));
        }
        vNode.appendChild(actions);
        cardNode.appendChild(vNode);
      });
      list.appendChild(cardNode);
    });
  }

  async function loadPluginAvailable(quiet) {
    var result = await adminCall('plugins.available', {}, quiet);
    if (result) {
      pluginState.available = Array.isArray(result.plugins) ? result.plugins : [];
      renderPluginMarketplace();
      showPluginError('');
    } else {
      showPluginError(pluginErrorText('plugins.available failed'));
    }
    return result;
  }

  async function refreshPluginCenter(quiet) {
    await loadStatus(quiet);
    await loadPlugins(quiet);
    await loadPluginAvailable(quiet);
    await loadPluginJobs(quiet);
  }

  async function pollPluginOperation(operationId) {
    var deadline = Date.now() + 120000;
    while (Date.now() < deadline) {
      var result = await adminCall('plugins.operation', { operationId: operationId }, true);
      if (!result) {
        var message = pluginErrorText('plugins.operation failed');
        pluginState.busy = false;
        await loadPluginJobs(true);
        await loadPlugins(true);
        setPluginOperation('failed', message);
        showPluginError(message);
        setPluginButtonsDisabled(false);
        return;
      }
      var op = operationFromResult(result) || {};
      setPluginOperation(op.state || 'running', describeOperation(op));
      if (op.state === 'succeeded') {
        pluginState.busy = false;
        showPluginReconnectHint(true);
        await loadPlugins(true);
        await loadPluginAvailable(true);
        await loadPluginJobs(true);
        await loadStatus(true);
        setPluginOperation('succeeded', describeOperation(op));
        setPluginButtonsDisabled(false);
        return;
      }
      if (op.state === 'failed') {
        var errorMessage = (op.errorCode || 'plugin.operation_failed') + ': ' + (op.errorMessage || 'plugin operation failed');
        pluginState.busy = false;
        await loadPluginJobs(true);
        await loadPlugins(true);
        setPluginOperation('failed', errorMessage);
        showPluginError(errorMessage);
        setPluginButtonsDisabled(false);
        return;
      }
      await sleep(250);
    }
    pluginState.busy = false;
    setPluginOperation('failed', '插件操作超时');
    showPluginError('插件操作超时');
    setPluginButtonsDisabled(false);
  }

  async function runPluginMutation(op, params) {
    if (pluginState.busy) {
      return;
    }
    pluginState.busy = true;
    showPluginError('');
    showPluginReconnectHint(false);
    setPluginOperation('queued', '提交 ' + op + '…');
    setPluginButtonsDisabled(true);
    var result = null;
    try {
      result = await adminCall(op, params, true);
    } catch (err) {
      result = null;
      lastAdminError = 'console: ' + String(err);
    }
    if (!result) {
      var failure = pluginErrorText('plugin operation failed');
      pluginState.busy = false;
      setPluginOperation('failed', failure);
      showPluginError(failure);
      setPluginButtonsDisabled(false);
      return;
    }
    var opResult = operationFromResult(result);
    var operationId = result.operationId || (opResult && opResult.operationId) || '';
    if (opResult) {
      setPluginOperation(opResult.state || 'queued', describeOperation(opResult));
    }
    if (!operationId) {
      pluginState.busy = false;
      setPluginOperation('failed', '插件操作响应缺少 operationId');
      showPluginError('插件操作响应缺少 operationId');
      setPluginButtonsDisabled(false);
      return;
    }
    await pollPluginOperation(operationId);
  }

  function bindEvents() {
    var ids = [
      ['refresh-status', function () { void loadStatus(false); }],
      ['load-workspaces', function () { void loadWorkspaces(false); }],
      ['load-grants', function () { void loadPluginGrants(false); }],
      ['load-devices', function () { void loadDevices(false); }],
      ['load-plugins', function () { void loadPlugins(false); }],
      ['refresh-plugins', function () { void refreshPluginCenter(false); }],
      ['load-plugin-available', function () { void loadPluginAvailable(false); }],
      ['load-plugin-jobs', function () { void loadPluginJobs(false); }],
      ['pair-operator', function () { void pairDevice('operator'); }],
      ['pair-admin', function () { void pairDevice('admin'); }]
    ];
    ids.forEach(function (entry) {
      var node = byId(entry[0]);
      if (node) {
        node.addEventListener('click', entry[1]);
      }
    });

    var createForm = byId('workspace-create-form');
    if (createForm) {
      createForm.addEventListener('submit', async function (event) {
        event.preventDefault();
        var form = event.currentTarget;
        var params = {
          workspaceId: inputValue(form, 'workspaceId').trim(),
          label: inputValue(form, 'label').trim(),
          root: inputValue(form, 'root').trim(),
          scopes: parseScopes(inputValue(form, 'scopes'))
        };
        if (forceChecked()) {
          params.force = true;
        }
        var result = await adminCall('workspaces.create', params);
        if (result) {
          createForm.reset();
          await loadWorkspaces(true);
          await loadPluginGrants(true);
          await loadStatus(true);
          showOutput(result);
        }
      });
    }

    var updateForm = byId('workspace-update-form');
    if (updateForm) {
      updateForm.addEventListener('submit', async function (event) {
        event.preventDefault();
        var form = event.currentTarget;
        var params = { workspaceId: inputValue(form, 'workspaceId').trim() };
        var label = inputValue(form, 'label').trim();
        var enabled = inputValue(form, 'enabled');
        if (label.length > 0) {
          params.label = label;
        }
        if (enabled === 'true' || enabled === 'false') {
          params.enabled = enabled === 'true';
        }
        if (inputChecked(form, 'setScopes')) {
          params.scopes = parseScopes(inputValue(form, 'scopes'));
        }
        if (forceChecked()) {
          params.force = true;
        }
        var result = await adminCall('workspaces.update', params);
        if (result) {
          await loadWorkspaces(true);
          await loadPluginGrants(true);
          await loadStatus(true);
          showOutput(result);
        }
      });
    }

    var grantsForm = byId('grants-set-form');
    if (grantsForm) {
      grantsForm.addEventListener('submit', async function (event) {
        event.preventDefault();
        var form = event.currentTarget;
        var params = {
          pluginId: inputValue(form, 'pluginId').trim(),
          workspaceId: inputValue(form, 'workspaceId').trim(),
          scopes: parseScopes(inputValue(form, 'scopes'))
        };
        if (inputChecked(form, 'force')) {
          params.force = true;
        }
        var result = await adminCall('pluginGrants.set', params);
        if (result) {
          await loadPluginGrants(true);
          await loadStatus(true);
          showOutput(result);
        }
      });
    }

    var pluginSearch = byId('plugin-market-search');
    if (pluginSearch) {
      pluginSearch.addEventListener('input', function () {
        pluginState.search = String(pluginSearch.value || '');
        renderPluginMarketplace();
      });
    }
    var pluginRepo = byId('plugin-market-repo');
    if (pluginRepo) {
      pluginRepo.addEventListener('change', function () {
        pluginState.repo = String(pluginRepo.value || '');
        renderPluginMarketplace();
      });
    }
  }

  async function initialize() {
    bindEvents();
    setAuthState('认证中');
    var hash = window.location.hash || '';
    var params = new URLSearchParams(hash.charAt(0) === '#' ? hash.slice(1) : hash);
    var token = params.get('token');
    if (params.get('section') === 'plugins') {
      pluginState.initialSection = 'plugins';
    }
    if (!token) {
      setAuthState('等待一次性 token（请使用启动 console 时输出的完整 URL 打开）');
      return;
    }
    try {
      var response = await fetch('/api/session', {
        method: 'POST',
        credentials: 'same-origin',
        cache: 'no-store',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ token: token })
      });
      var data = null;
      try {
        data = await response.json();
      } catch (err) {
        data = null;
      }
      if (!response.ok || !data || typeof data.csrfToken !== 'string' || data.csrfToken.length === 0) {
        var info = data && data.error ? data.error : null;
        if (info) {
          showError(String(info.code || 'console.error') + ': ' + String(info.message || 'authentication failed'));
        } else {
          showError('console: authentication failed');
        }
        setAuthState('认证失败（请重新启动 console 获取新的完整 URL）');
        return;
      }
      csrfToken = data.csrfToken;
      setAuthState('本机会话已认证');
    } catch (err) {
      showError('console: ' + String(err));
      setAuthState('认证失败');
      return;
    } finally {
      token = null;
      if (window.location.hash) {
        window.history.replaceState(null, '', window.location.pathname + window.location.search);
      }
    }
    await loadStatus(false);
    await loadWorkspaces(true);
    await loadPluginGrants(true);
    await loadDevices(true);
    await loadPlugins(true);
    await loadPluginAvailable(true);
    await loadPluginJobs(true);
    if (pluginState.initialSection === 'plugins') {
      var pluginSection = byId('plugins-section');
      if (pluginSection) {
        if (typeof pluginSection.scrollIntoView === 'function') {
          pluginSection.scrollIntoView({ block: 'start' });
        }
        if (typeof pluginSection.focus === 'function') {
          pluginSection.focus();
        }
      }
    }
  }

  void initialize();
})();
</script>
</body>
</html>
`
