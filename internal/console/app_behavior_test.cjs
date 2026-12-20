'use strict';

// Run with: node internal/console/app_behavior_test.cjs
// The suite uses only Node built-ins. Go skips it when Node is unavailable.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const original = fs.readFileSync(path.join(__dirname, 'static/app.js'), 'utf8');

function loadConsole() {
  const document = {
    readyState: 'loading', activeElement: null,
    addEventListener() {},
    createElement(tag) { return new Node(tag); },
    createTextNode(text) { const node = new Node('#text'); node.textContent = text; return node; },
    querySelectorAll(selector) {
      if (selector === '[data-probe-site]') return siteButtons;
      if (selector === '[data-probe-channel]') return channelButtons;
      return [];
    },
    querySelector() { return null; }
  };
  const siteButtons = [];
  const channelButtons = [];
  class Node {
    constructor(tag) {
      this.tagName = tag;
      this.children = [];
      this.attributes = {};
      this.listeners = {};
      this.disabled = false;
      this.hidden = false;
      this.className = '';
      this.classList = {
        add: name => { this.className += ' ' + name; },
        toggle: (name, enabled) => {
          const classes = this.className.split(/\s+/).filter(value => value && value !== name);
          if (enabled) classes.push(name);
          this.className = classes.join(' ');
        }
      };
      this.value = '';
      this.ownText = '';
    }
    set textContent(value) { this.ownText = String(value); this.children = []; }
    get textContent() { return this.ownText + this.children.map(child => child.textContent).join(''); }
    appendChild(child) { this.children.push(child); return child; }
    setAttribute(name, value) { this.attributes[name] = String(value); }
    getAttribute(name) { return this.attributes[name]; }
    addEventListener(name, handler) { this.listeners[name] = handler; }
    click() { if (!this.disabled && this.listeners.click) return this.listeners.click(); }
    focus() { document.activeElement = this; }
    select() { document.activeElement = this; this.selected = true; }
    contains(node) { return this === node || this.children.some(child => child.contains(node)); }
    querySelectorAll(selector) {
      const found = [];
      function visit(node) {
        node.children.forEach(child => {
          const attribute = selector.match(/^\[([^=]+)="([^"]*)"\]$/);
          if ((selector.startsWith('.') && child.className.split(/\s+/).includes(selector.slice(1))) ||
            (attribute && child.getAttribute(attribute[1]) === attribute[2]) ||
            selector.split(',').some(tag => child.tagName === tag.trim()) ||
            (selector.startsWith('button:not(') && ((child.tagName === 'button' && !child.disabled) || child.getAttribute('tabindex') === '0'))) found.push(child);
          visit(child);
        });
      }
      visit(this);
      return found;
    }
    querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  }
  const requests = [];
  const clipboard = [];
  const intervals = new Set();
  const context = {
    document, console,
    navigator: { clipboard: { writeText(value) { clipboard.push(value); return Promise.resolve(); } } },
    window: {
      location: { pathname: '/gateway/console/' },
      setInterval(tick) { intervals.add(tick); return tick; },
      clearInterval(tick) { intervals.delete(tick); }
    },
    fetch(url, options) {
      return new Promise((resolve, reject) => requests.push({
        url, options, reject,
        respond(status, body) { resolve({ status, ok: status >= 200 && status < 300, json: () => Promise.resolve(body) }); }
      }));
    }
  };
  const marker = /  if \(document\.readyState === 'loading'\)/;
  assert.match(original, marker, 'bootstrap marker must be unique and present');
  const instrumented = original.replace(marker, `globalThis.consoleUnderTest={state,els,FIELDS,CHOICE_LABELS,RESOURCES,breakerLineCell,breakerResetTarget,
    checkClientVersions,renderProfiles,showSettingsView,policyField,attemptResponseCell,runProbeSweep,probeUpstreamNow,probeChannelNow,probeScheduleText,probeBadge,renderProbes,probeDetail,requestDetail,copyRequestRecord,resetLines,lineDetailRow,LINE_LEADING_MODEL,actionCell,buildField,createKeysField,createModelPicker,upstreamAPILabel,
    openUpstreamHelp,closeUpstreamHelp,upstreamHelpKeydown,renderUpstreamHelp,renderBreakers,
    duplicateUpstream,copyUpstream,nextCopyName,openConfirm,closeConfirm,runConfirm,
    bindRequestPager,renderRequestPager,requestPages,requestsQuery,goToRequestPage,applyRequestLog,requestStatusBadge,renderRequests,requestReasoningCell,
    renderUsage,usageRetentionText,clearUsageLog,handleClearedUsage,
    stubEffects(effects){showNotice=effects.notice;showBanner=effects.banner;showAuth=effects.auth;refresh=effects.refresh;}};
    if (document.readyState === 'loading')`);
  vm.runInNewContext(instrumented, context, { filename: 'app.js' });
  const ui = context.consoleUnderTest;
  const effects = { notices: [], banners: [], auth: [], refreshes: 0 };
  ui.stubEffects({
    notice: message => effects.notices.push(message),
    banner: (title, detail) => effects.banners.push({title, detail}),
    auth: message => effects.auth.push(message),
    refresh: () => { effects.refreshes++; }
  });
  function button(label) {
    const node = new Node('button');
    const text = new Node('span'); text.className = 'btn-label'; text.textContent = label;
    node.appendChild(text); return node;
  }
  ui.els.probesRunAll = button('探测全部线路');
  ui.els.upstreamsProbeAll = button('检测全部');
  ui.els.upstreamsHelp = button('帮助');
  ui.els.upstreamsHelpClose = button('关闭');
  ui.els.upstreamsHelpFields = new Node('div');
  ui.els.upstreamsHelpContent = new Node('div');
  ui.els.upstreamsHelpContent.setAttribute('tabindex', '0');
  ui.els.upstreamsHelpContent.appendChild(ui.els.upstreamsHelpFields);
  ui.els.upstreamsHelpOverlay = new Node('div');
  ui.els.upstreamsHelpOverlay.hidden = true;
  ui.els.upstreamsHelpOverlay.appendChild(ui.els.upstreamsHelpClose);
  ui.els.upstreamsHelpOverlay.appendChild(ui.els.upstreamsHelpContent);
  ui.els.app = new Node('div');
  ui.els.breakersBody = new Node('tbody');
  ui.els.breakersMeta = new Node('span');
  ui.els.breakersEmpty = new Node('div');
  ui.els.breakersTable = new Node('table');
  for (const key of ['editorOverlay', 'confirmOverlay', 'secretOverlay']) { ui.els[key] = new Node('div'); ui.els[key].hidden = true; }
  // The confirm dialog can carry one input (the copy of an upstream needs a name
  // for it), so the harness gives it the same elements the page does.
  ui.els.confirmTitle = new Node('h2');
  ui.els.confirmText = new Node('p');
  ui.els.confirmField = new Node('div');
  ui.els.confirmField.hidden = true;
  ui.els.confirmFieldLabel = new Node('label');
  ui.els.confirmInput = new Node('input');
  ui.els.confirmFeedback = new Node('p');
  ui.els.confirmSubmit = button('确定');
  ui.els.confirmCancel = button('取消');
  return { ui, effects, requests, clipboard, intervals, document, siteButtons, channelButtons, button, Node };
}

function plain(value) { return JSON.parse(JSON.stringify(value)); }
function event(key, shiftKey = false) {
  return { key, shiftKey, prevented: false, preventDefault() { this.prevented = true; } };
}

async function testClientVersions() {
  const { ui, effects, requests, intervals, document, button, Node } = loadConsole();
  const profiles = [
    { id: 'codex', name: 'Codex CLI', confidence: 'verified', headers: { 'User-Agent': 'sample' } },
    { id: 'omp', name: 'Oh My Pi', confidence: 'passthrough' },
    { id: 'fluxgate', name: 'Fluxgate 统一版本', confidence: 'gateway', headers: { 'User-Agent': 'Fluxgate/abc1234' } }
  ];
  ui.els.profilesCheck = button('检查最新版本');
  ui.els.profilesBody = new Node('tbody');
  ui.els.profilesMeta = new Node('span');
  ui.els.profilesEmpty = new Node('div');
  ui.state.configuration = { client_profiles: profiles };
  ui.renderProfiles();
  assert.match(ui.els.profilesBody.textContent, /未检查/);
  assert.equal(requests.length, 0);
  const field = ui.buildField('upstreams', { name: 'client_profile', kind: 'text' }, { client_profile: 'codex' });
  assert.match(field.input.textContent, /Oh My Pi（原样透传）/);
  assert.match(field.input.textContent, /Fluxgate 统一版本（网关自身）/);
  assert.equal(field.read(), 'codex');
  field.input.value = 'fluxgate';
  assert.equal(field.read(), 'fluxgate');
  field.input.value = '';
  assert.equal(field.read(), '', 'selecting no preset must clear the saved value');

  const check = ui.checkClientVersions();
  assert.equal(ui.els.profilesCheck.disabled, true);
  ui.checkClientVersions();
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, '/gateway/management/client-profiles/versions');
  assert.equal(requests[0].options.method, 'POST');
  assert.deepEqual(JSON.parse(requests[0].options.body), {});
  ui.state.configuration = { client_profiles: profiles, resources: { upstreams: ['refreshed'] } };
  ui.state.expanded.profiles = { omp: true, fluxgate: true };
  const versions = { codex: { version: '0.170.1' }, omp: { version: '2.3.4', error: 'unreachable',
    source: 'https://registry.example/omp', checked_at: '2026-01-01T02:00:00Z', fetched_at: '2026-01-01T01:00:00Z' } };
  requests[0].respond(200, { client_versions: versions });
  await check;
  assert.equal(ui.els.profilesCheck.disabled, false);
  assert.equal(ui.state.configuration.resources.upstreams[0], 'refreshed');
  assert.equal(ui.els.profilesBody.children[0].children.length, 6);
  assert.equal(ui.els.profilesBody.children[2].children[0].colSpan, 6);
  assert.match(ui.els.profilesBody.textContent, /0\.170\.1/);
  assert.match(ui.els.profilesBody.textContent, /2\.3\.4上次结果/);
  assert.match(ui.els.profilesBody.textContent, /上次成功/);
  assert.match(ui.els.profilesBody.textContent, /本地构建/);
  assert.match(ui.els.profilesBody.textContent, /Fluxgate\/abc1234/);
  assert.doesNotMatch(ui.els.profilesBody.textContent, /未检查/);
  assert.match(ui.els.profilesBody.textContent, /registry.example/);
  assert.match(ui.els.profilesBody.textContent, /无法连接发布源/);
  assert.match(effects.banners.at(-1).detail, /1 \/ 2/);
  assert.match(ui.attemptResponseCell({response: '{"code":"client_not_allowed"}'}).textContent, /升级实际客户端/);

  const reference = ui.policyField({ key: 'gateway.client_releases.reference', kind: 'choice', choices: ['none', 'codex', 'omp'] }, 'omp');
  assert.match(reference.wrapper.textContent, /不发送参考版本Codex CLIOh My Pi/);
  assert.equal(reference.read(), 'omp');
  const automatic = ui.policyField({ key: 'gateway.client_releases.automatic', kind: 'bool' }, true);
  assert.equal(automatic.read(), true);
  ui.state.configuration.policy = { 'gateway.client_releases.reference': 'omp', 'gateway.client_releases.automatic': true };
  const snapshot = version => ({
    client_profiles: profiles.map(item => item.id === 'fluxgate' ? { ...item,
      headers: { ...item.headers, 'X-Fluxgate-Release-Reference': 'omp/' + version } } : item),
    client_versions: { codex: { version: '0.170.1' }, omp: { version } }
  });
  const retry = ui.checkClientVersions();
  requests.at(-1).respond(200, snapshot('2.3.5'));
  await retry;
  assert.match(effects.notices.at(-1), /2 \/ 2/);
  assert.match(ui.els.profilesMeta.textContent, /每日自动检查/);
  assert.match(ui.els.profilesBody.textContent, /2\.3\.5参考 omp/);
  assert.match(ui.els.profilesBody.textContent, /X-Fluxgate-Release-Referenceomp\/2\.3\.5/);
  assert.doesNotMatch(ui.els.profilesBody.textContent, /上次结果/);
  ui.state.view = 'settings';
  ui.els.settingsPanels = [];
  ui.els.settingsNav = new Node('nav');
  ui.state.configuration.policy['gateway.client_releases.automatic'] = false;
  ui.showSettingsView('profiles');
  assert.equal(intervals.size, 1);
  assert.equal(requests.length, 2, 'disabled automatic checks skip polling');
  ui.state.configuration.policy['gateway.client_releases.automatic'] = true;
  document.hidden = true;
  ui.state.timer();
  assert.equal(requests.length, 2, 'hidden tabs do not poll');
  document.hidden = false;
  const poll = ui.state.timer();
  ui.state.timer();
  assert.equal(requests.length, 3, 'only one cache read can be active');
  assert.equal(requests.at(-1).url, '/gateway/management/client-profiles/versions');
  assert.equal(requests.at(-1).options.method, 'GET');
  requests.at(-1).respond(200, snapshot('2.3.6'));
  await poll;
  assert.match(ui.els.profilesBody.textContent, /2\.3\.6参考 omp/);
  assert.match(ui.els.profilesBody.textContent, /X-Fluxgate-Release-Referenceomp\/2\.3\.6/);

  const late = ui.state.timer();
  const oldRequest = requests.at(-1);
  const manual = ui.checkClientVersions();
  requests.at(-1).respond(200, snapshot('2.3.7'));
  await manual;
  oldRequest.respond(200, snapshot('2.3.6'));
  await late;
  assert.match(ui.els.profilesBody.textContent, /2\.3\.7参考 omp/);
  const leaving = ui.state.timer();
  ui.showSettingsView('policy');
  assert.equal(intervals.size, 0);
  assert.equal(ui.state.timer, null);
  requests.at(-1).respond(200, snapshot('2.3.8'));
  await leaving;
  assert.equal(ui.state.configuration.client_versions.omp.version, '2.3.7');

  const denied = ui.checkClientVersions();
  requests.at(-1).respond(401, {});
  await denied;
  assert.equal(ui.els.profilesCheck.disabled, false);
  assert.equal(effects.auth.length, 1);
}

async function testUpstreamProbe() {
  const { ui, effects, requests, siteButtons, button } = loadConsole();
  const row = { id: '7' };
  const b = button('检测'); b.setAttribute('data-probe-site', '7'); siteButtons.push(b);
  const pending = ui.probeUpstreamNow(row, b);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, '/gateway/management/probes/run');
  assert.equal(requests[0].options.method, 'POST');
  assert.deepEqual(JSON.parse(requests[0].options.body), { site_id: 7 });
  assert.equal(b.disabled, true);
  assert.equal(b.textContent, '处理中…');
  ui.probeUpstreamNow(row, b);
  assert.equal(requests.length, 1, 'same site cannot be submitted twice');
  const repainted = ui.actionCell('upstreams', row, { actions: ['detect'] }).children[0].children[0];
  assert.equal(repainted.disabled, true, 'repainted row retains pending state');
  siteButtons.push(repainted);
  requests[0].respond(200, { probes: [{ ok: true }, { ok: false }, null] });
  await pending;
  assert.equal(b.disabled, false);
  assert.equal(repainted.disabled, false);
  assert.equal(b.textContent, '检测');
  assert.match(effects.notices[0], /1 \/ 3 条线路正常/);
  assert.match(effects.notices[0], /「探测」页/);
  assert.doesNotMatch(effects.notices[0], /出现在这里|当前列表/);
  assert.equal(effects.refreshes, 1);

  for (const [status, code, word] of [[400, 'invalid_probe', '参数无效'], [404, 'unknown_site', '没有可检测的线路'], [504, 'probe_timeout', '超时']]) {
    const p = ui.probeUpstreamNow(row, b);
    requests.at(-1).respond(status, { error: { code } });
    await p;
    assert.equal(b.disabled, false);
    assert.match(effects.banners.at(-1).detail, new RegExp(word));
  }
  const auth = ui.probeUpstreamNow(row, b);
  requests.at(-1).respond(401, {}); await auth;
  assert.equal(effects.auth.length, 1); assert.equal(b.disabled, false);
  const network = ui.probeUpstreamNow(row, b);
  requests.at(-1).reject(new Error('offline')); await network;
  assert.equal(b.disabled, false); assert.equal(b.textContent, '检测');
  assert.equal(effects.banners.at(-1).detail, 'offline');
  assert.deepEqual(Object.keys(ui.state.probes.sites), []);
  const count = requests.length;
  ui.probeUpstreamNow({id: 'bad'}, b);
  assert.equal(requests.length, count);
}

async function testChannelProbeFailure() {
  const { ui, requests, effects, button } = loadConsole();
  const b = button('再探测');
  let pending = ui.probeChannelNow('line', b);
  ui.probeChannelNow('line', b);
  assert.equal(requests.length, 1);
  assert.deepEqual(JSON.parse(requests[0].options.body), {channel_id: 'line'});
  requests[0].reject(new Error('channel offline'));
  await pending;
  assert.equal(b.disabled, false);
  assert.equal(b.textContent, '再探测');
  assert.equal(effects.banners.at(-1).detail, 'channel offline');
  pending = ui.probeChannelNow('line', b);
  requests.at(-1).respond(401, {}); await pending;
  assert.equal(effects.auth.length, 1);
 }

async function testSweep() {
  const { ui, effects, requests, button } = loadConsole();
  const upstream = ui.els.upstreamsProbeAll;
  let pending = ui.runProbeSweep(upstream, '检测全部');
  assert.deepEqual(JSON.parse(requests[0].options.body), {});
  assert.equal(upstream.disabled, true);
  assert.equal(ui.els.probesRunAll.disabled, true);
  ui.runProbeSweep();
  assert.equal(requests.length, 1);
  requests[0].respond(202, { started: true }); await pending;
  assert.equal(upstream.disabled, false);
  assert.equal(upstream.textContent, '检测全部');
  assert.equal(ui.els.probesRunAll.textContent, '探测全部线路');
  assert.match(effects.notices.at(-1), /「探测」页/);
  pending = ui.runProbeSweep();
  requests.at(-1).respond(409, {}); await pending;
  assert.match(effects.notices.at(-1), /还在进行中/);
  pending = ui.runProbeSweep();
  requests.at(-1).respond(401, {}); await pending;
  assert.equal(effects.auth.length, 1);
  pending = ui.runProbeSweep();
  requests.at(-1).reject(new Error('network')); await pending;
  assert.equal(ui.state.probes.running, false);
  assert.equal(ui.els.probesRunAll.disabled, false);
  assert.equal(upstream.disabled, false);
  assert.equal(effects.banners.at(-1).detail, 'network');
  const custom = button('开始');
  pending = ui.runProbeSweep(custom, '开始');
  requests.at(-1).respond(400, {}); await pending;
  assert.equal(custom.textContent, '开始');
}

async function testDisabledModelProbe() {
  const { ui, effects, requests, channelButtons } = loadConsole();
  const line = {id: '12', model: 'alias', sourceModel: 'actual-model', key: 'masked-key',
    enabled: false, reasons: ['上游停用', '线路停用']};
  function renderButton() {
    const row = ui.lineDetailRow(line, ui.LINE_LEADING_MODEL);
    assert.ok(row.textContent.includes('已停用'));
    const b = row.querySelector('[data-probe-channel="12"]');
    assert.ok(b, 'each model line in upstream details has a probe action');
    channelButtons.push(b);
    return b;
  }
  const b = renderButton();
  assert.equal(b.disabled, false, 'disabled routing must not disable model detection');
  assert.equal(b.textContent, '检测模型');
  const pending = b.click();
  assert.deepEqual(JSON.parse(requests[0].options.body), {channel_id: '12'});
  assert.equal(b.disabled, true);
  const repainted = renderButton();
  assert.equal(repainted.disabled, true, 'repaint retains the pending model check');
  assert.equal(repainted.textContent, '处理中…');
  repainted.click();
  assert.equal(requests.length, 1, 'repaint must not allow a duplicate probe');
  requests[0].respond(200, {probes: [{ok: true, model: 'actual-model'}]});
  await pending;
  for (const current of [b, repainted]) {
    assert.equal(current.disabled, false);
    assert.equal(current.textContent, '检测模型');
  }
  assert.match(effects.notices.at(-1), /模型「actual-model」检测完成：1 \/ 1/);
  assert.match(effects.notices.at(-1), /「探测」页/);
  assert.equal(effects.refreshes, 1);
  assert.equal(line.enabled, false);
  let retry = b.click();
  requests.at(-1).respond(404, {error: {code: 'unknown_channel'}});
  await retry;
  assert.match(effects.banners.at(-1).detail, /具体模型名/);
  retry = b.click();
  requests.at(-1).reject(new Error('model offline'));
  await retry;
  assert.equal(b.disabled, false);
  assert.equal(b.textContent, '检测模型');
  assert.deepEqual(Object.keys(ui.state.probes.channels), []);
}

async function testUpstreamStatusRefreshesLines() {
  const { ui, requests, effects } = loadConsole();
  const configuration = status => ({resources: {
    upstreams: [{id: 1, name: 'alpha', status}],
    accounts: [{id: 2, site_id: 1, status: 'active', access_token: 'masked-key'}],
    routes: [{id: 4, model_pattern: 'gpt-4o', enabled: true}],
    channels: [{id: 3, route_id: 4, account_id: 2, enabled: true}]
  }});
  const snapshot = enabled => ({channels: [{id: '3', enabled, state: {status: enabled ? 'ready' : 'inactive'}}]});
  const columns = ui.RESOURCES.upstreams.columns;
  const statusColumn = columns.find(column => column.label === '状态');
  const linesColumn = columns.find(column => column.label === '线路状态');
  const current = () => ui.state.configuration.resources.upstreams[0];
  let refreshedSnapshot;
  ui.stubEffects({
    notice: message => effects.notices.push(message),
    banner: (title, detail) => effects.banners.push({title, detail}),
    auth: message => effects.auth.push(message),
    refresh: () => { effects.refreshes++; ui.state.snapshot = refreshedSnapshot; }
  });
  ui.state.configuration = configuration('disabled');
  ui.state.snapshot = snapshot(false);
  assert.match(linesColumn.cell(current()).textContent, /停用 1/);

  for (const [status, enabled, label] of [['active', true, '可用 1'], ['disabled', false, '停用 1']]) {
    const b = statusColumn.cell(current());
    const previousSnapshot = ui.state.snapshot;
    b.click();
    assert.equal(b.disabled, true);
    b.click();
    const request = requests.at(-1);
    assert.equal(request.url, '/gateway/management/configuration/upstreams/1');
    assert.equal(request.options.method, 'PUT');
    assert.deepEqual(JSON.parse(request.options.body), {status});
    assert.equal(ui.state.snapshot, previousSnapshot, 'a pending write keeps the current line state');
    refreshedSnapshot = snapshot(enabled);
    const refreshes = effects.refreshes;
    request.respond(200, {configuration: configuration(status)});
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(effects.refreshes, refreshes + 1, 'a successful toggle refreshes runtime line states');
    assert.equal(ui.state.snapshot, refreshedSnapshot);
    assert.equal(current().status, status);
    assert.match(linesColumn.cell(current()).textContent, new RegExp(label));
  }
  assert.equal(requests.length, 2, 'each toggle submits one partial update');
  assert.equal(effects.banners.length, 0);

  const b = statusColumn.cell(current());
  b.click();
  requests.at(-1).respond(400, {error: {code: 'invalid_configuration'}});
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(b.disabled, false);
  assert.equal(effects.refreshes, 2, 'a refused toggle does not refresh or enable lines');
  assert.equal(current().status, 'disabled');
  assert.match(linesColumn.cell(current()).textContent, /停用 1/);
  assert.equal(effects.banners.length, 1);
}

function testHelpAndEditor() {
  const { ui, document, Node } = loadConsole();
  ui.openUpstreamHelp();
  assert.equal(ui.els.upstreamsHelpOverlay.hidden, false);
  assert.equal(document.activeElement, ui.els.upstreamsHelpClose);
  assert.equal(ui.els.upstreamsHelp.getAttribute('aria-expanded'), 'true');
  for (const [name, field] of Object.entries(ui.FIELDS.upstreams)) {
    // The mapping is edited per model inside the picker, so the dialog leaves it out.
    if (field.help && name !== 'model_mapping') assert.ok(ui.els.upstreamsHelpFields.textContent.includes(field.help), name);
  }
  assert.ok(!ui.els.upstreamsHelpFields.textContent.includes(ui.FIELDS.upstreams.model_mapping.help),
    'the mapping section describes an input the form does not render');
  assert.ok(ui.els.upstreamsHelpFields.children.every(section => section.className === 'upstream-help-section'));
  assert.match(ui.els.upstreamsHelpFields.textContent, /末四位掩码/);
  assert.match(ui.els.upstreamsHelpFields.textContent, /cn:deepseek-v4\.1-flash/);
  for (const shift of [false, true]) {
    (shift ? ui.els.upstreamsHelpClose : ui.els.upstreamsHelpContent).focus();
    const tab = event('Tab', shift);
    assert.equal(ui.upstreamHelpKeydown(tab), true);
    assert.equal(tab.prevented, true);
    assert.equal(document.activeElement, shift ? ui.els.upstreamsHelpContent : ui.els.upstreamsHelpClose);
  }
  const outside = event('Tab');
  ui.els.upstreamsHelp.focus();
  ui.upstreamHelpKeydown(outside);
  assert.equal(outside.prevented, true);
  assert.equal(document.activeElement, ui.els.upstreamsHelpClose);
  const escape = event('Escape');
  ui.upstreamHelpKeydown(escape);
  assert.equal(escape.prevented, true);
  assert.equal(ui.els.upstreamsHelpOverlay.hidden, true);
  assert.equal(document.activeElement, ui.els.upstreamsHelp);
  assert.equal(ui.els.editorOverlay.hidden, true);
  assert.equal(ui.upstreamHelpKeydown(event('Escape')), false, 'other dialogs keep their keyboard handler');
  ui.openUpstreamHelp();
  ui.closeUpstreamHelp();
  assert.equal(document.activeElement, ui.els.upstreamsHelp);
  ui.els.editorOverlay.hidden = false;
  ui.openUpstreamHelp();
  assert.equal(ui.els.upstreamsHelpOverlay.hidden, true, 'help cannot overlap an existing editor');

  const upstream = ui.buildField('upstreams', { name: 'url', kind: 'text' }, { url: 'https://example.test' });
  assert.equal(upstream.wrapper.querySelectorAll('.field-help').length, 0);
  const other = ui.buildField('proxies', { name: 'url', kind: 'text' }, null);
  assert.equal(other.wrapper.querySelectorAll('.field-help').length, 1, 'other resources retain field help');
  const keys = ui.createKeysField({name: 'keys'}, null);
  assert.equal(keys.wrapper.querySelectorAll('.field-help').length, 0);
  keys.input.value = 'key-one\nkey-two';
  assert.deepEqual(plain(keys.read()), ['key-one', 'key-two']);
  const picker = ui.createModelPicker(null);
  assert.equal(picker.wrapper.querySelectorAll('.field-help').length, 0);
  assert.match(picker.wrapper.textContent, /还没有模型/);
  assert.ok(picker.wrapper instanceof Node);
}

function testBreakerHistory() {
  const { ui } = loadConsole();
  assert.equal(ui.breakerLineCell({lines: ['known', 'known']}).textContent, 'known');
  ui.state.channelNames.line = 'Current';
  assert.equal(ui.breakerLineCell({channel_id: 'line'}).textContent, 'Current');
  const named = ui.breakerLineCell({site_id: 7, site_name: '<script>name</script>', key: 'SECRET'});
  assert.equal(named.textContent, '<script>name</script>（历史线路）');
  assert.equal(named.children.length, 0, 'names are plain text');
  assert.doesNotMatch(named.textContent + named.title, /SECRET/);
  assert.match(named.title, /密钥已不再属于任何线路/);
  assert.match(named.title, /全部恢复/);
  assert.equal(ui.breakerLineCell({site_id: 7}).textContent, '上游#7（历史线路）');
  // An upstream whose models were all deselected has no line in the snapshot, so
  // the name has to come from the configuration the console already holds.
  ui.state.configuration = {resources: {upstreams: [{id: 7, name: 'Token Nest'}]}};
  assert.equal(ui.breakerLineCell({site_id: 7}).textContent, 'Token Nest（历史线路）');
  assert.equal(ui.breakerLineCell({site_id: '7'}).textContent, 'Token Nest（历史线路）');
  ui.state.configuration = null;
  assert.equal(ui.breakerLineCell({}).textContent, '未关联线路（历史记录）');
  const exactHistory = ui.breakerLineCell({site_id: 7, circuit_id: 'historical-model-id'});
  assert.match(exactHistory.title, /点击「恢复」可单独清除/);
  assert.doesNotMatch(exactHistory.title, /全部恢复/);
  assert.equal(ui.breakerResetTarget({site_id: 7, site_name: 'Only display'}), null,
    'a single record must not fall back to resetting its entire upstream');
  assert.deepEqual(plain(ui.breakerResetTarget({circuit_id: 'model-a-id', site_id: 7, model: 'model-a'})),
    {scope: 'circuit', circuit_id: 'model-a-id'});
  assert.deepEqual(plain(ui.breakerResetTarget({channel_id: 'line', site_id: 7, model: 'm'})), {scope: 'channel', channel_id: 'line', model: 'm'});
  assert.equal(ui.breakerResetTarget({site_name: 'No identity'}), null);
}

async function testModelCooldownReset() {
  const { ui, requests, effects, button } = loadConsole();
  const modelA = {id: '10', model: 'public-a', enabled: true,
    state: {status: 'cooling', model: 'actual-a', circuit_id: 'scope-a'}, reasons: []};
  const modelB = {id: '11', model: 'model-b', enabled: true,
    state: {status: 'ready'}, reasons: []};
  const b = button('清除冷却');
  const sameCircuit = {...modelA, id: '12', model: 'another-public-name'};
  const pending = ui.resetLines([modelA, modelB, sameCircuit], b);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 1, 'shared key circuits must be reset only once');
  assert.deepEqual(JSON.parse(requests[0].options.body), {scope: 'circuit', circuit_id: 'scope-a'});
  assert.equal(b.disabled, true);
  requests[0].respond(200, {reset: 1});
  await pending;
  assert.equal(b.disabled, false);
  assert.equal(effects.refreshes, 1);
  assert.match(effects.notices.at(-1), /1 项冷却记录/);
}

function modelPicker(row) {
  const harness = loadConsole();
  const { ui, Node } = harness;
  ui.els.editorFields = new Node('div');
  ui.els.editorFeedback = new Node('div');
  const url = new Node('div');
  url.setAttribute('data-field', 'url');
  const input = new Node('input'); input.value = 'https://upstream.example/v1';
  url.appendChild(input); ui.els.editorFields.appendChild(url);
  const picker = ui.createModelPicker(row);
  ui.els.editorFields.appendChild(picker.wrapper);
  return { ...harness, picker };
}

function testRequestPager() {
  const { ui, effects, button, Node } = loadConsole();
  for (const name of ['First', 'Prev', 'Next', 'Last']) { ui.els['requests' + name] = button(name); }
  ui.els.requestsPageNote = new Node('span');
  ui.state.requests.total = 41;
  ui.state.requests.failedOnly = true;
  ui.state.requests.model = 'cn:gpt-4.1';
  ui.bindRequestPager();
  const render = () => ui.renderRequestPager(ui.state.requests.total, ui.requestPages());
  const disabled = () => ['First', 'Prev', 'Next', 'Last'].map(name => ui.els['requests' + name].disabled);
  render();
  assert.deepEqual(disabled(), [true, true, false, false]);
  assert.ok(ui.els.requestsPageNote.textContent.includes('第 1 / 3 页'));
  ui.els.requestsLast.click(); render();
  assert.equal(ui.state.requests.page, 2);
  assert.equal(ui.requestsQuery(), '/management/requests?limit=20&offset=40&failed=1&model=cn%3Agpt-4.1',
    'jumping to the last page preserves both filters');
  assert.deepEqual(disabled(), [false, false, true, true]);
  assert.ok(ui.els.requestsPageNote.textContent.includes('第 3 / 3 页'));
  const refreshes = effects.refreshes;
  ui.els.requestsLast.click(); ui.els.requestsNext.click();
  assert.equal(effects.refreshes, refreshes, 'disabled last-page buttons do not request another page');
  ui.els.requestsPrev.click(); render();
  assert.equal(ui.state.requests.page, 1);
  assert.deepEqual(disabled(), [false, false, false, false]);
  ui.els.requestsFirst.click(); render();
  assert.equal(ui.state.requests.page, 0);
  assert.match(ui.requestsQuery(), /offset=0&failed=1&model=cn%3Agpt-4.1/);
  ui.els.requestsNext.click(); render();
  assert.equal(ui.state.requests.page, 1, 'ordinary next-page navigation still works');
  ui.goToRequestPage(999);
  assert.equal(ui.state.requests.page, 2, 'page navigation cannot run beyond the last page');
  ui.applyRequestLog({ok: true, body: {requests: [], total: 1}}); render();
  assert.equal(ui.state.requests.page, 0, 'retention shrinking the log returns to its remaining page');
  assert.deepEqual(disabled(), [true, true, true, true], 'one page has no possible navigation');
  ui.state.requests.page = 4;
  ui.applyRequestLog({ok: true, body: {requests: [], total: 0}}); render();
  assert.equal(ui.state.requests.page, 0, 'an emptied log resets the page');
  assert.equal(ui.els.requestsPageNote.textContent, '共 0 条');
  assert.deepEqual(disabled(), [true, true, true, true]);
}

function testRequestFailureBadges() {
  const { ui } = loadConsole();
  for (const status of [101, 201, 204, 206, 301, 302, 304, 400, 429]) {
    assert.equal(ui.requestStatusBadge({status, failed: false}).className, 'badge badge-warning', String(status));
  }
  assert.equal(ui.requestStatusBadge({status: 200, failed: false}).className, 'badge badge-success');
  assert.equal(ui.requestStatusBadge({status: 200, error_code: 'wrong_answer'}).className, 'badge badge-warning');
  assert.equal(ui.requestStatusBadge({status: 200, error_code: '   '}).className, 'badge badge-success');
  assert.equal(ui.requestStatusBadge({status: 500, failed: true}).className, 'badge badge-danger');
  assert.equal(ui.requestStatusBadge({status: 0, failed: true}).textContent, '未转发');
}

async function testRequestReasoning() {
  const { ui, Node, button, clipboard } = loadConsole();
  for (const level of ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'ultra']) {
    assert.equal(ui.requestReasoningCell({reasoning_effort: level}).textContent, level,
      'reasoning levels retain the requested spelling, including unknown levels');
  }
  for (const value of [undefined, null, '', '   ']) {
    const node = ui.requestReasoningCell({reasoning_effort: value});
    assert.equal(node.textContent, '未指定');
    assert.match(node.title, /默认值未知/);
  }
  const unsafe = '<img src=x onerror=alert(1)>';
  const unknown = ui.requestReasoningCell({reasoning_effort: unsafe});
  assert.equal(unknown.textContent, unsafe);
  assert.equal(unknown.children.length, 0, 'unknown levels are rendered as plain text');

  for (const key of ['requestsBody', 'requestsMeta', 'requestsRetention', 'requestsTable', 'requestsEmpty']) {
    ui.els[key] = new Node(key === 'requestsTable' ? 'table' : 'div');
  }
  ui.els.requestsFailed = button('只看失败');
  ui.els.requestsTable.appendChild(new Node('thead'));
  const record = {id: 1, request_id: 'req-reasoning', model: 'gpt-test', path: '/v1/responses',
    reasoning_effort: 'xhigh', status: 200, duration_ms: 12, attempts: []};
  ui.applyRequestLog({ok: true, body: {requests: [record, {...record, id: 2, reasoning_effort: undefined}], total: 2}});
  ui.renderRequests();
  const headers = ui.els.requestsTable.querySelectorAll('th').map(node => node.textContent);
  assert.deepEqual(headers.slice(2, 5), ['模型', '推理等级', '线路']);
  assert.equal(ui.els.requestsBody.children[0].children[3].textContent, 'xhigh');
  assert.equal(ui.els.requestsBody.children[1].children[3].textContent, '未指定', 'old records do not assume a model default');
  ui.els.requestsBody.children[0].querySelector('button').listeners.click({stopPropagation() {}});
  const details = ui.els.requestsBody.children[1].children[0];
  assert.equal(details.colSpan, headers.length, 'expanded records cover the added column');
  assert.match(details.textContent, /推理等级xhigh/);
  details.querySelector('.copy-button').click();
  await Promise.resolve();
  assert.match(clipboard.at(-1), /推理等级: xhigh\n/);
}

function modelLines(picker) {
  return picker.wrapper.querySelectorAll('.model-line').map(line => ({
    box: line.children[0], name: line.querySelector('.model-exposed'), target: line.querySelector('.model-target')
  }));
}

function editInput(input, value) {
  input.value = value; input.listeners.input();
}

function pickerValues(picker) {
  return plain(Object.fromEntries(picker.fields.map(field => [field.name, field.read()])));
}

async function listModels(harness, models) {
  harness.picker.wrapper.querySelector('.picker-toolbar').children[0].click();
  assert.equal(harness.requests.at(-1).url, '/gateway/management/upstreams/models');
  harness.requests.at(-1).respond(200, { models });
  await new Promise(resolve => setImmediate(resolve));
}

function testModelNamesAreEditable() {
  const { picker } = modelPicker({
    models: ['deepseek-v4.1-flash', 'gpt-4.1'],
    model_mapping: { 'deepseek-v4.1-flash': 'cn:deepseek-v4.1-flash' }
  });
  let [deepseek, gpt] = modelLines(picker);
  assert.equal(deepseek.name.tagName, 'input');
  editInput(deepseek.name, ' Public-DeepSeek ');
  editInput(gpt.name, 'public-gpt');
  assert.equal(gpt.target.value, 'gpt-4.1', 'renaming an unmapped model preserves the upstream name');
  editInput(gpt.target, ' provider/gpt-4.1-latest ');
  assert.deepEqual(pickerValues(picker), {
    models: ['public-deepseek', 'public-gpt'],
    model_mapping: { 'public-deepseek': 'cn:deepseek-v4.1-flash', 'public-gpt': 'provider/gpt-4.1-latest' }
  });
  const filter = picker.wrapper.querySelector('.filter-input');
  editInput(filter, 'cn:deepseek');
  assert.equal(modelLines(picker).length, 1, 'the upstream name remains searchable after renaming');
  picker.wrapper.querySelector('.picker-bulk').children[1].click();
  assert.deepEqual(pickerValues(picker).models, ['public-gpt'], 'bulk selection stays scoped to visible rows');
  editInput(filter, '');
  picker.wrapper.querySelector('.picker-bulk').children[0].click();
  [deepseek, gpt] = modelLines(picker);
  assert.equal(deepseek.name.value, 'public-deepseek', 'a repaint preserves the edited name');
  editInput(gpt.name, 'channel/PUBLIC-DEEPSEEK:free');
  assert.throws(() => pickerValues(picker), error => /重复/.test(error.message));
  editInput(gpt.name, '   ');
  assert.throws(() => pickerValues(picker), error => /不能为空/.test(error.message));
  gpt.box.checked = false; gpt.box.listeners.change();
  assert.deepEqual(pickerValues(picker), {
    models: ['public-deepseek'], model_mapping: { 'public-deepseek': 'cn:deepseek-v4.1-flash' }
  });
}

function testManualModelAcceptsBothNames() {
  const { picker } = modelPicker(null);
  const [name, target, add] = picker.wrapper.querySelector('.picker-manual').children;
  name.value = ' Public-Model '; target.value = ' cn:Actual-Model ';
  const enter = event('Enter'); target.listeners.keydown(enter);
  assert.equal(enter.prevented, true);
  assert.deepEqual(pickerValues(picker), {
    models: ['public-model'], model_mapping: { 'public-model': 'cn:Actual-Model' }
  });
  assert.equal(name.value, ''); assert.equal(target.value, '');
  assert.doesNotMatch(picker.wrapper.textContent, /上游另有 public-model/, 'an alias is not an upstream spelling');
  editInput(modelLines(picker)[0].name, 'renamed-model');
  name.value = 'public-model'; target.value = 'another-model'; add.click();
  assert.deepEqual(pickerValues(picker), {
    models: ['public-model', 'renamed-model'],
    model_mapping: { 'public-model': 'another-model', 'renamed-model': 'cn:Actual-Model' }
  });
  name.value = 'channel/DeepSeek:free';
  name.listeners.keydown(event('Enter'));
  assert.equal(pickerValues(picker).model_mapping.deepseek, 'channel/DeepSeek:free',
    'omitting the upstream name keeps the existing normalization behavior');
}

async function testModelListingKeepsEachUpstreamIdSeparate() {
  const harness = modelPicker(null);
  const { picker } = harness;
  await listModels(harness, [
    'cn:deepseek-v4.1-flash', 'global:deepseek-v4.1-flash',
    'cline-free/deepseek-v4.1-flash:free', 'deepseek-v4.1-flash:thinking',
    'gpt-4.1', 'gpt-4.1'
  ]);
  assert.equal(modelLines(picker).length, 5, 'different prefixes and suffixes each get a row; exact duplicates do not');
  assert.deepEqual(pickerValues(picker).models, [], 'newly fetched models start unchecked');
  const deepseekRows = modelLines(picker).filter(line => line.name.value === 'deepseek-v4.1-flash');
  assert.equal(deepseekRows.length, 4, 'rows keep the same default canonical name without being merged');
  assert.deepEqual(deepseekRows.map(line => line.target.value).sort(), [
    'cline-free/deepseek-v4.1-flash:free', 'cn:deepseek-v4.1-flash',
    'deepseek-v4.1-flash:thinking', 'global:deepseek-v4.1-flash'
  ].sort());
  deepseekRows[0].box.checked = true; deepseekRows[0].box.listeners.change();
  deepseekRows[1].box.checked = true; deepseekRows[1].box.listeners.change();
  assert.throws(() => pickerValues(picker), error => /重复/.test(error.message),
    'two rows with the same default configured name cannot be submitted together');
  deepseekRows[1].box.checked = false; deepseekRows[1].box.listeners.change();
  editInput(deepseekRows[0].name, 'public-deepseek-cline');
  editInput(deepseekRows[1].name, 'public-deepseek-cn');
  deepseekRows[1].box.checked = true; deepseekRows[1].box.listeners.change();
  await listModels(harness, [
    'cn:deepseek-v4.1-flash', 'global:deepseek-v4.1-flash',
    'cline-free/deepseek-v4.1-flash:free', 'deepseek-v4.1-flash:thinking',
    'gpt-4.1', 'new-model'
  ]);
  assert.equal(modelLines(picker).length, 6, 'refresh preserves separate rows and adds each new id');
  const refreshedValues = pickerValues(picker);
  assert.deepEqual(refreshedValues.models.slice().sort(), ['public-deepseek-cline', 'public-deepseek-cn']);
  assert.deepEqual(refreshedValues.model_mapping, {
    'public-deepseek-cline': 'cline-free/deepseek-v4.1-flash:free',
    'public-deepseek-cn': 'cn:deepseek-v4.1-flash'
  });
  await listModels(harness, ['gpt-4.1', 'new-model']);
  assert.deepEqual(pickerValues(picker).models, [], 'missing upstream ids are individually deselected');
  assert.match(picker.wrapper.textContent, /上游未列出/);
  await listModels(harness, [
    'cn:deepseek-v4.1-flash', 'global:deepseek-v4.1-flash',
    'cline-free/deepseek-v4.1-flash:free', 'deepseek-v4.1-flash:thinking', 'gpt-4.1', 'new-model'
  ]);
  const values = pickerValues(picker);
  assert.deepEqual(values.models.slice().sort(), ['public-deepseek-cline', 'public-deepseek-cn'], 'each returning id restores its own selection');
  const reopened = modelPicker(values);
  await listModels(reopened, [
    'cn:deepseek-v4.1-flash', 'cline-free/deepseek-v4.1-flash:free'
  ]);
  const reopenedValues = pickerValues(reopened.picker);
  assert.deepEqual(reopenedValues.models.slice().sort(), ['public-deepseek-cline', 'public-deepseek-cn'],
    'saved configured names map to their own exact upstream ids when reopened');
  assert.deepEqual(reopenedValues.model_mapping, {
    'public-deepseek-cline': 'cline-free/deepseek-v4.1-flash:free',
    'public-deepseek-cn': 'cn:deepseek-v4.1-flash'
  });
}

// The circuit table is the reporter of the blank-column bug: every recorded
// circuit has to name something in its line column, including the ones that
// outlived their line.
function testBreakerTable() {
  const { ui } = loadConsole();
  ui.state.channelNames = {9: 'Current line'};
  ui.state.configuration = {resources: {upstreams: [{id: 1, name: 'Token Nest'}]}};
  ui.renderBreakers([
    {scope: 'channel', channel_id: '9', consecutive_failures: 0, cooldown_level: 0},
    {scope: 'key', lines: ['Token Nest'], consecutive_failures: 5, cooldown_level: 3},
    {scope: 'key', site_id: 1, site_name: 'Token Nest', consecutive_failures: 8, cooldown_level: 4},
    {scope: 'key', site_id: 2, consecutive_failures: 2, cooldown_level: 0},
    {scope: 'key', consecutive_failures: 1, cooldown_level: 0}
  ]);
  const rows = ui.els.breakersBody.children;
  assert.equal(rows.length, 5);
  const lineColumn = rows.map(row => row.children[1].textContent);
  assert.deepEqual(lineColumn, [
    'Current line',
    'Token Nest',
    'Token Nest（历史线路）',
    '上游#2（历史线路）',
    '未关联线路（历史记录）'
  ]);
  assert.ok(!lineColumn.includes('—'), 'a circuit must never render as a blank line');
  assert.equal(ui.els.breakersMeta.textContent, '跟踪 5 项');
  assert.equal(ui.els.breakersTable.hidden, false);
  assert.equal(ui.els.breakersEmpty.hidden, true);
  // Nothing recorded: the table steps aside for the empty state instead of
  // leaving an empty shell on the page.
  ui.renderBreakers([]);
  assert.equal(ui.els.breakersTable.hidden, true);
  assert.equal(ui.els.breakersEmpty.hidden, false);
  assert.equal(ui.els.breakersBody.children.length, 0);
}

// Copying an upstream is the one row action whose form cannot be filled in by the
// console: the keys only ever arrive masked, so the copy is made by the gateway.
// What the console owes is the new name, and it must not send the request without
// one.
async function testUpstreamDuplicate() {
  const { ui, effects, requests } = loadConsole();
  ui.state.configuration = { resources: { upstreams: [
    { id: 1, name: '臻速云' },
    { id: 2, name: '臻速云（副本）' }
  ] } };

  // The action is offered beside detect/edit/delete, and only for upstreams.
  const cell = ui.actionCell('upstreams', { id: 1, name: '臻速云' }, { actions: ['detect', 'duplicate', 'edit', 'delete'] });
  const labels = cell.children[0].children.map(child => child.textContent);
  assert.deepEqual(labels, ['检测', '复制', '编辑', '删除']);

  // The default name steps past the copy that already exists.
  assert.equal(ui.nextCopyName('臻速云'), '臻速云（副本 2）');
  assert.equal(ui.nextCopyName('LongCat'), 'LongCat（副本）');

  ui.duplicateUpstream({ id: 1, name: '臻速云' });
  assert.equal(ui.els.confirmOverlay.hidden, false);
  assert.equal(ui.els.confirmField.hidden, false);
  assert.equal(ui.els.confirmInput.value, '臻速云（副本 2）', 'the copy is prefilled with a free name');
  assert.equal(ui.els.confirmInput.placeholder, '新上游的名称');
  assert.match(ui.els.confirmText.textContent, /密钥/);

  // A blank name keeps the dialog open and sends nothing.
  ui.els.confirmInput.value = '   ';
  await ui.runConfirm();
  assert.equal(requests.length, 0, 'an unnamed copy is never sent');
  assert.equal(ui.els.confirmOverlay.hidden, false);
  assert.match(ui.els.confirmFeedback.textContent, /名称/);

  // A filled-in name is sent to the duplicate endpoint of that upstream.
  ui.els.confirmInput.value = ' 新线路 ';
  const sent = ui.runConfirm();
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, '/gateway/management/configuration/upstreams/1/duplicate');
  assert.equal(requests[0].options.method, 'POST');
  assert.deepEqual(JSON.parse(requests[0].options.body), { name: '新线路' });
  assert.equal(ui.els.confirmOverlay.hidden, false, 'the dialog waits for the gateway');

  requests[0].respond(201, { configuration: { resources: { upstreams: [] } } });
  await sent;
  assert.equal(ui.els.confirmOverlay.hidden, true);
  assert.equal(ui.els.confirmField.hidden, true, 'the input belongs to the dialog that asked for it');
  assert.match(effects.notices.at(-1), /已复制为「新线路」/);

  // A refusal is reported in the dialog rather than closing it, so the operator
  // can correct the name without starting over.
  ui.duplicateUpstream({ id: 1, name: '臻速云' });
  const refused = ui.runConfirm();
  requests.at(-1).respond(400, { error: { code: 'invalid_configuration', message: 'the copy needs a name of its own' } });
  await refused;
  assert.equal(ui.els.confirmOverlay.hidden, false);
  assert.match(ui.els.confirmFeedback.textContent, /name of its own/);
  assert.equal(ui.els.confirmSubmit.disabled, false);
  ui.closeConfirm();
}

function testDailyUsage() {
  const { ui, document, effects, Node } = loadConsole();
  ui.els.usageWindow = new Node('select');
  ui.els.usageMeta = new Node('span');
  ui.els.usageRetention = new Node('span');
  ui.els.usageEmpty = new Node('div');
  const emptyText = new Node('p');
  ui.els.usageEmpty.querySelector = () => emptyText;
  ui.els.usageStats = {};
  ui.els.usageTables = { daily: new Node('tbody'), channels: new Node('tbody'), 'daily-channels': new Node('tbody') };
  const groups = new Node('div');
  document.querySelector = selector => selector.includes('.usage-groups') ? groups : null;
  const alpha = { id: 'a', name: '同名渠道', requests: 2, prompt_tokens: 10, completion_tokens: 3, total_tokens: 13 };
  const beta = { id: 'b', name: '同名渠道', requests: 1, prompt_tokens: 4, completion_tokens: 2, total_tokens: 6 };
  ui.state.usage.window = '7d';
  ui.state.usage.summary = {
    requests: 3, succeeded: 3, failed: 0, reported: 3, prompt_tokens: 14, completion_tokens: 5, total_tokens: 19,
    timezone: 'Asia/Shanghai', channels: [alpha, beta],
    daily: [
      { day: '2026-12-16', requests: 2, prompt_tokens: 10, completion_tokens: 3, total_tokens: 13, channels: [alpha] },
      { day: '2026-12-15', requests: 1, prompt_tokens: 4, completion_tokens: 2, total_tokens: 6, channels: [beta] }
    ],
    retention: { enabled: false, days: 2, rows: 2, count: 3, oldest: '2026-12-15T00:00:00+08:00' }
  };
  ui.renderUsage();
  assert.equal(groups.hidden, false, 'disabling recording still displays historical aggregates');
  assert.equal(ui.els.usageEmpty.hidden, true);
  assert.equal(ui.els.usageMeta.textContent.includes('Asia/Shanghai'), true);
  assert.match(ui.els.usageRetention.textContent, /统计已关闭，已有汇总仍可查看和清空/);
  assert.match(ui.els.usageRetention.textContent, /2 天 · 2 项渠道日汇总/);
  assert.match(ui.els.usageRetention.textContent, /累计 3 个请求/);
  assert.doesNotMatch(ui.els.usageRetention.textContent, /保留最近|undefined/);
  assert.equal(ui.els.usageTables.daily.children.length, 2);
  assert.equal(ui.els.usageTables.daily.children[0].children[0].textContent, '2026-12-16', 'server date is rendered literally');
  assert.equal(ui.els.usageTables.channels.children.length, 2, 'channels with matching names retain separate identities');
  assert.match(ui.els.usageTables.channels.children[0].children[0].textContent, /同名渠道a/);
  assert.match(ui.els.usageTables.channels.children[1].children[0].textContent, /同名渠道b/);
  const details = ui.els.usageTables['daily-channels'];
  assert.equal(details.children.length, 2);
  assert.equal(details.children[0].children.length, 6);
  assert.equal(details.children[1].children[0].textContent, '2026-12-15');
  assert.match(details.children[1].children[1].textContent, /同名渠道b/);
  assert.equal(ui.state.usage.summary.daily[0].channels[0].day, undefined, 'rendering does not mutate the API response');

  ui.state.usage.summary = { requests: 0, reported: 0, retention: { enabled: false } };
  ui.renderUsage();
  assert.equal(groups.hidden, true);
  assert.equal(ui.els.usageEmpty.hidden, false);
  assert.match(emptyText.textContent, /统计已关闭/);
  assert.equal(details.children[0].children[0].colSpan, 6);

  ui.clearUsageLog();
  assert.match(ui.els.confirmText.textContent, /全部日期、全部渠道/);
  assert.match(ui.els.confirmText.textContent, /历史累计无法恢复/);
  ui.closeConfirm();
  ui.handleClearedUsage({ ok: true, body: { cleared: 3 } });
  assert.match(effects.notices.at(-1), /已清空用量汇总，涉及 3 个请求/);
  assert.equal(effects.refreshes, 1);
}

async function testProbeDiagnostics() {
  const { ui, Node, clipboard } = loadConsole();
  for (const name of ['probesBody', 'probesMeta', 'probesSchedule', 'probesRetention', 'probesTable', 'probesEmpty']) {
    ui.els[name] = new Node('div');
  }
  const requestBody = '{"messages":[{"content":"What is 1932 / 21?"}]}';
  const responseBody = 'data: {"content":"92.95238095238095"}\n\n' + 'raw data\n'.repeat(9000) + '<script>raw-only</script>';
  const error = 'full error '.repeat(200) + 'final cause';
  const diagnostics = {
    question: 'What is 1932 / 21?', expected_answer: '92', answer: '92.95238095238095', answer_found: true, error,
    api: 'chat_completions', client_profile: 'deepseek-harness',
    request: { method: 'POST', url: 'https://example.test/v1/chat/completions', host: 'example.test', content_length: requestBody.length, headers: {Authorization: ['[REDACTED]']}, body: requestBody },
    response: { protocol: 'HTTP/2.0', status: 200, headers: {'X-Request-Id': ['upstream-id']}, body: responseBody, body_bytes: responseBody.length }
  };
  const run = { at: '2026-12-17T09:54:18Z', channel_id: '23', channel_name: 'goldgom', model: 'model', kind: 'manual', ok: false, reason: 'wrong_answer', detail: error, status: 200, diagnostics };
  ui.state.probes.runs = [run];
  ui.state.probes.total = 1;
  ui.renderProbes();
  assert.equal(ui.els.probesBody.children.length, 1);
  const expand = ui.els.probesBody.children[0].children.at(-1).children[0];
  expand.listeners.click({stopPropagation() {}});
  assert.equal(ui.els.probesBody.children.length, 2);
  const detail = ui.els.probesBody.children[1];
  assert.ok(detail.textContent.includes(requestBody));
  assert.ok(detail.textContent.includes(responseBody));
  assert.ok(detail.textContent.includes(error));
  assert.ok(detail.textContent.includes('参考答案（不影响线路状态）'));
  assert.ok(detail.querySelectorAll('pre').some(node => node.textContent === '92'));
  const payloads = detail.querySelectorAll('pre');
  assert.ok(payloads.some(node => node.textContent === responseBody), 'raw response remains text without shortening or HTML parsing');
  detail.querySelector('[aria-label="复制完整探测详情"]').click();
  await Promise.resolve();
  assert.ok(clipboard.at(-1).includes(requestBody));
  assert.ok(clipboard.at(-1).includes(responseBody));
  assert.ok(clipboard.at(-1).includes(error));
  ui.renderProbes();
  assert.equal(ui.els.probesBody.children.length, 2, 'refresh preserves expanded diagnostics');
  const record = {request_id: 'req', source: 'probe', path: '/management/probes/manual', attempts: [{number: 1, diagnostics, response: responseBody, error}]};
  assert.ok(ui.requestDetail(record).textContent.includes(requestBody));
  ui.copyRequestRecord(record);
  await Promise.resolve();
  assert.ok(clipboard.at(-1).includes(requestBody));
  assert.ok(clipboard.at(-1).includes(responseBody));
  assert.ok(clipboard.at(-1).includes(error));
  const legacy = ui.probeDetail({detail: 'old error'});
  assert.match(legacy.textContent, /历史记录未保存/);
  const partial = ui.probeDetail({diagnostics: {...diagnostics, response: {...diagnostics.response, read_error: 'connection interrupted', body_truncated: true}}});
  assert.match(partial.textContent, /connection interrupted/);
  assert.match(partial.textContent, /响应未完整读取/);
  const canceled = ui.probeDetail({detail: 'automatic probing disabled', diagnostics});
  assert.ok(canceled.textContent.includes(error), 'a cancellation summary keeps the complete underlying error');
}

(async () => {
  const { ui } = loadConsole();
  assert.match(ui.probeScheduleText({enabled: false, startup: true, idle_seconds: 60, concurrency: 4}), /自动探测已关闭/);
  assert.match(ui.probeScheduleText({enabled: true, startup: false, idle_seconds: 0, concurrency: 4}), /自动探测已关闭/);
  assert.match(ui.probeScheduleText({enabled: true, startup: true, idle_seconds: 60, concurrency: 4}), /冷却恢复后核对/);
  const canceled = ui.probeBadge({ok: false, reason: 'canceled'});
  assert.equal(canceled.textContent, '已取消');
  assert.match(canceled.className, /badge-muted/);
  for (const [api, endpoint] of Object.entries({ chat_completions: '/v1/chat/completions', responses: '/v1/responses', claude: '/v1/messages' })) {
    assert.equal(ui.upstreamAPILabel(api), endpoint);
    assert.equal(ui.CHOICE_LABELS.upstream_api[api], endpoint);
  }
  await testClientVersions();
  await testUpstreamProbe();
  await testUpstreamDuplicate();
  await testSweep();
  await testChannelProbeFailure();
  await testProbeDiagnostics();
  await testDisabledModelProbe();
  await testUpstreamStatusRefreshesLines();
  testHelpAndEditor();
  testModelNamesAreEditable();
  testManualModelAcceptsBothNames();
  await testModelListingKeepsEachUpstreamIdSeparate();
  testRequestPager();
  testRequestFailureBadges();
  await testRequestReasoning();
  testBreakerHistory();
  await testModelCooldownReset();
  testBreakerTable();
  testDailyUsage();
  console.log('console behavior tests passed (client versions, probes, upstream copy, help/editor, model picker, request pager/status/reasoning, breaker table, breaker history, daily usage)');
})().catch(error => { console.error(error); process.exitCode = 1; });
