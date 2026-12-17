/* Fluxgate 管理台 — 原生 ES2020 实现，不依赖任何外部库。
 * 所有网关数据都通过 textContent/DOM API 渲染，因此上游配置值永远不会被
 * 当作标记解析。 */
(function () {
  'use strict';

  var REFRESH_MS = 10000;

  /* The console may be mounted under a path prefix by a reverse proxy (for
   * example /gateway/console/), so management calls are resolved against the
   * directory the page was actually served from instead of the server root.
   * The last /console/ marker wins so a prefix that itself contains the
   * segment still resolves correctly. */
  var API_BASE = (function () {
    var path = window.location.pathname || '/console/';
    var marker = path.lastIndexOf('/console/');
    if (marker === -1) {
      return path.replace(/[^/]*$/, '');
    }
    return path.slice(0, marker + 1);
  })();

  function apiPath(suffix) {
    return API_BASE + suffix.replace(/^\//, '');
  }

  /* 管理视图 = 概览之外的视图，它们读取的是可写的配置清单。设置页也读取配置，
   * 因为运行策略和配置一起返回。 */
  var VIEWS = ['overview', 'usage', 'traffic', 'probes', 'upstream', 'routes', 'pins', 'requests', 'keys', 'proxies', 'pools', 'settings'];
  /* 请求记录页读的是网关自己的日志，不依赖配置清单，所以它不在 MANAGEMENT_VIEWS
   * 里：配置读不出来的时候，记录仍然看得到。 */
  var MANAGEMENT_VIEWS = { upstream: true, routes: true, pins: true, keys: true, proxies: true, pools: true, settings: true };
  /* 会自己刷新的视图：概览读取运行时快照，路由页读取每条线路的实时状态，请求
   * 记录页读的是一份还在增长的日志。其余视图是可编辑的配置表，只能在操作者
   * 自己触发时重画。 */
  var LIVE_VIEWS = { overview: true, usage: true, traffic: true, probes: true, routes: true, requests: true };

  /* The settings view groups its panels by function and shows one group at a
   * time, so no single page carries the account, the runtime policy and the
   * proxies at once. */
  var SETTINGS_VIEWS = ['account', 'policy', 'profiles'];

  /* The sidebar groups its views by what they are for, and the top bar names the
   * group and the view it is showing, so a page is always placeable without
   * looking at the sidebar. */
  var VIEW_GROUPS = {
    overview: '监控',
    usage: '监控',
    traffic: '监控',
    probes: '监控',
    requests: '监控',
    upstream: '渠道',
    routes: '渠道',
    pins: '渠道',
    keys: '访问',
    proxies: '访问',
    pools: '访问',
    settings: '系统'
  };

  var VIEW_TITLES = {
    overview: '概览',
    usage: '用量',
    traffic: '流量',
    probes: '探测',
    requests: '请求记录',
    upstream: '上游',
    routes: '路由',
    pins: '渠道固定',
    keys: '客户端密钥',
    proxies: '代理',
    pools: '代理池',
    settings: '设置'
  };

  var state = {
    view: 'overview',
    settingsView: 'account',
    snapshot: null,
    configuration: null,
    configurationError: null,
    username: '',
    channelNames: {},
    timer: null,
    countdown: 0,
    loading: false,
    editor: null,
    confirm: null,
    policySignature: null,
    // requests holds the record of served requests: what the gateway answered,
    // and the filters the operator narrowed the view with.
    requests: { records: [], total: 0, page: 0, retention: null, error: null, failedOnly: false, model: '' },
    // usage holds the token accounting over the window the operator picked. It is
    // read on its own so a usage refresh never waits on the configuration.
    usage: { window: '7d', summary: null, error: null },
    traffic: { period: 'day', date: '', summary: null, error: null },
    // probes holds the lines a probe could ask, and what the probes found.
    probes: { targets: [], runs: [], total: 0, retention: null, policy: null, error: null, running: false, sites: {}, channels: {} },
    // poolLeases holds the leases the gateway holds from its pools.
    poolLeases: { assignments: [], pools: [], sites: {}, error: null },
    // revealedKeys holds the client keys an operator asked to see, by row id.
    // The listing only ever carries the mask, so a value lives here only after a
    // deliberate read, and it is dropped again on the next configuration read.
    revealedKeys: {},
    // expanded remembers which rows were opened, by view and row id, so an
    // automatic repaint does not fold the detail an operator is reading.
    expanded: { routes: {}, upstreams: {}, requests: {} },
    // failure is the signature of the failure the refresh loop already reported,
    // so a gateway that stays down is announced once instead of every tick.
    failure: null,
    cdTimer: null
  };

  var els = {};

  function $(id) { return document.getElementById(id); }

  function cacheElements() {
    els.authOverlay = $('auth-overlay');
    els.authForm = $('auth-form');
    els.authUsername = $('auth-username');
    els.authPassword = $('auth-password');
    els.authError = $('auth-error');
    els.authSubmit = $('auth-submit');
    els.app = $('app');
    els.nav = document.querySelector('.console-sidebar');
    els.crumb = $('topbar-crumb');
    els.viewPanels = document.querySelectorAll('[data-view-panel]');

    els.status = $('topbar-status');
    els.statusLabel = els.status.querySelector('[data-status-label]');
    els.version = $('topbar-version');
    els.uptime = $('topbar-uptime');
    els.refresh = $('refresh-button');
    els.signout = $('signout-button');

    // Settings view and the password forms. Its container is one of the app's
    // views, because the settings page is a sibling of the dashboard rather than
    // a separate page load.
    els.settingsView = $('settings-view');
    els.settingsNav = $('settings-nav');
    els.settingsPanels = document.querySelectorAll('[data-settings-panel]');
    els.settingsAccount = $('settings-account');
    els.passwordForm = $('password-form');
    els.currentPassword = $('current-password');
    els.newPassword = $('new-password');
    els.confirmPassword = $('confirm-password');
    els.passwordFeedback = $('password-feedback');
    els.passwordSubmit = $('password-submit');
    els.passwordCancel = $('password-cancel');

    els.passwordRequired = $('password-required');
    els.requiredForm = $('required-password-form');
    els.requiredCurrent = $('required-current-password');
    els.requiredNew = $('required-new-password');
    els.requiredConfirm = $('required-confirm-password');
    els.requiredFeedback = $('required-password-feedback');
    els.requiredSubmit = $('required-password-submit');
    els.requiredSignout = $('required-signout');

    els.policyPanels = $('policy-panels');
    els.breakersResetAll = $('breakers-reset-all');
    els.routingBody = document.querySelector('[data-body="routing"]');
    els.routingEmpty = document.querySelector('[data-empty="routing"]');
    els.routingMeta = document.querySelector('[data-panel="routing"] [data-meta]');
    els.routingTable = document.querySelector('[data-table="routing"]');
    els.upstreamsBody = document.querySelector('[data-management="upstreams"] [data-body]');
    els.upstreamsProbeAll = $('upstreams-probe-all');
    els.upstreamsHelp = $('upstreams-help');
    els.upstreamsHelpOverlay = $('upstreams-help-overlay');
    els.upstreamsHelpFields = $('upstreams-help-fields');
    els.upstreamsHelpClose = $('upstreams-help-close');

    els.requestsBody = document.querySelector('[data-requests-body]');
    els.requestsEmpty = document.querySelector('[data-empty="requests"]');
    els.requestsMeta = document.querySelector('[data-panel="requests"] [data-meta]');
    els.requestsTable = document.querySelector('[data-table="requests"]');
    els.requestsFailed = $('requests-failed');
    els.requestsModel = $('requests-model');
    els.requestsRetention = document.querySelector('[data-panel="requests"] [data-retention]');
    els.requestsClear = $('requests-clear');
    els.requestsFirst = $('requests-first');
    els.requestsPrev = $('requests-prev');
    els.requestsNext = $('requests-next');
    els.requestsLast = $('requests-last');
    els.requestsPageNote = document.querySelector('[data-page-note]');

    // Daily totals, channel totals, and the channels that make up each day.
    els.usageWindow = $('usage-window');
    els.usageMeta = document.querySelector('[data-view-panel="usage"] [data-usage-meta]');
    els.usageRetention = document.querySelector('[data-usage-retention]');
    els.usageClear = $('usage-clear');
    els.usageEmpty = document.querySelector('[data-usage-empty]');
    els.usageStats = {};
    document.querySelectorAll('[data-usage-stat]').forEach(function (card) {
      els.usageStats[card.getAttribute('data-usage-stat')] = card;
    });
    els.usageTables = {};
    document.querySelectorAll('[data-usage-table]').forEach(function (table) {
      els.usageTables[table.getAttribute('data-usage-table')] = table.querySelector('tbody');
    });
    els.trafficPeriod = $('traffic-period');
    els.trafficDate = $('traffic-date');
    els.trafficMeta = document.querySelector('[data-traffic-meta]');
    els.trafficCoverage = document.querySelector('[data-traffic-coverage]');
    els.trafficBody = document.querySelector('[data-traffic-body]');
    els.trafficTable = document.querySelector('[data-traffic-table]');
    els.trafficEmpty = document.querySelector('[data-traffic-empty]');
    els.trafficStats = document.querySelectorAll('[data-traffic-stat]');

    // The probe view: which lines could be asked and how each last answered, the
    // kind of each check that ran, and the two actions (a sweep now, and one line
    // again).
    els.probesTargetsMeta = document.querySelector('[data-probes-targets-meta]');
    els.probesTargetsBody = document.querySelector('[data-probes-targets-body]');
    els.probesTargetsEmpty = document.querySelector('[data-probes-targets-empty]');
    els.probesTargetsTable = document.querySelector('[data-probes-targets-table]');
    els.probesMeta = document.querySelector('[data-view-panel="probes"] [data-probes-meta]');
    els.probesSchedule = document.querySelector('[data-probes-schedule]');
    els.probesRetention = document.querySelector('[data-probes-retention]');
    els.probesBody = document.querySelector('[data-probes-body]');
    els.probesEmpty = document.querySelector('[data-probes-empty]');
    els.probesTable = document.querySelector('[data-probes-table]');
    els.probesRunAll = $('probes-run-all');
    els.probesClear = $('probes-clear');

    // The client fingerprint catalog: the gateway owns the presets, this view
    // only lays them out with the evidence each one records.
    els.profilesCheck = $('profiles-check-versions');
    els.profilesMeta = document.querySelector('[data-profiles-meta]');
    els.profilesBody = document.querySelector('[data-profiles-body]');
    els.profilesEmpty = document.querySelector('[data-profiles-empty]');

    // The pool leases: one row per account that holds an address.
    els.poolLeasesBody = document.querySelector('[data-pool-leases]');
    els.poolLeasesEmpty = document.querySelector('[data-pool-leases-empty]');
    els.poolLeasesTable = document.querySelector('[data-pool-leases-table]');
    els.poolLeasesMeta = document.querySelector('[data-pool-leases-meta]');

    els.banner = $('error-banner');
    els.bannerTitle = els.banner.querySelector('[data-banner-title]');
    els.bannerDetail = els.banner.querySelector('[data-banner-detail]');
    els.bannerRetry = $('banner-retry');
    els.notice = $('notice');
    els.noticeText = els.notice.querySelector('[data-notice]');

    els.stats = {
      service: document.querySelector('[data-stat="service"]'),
      models: document.querySelector('[data-stat="models"]'),
      channels: document.querySelector('[data-stat="channels"]'),
      breakers: document.querySelector('[data-stat="breakers"]')
    };

    els.breakersBody = document.querySelector('[data-breakers-body]');
    els.breakersEmpty = document.querySelector('[data-breakers-empty]');
    els.breakersMeta = document.querySelector('[data-panel="breakers"] [data-meta]');
    els.breakersTable = document.querySelector('[data-breakers-table]');

    els.channelsBody = document.querySelector('[data-channels-body]');
    els.channelsEmpty = document.querySelector('[data-channels-empty]');
    els.channelsMeta = document.querySelector('[data-panel="channels"] [data-meta]');
    els.channelsTable = document.querySelector('[data-channels-table]');

    els.modelsCloud = document.querySelector('[data-models-cloud]');
    els.modelsEmpty = document.querySelector('[data-models-empty]');
    els.modelsEmptyText = document.querySelector('[data-models-empty-text]');
    els.modelsMeta = document.querySelector('[data-panel="models"] [data-meta]');
    els.modelFilter = $('model-filter');

    state.emptyText = {};
    document.querySelectorAll('[data-empty]').forEach(function (node) {
      var paragraph = node.querySelector('[data-empty-text]') || node;
      state.emptyText[node.getAttribute('data-empty')] = paragraph.textContent;
    });

    els.footerGenerated = document.querySelector('[data-footer-generated]');
    els.footerLoaded = document.querySelector('[data-footer-loaded]');

    els.editorOverlay = $('editor-overlay');
    els.editorTitle = $('editor-title');
    els.editorNote = $('editor-note');
    els.editorForm = $('editor-form');
    els.editorFields = $('editor-fields');
    els.editorFeedback = $('editor-feedback');
    els.editorSubmit = $('editor-submit');
    els.editorClose = $('editor-close');
    els.editorCancel = $('editor-cancel');

    els.confirmOverlay = $('confirm-overlay');
    els.confirmTitle = $('confirm-title');
    els.confirmText = $('confirm-text');
    els.confirmField = $('confirm-field');
    els.confirmFieldLabel = $('confirm-field-label');
    els.confirmInput = $('confirm-input');
    els.confirmFeedback = $('confirm-feedback');
    els.confirmSubmit = $('confirm-submit');
    els.confirmCancel = $('confirm-cancel');

    els.secretOverlay = $('secret-overlay');
    els.secretText = $('secret-text');
    els.secretValue = $('secret-value');
    els.secretCopy = $('secret-copy');
    els.secretClose = $('secret-close');
    els.secretFeedback = $('secret-feedback');
  }

  /* ===== Formatting helpers ===== */

  /* 上游配置里的枚举值按中文显示；未知值原样保留，这样新值不会因为管理台
   * 还没有对应的翻译就消失。 */
  var ENUM_LABELS = {
    routing_strategy: {
      weighted: '加权轮询',
      round_robin: '轮询',
      stable_first: '固定优先'
    },
    breaker_mode: {
      cooldown: '通道冷却',
      disable: '通道禁用',
      key_cooldown: '密钥冷却',
      key_model_cooldown: '密钥+模型冷却'
    },
    proxy_source: {
      direct: '直连',
      key: '密钥代理',
      system: '系统代理',
      site: '站点代理'
    },
    scope: {
      channel: '通道',
      key: '密钥',
      key_model: '密钥+模型'
    }
  };

  function enumLabel(kind, value, fallback) {
    var raw = text(value, fallback);
    var labels = ENUM_LABELS[kind];
    if (labels && labels[raw]) { return labels[raw]; }
    return raw;
  }

  function formatDuration(ms) {
    if (typeof ms !== 'number' || !isFinite(ms) || ms < 0) { return '—'; }
    var totalSeconds = Math.floor(ms / 1000);
    var days = Math.floor(totalSeconds / 86400);
    var hours = Math.floor((totalSeconds % 86400) / 3600);
    var minutes = Math.floor((totalSeconds % 3600) / 60);
    var seconds = totalSeconds % 60;
    if (days > 0) { return days + ' 天 ' + hours + ' 小时'; }
    if (hours > 0) { return hours + ' 小时 ' + minutes + ' 分'; }
    if (minutes > 0) { return minutes + ' 分 ' + seconds + ' 秒'; }
    return seconds + ' 秒';
  }

  function formatTimestamp(value) {
    if (!value) { return '—'; }
    var parsed = new Date(value);
    if (isNaN(parsed.getTime())) { return String(value); }
    return parsed.toLocaleString();
  }

  function formatCountdown(seconds) {
    if (seconds <= 0) { return '刷新中…'; }
    return seconds + ' 秒后';
  }

  function relativeUntil(value) {
    if (!value) { return ''; }
    var parsed = new Date(value);
    if (isNaN(parsed.getTime())) { return ''; }
    var delta = parsed.getTime() - Date.now();
    if (delta <= 0) { return '已过期'; }
    return '恢复还需 ' + formatDuration(delta);
  }

  function text(value, fallback) {
    if (value === null || value === undefined || value === '') {
      return fallback === undefined ? '—' : fallback;
    }
    return String(value);
  }

  function pad(value) { return value < 10 ? '0' + value : String(value); }

  /* localInputValue renders a stored timestamp into the value an
   * input[type=datetime-local] expects, so editing shows the operator's own
   * clock rather than UTC. */
  function localInputValue(value) {
    if (!value) { return ''; }
    var parsed = new Date(value);
    if (isNaN(parsed.getTime())) { return ''; }
    return parsed.getFullYear() + '-' + pad(parsed.getMonth() + 1) + '-' + pad(parsed.getDate()) +
      'T' + pad(parsed.getHours()) + ':' + pad(parsed.getMinutes());
  }

  /* ===== DOM builders ===== */

  function element(tag, className, content) {
    var node = document.createElement(tag);
    if (className) { node.className = className; }
    if (content !== undefined) { node.textContent = content; }
    return node;
  }

  function cell(row, content, className) {
    var td = document.createElement('td');
    if (className) { td.className = className; }
    if (content === null || content === undefined) {
      td.textContent = '—';
    } else if (typeof content === 'string') {
      td.textContent = content;
    } else {
      td.appendChild(content);
    }
    return row.appendChild(td);
  }

  function badge(label, variant) {
    return element('span', 'badge badge-' + variant, label);
  }

  function tag(label) {
    return element('span', 'tag', label);
  }

  function enabledBadge(enabled) {
    return badge(enabled ? '已启用' : '已禁用', enabled ? 'success' : 'danger');
  }

  /* ===== Resource metadata =====
   * The server owns which fields exist and how each one is validated; this table
   * only says how a field is labelled and which widget it gets. A field the
   * server returns without an entry here still renders, as a plain text input
   * named after the column, so a new column is usable before this file knows
   * about it. */

  var CHOICE_LABELS = {
    route_mode: { pattern: '按模型匹配', explicit_group: '显式分组' },
    routing_strategy: { weighted: '加权随机', round_robin: '加权随机', stable_first: '固定优先' },
    key_mode: { available_first: '可用优先', round_robin: '加权随机' },
    key_cd_mode: { key_cooldown: '按 key 冷却', key_model_cooldown: '按 key + 模型冷却' },
    upstream_api: { chat_completions: '/v1/chat/completions', responses: '/v1/responses', claude: '/v1/messages' },
    protocol: { http: 'HTTP', https: 'HTTPS', socks5: 'SOCKS5', socks5h: 'SOCKS5H' },
    mode: { strict: '严格固定', preferred: '固定优先' },
    sort: { cost: '价格', ttft: '首字延迟', tps: '吞吐' },
    pipeline: { direct: 'direct 管线', planner: 'planner 管线' },
    pools: { mode: { auto: '自动', per_ipv6: '每租约独立端口', multiplex: '复用端口' } }
  };

  function choiceOptions(field, resource) {
    // A field name is not unique across resources — a pin's mode and a pool's mode
    // have different choices — so a resource-scoped table wins over the shared one.
    var scoped = resource && CHOICE_LABELS[resource] ? CHOICE_LABELS[resource][field.name] : null;
    var labels = scoped || CHOICE_LABELS[field.name] || {};
    return (field.choices || []).map(function (value) {
      return { value: value, label: labels[value] || value };
    });
  }

  /* 客户端指纹预设是网关给的数据，不是这里写死的清单：名字、可信度都由预设自己
   * 声明，所以下拉里显示的是预设名与它被核实的程度。 */
  function clientProfileOptions() {
    var catalog = (state.configuration && state.configuration.client_profiles) || [];
    return catalog.map(function (profile) {
      var label = (profile.starred ? '★ ' : '') + (profile.name || profile.id);
      if (PROFILE_CONFIDENCE[profile.confidence]) {
        label += '（' + PROFILE_CONFIDENCE[profile.confidence].label + '）';
      }
      return { value: profile.id, label: label };
    });
  }

  var STATUS_OPTIONS = [
    { value: 'active', label: '启用' },
    { value: 'disabled', label: '停用' }
  ];

  var KEY_MODE_OPTIONS = [
    { value: 'available_first', label: '可用优先' },
    { value: 'round_robin', label: '加权随机' }
  ];

  var CD_MODE_OPTIONS = [
    { value: 'key_cooldown', label: '按 key 冷却' },
    { value: 'key_model_cooldown', label: '按 key + 模型冷却' }
  ];

  /* 一个上游的 key 冷却模式。默认按 key：一个 key 在一个模型上失败，同一个 key
   * 在这个上游的其他模型上也不再尝试；按 key + 模型则只退出失败的那个模型。 */
  function cdModeLabel(value) {
    return value === 'key_model_cooldown' ? '按 key + 模型' : '按 key';
  }

  function keyModeLabel(value) {
    return value === 'available_first' ? '可用优先' : '加权随机';
  }

  /* 上游实际调用的对话接口：空值表示跟着调用方走，网关只改请求头和模型，
   * 不改协议；非空时网关会改用该接口，并在需要时转换请求与回答。 */
  function upstreamAPILabel(value) {
    return CHOICE_LABELS.upstream_api[value] || '跟随';
  }

  /* 一条线路（一个上游密钥）的密钥模式，来自它所在路由的策略：可用优先的
   * 上游让第一个密钥保持最高优先级，其余上游的密钥同权随机。 */
  function channelKeyModeLabel(strategy) {
    if (strategy === 'stable_first') { return '可用优先'; }
    if (strategy === 'round_robin') { return '加权随机'; }
    return '加权随机';
  }

  /* FIELDS[resource][column]
   *
   * 「上游」的表单是自建的（密钥要一行一个、模型要能拉取和勾选），这里仍然保留
   * 它的字段标签，因为字段级报错要用它们指出是哪一个输入。 */
  var FIELDS = {
    upstreams: {
      name: { label: '名称', placeholder: '例如 OpenAI 官方' },
      url: {
        label: 'API 地址', placeholder: 'https://api.example.com', normalize: normalizeAPIAddress,
        help: '上游服务的根地址。只填到域名时会自动补上 /v1，结尾多余的 / 会去掉；上游挂在子路径下时请把子路径写上（例如 https://example.com/openai）。'
      },
      upstream_api: {
        label: '接口类型', type: 'select', blankLabel: '跟随下游（不转换）', blankIsValue: true,
        help: '这个上游实际使用的对话接口。跟随下游：按调用方请求的路径原样转发（默认）。选 /v1/chat/completions、/v1/responses 或 /v1/messages 后，网关会改用该接口；调用方使用其他协议时，请求和回答（含流式事件）会自动转换。支持三个对话接口互转，其余接口始终原样转发。'
      },
      global_weight: { label: '权重', type: 'number', step: 'any', placeholder: '1', help: '优先级相同时按权重随机分配：权重越大，被选中的概率越高。' },
      priority: { label: '优先级', type: 'number', step: '1', placeholder: '0', help: '数值越大越先用：只要优先级更高的上游还有可用线路，请求就不会落到优先级更低的上游；优先级相同（默认 0）的按权重随机分配。' },
      custom_headers: { label: '请求头', type: 'json', placeholder: '{"X-Custom": "value"}', help: 'JSON 对象。自定义值可覆盖普通预设的同名头，留空可去掉该头。「Fluxgate 统一版本」固定的客户端标识不受这里的设置影响。' },
      client_profile: {
        label: '客户端指纹', type: 'select', options: clientProfileOptions,
        blankIsValue: true, blankLabel: '原样透传（不使用预设）',
        help: '要让不同下游发送相同的客户端版本，选择「Fluxgate 统一版本」。可在「运行策略 → 客户端版本」中配置在线参考渠道。留空或选择透传项会保留下游版本。其他预设遇到匹配的原生客户端时可能保留其版本。'
      },
      pool_id: {
        label: '代理池', type: 'select', options: poolCandidates,
        help: '这个上游的每个账号从这里申请一个出口租约（一个独立 IP）。同一个上游的账号不会共用出口，不同上游可以共用。'
      },
      proxy_url: { label: '代理', placeholder: 'http://127.0.0.1:7890', help: '留空表示直连；填 system 表示使用系统代理。获取模型和转发请求都走这个出口。' },
      status: { label: '状态', type: 'select', options: STATUS_OPTIONS, help: '停用后该上游的线路不再参与选路。' },
      keys: { label: '密钥', help: '一行一个，可以整段粘贴。留空表示保持已保存的密钥不变。' },
      key_mode: { label: '密钥模式', type: 'select', options: KEY_MODE_OPTIONS, help: '可用优先：先用第一个密钥，失败或熔断后再用下一个。加权随机：按权重在所有密钥之间随机分配。' },
      key_cd_mode: { label: 'Key 冷却模式', type: 'select', options: CD_MODE_OPTIONS, help: '按 key 冷却（默认）：一个密钥失败后整个密钥退出轮换，它在这个上游的其他模型上也不再尝试。按 key + 模型冷却：只退出失败的那个模型，密钥在其他模型上照常使用。' },
      key_concurrency: {
        label: '密钥并发', type: 'number', step: '1', placeholder: '0',
        help: '每个密钥同时最多处理几个请求。1 表示这个上游的每个密钥同一时间只处理一个请求，其余请求排在后面等它空出来；留空或 0 表示不限制。额度按密钥算：同一个密钥在这个上游的所有模型上共用这一个额度，所以并发为 1 时几张不同的模型请求也会依次通过这个密钥。'
      },
      channel_concurrency: {
        label: '线路并发', type: 'number', step: '1', placeholder: '0',
        help: '每条模型 + 密钥线路同时最多处理几个请求。1 表示同一条线路一次只处理一个请求；同一密钥的其他模型线路不受这个值影响。留空或 0 表示不限制。可以和密钥并发同时设置，请求必须同时满足两个上限。'
      },
      max_conversation_turns: {
        label: '对话轮数上限', type: 'number', step: '1', placeholder: '0',
        help: '只对这个上游生效。超限时网关在转发前返回客户端压缩并重试的指令；Responses 链会按网关记录的 response ID 累计，未知 ID 会要求压缩完整历史并移除 previous_response_id。POST /v1/responses/compact 不受此轮数限制；留空或 0 表示不限制。'
      },
      auto_sync_models: {
        label: '自动同步模型列表',
        help: '开启后立即按第一个密钥可见的完整列表同步，自动启用新增模型，移除上游不再提供的模型。手动取消勾选的模型也会在下次同步时恢复。同步间隔在「设置 → 运行策略 → 模型同步」中调整，默认 30 分钟。'
      },
      models: { label: '模型', help: '勾选这个上游提供的模型，保存后网关自动建立路由。' },
      model_mapping: { label: '模型映射', help: '把客户端请求的模型名换成上游认识的模型名。' }
    },
    keys: {
      name: { label: '名称', placeholder: '例如 内部服务' },
      key: { label: '密钥', help: '留空由网关自动生成；填写则使用你指定的值，且不能与已有密钥重复。' },
      enabled: { label: '启用' },
      expires_at: { label: '过期时间', type: 'datetime', help: '留空表示永不过期。' },
      max_cost: { label: '额度上限', type: 'number', step: 'any', help: '留空表示不限制。' },
      used_cost: { label: '已用额度', type: 'number', step: 'any', help: '由对账逻辑维护，可在这里重置。' },
      max_requests: { label: '请求数上限', type: 'number', step: '1', help: '留空表示不限制。' },
      used_requests: { label: '已用请求数', type: 'number', step: '1' },
      supported_models: {
        label: '排除模型', type: 'choice_list', filterPlaceholder: '筛选模型…',
        help: '勾选要拒绝的模型：命中的模型会被拒绝，也不会出现在 /v1/models 中。也支持手填一条模式（例如 re:^o1）。',
        manual: { placeholder: '手动添加模型名或 re: 模式', action: '添加' },
        candidates: modelCandidates, describe: function (value) { return String(value); },
        emptyText: '网关还没有可排除的模型：先在上游里勾选模型。'
      },
      allowed_route_ids: {
        label: '限定路由', type: 'choice_list', filterPlaceholder: '筛选路由…',
        help: '勾选后只允许这些路由；一个都不勾表示不限制。',
        candidates: routeCandidates, describe: function (value) { return referenceLabel('routes', value); },
        emptyText: '网关里还没有路由：先在上游里勾选模型，路由会自动建立。'
      },
      allowed_site_ids: {
        label: '限定上游', type: 'choice_list', filterPlaceholder: '筛选上游…',
        help: '勾选后只允许这些上游的线路；一个都不勾表示不限制。这里允许的上游仍然会被「排除上游」去掉。',
        candidates: upstreamCandidates, describe: function (value) { return referenceLabel('sites', value); },
        emptyText: '还没有上游。'
      },
      excluded_site_ids: {
        label: '排除上游', type: 'choice_list', filterPlaceholder: '筛选上游…',
        help: '勾选后这些上游的线路不会被选中；同一个上游既被限定又被排除时，按排除处理。',
        candidates: upstreamCandidates, describe: function (value) { return referenceLabel('sites', value); },
        emptyText: '还没有上游。'
      },
      site_weight_multipliers: { label: '上游权重系数', type: 'json', placeholder: '{"3": 2}', help: 'JSON 对象，键是上游 ID，值是大于 0 的倍数。' },
      excluded_credential_refs: {
        label: '排除凭据', type: 'json',
        placeholder: '[{"kind":"account_token","siteId":1,"accountId":2,"tokenId":3}]',
        help: 'JSON 数组，精确排除某个上游密钥对应的线路。'
      }
    },
    proxies: {
      name: { label: '名称', placeholder: '例如 本地出口' },
      protocol: { label: '协议', type: 'select' },
      url: { label: '代理地址', placeholder: 'http://127.0.0.1:7890', help: '支持的协议：http、https、socks5、socks5h。' },
      is_default: { label: '设为默认代理', help: '没有其他代理设置生效时使用它。' },
      enabled: { label: '启用' }
    },
    pins: {
      site_id: {
        label: '上游', type: 'select', options: upstreamCandidates,
        help: '这条固定配置属于哪个上游。'
      },
      model: {
        label: '模型', placeholder: '例如 gpt-4.1',
        help: '要固定的模型。按路由暴露的名字或用上游认识的写法都可以，比较按模型身份进行。'
      },
      mode: {
        label: '固定方式', type: 'select',
        help: '严格固定：按顺序给每个内部渠道一次独占尝试，请求不会落到列表之外。固定优先：把整个优先序交给上游，由它自己选。'
      },
      providers: {
        label: '内部渠道', type: 'json', placeholder: '["alibaba", "baseten"]',
        help: 'JSON 数组，按尝试顺序填写上游内部渠道的名字（用上游自己的拼写）。'
      },
      exclude: {
        label: '排除的内部渠道', type: 'json', placeholder: '["google"]',
        help: 'JSON 数组，从上面的列表里去掉这些内部渠道。'
      },
      sort: {
        label: '排序', type: 'select',
        help: '让上游在可选范围内按这个指标挑。留空表示不排序。'
      },
      pipeline: {
        label: '管线', type: 'select',
        help: '上游认的写法。留空时两种都写入，由上游忽略不认识的那种；探测到之后会写入探测结果。'
      },
      probed_at: {
        label: '最近探测时间', type: 'datetime',
        help: '由探测写入，通常不需要手改。'
      },
      last_provider: {
        label: '最近实际内部渠道',
        help: '由探测写入，只作参考。'
      }
    },
    pools: {
      name: { label: '名称', placeholder: '例如 出口池 A' },
      admin_url: {
        label: '管理地址', placeholder: 'http://10.0.0.5:8080',
        help: '池子的管理端 API 地址（用于申请、换 IP、释放租约）。'
      },
      token: { label: '管理令牌', help: '池子要求鉴权时填写；列表里只显示掩码，留空表示保持原值。' },
      socks_host: {
        label: 'SOCKS5 地址', placeholder: '10.0.0.5',
        help: '只填主机（可以带端口）。留空表示 SOCKS5 服务与管理端在同一台机器上。'
      },
      mode: {
        label: 'SOCKS5 模式', type: 'select',
        help: '自动：按池子自报的模式决定；每租约独立端口；复用同一端口并用租约名作为用户名。'
      },
      enabled: { label: '启用' }
    }
  };

  /* Upstream help is rendered separately, never inside the editor. */
  var UPSTREAM_MODEL_HELP =
    '勾选这个上游提供的模型；保存后网关会自动为它们建立路由。模型名会去掉大小写和' +
    '渠道路径（/ 前面）的差别，:free、:nitro 这类已知变体后缀也算同一个模型：' +
    'cline-free/deepseek-v4.1-flash:free 和 DeepSeek-V4.1-Flash 是同一个模型。' +
    'cn:deepseek-v4.1-flash 这类名字里，第一个冒号前是渠道分组，冒号后面才是模型：' +
    '模型名是 deepseek-v4.1-flash，「上游模型名」自动填 cn:deepseek-v4.1-flash，' +
    '发往上游的就是上游列出的写法；同一个模型由多个分组提供时（cn: 与 global:）' +
    '只留一条，行里标出另一种写法，「上游模型名」可改成想要的那一组。' +
    '模型列表里的模型名可以直接修改，改名时会保留原来的上游模型名；手动添加时也可以同时填写两者。' +
    '「获取模型」按上游最新的列表重建：勾选保持原样，上游新增的模型默认不勾选，' +
    '用「全选」「反选」或逐个勾选来挑；上游不再提供的自动取消勾选并标出。' +
    '全选和反选只作用于当前筛选显示的模型，也可以手动添加模型名。';
  var UPSTREAM_KEYS_MASK_HELP = '编辑时已保存的密钥仅显示末四位掩码，按原行序排列；提交掩码表示保留对应密钥，不会把掩码当作新密钥。留空表示保持已保存的密钥不变。';

  function renderUpstreamHelp() {
    els.upstreamsHelpFields.textContent = '';
    // Every field the form renders. The model mapping is edited inside the picker,
    // one model at a time, so a section presenting it as a form field would
    // describe an input the operator cannot find.
    Object.keys(FIELDS.upstreams).forEach(function (name) {
      if (name === 'model_mapping') { return; }
      var meta = FIELDS.upstreams[name];
      if (!meta.help) { return; }
      var section = element('section', 'upstream-help-section');
      section.appendChild(element('h3', '', meta.label || name));
      section.appendChild(element('p', 'modal-note', meta.help));
      if (name === 'keys') { section.appendChild(element('p', 'modal-note', UPSTREAM_KEYS_MASK_HELP)); }
      if (name === 'models') { section.appendChild(element('p', 'modal-note', UPSTREAM_MODEL_HELP)); }
      els.upstreamsHelpFields.appendChild(section);
    });
  }

  function openUpstreamHelp() {
    if (!els.editorOverlay.hidden || !els.confirmOverlay.hidden || !els.secretOverlay.hidden) { return; }
    renderUpstreamHelp();
    els.upstreamsHelpOverlay.hidden = false;
    els.upstreamsHelp.setAttribute('aria-expanded', 'true');
    els.upstreamsHelpClose.focus();
  }

  function closeUpstreamHelp(restoreFocus) {
    if (!els.upstreamsHelpOverlay || els.upstreamsHelpOverlay.hidden) { return; }
    els.upstreamsHelpOverlay.hidden = true;
    els.upstreamsHelp.setAttribute('aria-expanded', 'false');
    if (restoreFocus !== false && !els.app.hidden) { els.upstreamsHelp.focus(); }
  }

  function upstreamHelpKeydown(event) {
    if (!els.upstreamsHelpOverlay || els.upstreamsHelpOverlay.hidden) { return false; }
    if (event.key === 'Escape') {
      event.preventDefault();
      closeUpstreamHelp();
    } else if (event.key === 'Tab') {
      var focusable = els.upstreamsHelpOverlay.querySelectorAll('button:not([disabled]), [href], [tabindex="0"]');
      var first = focusable[0];
      var last = focusable[focusable.length - 1];
      if (first && ((event.shiftKey ? document.activeElement === first : document.activeElement === last) ||
        !els.upstreamsHelpOverlay.contains(document.activeElement))) {
        event.preventDefault();
        (event.shiftKey ? last : first).focus();
      }
    }
    return true;
  }

  /* RESOURCES[resource] describes the management table of a resource. */
  var RESOURCES = {
    upstreams: {
      title: '上游',
      create: '添加上游',
      noun: '上游',
      // 表格按选路顺序列：优先级高的排在上面，网关会先试它的线路。同一个优先级
      // 按名称排，改优先级时行的位置会跟着变，改完能直接看出谁先被用。
      order: function (left, right) {
        var leftPriority = number(left.priority);
        var rightPriority = number(right.priority);
        if (leftPriority !== rightPriority) { return rightPriority - leftPriority; }
        var leftName = text(left.name, '');
        var rightName = text(right.name, '');
        if (leftName !== rightName) { return leftName < rightName ? -1 : 1; }
        return number(left.id) - number(right.id);
      },
      columns: [
        {
          label: '名称',
          title: '上游名称；下面一行是它实际调用的对话接口，「跟随」表示按调用方的协议原样转发。',
          cell: function (row) { return upstreamNameCell(row); }
        },
        {
          label: 'API 地址',
          title: '上游服务的根地址。地址较长时在格子里折行显示，完整地址在「编辑」里也能看到。',
          cell: function (row) { return upstreamURLCell(row); }
        },
        // 优先级和权重都就地改：它们是选路时最常调的两个值，改一次就写一次，
        // 不用打开编辑框。
        { label: '优先级', className: 'num field-column', cell: function (row) { return priorityField(row); } },
        { label: '权重', className: 'num field-column', cell: function (row) { return weightField(row); } },
        { label: '密钥', cell: function (row) { return upstreamKeysCell(row); } },
        { label: '模型', cell: function (row) { return upstreamModelsCell(row); } },
        { label: '线路状态', cell: function (row) { return lineSummary(upstreamLines(row.id)); } },
        // 状态就地切换：停用一个不稳的上游、把一个修好的上游放回来，是最常做
        // 的事，不该为它走一遍要重填密钥和模型的编辑框。
        {
          label: '状态', title: '点状态徽标即可启用或停用这个上游，不必打开编辑框。',
          cell: function (row) { return upstreamStatusToggle(row); }
        }
      ],
      actions: ['detect', 'duplicate', 'edit', 'delete'],
      // 一个上游的每个密钥都是一条线路，各有自己的优先级和当前状态。展开的内容
      // 只在真的展开时才构建，折叠着的一行不必付这个代价。
      detail: function (row) {
        return { node: function () { return upstreamDetail(row); } };
      },
      describe: function (row) { return text(row.name, '#' + row.id); }
    },
    keys: {
      title: '客户端密钥',
      create: '添加密钥',
      noun: '密钥',
      columns: [
        { label: 'ID', className: 'num', cell: function (row) { return '#' + row.id; } },
        { label: '名称', cell: function (row) { return element('span', 'cell-strong', text(row.name)); } },
        { label: '密钥', cell: function (row) { return clientKeyCell(row); } },
        { label: '状态', cell: function (row) { return enabledBadge(row.enabled); } },
        { label: '过期', cell: function (row) { return expiryCell(row.expires_at); } },
        { label: '用量', cell: function (row) { return usageCell(row); } },
        { label: '排除模型', className: 'num', cell: function (row) { return jsonSize(row.supported_models, 'array'); } }
      ],
      actions: ['edit', 'reveal', 'rotate', 'delete'],
      // The gateway generates the value when the create request omits it, so an
      // empty input is a valid create rather than a missing required field.
      optionalSecrets: ['key'],
      describe: function (row) { return text(row.name, '#' + row.id); }
    },
    proxies: {
      title: '代理',
      create: '添加代理',
      noun: '代理',
      columns: [
        { label: 'ID', className: 'num', cell: function (row) { return '#' + row.id; } },
        { label: '名称', cell: function (row) { return element('span', 'cell-strong', text(row.name)); } },
        { label: '协议', cell: function (row) { return tag(enumLabel('protocol', row.protocol, 'http')); } },
        { label: '地址', cell: function (row) { return element('span', 'mono', text(row.url)); } },
        { label: '默认', cell: function (row) { return row.is_default ? badge('默认', 'info') : '—'; } },
        { label: '状态', cell: function (row) { return enabledBadge(row.enabled); } }
      ],
      actions: ['edit', 'delete'],
      describe: function (row) { return text(row.name, '#' + row.id); }
    },
    pools: {
      title: '代理池',
      create: '添加代理池',
      noun: '代理池',
      columns: [
        { label: '名称', cell: function (row) { return element('span', 'cell-strong', text(row.name)); } },
        { label: '管理地址', cell: function (row) { return element('span', 'mono', text(row.admin_url)); } },
        {
          label: 'SOCKS5 地址',
          cell: function (row) {
            return row.socks_host
              ? element('span', 'mono', text(row.socks_host))
              : element('span', 'cell-muted', '与管理端同机');
          }
        },
        { label: '模式', cell: function (row) { return tag(enumLabel('mode', row.mode, 'auto')); } },
        { label: '状态', cell: function (row) { return enabledBadge(row.enabled); } }
      ],
      actions: ['test', 'edit', 'delete'],
      describe: function (row) { return text(row.name, '#' + row.id); }
    },
    pins: {
      title: '渠道固定',
      create: '添加固定',
      noun: '固定配置',
      order: function (left, right) {
        var leftSite = text(left.site_name, '');
        var rightSite = text(right.site_name, '');
        if (leftSite !== rightSite) { return leftSite < rightSite ? -1 : 1; }
        var leftModel = text(left.model, '');
        var rightModel = text(right.model, '');
        return leftModel < rightModel ? -1 : (leftModel > rightModel ? 1 : 0);
      },
      columns: [
        { label: '上游', cell: function (row) { return element('span', 'cell-strong', text(row.site_name, '#' + row.site_id)); } },
        { label: '模型', cell: function (row) { return element('span', 'mono', text(row.model)); } },
        {
          label: '固定方式',
          cell: function (row) {
            return row.mode === 'preferred'
              ? badge('固定优先', 'info')
              : badge('严格固定', 'violet');
          }
        },
        { label: '内部渠道（按尝试顺序）', cell: function (row) { return pinProvidersCell(row); } },
        { label: '排除', cell: function (row) { return pinExcludeCell(row); } },
        { label: '排序', cell: function (row) { return row.sort ? tag(enumLabel('sort', row.sort, row.sort)) : '—'; } },
        { label: '管线', cell: function (row) { return row.pipeline ? tag(enumLabel('pipeline', row.pipeline, row.pipeline)) : element('span', 'cell-muted', '两种都写'); } },
        {
          label: '最近探测',
          title: '由探测写入：上游确认的管线、最近一次真正服务的内部渠道。',
          cell: function (row) {
            var parts = [];
            if (row.probed_at) { parts.push(formatTimestamp(row.probed_at)); }
            if (row.last_provider) { parts.push('实际：' + row.last_provider); }
            return parts.length ? element('span', 'cell-muted', parts.join(' · ')) : element('span', 'cell-muted', '—');
          }
        }
      ],
      actions: ['probe', 'validate', 'edit', 'delete'],
      describe: function (row) { return text(row.site_name, '#' + row.site_id) + ' / ' + text(row.model); }
    }
  };

  function upstreamKeyList(row) {
    var keys = parseJSON(row ? row.keys : null);
    return Array.isArray(keys) ? keys : [];
  }

  function upstreamKeyMode(row) {
    return row.key_mode === 'available_first' ? 'available_first' : 'round_robin';
  }

  /* 一个上游每个密钥的并发上限。0（或空）表示不限制，这也是没设置过的上游的
   * 状态：网关不排队，请求直接发出去。 */
  function upstreamKeyConcurrency(row) {
    var limit = number(row.key_concurrency);
    return limit > 0 ? limit : 0;
  }

  /* 一条模型 + 密钥线路自己的并发上限。0（或空）表示不限制。 */
  function upstreamChannelConcurrency(row) {
    var limit = number(row.channel_concurrency);
    return limit > 0 ? limit : 0;
  }

  function upstreamMaxConversationTurns(row) {
    var limit = number(row.max_conversation_turns);
    return limit > 0 ? limit : 0;
  }

  /* 名称下面带一行接口。接口原来专占一列，但它是这个上游的一个属性，不是独立的
   * 一类信息：收在名称下面既省下一列宽度，也不丢掉「一眼看出这个上游会不会被转换」
   * 那个用处。 */
  function upstreamNameCell(row) {
    var wrapper = element('div', 'cell-stack');
    wrapper.appendChild(element('span', 'cell-strong', text(row.name)));
    wrapper.appendChild(element('span', 'cell-sub',
      row.upstream_api ? upstreamAPILabel(row.upstream_api) : '跟随'));
    return wrapper;
  }

    /* 上游地址通常很长。这里不截断：截成省略号恰好会把区分两条上游的那一截藏起来，
   * 而这一行本来就有两行高（名称下面还有接口），折行不占额外的高度。上限与下限都要
   * 给——可折行的文本最小宽度只有一个字符，没有下限时表格会把这一列压到最窄。 */
  function upstreamURLCell(row) {
    var url = text(row.url, '');
    var span = element('span', 'mono cell-url', url);
    span.title = url;
    return span;
  }

  function upstreamKeysCell(row) {
    var wrapper = element('span', 'tag-list');
    var keys = upstreamKeyList(row);
    wrapper.appendChild(tag(keys.length + ' 个'));
    wrapper.appendChild(tag(keyModeLabel(upstreamKeyMode(row))));
    wrapper.appendChild(tag(cdModeLabel(row.key_cd_mode)));
    // 并发上限只在设置过时占一个标签：没设置是默认状态，不必每个上游都写一遍。
    if (upstreamKeyConcurrency(row) > 0) {
      wrapper.appendChild(tag('密钥并发 ' + upstreamKeyConcurrency(row)));
    }
    if (upstreamChannelConcurrency(row) > 0) {
      wrapper.appendChild(tag('线路并发 ' + upstreamChannelConcurrency(row)));
    }
    if (upstreamMaxConversationTurns(row) > 0) {
      wrapper.appendChild(tag('轮数上限 ' + upstreamMaxConversationTurns(row)));
    }
    return wrapper;
  }

  function upstreamModelsCell(row) {
    var models = parseJSON(row.models);
    if (row.auto_sync_models) {
      var synced = tag((Array.isArray(models) ? models.length : 0) + ' · 自动同步');
      synced.title = Array.isArray(models) ? models.join('\n') : '';
      return synced;
    }
    if (!Array.isArray(models) || models.length === 0) {
      return element('span', 'cell-muted', '未选择');
    }
    var count = tag(String(models.length));
    count.title = models.join('\n');
    return count;
  }

  /* ===== 上游状态就地切换 =====
   *
   * 启用与停用是运营最常做的一个动作：停掉一个不稳的上游，或者把一个修好的上游
   * 放回来。它是这一行的全部状态，所以点徽标就切换——打开编辑框只为了改这一个值，
   * 却要重看一遍密钥和模型，那是多余的。
   *
   * 切换写的是同一个 PUT 接口，只带 status 一个字段：更新只应用请求里带的字段，
   * 所以密钥、模型和映射都不会被这次点击动到。 */

  function upstreamStatusToggle(row) {
    var name = text(row.name, '#' + row.id);
    var active = text(row.status, 'active') === 'active';
    var button = element('button', 'badge badge-toggle ' + (active ? 'badge-success' : 'badge-muted'));
    button.type = 'button';
    button.appendChild(element('span', '', active ? '已启用' : '已停用'));
    button.setAttribute('aria-label', (active ? '停用' : '启用') + '上游「' + name + '」');
    button.title = active
      ? '点击停用：这个上游的线路立刻不再参与选路。'
      : '点击启用：这个上游的线路重新参与选路。';
    button.addEventListener('click', function () { toggleUpstreamStatus(row, button); });
    return button;
  }

  function toggleUpstreamStatus(row, button) {
    var name = text(row.name, '#' + row.id);
    var disable = text(row.status, 'active') === 'active';
    var next = disable ? 'disabled' : 'active';
    button.disabled = true;
    put('/management/configuration/upstreams/' + row.id, { status: next }).then(function (result) {
      if (result.ok) {
        if (result.body && result.body.configuration) { applyConfiguration(result.body.configuration); }
        renderManagement();
        renderRouting();
        showNotice(disable
          ? '已停用「' + name + '」，它的线路不再参与选路。'
          : '已启用「' + name + '」，它的线路重新参与选路。');
        // 线路的有效状态来自运行快照，保存返回的配置清单不包含这份状态。
        refresh();
        return;
      }
      button.disabled = false;
      if (result.status === 401) { showAuth('登录状态已失效，请重新登录后继续。'); return; }
      showBanner((disable ? '停用' : '启用') + '未生效',
        errorMessage(result.body, '网关拒绝了这次修改。'));
    }).catch(function (err) {
      button.disabled = false;
      showBanner('无法连接网关', String(err && err.message ? err.message : err));
    });
  }

  /* ===== 上游优先级与权重 =====
   *
   * 选路先看优先级、再看权重：优先级决定「先用谁」，权重决定同一优先级之间各自
   * 分到多少请求。两者都是上游最常调的值，所以都就地可改——改完按回车或点
   * 「保存」，一次写一个字段。 */

  function priorityField(row) {
    return inlineNumberField(row, {
      field: 'priority',
      label: '优先级',
      integer: true,
      title: '上游优先级：数值越大越先用；数值相同的按权重随机分配。'
    });
  }

  function weightField(row) {
    return inlineNumberField(row, {
      field: 'global_weight',
      label: '权重',
      integer: false,
      positive: true,
      title: '上游权重：同一优先级的上游之间按这个倍数随机分配请求。'
    });
  }

  function inlineNumberField(row, options) {
    var stored = number(row[options.field]);
    if (options.positive && !(stored > 0)) { stored = 1; }
    var wrapper = element('span', 'weight-field');
    var input = document.createElement('input');
    input.type = 'number';
    input.step = options.integer ? '1' : 'any';
    input.className = 'field-input weight-input';
    input.value = formatWeight(stored);
    input.setAttribute('aria-label', options.label);
    input.title = options.title;

    var save = element('button', 'btn btn-ghost btn-small weight-save', '保存');
    save.type = 'button';
    save.title = '保存' + options.label;
    save.disabled = true;
    wrapper.appendChild(input);
    wrapper.appendChild(save);

    function current() {
      var value = Number(input.value);
      if (!isFinite(value)) { return NaN; }
      if (options.integer && Math.floor(value) !== value) { return NaN; }
      if (options.positive && !(value > 0)) { return NaN; }
      return value;
    }
    function refresh() {
      var value = current();
      var valid = isFinite(value);
      var changed = valid && value !== stored;
      wrapper.classList.toggle('is-invalid', !valid);
      wrapper.classList.toggle('is-dirty', changed);
      save.disabled = !changed;
    }
    input.addEventListener('input', refresh);
    input.addEventListener('keydown', function (event) {
      if (event.key === 'Enter') { event.preventDefault(); save.click(); return; }
      if (event.key === 'Escape') { input.value = formatWeight(stored); refresh(); }
    });
    save.addEventListener('click', function () {
      var value = current();
      if (!isFinite(value) || value === stored) { return; }
      saveUpstreamNumber(row, options, value, input, save, stored);
    });
    return wrapper;
  }

  /* formatWeight keeps a weight readable: whole numbers stay whole, and a
   * fractional one keeps the digits that were stored. */
  function formatWeight(value) {
    return String(Number(value));
  }

  function saveUpstreamNumber(row, options, value, input, button, stored) {
    var name = text(row.name, '#' + row.id);
    var values = {};
    values[options.field] = value;
    setSubmitting(button, true, '保存');
    put('/management/configuration/upstreams/' + row.id, values).then(function (result) {
      if (result.ok) {
        if (result.body && result.body.configuration) { applyConfiguration(result.body.configuration); }
        renderManagement();
        renderRouting();
        showNotice('已把「' + name + '」的' + options.label + '改为 ' + formatWeight(value) + '，下一个请求就按它选路。');
        return;
      }
      setSubmitting(button, false, '保存');
      button.disabled = false;
      if (result.status === 401) { showAuth('登录状态已失效，请重新登录后继续。'); return; }
      if (result.status === 400) {
        input.value = formatWeight(stored);
        showBanner(options.label + '未保存', errorMessage(result.body, options.label + '的取值不合法。'));
        return;
      }
      showBanner(options.label + '未保存', errorMessage(result.body, '网关拒绝了这次修改。'));
    }).catch(function (err) {
      setSubmitting(button, false, '保存');
      button.disabled = false;
      showBanner('无法连接网关', String(err && err.message ? err.message : err));
    });
  }

  /* upstreamLines returns the lines of one upstream, the same way the routing
   * table lists them. */
  function upstreamLines(siteID) {
    return channelLines().filter(function (line) { return line.siteID === String(siteID); });
  }

  /* upstreamDetail is what an expanded upstream shows: every line it holds, with
   * the key, the model name and the state of each, and what its own circuits have
   * recorded: consecutive failures, how often it has cooled down, and how long the
   * current cooldown has left. */
  function upstreamDetail(row) {
    var wrapper = element('div', 'detail-body');
    var lines = upstreamLines(row.id);
    if (lines.length === 0) {
      wrapper.appendChild(element('p', 'detail-note',
        '这个上游还没有线路。点「编辑」勾选它提供的模型，网关会为每个密钥建立一条线路。'));
      return wrapper;
    }
    wrapper.appendChild(element('p', 'detail-note',
      '共 ' + lines.length + ' 条模型线路，每个模型按密钥分别建立线路。这个上游的冷却模式是' +
      cdModeLabel(row.key_cd_mode) + '：' +
      (row.key_cd_mode === 'key_model_cooldown'
        ? '密钥只在失败的那个模型上退出，其他模型照常使用。'
        : '密钥一旦失败就整体退出，它在其他模型上也不再被选中。') +
      '一条线路连续失败到阈值会进入冷却，冷却到期后失败计数继续累加，所以它再失败一次就会重新冷却，冷却时长每次翻倍直到上限。' +
      (upstreamKeyConcurrency(row) > 0
        ? '每个密钥同时最多处理 ' + upstreamKeyConcurrency(row) + ' 个请求' +
          (upstreamKeyConcurrency(row) === 1 ? '，也就是说一个密钥同一时间只处理一个。' : '。')
        : '密钥并发没有设置。') +
      (upstreamChannelConcurrency(row) > 0
        ? '每条模型 + 密钥线路同时最多处理 ' + upstreamChannelConcurrency(row) + ' 个请求。'
        : '线路并发没有设置。') +
      '超过任一上限时会尝试其他有余量的线路；如果都已满，请求会等待空位。'));
    wrapper.appendChild(lineDetailTable(lines, LINE_LEADING_MODEL));
    wrapper.appendChild(element('p', 'detail-note',
      '点击「检测模型」可使用对应密钥检查该模型；「检测」和「检测全部」会检查每个模型的线路。停用或冷却不影响手动检测，检测不会改变线路状态。'));
    return wrapper;
  }

  /* ===== Configuration lookups ===== */

  function resourceRows(name) {
    var resources = state.configuration && state.configuration.resources;
    var rows = resources && resources[name];
    return Array.isArray(rows) ? rows : [];
  }

  function rowByID(name, id) {
    var rows = resourceRows(name);
    for (var index = 0; index < rows.length; index++) {
      if (String(rows[index].id) === String(id)) { return rows[index]; }
    }
    return null;
  }

  /* A reference is shown as the name the operator knows, with the id kept in the
   * label so a missing name is still identifiable. */
  function referenceLabel(resource, id) {
    var row = rowByID(resource, id);
    if (!row) { return '#' + id + '（已删除）'; }
    switch (resource) {
      case 'sites': return text(row.name, '#' + row.id);
      case 'routes': return text(row.display_name, row.model_pattern) + ' (#' + row.id + ')';
      case 'accounts': return siteName(row.site_id) + ' (#' + row.id + ')';
      case 'tokens': return accountName(row.account_id) + ' · 令牌 #' + row.id;
      default: return '#' + row.id;
    }
  }

  function siteName(id) { return id ? referenceLabel('sites', id) : '—'; }
  function routeName(id) { return id ? referenceLabel('routes', id) : '—'; }
  function accountName(id) { return id ? referenceLabel('accounts', id) : '—'; }
  function tokenName(id) { return id ? referenceLabel('tokens', id) : '—'; }

  /* 排除模型、限定路由、限定上游、排除上游这四项都是从一个列表里挑，所以候选来自
   * 网关已经读到的配置，而不是让 operator 手写 JSON。 */

  /* 代理池的候选：上游表单与池子页共用。 */
  function poolCandidates() {
    return resourceRows('pools').map(function (row) {
      return { value: row.id, label: text(row.name, '#' + row.id) };
    });
  }

  function upstreamCandidates() {    return resourceRows('upstreams').map(function (row) {
      var models = parseJSON(row.models);
      var count = Array.isArray(models) ? models.length : 0;
      return {
        value: row.id,
        label: text(row.name, '#' + row.id),
        detail: '#' + row.id + ' · ' + count + ' 个模型'
      };
    });
  }

  /* 一个固定配置的「内部渠道」是上游自己的 provider 名字，网关只负责按顺序写进
   * 请求体，不维护清单：名字写错时由上游报错。排除项在这里划掉，operator 一眼能
   * 看出哪个渠道不会真的被尝试。 */
  function providerNames(value) {
    var parsed = parseJSON(value);
    if (!Array.isArray(parsed)) { return []; }
    return parsed.map(function (name) { return String(name); });
  }

  function pinProvidersCell(row) {
    var providers = providerNames(row.providers);
    var excluded = providerNames(row.exclude);
    if (providers.length === 0) { return element('span', 'cell-muted', '—'); }
    var wrap = element('span', 'tag-list');
    providers.forEach(function (name, index) {
      var node = tag((index + 1) + '. ' + name);
      if (excluded.indexOf(name) !== -1) {
        node.classList.add('is-excluded');
        node.title = '已排除：这个内部渠道不会被尝试';
      }
      wrap.appendChild(node);
    });
    return wrap;
  }

  function pinExcludeCell(row) {
    var excluded = providerNames(row.exclude);
    if (excluded.length === 0) { return element('span', 'cell-muted', '—'); }
    return tag(excluded.join(', '));
  }

  /* probePinRow asks the upstream which internal providers a model has. What it
   * finds is written back onto the row, so the next refresh shows the pipeline it
   * discovered and the order it named. */
  function probePinRow(row, button) {
    setSubmitting(button, true, '探测');
    post('/management/pins/probe', { site_id: row.site_id, model: row.model }).then(function (result) {
      setSubmitting(button, false, '探测');
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      if (result.ok) {
        var body = result.body || {};
        var providers = Array.isArray(body.providers) ? body.providers : [];
        var parts = [];
        parts.push(body.pipeline ? '管线 ' + body.pipeline : '未识别出管线');
        if (body.last_provider) { parts.push('实际服务 ' + body.last_provider); }
        parts.push(providers.length
          ? '发现 ' + providers.length + ' 个内部渠道：' + providers.join('、')
          : '上游没有点名内部渠道清单');
        showNotice('探测完成：' + parts.join(' · '));
        refresh();
        return;
      }
      refreshFailure('探测失败', errorMessage(result.body, '上游没有回答探测请求。'));
    });
  }

  /* validatePinRow asks each provider, one at a time and exclusively, whether it
   * answers right now. The result is not stored: it is a snapshot of this moment. */
  function validatePinRow(row, button) {
    var excluded = providerNames(row.exclude);
    var providers = providerNames(row.providers).filter(function (name) {
      return excluded.indexOf(name) === -1;
    });
    if (providers.length === 0) {
      showNotice('这一行还没有可验证的内部渠道：先填好顺序，或者点「探测」让上游报一份。');
      return;
    }
    setSubmitting(button, true, '验证');
    post('/management/pins/validate', {
      site_id: row.site_id,
      model: row.model,
      providers: providers
    }).then(function (result) {
      setSubmitting(button, false, '验证');
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      if (!result.ok) {
        refreshFailure('验证失败', errorMessage(result.body, '无法验证这些内部渠道。'));
        return;
      }
      var results = (result.body && result.body.results) || [];
      var usable = 0, limited = 0, rejected = 0, broken = 0;
      var failures = [];
      results.forEach(function (entry) {
        if (entry.ok) { usable++; return; }
        if (entry.reason === 'rate_limited') { limited++; }
        else if (entry.reason === 'auth_rejected') { rejected++; }
        else { broken++; }
        failures.push(entry.provider + '：' + (PROBE_REASON_LABELS[entry.reason] || entry.reason)
          + (entry.detail ? '（' + shorten(entry.detail, 80) + '）' : ''));
      });
      showNotice('验证完成：可用 ' + usable + ' · 限流 ' + limited + ' · 鉴权失败 ' + rejected + ' · 不可用 ' + broken + '。');
      if (failures.length) {
        showBanner('部分内部渠道不可用', failures.join('；'));
      }
    });
  }

  function routeCandidates() {
    return resourceRows('routes').map(function (row) {
      var detail = '#' + row.id;
      if (row.model_pattern) { detail += ' · ' + row.model_pattern; }
      return {
        value: row.id,
        label: text(row.display_name, text(row.model_pattern, '#' + row.id)),
        detail: detail
      };
    });
  }

  /* 可排除的模型：网关当前在路由的模型，加上上游里勾选的模型和路由上的匹配模式
   * （路由模式可能是 re: 形式，按模式整体排除也是合理的用法）。 */
  function modelCandidates() {
    var seen = {};
    var candidates = [];
    function add(value) {
      var name = String(value === null || value === undefined ? '' : value).trim();
      if (name === '' || seen[name]) { return; }
      seen[name] = true;
      candidates.push({ value: name, label: name });
    }
    var routed = state.configuration && state.configuration.models;
    if (Array.isArray(routed)) { routed.forEach(add); }
    resourceRows('routes').forEach(function (row) { add(row.model_pattern); });
    resourceRows('upstreams').forEach(function (row) {
      var models = parseJSON(row.models);
      if (Array.isArray(models)) { models.forEach(add); }
    });
    candidates.sort(function (left, right) {
      return left.value < right.value ? -1 : (left.value > right.value ? 1 : 0);
    });
    return candidates;
  }

  function channelCount(routeID) {
    return resourceRows('channels').filter(function (row) {
      return String(row.route_id) === String(routeID);
    }).length;
  }

  function statusBadge(status) {
    var value = text(status, 'active');
    if (value === 'active') { return badge('已启用', 'success'); }
    if (value === 'disabled') { return badge('已停用', 'muted'); }
    return badge(value, 'muted');
  }

  function secretCell(value) {
    if (!value) { return element('span', 'cell-muted', '未设置'); }
    return element('span', 'mono secret', value);
  }

  /* 客户端密钥默认只显示掩码。「显示」按需向网关读一次完整值，「复制」读一次
   * 并放进剪贴板——两者都是一次明确的动作，明文不会跟着配置清单一起下发，也
   * 就不会留在浏览器缓存或截图里。 */
  function clientKeyCell(row) {
    var revealed = state.revealedKeys[String(row.id)];
    if (!revealed) { return secretCell(row.key); }
    return element('span', 'mono secret key-revealed', revealed);
  }

  /* revealClientKey reads one client key from the gateway. It answers null when
   * the read was refused, having already reported why. */
  function revealClientKey(row) {
    return post('/management/configuration/keys/' + row.id + '/reveal', {}).then(function (result) {
      if (result.ok && result.body && result.body.key) { return String(result.body.key); }
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return null;
      }
      showBanner('读取密钥失败', errorMessage(result.body, '网关拒绝了这次读取。'));
      return null;
    }).catch(function (err) {
      showBanner('无法连接网关', String(err && err.message ? err.message : err));
      return null;
    });
  }

  function toggleKeyReveal(row, button) {
    var id = String(row.id);
    if (state.revealedKeys[id]) {
      delete state.revealedKeys[id];
      renderManagement();
      return;
    }
    setSubmitting(button, true, '显示');
    revealClientKey(row).then(function (value) {
      setSubmitting(button, false, '显示');
      if (value === null) { return; }
      state.revealedKeys[id] = value;
      renderManagement();
      showNotice('已显示「' + text(row.name, '#' + row.id) + '」的完整密钥；刷新后重新隐藏。');
    });
  }

  function copyClientKey(row, button) {
    var id = String(row.id);
    var name = text(row.name, '#' + row.id);
    var revealed = state.revealedKeys[id];
    if (revealed) {
      writeClipboard(revealed, function (copied) { reportKeyCopy(copied, name); });
      return;
    }
    setSubmitting(button, true, '复制');
    revealClientKey(row).then(function (value) {
      setSubmitting(button, false, '复制');
      if (value === null) { return; }
      state.revealedKeys[id] = value;
      writeClipboard(value, function (copied) { reportKeyCopy(copied, name); });
    });
  }

  function reportKeyCopy(copied, name) {
    if (copied) {
      showNotice('已复制密钥「' + name + '」。');
      return;
    }
    // 明文已经读回来了，只是浏览器不给写剪贴板：让它显示出来，由操作者自己复制。
    renderManagement();
    showBanner('无法自动复制', '浏览器不允许自动写入剪贴板，请从「密钥」列手动复制已显示的内容。');
  }

  /* writeClipboard copies a value that is not sitting in a form field. A gateway
   * reached over plain HTTP has no navigator.clipboard — it is only defined in a
   * secure context — so the fallback selects a temporary field and uses the
   * legacy copy command. */
  function writeClipboard(value, done) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(value).then(
        function () { done(true); },
        function () { done(copyThroughField(value)); }
      );
      return;
    }
    done(copyThroughField(value));
  }

  function copyThroughField(value) {
    var field = document.createElement('textarea');
    field.value = value;
    field.setAttribute('readonly', '');
    field.className = 'clipboard-proxy';
    document.body.appendChild(field);
    var copied = false;
    try {
      field.select();
      copied = document.execCommand('copy');
    } catch (error) {
      copied = false;
    }
    document.body.removeChild(field);
    return copied;
  }

  function proxyCell(proxyURL, useSystemProxy) {
    if (proxyURL) { return element('span', 'mono', proxyURL); }
    if (useSystemProxy) { return tag('系统代理'); }
    return element('span', 'cell-muted', '直连');
  }

  function accountProxyCell(extraConfig) {
    var parsed = parseJSON(extraConfig);
    if (!parsed || typeof parsed !== 'object') { return element('span', 'cell-muted', '直连'); }
    return proxyCell(parsed.proxyUrl, parsed.useSystemProxy === true);
  }

  function expiryCell(value) {
    if (!value) { return element('span', 'cell-muted', '永不过期'); }
    var parsed = new Date(value);
    if (!isNaN(parsed.getTime()) && parsed.getTime() <= Date.now()) {
      return badge('已过期 ' + formatTimestamp(value), 'danger');
    }
    return element('span', '', formatTimestamp(value));
  }

  function usageCell(row) {
    var requests = String(row.used_requests || 0) +
      (row.max_requests === null || row.max_requests === undefined ? ' / 不限' : ' / ' + row.max_requests);
    var cost = String(row.used_cost || 0) +
      (row.max_cost === null || row.max_cost === undefined ? ' / 不限' : ' / ' + row.max_cost);
    var wrapper = element('span', 'usage');
    wrapper.appendChild(element('span', 'tag', '请求 ' + requests));
    wrapper.appendChild(element('span', 'tag', '额度 ' + cost));
    return wrapper;
  }

  function jsonSize(value, kind) {
    var parsed = parseJSON(value);
    if (parsed === null || parsed === undefined) { return '0'; }
    if (kind === 'array' && Array.isArray(parsed)) { return String(parsed.length); }
    if (kind === 'object' && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return String(Object.keys(parsed).length);
    }
    return '0';
  }

  function routeIDList(value) {
    var parsed = parseJSON(value);
    if (!Array.isArray(parsed) || parsed.length === 0) { return element('span', 'cell-muted', '—'); }
    var wrapper = element('span', 'tag-list');
    parsed.forEach(function (id) {
      wrapper.appendChild(tag(routeName(id)));
    });
    return wrapper;
  }

  function parseJSON(value) {
    if (value === null || value === undefined || value === '') { return null; }
    if (typeof value !== 'string') { return value; }
    try {
      return JSON.parse(value);
    } catch (error) {
      return null;
    }
  }

  /* ===== API address =====
   *
   * 一个上游的地址有好几种写法：https://host、https://host/、https://host/v1、
   * https://host/v1/，还有从文档里整段复制来的 https://host/v1/chat/completions。
   * 网关探测模型列表时能分辨这些写法，这里再把它们归成一个规范形式存下来，operator
   * 看到的和探测、转发用的是同一个地址。 */

  var ENDPOINT_SUFFIX = /\/(chat\/completions|completions|responses|messages|models)$/i;

  function normalizeAPIAddress(value) {
    var raw = String(value === null || value === undefined ? '' : value).trim();
    if (raw === '') { return ''; }
    // 粘贴完整接口地址时退回到版本根，例如 /v1/chat/completions 变成 /v1。
    var trimmed = raw.replace(/\/+$/, '').replace(ENDPOINT_SUFFIX, '').replace(/\/+$/, '');
    var parsed = parseAddress(trimmed);
    if (!parsed || parsed.search || parsed.hash) { return trimmed; }
    // 只填到域名时补上 /v1；写了别的路径就按写的来，上游可能挂在子路径下。
    if (parsed.pathname === '' || parsed.pathname === '/') { return trimmed + '/v1'; }
    return trimmed;
  }

  function parseAddress(value) {
    try {
      return new URL(value);
    } catch (error) {
      return null;
    }
  }

  /* ===== Session handling =====
   * The session lives in an HTTP-only cookie set by the gateway, so this script
   * never holds a credential it could leak. It asks the gateway who it is
   * instead of remembering, which also means a session revoked elsewhere
   * (a password reset, a sign-out) is noticed on the next request. */

  function showAuth(message) {
    closeUpstreamHelp(false);
    stopAutoRefresh();
    stopCooldownTicker();
    els.app.hidden = true;
    els.passwordRequired.hidden = true;
    els.authOverlay.hidden = false;
    els.authError.hidden = !message;
    els.authError.textContent = message || '';
    els.authSubmit.disabled = false;
    els.authSubmit.querySelector('.btn-label').textContent = '登录';
    els.authPassword.value = '';
    els.authUsername.focus();
  }

  function showConsole() {
    els.authOverlay.hidden = true;
    els.app.hidden = false;
    startCooldownTicker();
    showView('overview');
  }

  /* The forced-change screen: the account still has the built-in password, so
   * the gateway serves no data. Only the password form and sign-out are usable. */
  function showPasswordRequired() {
    stopAutoRefresh();
    els.authOverlay.hidden = true;
    els.app.hidden = false;
    els.passwordRequired.hidden = false;
    resetPasswordForm(els.requiredForm, els.requiredCurrent, els.requiredNew,
      els.requiredConfirm, els.requiredFeedback);
    els.requiredCurrent.focus();
  }

  function showView(name) {
    if (VIEWS.indexOf(name) === -1) { name = 'overview'; }
    state.view = name;
    els.passwordRequired.hidden = true;
    for (var index = 0; index < els.viewPanels.length; index++) {
      var panel = els.viewPanels[index];
      panel.hidden = panel.getAttribute('data-view-panel') !== name;
    }
    var buttons = els.nav.querySelectorAll('[data-view]');
    for (var buttonIndex = 0; buttonIndex < buttons.length; buttonIndex++) {
      var button = buttons[buttonIndex];
      var active = button.getAttribute('data-view') === name;
      button.classList.toggle('is-active', active);
      button.setAttribute('aria-current', active ? 'page' : 'false');
    }
    if (name === 'settings') {
      els.settingsAccount.textContent = state.username
        ? '当前登录账号：' + state.username + '。'
        : '已登录。';
      resetPasswordForm(els.passwordForm, els.currentPassword, els.newPassword,
        els.confirmPassword, els.passwordFeedback);
      showSettingsView(state.settingsView);
      if (state.settingsView === 'account') { els.currentPassword.focus(); }
    }
    if (els.crumb) {
      els.crumb.textContent = (VIEW_GROUPS[name] || '') + ' / ' + (VIEW_TITLES[name] || name);
    }
    // Only the live views refresh on their own: a management form must not be
    // repainted from under the operator while it is being filled in. The routing
    // table is read-only, and it reports line states that change without an
    // operator doing anything, so it counts as live.
    if (LIVE_VIEWS[name]) {
      startAutoRefresh();
    } else if (name !== 'settings') {
      stopAutoRefresh();
    }
    if (MANAGEMENT_VIEWS[name] && !state.configuration) { refresh(); }
  }

  /* showSettingsView switches the group of settings on screen. The password
   * form is not reset here: an operator who steps over to the proxies and comes
   * back finds what they had typed, and only entering the settings view afresh
   * starts the form over. */
  function showSettingsView(name) {
    if (SETTINGS_VIEWS.indexOf(name) === -1) { name = 'account'; }
    state.settingsView = name;
    for (var index = 0; index < els.settingsPanels.length; index++) {
      var panel = els.settingsPanels[index];
      panel.hidden = panel.getAttribute('data-settings-panel') !== name;
    }
    var buttons = els.settingsNav.querySelectorAll('[data-settings-view]');
    for (var buttonIndex = 0; buttonIndex < buttons.length; buttonIndex++) {
      var button = buttons[buttonIndex];
      var active = button.getAttribute('data-settings-view') === name;
      button.classList.toggle('is-active', active);
      button.setAttribute('aria-current', active ? 'page' : 'false');
    }
    stopAutoRefresh();
    if (name === 'profiles') {
      renderProfiles();
      refreshCachedVersions();
      state.timer = window.setInterval(refreshCachedVersions, REFRESH_MS);
    }
  }

  function signOut() {
    stopAutoRefresh();
    state.snapshot = null;
    state.configuration = null;
    state.revealedKeys = {};
    els.authUsername.value = '';
    els.authPassword.value = '';
    post('/management/logout').catch(function () { /* the cookie is cleared server-side */ })
      .then(function () { showAuth(''); });
  }

  /* ===== Data access ===== */

  function request(path) {
    return fetch(apiPath(path), {
      method: 'GET',
      headers: { 'Accept': 'application/json' },
      cache: 'no-store',
      credentials: 'same-origin'
    }).then(readResponse);
  }

  function send(method, path, payload) {
    return fetch(apiPath(path), {
      method: method,
      headers: payload
        ? { 'Content-Type': 'application/json', 'Accept': 'application/json' }
        : { 'Accept': 'application/json' },
      body: payload ? JSON.stringify(payload) : undefined,
      cache: 'no-store',
      credentials: 'same-origin'
    }).then(readResponse);
  }

  function post(path, payload) { return send('POST', path, payload); }
  function put(path, payload) { return send('PUT', path, payload); }
  function remove(path) { return send('DELETE', path); }

  function readResponse(response) {
    return response.json().catch(function () { return null; }).then(function (body) {
      return { status: response.status, ok: response.ok, body: body };
    });
  }

  /* 网关返回的错误码到中文提示的映射。网关的 code 字段是自动化依赖的契约，
   * 所以这里只做显示层翻译，不改动接口本身；未知错误码仍回退到网关的原文，
   * 新错误码不会因此被吞掉。 */
  var CODE_MESSAGES = {
    // 登录与会话
    invalid_credentials: '用户名或密码错误。',
    missing_credentials: '请输入用户名和密码。',
    too_many_attempts: '失败次数过多，请稍后重试。',
    unauthorized: '登录状态已失效，请重新登录。',
    console_auth_not_configured: '本网关未配置管理台登录。',
    management_auth_not_configured: '本网关未配置管理接口认证。',
    authentication_failed: '网关在处理登录时出错。',
    password_change_required: '请先修改默认密码，之后才能读取数据。',
    // 修改密码
    password_unchanged: '新密码不能与当前密码相同。',
    password_empty: '新密码不能为空，否则将无法再次登录。',
    invalid_password: '密码不符合要求（最长 4096 字节，且必须是有效的 UTF-8 文本）。',
    password_change_failed: '新密码保存失败。',
    invalid_json: '请求格式不正确。',
    // 配置管理
    configuration_not_supported: '本网关未启用配置管理，只能用配置文件维护。',
    configuration_not_found: '这条配置已经不存在，请刷新后重试。',
    configuration_write_failed: '网关保存失败，请查看网关日志。',
    configuration_conflict: '该值已被占用，请换一个再试。',
    configuration_referenced: '无法删除：仍有其他配置引用这条记录。',
    configuration_reload_failed: '变更已写入数据库，但网关重新加载配置失败，请重启网关后再试。',
    cross_origin_rejected: '请求来源不是管理台本身，已拒绝。',
    unknown_resource: '未知的配置类型。',
    request_too_large: '提交的内容过大。',
    // 运行策略与上游探测
    upstream_probe_failed: '获取模型失败，请检查 API 地址和密钥。',
    upstream_unreachable: '无法连接该上游。',
    invalid_probe: '检测参数无效，请刷新上游列表后重试。',
    unknown_site: '这个上游没有可检测的线路：缺少密钥，或没有能发给上游的具体模型名。',
    unknown_channel: '这条线路已不存在，或缺少可用于检测的密钥和具体模型名。',
    probe_timeout: '检测超时，请稍后重试；已完成的结果可在「探测」页查看。',
    unknown_circuit: '这条冷却记录已不存在，请刷新后重试。',
    breakers_not_supported: '本网关没有可恢复的熔断记录。'
  };

  /* 字段级校验失败的中文说明。reason 是网关稳定给出的原因码，params 携带
   * 模板需要的数值；未知原因码回退到网关的英文原文。 */
  var REASON_MESSAGES = {
    required: function (field) { return '「' + field + '」必须填写。'; },
    too_long: function (field, params) { return '「' + field + '」最长 ' + params.limit + ' 字节。'; },
    not_allowed: function (field, params) {
      return '「' + field + '」只能是 ' + (params.choices || []).join(' / ') + '。';
    },
    must_be_positive: function (field) { return '「' + field + '」必须大于 0。'; },
    missing_reference: function (field, params) {
      return '「' + field + '」指向的 ' + params.table + ' 记录（ID ' + params.id + '）不存在。';
    },
    reference_mismatch: function (field, params) {
      return '「' + field + '」属于账号 ' + params.owner + '，与所选账号 ' + params.account + ' 不一致。';
    },
    unknown_field: function (field) { return '不认识的字段「' + field + '」。'; },
    referenced: function (field, params) {
      var noun = RESOURCE_NOUNS[params.resource] || params.resource;
      return '无法删除：仍有 ' + params.count + ' 条「' + noun + '」引用这条记录，请先删除它们或改指向别处。';
    },
    // 探测上游模型列表时的原因码，用于把失败说清楚。
    invalid_request: function () { return '请先填写 API 地址，并至少填一个密钥。'; },
    invalid_proxy: function (field, params) {
      return '代理地址不可用：' + text(params.detail, '请检查「代理」这一栏或设置页里的默认代理。');
    },
    no_model_endpoint: function (field, params) {
      var tried = Array.isArray(params.endpoints) && params.endpoints.length
        ? '（已尝试 ' + params.endpoints.join('、') + '）' : '';
      return '该上游没有可用的模型列表接口' + tried + '，请检查 API 地址，或手动添加模型名。';
    },
    credential_rejected: function (field, params) { return '上游拒绝了该密钥（HTTP ' + params.status + '），请检查密钥是否正确。'; },
    upstream_status: function (field, params) { return '上游返回了 HTTP ' + params.status + '。'; },
    unreadable_response: function () { return '上游返回的不是模型列表，请手动添加模型名。'; },
    unreachable: function (field, params) {
      var where = [];
      if (params.endpoint) { where.push('尝试地址 ' + params.endpoint); }
      var outbound = proxyPhrase(params);
      if (outbound) { where.push('出口 ' + outbound); }
      var detail = params.detail ? ' 网关的报错：' + params.detail : '';
      return '无法连接该上游' + (where.length ? '（' + where.join('，') + '）' : '') +
        '，请检查地址、代理和网络。' + detail;
    }
  };

  /* proxyPhrase names the outbound the gateway used, from the stable source code
   * the probe reports. */
  function proxyPhrase(params) {
    switch (params.proxy_source) {
      case 'system': return '系统代理';
      case 'direct': return '直连';
      case 'key':
      case 'site':
      case 'default':
        return params.proxy_url ? '代理 ' + params.proxy_url : '代理';
      default:
        return params.proxy_url ? '代理 ' + params.proxy_url : '';
    }
  }

  /* 配置类型的中文名，用于「仍有 N 条××引用」这类提示。 */
  var RESOURCE_NOUNS = {
    upstreams: '上游', sites: '上游', accounts: '上游凭据', tokens: '上游密钥', routes: '路由',
    channels: '线路', keys: '客户端密钥', proxies: '代理'
  };

  function apiError(body) {
    return body && body.error && typeof body.error === 'object' ? body.error : null;
  }

  function errorMessage(body, fallback) {
    var error = apiError(body);
    if (error) {
      if (error.reason && REASON_MESSAGES[error.reason]) {
        var field = labelFor(error.field) || error.field || '';
        return REASON_MESSAGES[error.reason](field, error.params || {});
      }
      if (error.code && CODE_MESSAGES[error.code]) {
        var message = CODE_MESSAGES[error.code];
        // 删除被拒时网关会说明是哪一类记录挡住了它，原文是英文，这里补一句中文。
        if (error.code === 'configuration_referenced' && error.message) {
          return message + '（' + error.message + '）';
        }
        // 探测类错误的具体原因（凭据被拒、返回了非 JSON 等）来自网关，附在后面。
        if (error.message) { return message + '（' + error.message + '）'; }
        return message;
      }
      if (error.message) { return error.message; }
      if (error.code) { return error.code; }
    }
    return fallback;
  }

  /* labelFor returns the Chinese label of a column, whichever resource declares
   * it, so a field error can name the input the operator sees. */
  function labelFor(field) {
    if (!field) { return ''; }
    var resources = Object.keys(FIELDS);
    for (var index = 0; index < resources.length; index++) {
      var meta = FIELDS[resources[index]][field];
      if (meta && meta.label) { return meta.label; }
    }
    return '';
  }

  function fieldErrorField(body) {
    var error = apiError(body);
    return error && error.field ? error.field : '';
  }

  /* ===== Refresh loop ===== */

  function refresh() {
    if (state.loading) { return; }
    state.loading = true;
    els.refresh.classList.add('spinning');

    var wantsConfiguration = MANAGEMENT_VIEWS[state.view] || !state.configuration;
    var wantsRequests = state.view === 'requests';
    var wantsUsage = state.view === 'usage';
    var wantsTraffic = state.view === 'traffic';
    var trafficURL = trafficQuery();
    var wantsProbes = state.view === 'probes';
    var wantsPools = state.view === 'pools';
    var calls = [request('/management/status'), request('/management/snapshot')];
    // The index of each optional call is tracked rather than assumed, so a view
    // that needs one of them cannot read another's answer.
    var configurationIndex = -1;
    if (wantsConfiguration) {
      configurationIndex = calls.length;
      calls.push(request('/management/configuration'));
    }
    var requestsIndex = -1;
    if (wantsRequests) {
      requestsIndex = calls.length;
      calls.push(request(requestsQuery()));
    }
    var usageIndex = -1;
    if (wantsUsage) {
      usageIndex = calls.length;
      calls.push(request('/management/usage?window=' + encodeURIComponent(state.usage.window)));
    }
    var probesIndex = -1;
    var trafficIndex = -1;
    if (wantsTraffic) {
      trafficIndex = calls.length;
      calls.push(request(trafficURL));
    }
    if (wantsProbes) {
      probesIndex = calls.length;
      calls.push(request('/management/probes?limit=100'));
    }
    var poolLeasesIndex = -1;
    if (wantsPools) {
      poolLeasesIndex = calls.length;
      calls.push(request('/management/pools/leases'));
    }

    Promise.all(calls).then(function (results) {
      var status = results[0];
      var snapshot = results[1];
      var configuration = configurationIndex === -1 ? null : results[configurationIndex];

      if (status.status === 401 || snapshot.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      // The gateway refuses data to an account that still holds the default
      // password; show the forced-change screen rather than a failure toast.
      if (status.status === 403 || snapshot.status === 403) {
        showPasswordRequired();
        return;
      }
      if (status.status === 503 || snapshot.status === 503) {
        hideBanner();
        renderUnavailable(errorMessage(status.body, '本网关未配置管理台登录。'));
        return;
      }
      if (!status.ok || !snapshot.ok) {
        refreshFailure('网关请求失败',
          errorMessage(!status.ok ? status.body : snapshot.body, '网关返回了预期之外的响应。'));
        return;
      }

      if (configuration) {
        if (configuration.status === 503) {
          // A gateway started without a write store can still be viewed.
          state.configuration = null;
          state.configurationError = errorMessage(configuration.body, '本网关未启用配置管理。');
        } else if (configuration.ok) {
          applyConfiguration(configuration.body);
        } else {
          state.configurationError = errorMessage(configuration.body, '读取配置失败。');
        }
      }

      if (requestsIndex !== -1) {
        applyRequestLog(results[requestsIndex]);
      }
      if (usageIndex !== -1) {
        applyUsage(results[usageIndex]);
      }
      if (trafficIndex !== -1 && trafficURL === trafficQuery()) {
        applyTraffic(results[trafficIndex]);
      }
      if (probesIndex !== -1) {
        applyProbes(results[probesIndex]);
      }
      if (poolLeasesIndex !== -1) {
        applyPoolLeases(results[poolLeasesIndex]);
      }

      hideBanner();
      state.failure = null;
      state.snapshot = snapshot.body || {};
      render(status.body || {}, state.snapshot);
      renderManagement();
      renderRouting();
      renderRequests();
      renderUsage();
      renderTraffic();
      renderProbes();
      renderPoolLeases();
      renderPolicy();
      renderProfiles();
    }).catch(function (err) {
      refreshFailure('无法连接网关', String(err && err.message ? err.message : err));
    }).then(function () {
      state.loading = false;
      els.refresh.classList.remove('spinning');
      resetCountdown();
      // A filter change while the previous read was pending needs its own read.
      if (state.view === 'traffic' && (!wantsTraffic || trafficURL !== trafficQuery())) { refresh(); }
    });
  }

  /* applyConfiguration installs a configuration payload, whether it arrived from
   * a read or as the tail of a write response. */
  function applyConfiguration(configuration) {
    state.configuration = configuration || null;
    state.configurationError = null;
    // A revealed client key is dropped with every configuration read, so the
    // plaintext lives in the page only between the operator asking for it and the
    // next refresh.
    state.revealedKeys = {};
  }

  function renderUnavailable(message) {
    setStatus('unknown', '不可用');
    setStat('service', '—', '管理接口已关闭', '');
    setStat('models', '—', '未知', '');
    setStat('channels', '—', '未知', '');
    setStat('breakers', '—', '未知', '');
    els.breakersBody.textContent = '';
    els.channelsBody.textContent = '';
    els.modelsCloud.textContent = '';
    els.channelsEmpty.hidden = false;
    els.breakersEmpty.hidden = false;
    els.modelsEmpty.hidden = false;
    els.breakersMeta.textContent = '';
    els.channelsMeta.textContent = '';
    els.modelsMeta.textContent = '';
    if (els.requestsMeta) {
      els.requestsMeta.textContent = '';
      els.requestsBody.textContent = '';
      els.requestsTable.hidden = true;
      els.requestsEmpty.hidden = false;
      setEmptyText(els.requestsEmpty, 'requests', message);
    }
    refreshFailure('管理接口不可用', message);
  }

  /* ===== Rendering ===== */

  function setStatus(kind, label) {
    els.status.className = 'status-pill status-' + kind;
    els.statusLabel.textContent = label;
  }

  function setStat(name, value, sub, variant) {
    var card = els.stats[name];
    if (!card) { return; }
    var valueNode = card.querySelector('[data-value]');
    var subNode = card.querySelector('[data-sub]');
    valueNode.textContent = value;
    valueNode.className = 'stat-value' + (variant ? ' is-' + variant : '');
    if (sub !== undefined) { subNode.textContent = sub; }
  }

  function render(status, snapshot) {
    var ready = status.ready === true;
    setStatus(ready ? 'ok' : 'bad', ready ? '就绪' : '未就绪');
    setStat('service', ready ? '在线' : '降级', status.service ? text(status.service) : '网关服务',
      ready ? 'ok' : 'bad');
    // Which build is running, next to how long it has been running. The status
    // carries the abbreviation it wants shown; the full revision goes in the
    // tooltip for the one matching it against the repository.
    els.version.textContent = text(status.version, '未知');
    els.version.title = status.commit ? '仓库版本 ' + status.commit : '仓库版本未知';
    els.uptime.textContent = '已运行 ' + formatDuration(status.uptime_ms);
    els.uptime.title = '进程运行时长';

    var channels = Array.isArray(snapshot.channels) ? snapshot.channels : [];
    var breakers = Array.isArray(snapshot.breakers) ? snapshot.breakers : [];
    var models = Array.isArray(snapshot.models) ? snapshot.models : [];

    state.channelNames = {};
    channels.forEach(function (channel) {
      if (channel && channel.id) { state.channelNames[channel.id] = channel.name || channel.id; }
    });

    var enabled = channels.filter(function (channel) { return channel && channel.enabled; }).length;
    var openCount = breakers.filter(isBreakerOpen).length;

    var modelCount = typeof status.model_count === 'number' ? status.model_count : models.length;
    setStat('models', String(modelCount), '来自通道 ' + models.length + ' 个', '');
    setStat('channels', String(channels.length), '已启用 ' + enabled + ' 个', '');
    setStat('breakers', String(openCount), '熔断 ' + openCount + ' / 跟踪 ' + breakers.length,
      openCount > 0 ? 'bad' : 'ok');

    renderBreakers(breakers);
    renderChannels(channels);
    renderModels(models, els.modelFilter.value);

    els.footerGenerated.textContent = '快照时间：' + formatTimestamp(snapshot.generated_at);
    els.footerLoaded.textContent = '配置加载：' + formatTimestamp(snapshot.loaded_at);
  }

  function isBreakerOpen(entry) {
    if (!entry) { return false; }
    if (entry.disabled) { return true; }
    if (!entry.blocked_until) { return false; }
    var parsed = new Date(entry.blocked_until);
    return !isNaN(parsed.getTime()) && parsed.getTime() > Date.now();
  }

  function renderChannels(channels) {
    els.channelsBody.textContent = '';
    els.channelsMeta.textContent = '已配置 ' + channels.length + ' 条线路';

    if (channels.length === 0) {
      els.channelsEmpty.hidden = false;
      els.channelsTable.hidden = true;
      return;
    }
    els.channelsTable.hidden = false;
    els.channelsEmpty.hidden = true;

    channels.forEach(function (channel) {
      var row = document.createElement('tr');

      var nameCell = document.createElement('td');
      nameCell.appendChild(element('span', 'cell-strong', text(channel.name, channel.id)));
      nameCell.appendChild(element('span', 'cell-id', '#' + text(channel.id)));
      row.appendChild(nameCell);

      cell(row, badge(channel.enabled ? '已启用' : '已禁用', channel.enabled ? 'success' : 'danger'));
      // The priority that decides which upstream answers is the upstream's own;
      // the line's own priority no longer takes part in selection.
      cell(row, String(channel.site_priority === undefined ? 0 : channel.site_priority), 'num');
      cell(row, String(channel.weight === undefined ? 0 : channel.weight), 'num');
      cell(row, tag(channelKeyModeLabel(channel.routing_strategy)));

      var proxyVariant = channel.proxy_source === 'direct' ? 'muted' : 'info';
      cell(row, badge(enumLabel('proxy_source', channel.proxy_source, 'direct'), proxyVariant));

      els.channelsBody.appendChild(row);
    });
  }

  /* renderBreakers lists the recorded circuits. A tripped circuit can be cleared
   * from here, which is the manual half of recovery: a channel cooled down for
   * another fifteen minutes returns to service as soon as an operator who has
   * fixed the upstream says so. */
  function renderBreakers(breakers) {
    els.breakersBody.textContent = '';
    els.breakersMeta.textContent = '跟踪 ' + breakers.length + ' 项';

    if (breakers.length === 0) {
      els.breakersEmpty.hidden = false;
      els.breakersTable.hidden = true;
      return;
    }
    els.breakersTable.hidden = false;
    els.breakersEmpty.hidden = true;

    breakers.forEach(function (entry) {
      var row = document.createElement('tr');
      var open = isBreakerOpen(entry);

      cell(row, badge(enumLabel('scope', entry.scope, 'channel'), open ? 'warning' : 'muted'));
      // 熔断记录按上游密钥归档，密钥只有网关持有，所以这里显示的是受影响的
      // 线路：按线路归档的记录用自己的名字，按密钥归档的记录用它覆盖的每一条。
      cell(row, breakerLineCell(entry));
      cell(row, entry.model ? tag(entry.model) : '—');
      cell(row, String(entry.consecutive_failures || 0), 'num');
      cell(row, String(entry.cooldown_level || 0), 'num');

      var stateCell = document.createElement('td');
      var label = '正常';
      var variant = 'success';
      if (entry.disabled) {
        label = '已禁用';
        variant = 'danger';
      } else if (open) {
        var remaining = relativeUntil(entry.blocked_until);
        label = remaining ? '熔断（' + remaining + '）' : '熔断';
        variant = 'danger';
      }
      stateCell.appendChild(badge(label, variant));
      row.appendChild(stateCell);

      var actionCell = document.createElement('td');
      actionCell.className = 'actions';
      if (open || entry.consecutive_failures > 0) {
        var restore = busyButton('btn btn-ghost btn-small', '恢复');
        restore.addEventListener('click', function () { resetBreaker(entry, restore); });
        actionCell.appendChild(restore);
      }
      row.appendChild(actionCell);

      els.breakersBody.appendChild(row);
    });
  }

  /* breakerLineCell names the lines a recorded circuit holds out of rotation. A
   * circuit filed under a credential covers every line presenting it, and the
   * gateway reports those lines rather than the credential it is filed under.
   *
   * A circuit can outlive the line that recorded it: a key is replaced, an
   * upstream's models are all deselected, an upstream is deleted. The gateway then
   * has no line to name, but the circuit is still listed and still counted, so the
   * cell names the upstream it belonged to instead of leaving the column blank —
   * an empty cell reads as a rendering fault rather than as the staleness it is. */
  function breakerLineCell(entry) {
    var names = [];
    if (Array.isArray(entry.lines)) { names = uniqueValues(entry.lines); }
    if (names.length === 0 && entry.channel_id) {
      names = [state.channelNames[entry.channel_id] || String(entry.channel_id)];
    }
    if (names.length === 0) {
      var siteID = number(entry.site_id);
      var owner = siteID > 0 ? (upstreamNameOf(siteID, entry.site_name) || '上游#' + siteID) : '';
      var historical = element('span', 'cell-muted',
        owner ? owner + '（历史线路）' : '未关联线路（历史记录）');
      var historyDescription = owner
        ? '这条记录对应的密钥已不再属于任何线路（可能已更换或上游已删除），所以只能标出它原来的上游；用「全部恢复」可以清除这条历史记录。'
        : '这条记录没有可关联的线路或上游；用「全部恢复」可以清除历史记录。';
      historical.title = entry.circuit_id
        ? historyDescription.replace(/用「全部恢复」可以清除.*$/, '点击「恢复」可单独清除这条历史记录。')
        : historyDescription;
      return historical;
    }
    var node = element('span', 'cell-strong', names.join('、'));
    node.title = names.join('、');
    return node;
  }

  /* upstreamNameOf names one upstream the way the operator knows it: the label the
   * gateway sent with the circuit, or the name the configuration holds for that id.
   * The configuration is read because an upstream that serves no line right now —
   * every model deselected, every key removed — is absent from the snapshot's lines
   * but still present as an upstream. */
  function upstreamNameOf(id, fallback) {
    var name = String(fallback === null || fallback === undefined ? '' : fallback).trim();
    if (name) { return name; }
    var row = rowByID('upstreams', id);
    return row ? text(row.name, '') : '';
  }

  /* resetBreaker clears the exact recorded circuit using its opaque identifier,
   * including credential-scoped and historical records, without exposing keys. */
  function resetBreaker(entry, button) {
    var target = breakerResetTarget(entry);
    if (!target) {
      showNotice('这条熔断记录没有可用的线路或上游信息，请用「全部恢复」清除。');
      return;
    }
    setSubmitting(button, true, '恢复');
    post('/management/breakers/reset', target).then(function (result) {
      setSubmitting(button, false, '恢复');
      if (result.ok) {
        showNotice('已恢复，下一个请求会重新尝试它。');
        refresh();
        return;
      }
      if (result.status === 401) { showAuth('登录状态已失效，请重新登录后继续。'); return; }
      showBanner('恢复失败', errorMessage(result.body, '网关拒绝了这次恢复。'));
    }).catch(function (err) {
      setSubmitting(button, false, '恢复');
      showBanner('无法连接网关', String(err && err.message ? err.message : err));
    });
  }

  /* breakerResetTarget renders the request that clears one recorded circuit the
   * way the gateway addresses one, or null when the browser cannot address it. */
  function breakerResetTarget(entry) {
    if (entry.circuit_id) {
      return { scope: 'circuit', circuit_id: entry.circuit_id };
    }
    if (entry.channel_id) {
      return { scope: 'channel', channel_id: entry.channel_id, model: entry.model || '' };
    }
    return null;
  }

  function resetAllBreakers() {
    setSubmitting(els.breakersResetAll, true, '全部恢复');
    post('/management/breakers/reset', { scope: 'all' }).then(function (result) {
      setSubmitting(els.breakersResetAll, false, '全部恢复');
      if (result.ok) {
        var count = result.body && typeof result.body.reset === 'number' ? result.body.reset : 0;
        showNotice(count > 0 ? '已恢复 ' + count + ' 条熔断记录。' : '没有需要恢复的熔断记录。');
        refresh();
        return;
      }
      if (result.status === 401) { showAuth('登录状态已失效，请重新登录后继续。'); return; }
      showBanner('恢复失败', errorMessage(result.body, '网关拒绝了这次恢复。'));
    }).catch(function (err) {
      setSubmitting(els.breakersResetAll, false, '全部恢复');
      showBanner('无法连接网关', String(err && err.message ? err.message : err));
    });
  }

  /* ===== 路由 =====
   *
   * 一行是一个模型，先只给结论：几个上游、几条线路、现在能不能用。点开它才是
   * 线路本身——一个上游密钥一条线路，各有自己的优先级、权重和状态。
   *
   * 线路的状态由网关算好（见下面的 lineStatus）：熔断记录是按上游密钥记的，密钥
   * 只有网关持有，所以「可用 / 冷却中 / 已熔断」这些判断不在页面上做。
   */

  /* renderRouting lays out one row per model. A model with no line at all is
   * still listed, because a route an operator disabled is worth seeing. */
  function renderRouting() {
    if (!els.routingBody) { return; }
    els.routingBody.textContent = '';
    var routes = routingRows();
    els.routingMeta.textContent = routes.length + ' 个模型';

    var empty = els.routingEmpty;
    if (state.configuration === null) {
      els.routingTable.hidden = true;
      empty.hidden = false;
      setEmptyText(empty, 'routing', state.configurationError || '尚未读取配置。');
      return;
    }
    if (routes.length === 0) {
      els.routingTable.hidden = false;
      empty.hidden = false;
      setEmptyText(empty, 'routing', '还没有可路由的模型。到「上游」页添加一个上游并选中模型。');
      return;
    }
    els.routingTable.hidden = false;
    empty.hidden = true;
    setEmptyText(empty, 'routing', '还没有可路由的模型。到「上游」页添加一个上游并选中模型。');

    var head = els.routingTable.querySelector('thead');
    if (head) { head.textContent = ''; } else {
      head = document.createElement('thead');
      els.routingTable.insertBefore(head, els.routingTable.firstChild);
    }
    var columns = ['模型', '上游', '匹配方式', '线路', '状态', ''];
    var headerRow = document.createElement('tr');
    columns.forEach(function (label) {
      var th = document.createElement('th');
      th.textContent = label;
      if (label === '线路') { th.className = 'num'; }
      if (label === '') { th.className = 'actions'; }
      headerRow.appendChild(th);
    });
    head.appendChild(headerRow);

    routes.forEach(function (entry) {
      var key = String(entry.id);
      var expanded = isExpanded('routes', key);

      var row = document.createElement('tr');
      row.className = 'row-expandable';
      row.setAttribute('data-toggle-group', 'routes');
      row.setAttribute('data-toggle-key', key);
      if (expanded) { row.classList.add('is-expanded'); }

      var nameCell = document.createElement('td');
      nameCell.className = 'toggle-cell';
      nameCell.appendChild(expandCaret(expanded, '模型 ' + entry.model));
      nameCell.appendChild(element('span', 'cell-strong mono', entry.model));
      row.appendChild(nameCell);

      cell(row, entry.upstreams.length ? entry.upstreams.join('、') : '—');
      cell(row, tag(entry.mode));
      cell(row, String(entry.lines.length), 'num');
      cell(row, lineSummary(entry.lines));

      row.appendChild(lineActionsCell(entry.lines, 'routes', key, expanded, renderRouting));
      els.routingBody.appendChild(row);

      if (expanded) {
        els.routingBody.appendChild(detailRow(columns.length, routeUpstreamTable(entry)));
      }
    });
  }

  /* routeUpstreamTable is the second level of the routing view: one row per
   * upstream that serves the model, in the order the gateway would try them. A
   * row opens into that upstream's keys, because which key answers is the
   * upstream's own business — and seeing it is how an operator tells a dead key
   * from a dead upstream. */
  function routeUpstreamTable(entry) {
    var wrapper = element('div', 'detail-body');
    wrapper.appendChild(element('p', 'detail-note',
      '共 ' + entry.groups.length + ' 个上游提供这个模型，网关先用优先级最高的上游；' +
      '优先级相同的按权重分配，选中上游后再按它的密钥模式挑密钥。展开可以看到每个上游的密钥和各条线路的冷却情况。'));

    var table = element('table', 'data-table detail-table');
    var head = document.createElement('thead');
    var headerRow = document.createElement('tr');
    ['上游', '优先级', '权重', '密钥模式', '冷却模式', '线路状态', '冷却剩余', ''].forEach(function (label) {
      var th = document.createElement('th');
      th.textContent = label;
      if (label === '优先级' || label === '权重') { th.className = 'num'; }
      if (label === '') { th.className = 'actions'; }
      headerRow.appendChild(th);
    });
    head.appendChild(headerRow);
    table.appendChild(head);

    var body = document.createElement('tbody');
    entry.groups.forEach(function (group) {
      appendRouteUpstreamRow(body, entry, group);
    });
    table.appendChild(body);
    wrapper.appendChild(table);
    return wrapper;
  }

  function appendRouteUpstreamRow(body, entry, group) {
    var rowKey = upstreamRowKey(entry.id, group.siteID);
    var expanded = isExpanded(UPSTREAM_GROUP, rowKey);
    var row = document.createElement('tr');
    row.className = 'row-expandable';
    row.setAttribute('data-toggle-group', UPSTREAM_GROUP);
    row.setAttribute('data-toggle-key', rowKey);
    if (expanded) { row.classList.add('is-expanded'); }

    var nameCell = document.createElement('td');
    nameCell.className = 'toggle-cell';
    nameCell.appendChild(expandCaret(expanded, '上游 ' + group.upstream));
    nameCell.appendChild(element('span', 'cell-strong', group.upstream));
    row.appendChild(nameCell);

    cell(row, String(group.priority), 'num');
    cell(row, formatWeight(group.weight), 'num');
    cell(row, tag(keyModeLabel(group.keyMode)));
    cell(row, tag(cdModeLabel(group.cdMode)));
    cell(row, lineSummary(group.lines));
    row.appendChild(cooldownCell(group.lines));
    row.appendChild(lineActionsCell(group.lines, UPSTREAM_GROUP, rowKey, expanded, renderRouting));
    body.appendChild(row);

    // The keys of one upstream appear inside the row that names the upstream, so
    // the three levels read as one nested structure.
    if (expanded) {
      body.appendChild(detailRow(8, lineDetailTable(group.lines, null)));
    }
  }

  /* routingRows joins each route with the lines that serve it: the upstream each
   * line belongs to, the key it presents, and the model name that upstream knows
   * the model by. The lines are also grouped by upstream, which is the second
   * level of the view: the gateway picks an upstream first and a key second. */
  function routingRows() {
    var byRoute = {};
    channelLines().forEach(function (line) {
      if (!byRoute[line.routeID]) { byRoute[line.routeID] = []; }
      byRoute[line.routeID].push(line);
    });

    return resourceRows('routes').map(function (route) {
      var lines = byRoute[String(route.id)] || [];
      return {
        id: route.id,
        model: routeModel(route),
        mode: routingMode(route),
        upstreams: uniqueValues(lines.map(function (line) { return line.upstream; })),
        lines: lines,
        groups: upstreamGroups(lines)
      };
    }).filter(function (entry) {
      return entry.model !== '';
    }).sort(function (left, right) {
      return left.model < right.model ? -1 : (left.model > right.model ? 1 : 0);
    });
  }

  /* upstreamGroups collects the lines of one model per upstream, keeping the order
   * channelLines put them in: highest upstream priority first, which is the order
   * the gateway would try them. */
  function upstreamGroups(lines) {
    var order = [];
    var bySite = {};
    lines.forEach(function (line) {
      if (!bySite[line.siteID]) {
        order.push(line.siteID);
        bySite[line.siteID] = {
          siteID: line.siteID,
          upstream: line.upstream,
          priority: line.sitePriority,
          weight: line.siteWeight,
          keyMode: line.keyMode,
          cdMode: line.cdMode,
          lines: []
        };
      }
      bySite[line.siteID].lines.push(line);
    });
    return order.map(function (siteID) { return bySite[siteID]; });
  }

  /* UPSTREAM_GROUP is the expansion group of the routing view's second level. The
   * key carries the route as well as the upstream, because one upstream can serve
   * several models and each of those rows opens on its own. */
  var UPSTREAM_GROUP = 'route-upstreams';

  function upstreamRowKey(routeID, siteID) {
    return String(routeID) + ':' + String(siteID);
  }

  /* lineIDOrder orders two lines by their id, which is the order an upstream
   * stores its keys in and therefore the order the gateway tries them. */
  function lineIDOrder(left, right) {
    var leftID = number(left);
    var rightID = number(right);
    if (leftID !== rightID) { return leftID - rightID; }
    return left < right ? -1 : (left > right ? 1 : 0);
  }

  function routeModel(route) {
    if (!route) { return ''; }
    return String(route.display_name || '').trim() || String(route.model_pattern || '').trim();
  }

  function routingMode(route) {
    if (route.route_mode === 'explicit_group') { return '分组'; }
    var pattern = String(route.model_pattern || '');
    if (String(route.display_name || '').trim()) { return '别名'; }
    if (pattern.indexOf('re:') === 0) { return '正则'; }
    if (pattern.indexOf('*') !== -1 || pattern.indexOf('?') !== -1) { return '通配'; }
    return '精确';
  }

  /* ===== 线路 =====
   *
   * 一条线路是一个上游密钥在一个模型上的一次机会。网关先选上游（优先级最高的一
   * 批，同级按权重随机），选中之后再按这个上游的密钥模式挑密钥；某条线路失败只
   * 影响它自己，同一个上游的下一个密钥接上。状态来自快照（网关算的），配置侧只
   * 负责说清楚它是哪个上游、哪个密钥，以及为什么被配置本身停用。
   */

  /* channelLines joins every configured line with what the running gateway
   * reports about it: its effective state, and the circuit that holds it. The
   * join is cached until the configuration it was built from is replaced, since
   * every row of both pages asks for a slice of it. */
  var linesCache = null;

  function channelLines() {
    if (linesCache && linesCache.configuration === state.configuration &&
      linesCache.snapshot === state.snapshot) {
      return linesCache.lines;
    }

    var live = {};
    var snapshotChannels = state.snapshot && Array.isArray(state.snapshot.channels)
      ? state.snapshot.channels : [];
    snapshotChannels.forEach(function (channel) {
      if (channel && channel.id) { live[String(channel.id)] = channel; }
    });

    var routes = indexByID(resourceRows('routes'));
    var accounts = indexByID(resourceRows('accounts'));
    var sites = indexByID(resourceRows('upstreams'));
    var tokens = indexByID(resourceRows('tokens'));

    var lines = resourceRows('channels').map(function (channel) {
      var route = routes[String(channel.route_id)] || null;
      var account = accounts[String(channel.account_id)] || null;
      var site = account ? sites[String(account.site_id)] || null : null;
      var token = channel.token_id ? tokens[String(channel.token_id)] || null : null;
      var reported = live[String(channel.id)] || null;
      return {
        id: String(channel.id),
        routeID: String(channel.route_id),
        siteID: account ? String(account.site_id) : '',
        upstream: site ? text(site.name, '#' + site.id) : '—',
        key: token ? text(token.token) : (account ? text(account.access_token) : '—'),
        keyLabel: channel.token_id ? ('令牌 #' + channel.token_id) : ('凭据 #' + channel.account_id),
        model: routeModel(route),
        sourceModel: String(channel.source_model || '').trim(),
        priority: number(channel.priority),
        sitePriority: site ? number(site.priority) : 0,
        siteWeight: site ? number(site.global_weight) : 0,
        keyMode: site ? text(site.key_mode, 'round_robin') : 'round_robin',
        cdMode: site ? text(site.key_cd_mode, 'key_cooldown') : 'key_cooldown',
        weight: number(channel.weight),
        // The configuration row says whether the line itself is on; the snapshot
        // adds whether the route, the key, the credential and the upstream are.
        enabled: reported ? reported.enabled !== false : channel.enabled !== false,
        state: reported && reported.state ? reported.state : null,
        reasons: lineDisabledReasons(channel, route, account, site, token)
      };
    }).sort(function (left, right) {
      // 与网关的选路顺序一致：先上游优先级，同一上游的密钥按线路编号排——网关也
      // 是这么挑密钥的，所以表里的先后就是请求的先后。
      if (left.sitePriority !== right.sitePriority) { return right.sitePriority - left.sitePriority; }
      if (left.upstream !== right.upstream) { return left.upstream < right.upstream ? -1 : 1; }
      if (left.siteID !== right.siteID) { return left.siteID < right.siteID ? -1 : 1; }
      return lineIDOrder(left.id, right.id);
    });

    linesCache = { configuration: state.configuration, snapshot: state.snapshot, lines: lines };
    return lines;
  }

  /* indexByID indexes rows by id, so the joins above stay linear instead of
   * scanning a table once per row. */
  function indexByID(rows) {
    var byID = {};
    rows.forEach(function (row) {
      if (row && row.id !== null && row.id !== undefined) { byID[String(row.id)] = row; }
    });
    return byID;
  }

  /* lineDisabledReasons says why the configuration holds a line out of rotation,
   * which the effective flag on its own does not say: a line is off when any of
   * the five things it depends on is. */
  function lineDisabledReasons(channel, route, account, site, token) {
    var reasons = [];
    if (route && route.enabled === false) { reasons.push('路由停用'); }
    if (channel.enabled === false) { reasons.push('线路停用'); }
    if (token && token.enabled === false) { reasons.push('密钥停用'); }
    if (account && account.status && account.status !== 'active') { reasons.push('凭据停用'); }
    if (site && site.status && site.status !== 'active') { reasons.push('上游停用'); }
    return reasons;
  }

  /* lineStatus reads a line's state for display. */
  function lineStatus(line) {
    var state = line.state || {};
    if (!line.enabled) {
      return {
        label: '已停用', variant: 'muted',
        reason: line.reasons.length ? '（' + line.reasons.join('、') + '）' : '（配置停用）'
      };
    }
    if (state.status === 'disabled') {
      return { label: '已熔断', variant: 'danger', reason: '（需手动恢复）', tripped: true };
    }
    if (state.status === 'cooling') {
      return {
        label: '冷却中', variant: 'warning', tripped: true,
        blockedUntil: state.blocked_until || '',
        model: state.model || '',
        reason: state.model ? '（模型 ' + state.model + '）' : ''
      };
    }
    return { label: '可用', variant: 'success' };
  }

  /* lineSummary is the short answer a collapsed row gives: how many lines are in
   * each state. It is the same widget on both pages, so a model and an upstream
   * report their lines the same way. */
  function lineSummary(lines) {
    if (!lines || lines.length === 0) {
      return element('span', 'cell-muted', '无线路');
    }
    var counts = { ready: 0, cooling: 0, tripped: 0, inactive: 0 };
    var soonest = '';
    lines.forEach(function (line) {
      var status = lineStatus(line);
      if (status.tripped) {
        counts[status.label === '冷却中' ? 'cooling' : 'tripped'] += 1;
      } else if (status.variant === 'success') {
        counts.ready += 1;
      } else {
        counts.inactive += 1;
      }
      if (status.blockedUntil && (!soonest || status.blockedUntil < soonest)) {
        soonest = status.blockedUntil;
      }
    });

    var wrapper = element('span', 'tag-list');
    if (counts.ready) { wrapper.appendChild(statusTag('可用 ' + counts.ready, 'success')); }
    if (counts.cooling) {
      var cooling = statusTag('冷却 ' + counts.cooling, 'warning');
      if (soonest) { cooling.title = '最早在 ' + formatTimestamp(soonest) + ' 恢复'; }
      wrapper.appendChild(cooling);
    }
    if (counts.tripped) { wrapper.appendChild(statusTag('已熔断 ' + counts.tripped, 'danger')); }
    if (counts.inactive) { wrapper.appendChild(statusTag('已停用 ' + counts.inactive, 'muted')); }
    return wrapper;
  }

  /* statusTag is a badge that reads as a count: 「可用 3」. */
  function statusTag(label, variant) {
    return element('span', 'badge badge-' + variant, label);
  }

  /* 展开的线路表前面那一列取决于从哪一页看：上游页一行本来就是一个上游，要知道
   * 每条线路服务哪个模型。路由页的密钥表更下一层，上游已经写在父行上，就不重复了。 */
  var LINE_LEADING_UPSTREAM = {
    label: '上游',
    cell: function (line) { return element('span', 'cell-strong', line.upstream); }
  };
  var LINE_LEADING_MODEL = {
    label: '模型',
    cell: function (line) { return element('span', 'cell-strong mono', line.model); }
  };

  /* lineDetailTable is the third level: the keys of one upstream, each with the
   * state of its own circuit — how many failures it has recorded, how many times
   * it has been cooled down, and how long it has left. `leading` names the column
   * that identifies a line when the table is read outside the upstream it belongs
   * to, and is null on the routing page, where the row above already says it. */
  function lineDetailTable(lines, leading) {
    var labels = (leading ? [leading.label] : []).concat(
      ['密钥', '上游模型名', '状态', '连续失败', '冷却次数', '冷却剩余', '']);
    var table = element('table', 'data-table detail-table');
    var head = document.createElement('thead');
    var headerRow = document.createElement('tr');
    labels.forEach(function (label) {
      var th = document.createElement('th');
      th.textContent = label;
      if (label === '连续失败') {
        th.className = 'num';
        th.title = '这条线路（或它所在的 key）连续失败了多少次。成功后计数清零；冷却到期恢复后计数继续累加，所以再失败一次就会重新进入冷却。';
      }
      if (label === '冷却次数') {
        th.className = 'num';
        th.title = '累计进入冷却的次数，决定这次冷却有多长：每次翻倍，到上限为止。';
      }
      if (label === '') { th.className = 'actions'; }
      headerRow.appendChild(th);
    });
    head.appendChild(headerRow);
    table.appendChild(head);

    var body = document.createElement('tbody');
    lines.forEach(function (line) { body.appendChild(lineDetailRow(line, leading)); });
    table.appendChild(body);
    if (lines.length === 0) {
      var emptyRow = document.createElement('tr');
      cell(emptyRow, element('span', 'cell-muted', '这条线路还没有建立。'), 'detail-empty');
      body.appendChild(emptyRow);
    }
    return table;
  }

  function lineDetailRow(line, leading) {
    var status = lineStatus(line);
    var row = document.createElement('tr');

    if (leading) { cell(row, leading.cell(line)); }
    cell(row, element('span', 'mono', line.key));
    cell(row, line.sourceModel ? element('span', 'mono', line.sourceModel) : element('span', 'cell-muted', '与模型名相同'));

    var statusCell = document.createElement('td');
    statusCell.appendChild(badge(status.label, status.variant));
    if (status.reason) { statusCell.appendChild(element('span', 'status-note', status.reason)); }
    row.appendChild(statusCell);

    cell(row, failureCount(line), 'num');
    cell(row, cooldownLevel(line), 'num');
    row.appendChild(cooldownCell([line]));

    var actionCell = document.createElement('td');
    actionCell.className = 'actions';
    if (leading === LINE_LEADING_MODEL) {
      var detect = busyButton('btn btn-ghost btn-small', '检测模型');
      detect.title = '使用这条线路的密钥检测该模型，停用或冷却不影响检测；结果可在「探测」页查看。';
      detect.setAttribute('data-probe-channel', line.id);
      detect.setAttribute('data-probe-label', '检测模型');
      setSubmitting(detect, Boolean(state.probes.channels[line.id]), '检测模型');
      detect.addEventListener('click', function () { return probeChannelNow(line.id, detect); });
      actionCell.appendChild(detect);
    }
    if (status.tripped) {
      var restore = busyButton('btn btn-ghost btn-small', '清除冷却');
      restore.title = '清除这条线路的熔断记录，下一个请求会重新尝试它';
      restore.addEventListener('click', function () { resetLines([line], restore); });
      actionCell.appendChild(restore);
    }
    row.appendChild(actionCell);
    return row;
  }

  /* failureCount is how many times in a row the line has failed. It is what the
   * breaker is counting towards its next cooldown, and it survives a cooldown
   * expiring: a line that fails again right after recovering is cooled again
   * immediately, which is why the number is worth showing. */
  function failureCount(line) {
    var state = line.state || {};
    if (!line.enabled || state.consecutive_failures === undefined) { return '—'; }
    return String(number(state.consecutive_failures));
  }

  /* cooldownLevel is how many times the line has been cooled down, which is also
   * how the wait grows: each level doubles the last one up to the configured
   * maximum. */
  function cooldownLevel(line) {
    var state = line.state || {};
    if (!line.enabled || state.cooldown_level === undefined) { return '—'; }
    return String(number(state.cooldown_level));
  }

  /* cooldownCell is the remaining cooldown of one line, or of the first line of a
   * group that is cooling: the soonest of them, which is the moment the upstream
   * becomes usable again. */
  function cooldownCell(lines) {
    var soonest = '';
    (lines || []).forEach(function (line) {
      var status = lineStatus(line);
      if (status.blockedUntil && (!soonest || status.blockedUntil < soonest)) {
        soonest = status.blockedUntil;
      }
    });
    var node = cell(document.createElement('tr'), '—', 'cd');
    if (soonest) {
      node.setAttribute('data-cd-until', soonest);
      node.textContent = cooldownText(soonest);
    }
    return node;
  }

  /* lineActionsCell is the trailing cell of a line list: opening and closing the
   * row, and clearing the circuits of the lines it covers when any of them is
   * held out of rotation. */
  function lineActionsCell(lines, group, key, expanded, render) {
    var td = document.createElement('td');
    td.className = 'actions';
    var tripped = (lines || []).some(function (line) { return lineStatus(line).tripped; });
    if (tripped) {
      var restore = busyButton('btn btn-ghost btn-small', '清除冷却');
      restore.title = '清除这些线路的熔断记录，下一个请求会重新尝试它们';
      restore.addEventListener('click', function (event) {
        event.stopPropagation();
        resetLines(lines, restore);
      });
      td.appendChild(restore);
    }
    var toggle = element('button', 'btn btn-ghost btn-small', expanded ? '收起' : '展开');
    toggle.type = 'button';
    toggle.setAttribute('aria-expanded', expanded ? 'true' : 'false');
    toggle.addEventListener('click', function (event) {
      event.stopPropagation();
      toggleExpanded(group, key);
      (render || renderRouting)();
    });
    td.appendChild(toggle);
    return td;
  }

  /* cooldownText is the CD a line is serving: how long until it is tried again. */
  function cooldownText(until) {
    if (!until) { return '—'; }
    var parsed = new Date(until);
    if (isNaN(parsed.getTime())) { return '—'; }
    var remaining = parsed.getTime() - Date.now();
    if (remaining <= 0) { return '已到期'; }
    return '剩 ' + formatDuration(remaining);
  }

  /* tickCooldowns re-renders every visible countdown once a second, so a cooling
   * line counts down instead of showing the value it had when the panel was
   * painted. */
  function tickCooldowns() {
    var nodes = document.querySelectorAll('[data-cd-until]');
    for (var index = 0; index < nodes.length; index++) {
      nodes[index].textContent = cooldownText(nodes[index].getAttribute('data-cd-until'));
    }
  }

  /* resetLines clears the recorded circuits reported for these lines. Shared
   * circuits are submitted once, using an opaque ID that keeps keys private. */
  function resetLines(lines, button) {
    var seen = Object.create(null);
    var targets = (lines || []).filter(function (line) {
      if (!lineStatus(line).tripped) { return false; }
      var key = line.state && line.state.circuit_id
        ? line.state.circuit_id : line.id + '\u0000' + ((line.state && line.state.model) || line.model);
      if (seen[key]) { return false; }
      seen[key] = true;
      return true;
    });
    if (targets.length === 0) { return; }
    setSubmitting(button, true, '清除冷却');
    var cleared = 0;
    var failed = null;
    // Send one request per distinct circuit, in sequence.
    var chain = Promise.resolve();
    targets.forEach(function (line) {
      chain = chain.then(function () {
        var target = line.state && line.state.circuit_id
          ? { scope: 'circuit', circuit_id: line.state.circuit_id }
          : {
            scope: 'channel',
            channel_id: line.id,
            model: (line.state && line.state.model) || line.model
          };
        return post('/management/breakers/reset', target).then(function (result) {
          if (result.ok) { cleared += 1; return; }
          if (!failed) { failed = result; }
        });
      });
    });
    return chain.then(function () {
      setSubmitting(button, false, '清除冷却');
      if (failed) {
        if (failed.status === 401) { showAuth('登录状态已失效，请重新登录后继续。'); return; }
        showBanner('清除冷却失败', errorMessage(failed.body, '网关拒绝了这次清除。'));
        if (cleared > 0) { refresh(); }
        return;
      }
      showNotice('已清除 ' + cleared + ' 项冷却记录，下一个请求会重新尝试对应线路。');
      refresh();
    }).catch(function (err) {
      setSubmitting(button, false, '清除冷却');
      showBanner('无法连接网关', String(err && err.message ? err.message : err));
    });
  }

  /* ===== 请求记录 =====
   *
   * 客户端拿到的只有状态码和错误码，上游自己返回的那句话只留在记录里，所以
   * 排查一次报错从这里开始：先看是哪条线路、上游说了什么，再判断是地址写错、
   * 密钥用尽还是被限流。 */

  /* REQUEST_LOG_PAGE_SIZE 是请求记录一页的条数。网关保留的记录可能更多，页面一次
   * 只读一页，够看清最近发生了什么，又不必把上千条一次画出来。 */
  var REQUEST_LOG_PAGE_SIZE = 20;

  function requestsQuery() {
    var parts = [
      'limit=' + REQUEST_LOG_PAGE_SIZE,
      'offset=' + (state.requests.page * REQUEST_LOG_PAGE_SIZE)
    ];
    if (state.requests.failedOnly) { parts.push('failed=1'); }
    var model = state.requests.model.trim();
    if (model !== '') { parts.push('model=' + encodeURIComponent(model)); }
    return '/management/requests?' + parts.join('&');
  }

  /* requestPages is how many pages the filtered log has, at least one so the view
   * always has a page to name. */
  function requestPages() {
    return Math.max(1, Math.ceil(state.requests.total / REQUEST_LOG_PAGE_SIZE));
  }

  /* applyRequestLog installs one answer of the request view. A gateway that keeps
   * no log answers with a reason, which is shown instead of an empty table. */
  function applyRequestLog(result) {
    if (result && result.ok && result.body) {
      state.requests.records = Array.isArray(result.body.requests) ? result.body.requests : [];
      state.requests.total = number(result.body.total);
      state.requests.retention = result.body.retention || null;
      state.requests.error = null;
      // Records age out of the log while a page is open, so the page the operator
      // is on can stop existing. Falling back to the last page keeps the view on
      // records rather than on an empty table.
      if (state.requests.total === 0) {
        state.requests.page = 0;
      } else if (state.requests.records.length === 0 && state.requests.page > 0) {
        state.requests.page = requestPages() - 1;
        refresh();
      }
      return;
    }
    state.requests.records = [];
    state.requests.total = 0;
    state.requests.retention = null;
    state.requests.error = result ? errorMessage(result.body, '读取请求记录失败。') : '读取请求记录失败。';
  }

  function renderRequests() {
    if (!els.requestsBody) { return; }
    els.requestsBody.textContent = '';

    var records = state.requests.records;
    var total = state.requests.total;
    var pages = requestPages();
    els.requestsMeta.textContent = total === 0
      ? '暂无记录'
      : '共 ' + total + ' 条 · 第 ' + (state.requests.page + 1) + ' / ' + pages + ' 页';
    els.requestsRetention.textContent = retentionText(state.requests.retention);
    els.requestsFailed.classList.toggle('is-active', state.requests.failedOnly);
    els.requestsFailed.setAttribute('aria-pressed', state.requests.failedOnly ? 'true' : 'false');
    renderRequestPager(total, pages);

    if (state.requests.error) {
      els.requestsTable.hidden = true;
      els.requestsEmpty.hidden = false;
      setEmptyText(els.requestsEmpty, 'requests', state.requests.error);
      return;
    }
    if (records.length === 0) {
      els.requestsTable.hidden = true;
      els.requestsEmpty.hidden = false;
      setEmptyText(els.requestsEmpty, 'requests', emptyRequestsText());
      return;
    }
    els.requestsTable.hidden = false;
    els.requestsEmpty.hidden = true;
    setEmptyText(els.requestsEmpty, 'requests', emptyRequestsText());

    var columns = ['时间', '结果', '模型', '推理等级', '线路', '尝试', '耗时', '说明', ''];
    // 线路和尝试是排查故障时一起读的两列，各自的表头说明它记的是什么：路径只记
    // 真正发过请求的线路，尝试是发到上游的次数。
    var columnTitles = {
      '推理等级': '客户端请求明确指定的推理等级；未指定或历史记录未保存时不推断模型默认值。',
      '线路': '这条请求实际走过的线路：只有真正发过请求的线路在这里，被熔断跳过的不计入。',
      '尝试': '发到上游的次数：同一条线路重试几次就算几次，所以可能多于线路一栏里的名字个数。'
    };
    var head = els.requestsTable.querySelector('thead');
    if (head) { head.textContent = ''; } else {
      head = document.createElement('thead');
      els.requestsTable.insertBefore(head, els.requestsTable.firstChild);
    }
    var headerRow = document.createElement('tr');
    columns.forEach(function (label) {
      var th = document.createElement('th');
      th.textContent = label;
      if (label === '尝试' || label === '耗时') { th.className = 'num'; }
      if (label === '') { th.className = 'actions'; }
      if (columnTitles[label]) { th.title = columnTitles[label]; }
      headerRow.appendChild(th);
    });
    head.appendChild(headerRow);

    records.forEach(function (record) {
      var key = String(record.id);
      var expanded = isExpanded('requests', key);

      var row = document.createElement('tr');
      row.className = 'row-expandable';
      row.setAttribute('data-toggle-group', 'requests');
      row.setAttribute('data-toggle-key', key);
      if (expanded) { row.classList.add('is-expanded'); }

      var timeCell = document.createElement('td');
      timeCell.className = 'toggle-cell';
      timeCell.appendChild(expandCaret(expanded, '请求 ' + text(record.request_id)));
      var clock = element('span', 'cell-strong mono', formatClock(record.at));
      // The exact timestamp and the request id a client can quote stay reachable
      // without widening the column.
      clock.title = formatTimestamp(record.at) + ' · ' + text(record.request_id);
      timeCell.appendChild(clock);
      row.appendChild(timeCell);

      cell(row, requestResultCell(record));
      cell(row, record.model ? element('span', 'mono', record.model) : element('span', 'cell-muted', '—'));
      cell(row, requestReasoningCell(record));
      cell(row, requestLineSummary(record.attempts));
      cell(row, String(record.attempts ? record.attempts.length : 0), 'num');
      cell(row, formatMilliseconds(record.duration_ms), 'num');
      cell(row, requestNote(record));

      row.appendChild(expandActionCell('requests', key, expanded, renderRequests));
      els.requestsBody.appendChild(row);

      if (expanded) {
        els.requestsBody.appendChild(detailRow(columns.length, requestDetail(record)));
      }
    });
  }

  /* retentionText says how far back the log reaches, which is the difference
   * between "nothing failed" and "the evidence has already been dropped". */
  function retentionText(retention) {
    if (!retention) { return ''; }
    if (retention.enabled === false) {
      return '请求记录已关闭（设置 → 运行策略）';
    }
    return '保留最近 ' + number(retention.keep) + ' 条';
  }

  function emptyRequestsText() {
    if (state.requests.failedOnly) { return '没有失败的请求。'; }
    return '还没有请求记录。经过网关的每个请求都会记在这里。';
  }

  /* ===== 用量统计 =====
   *
   * 用量页只读按天、按渠道累加的汇总。数字是上游在响应里自报的，网关不估算，所以「请求数」
   * 与「已计量」的差就是上游没回 usage 的请求——那是未知，不是零。
   */

  function trafficQuery() {
    var query = '/management/traffic?period=' + encodeURIComponent(state.traffic.period) + '&count=14';
    if (state.traffic.date) { query += '&date=' + encodeURIComponent(state.traffic.date); }
    return query;
  }

  function applyTraffic(result) {
    state.traffic.summary = result && result.ok ? result.body : null;
    state.traffic.error = state.traffic.summary ? null : errorMessage(result && result.body, '读取流量统计失败。');
  }

  function formatBytes(value) {
    var bytes = Number(value);
    if (!isFinite(bytes) || bytes < 0) { return '—'; }
    if (bytes < 1024) { return bytes.toLocaleString('zh-CN') + ' B'; }
    var units = ['KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
    var index = -1;
    do { bytes /= 1024; index++; } while (bytes >= 1024 && index < units.length - 1);
    return bytes.toLocaleString('zh-CN', { maximumFractionDigits: 2 }) + ' ' + units[index];
  }

  function trafficPeriodLabel(bucket, period) {
    var since = bucket.since.slice(0, 10);
    if (period === 'day') { return since; }
    // Operate on calendar dates, independent of the browser's own timezone.
    var last = new Date(bucket.until.slice(0, 10) + 'T00:00:00Z');
    last.setUTCDate(last.getUTCDate() - 1);
    return since + ' ~ ' + last.toISOString().slice(0, 10);
  }

  function renderTraffic() {
    if (!els.trafficBody) { return; }
    var summary = state.traffic.summary;
    els.trafficBody.textContent = '';
    els.trafficTable.hidden = !summary;
    els.trafficEmpty.hidden = !!summary;
    els.trafficStats.forEach(function (node) {
      var value = summary ? summary.current[node.getAttribute('data-traffic-stat')] : null;
      node.textContent = summary ? formatBytes(value) : '—';
      node.title = summary ? formatCount(value) + ' 字节' : '';
    });
    if (!summary) {
      els.trafficMeta.textContent = state.traffic.error || '正在读取';
      els.trafficCoverage.textContent = '';
      els.trafficEmpty.querySelector('[data-empty-text]').textContent = state.traffic.error || '正在读取流量统计。';
      return;
    }
    els.trafficMeta.textContent = trafficPeriodLabel(summary.current, summary.period) + ' · ' + summary.timezone;
    els.trafficCoverage.textContent = '自 ' + formatTimestamp(summary.started_at) + ' 开始累计；此前流量未记录。当前周期持续更新，历史汇总长期保留，不受请求记录和 token 用量的开关或清空影响。每 5 秒落盘，正常退出时保存，异常终止可能丢失尚未落盘的数据。';
    var fields = ['client_inbound_bytes', 'client_outbound_bytes', 'upstream_inbound_bytes',
      'upstream_outbound_bytes', 'inbound_bytes', 'outbound_bytes', 'total_bytes'];
    (summary.history || []).forEach(function (bucket) {
      var row = document.createElement('tr');
      cell(row, trafficPeriodLabel(bucket, summary.period), 'mono');
      fields.forEach(function (field) {
        var label = element('span', '', formatBytes(bucket[field]));
        label.title = formatCount(bucket[field]) + ' 字节';
        cell(row, label, 'num');
      });
      els.trafficBody.appendChild(row);
    });
  }

  function applyUsage(result) {
    if (result && result.ok && result.body) {
      state.usage.summary = result.body;
      state.usage.error = null;
      return;
    }
    state.usage.summary = null;
    state.usage.error = result ? errorMessage(result.body, '读取用量统计失败。') : '读取用量统计失败。';
  }

  function formatCount(value) {
    var count = number(value);
    if (!isFinite(count)) { return '—'; }
    return count.toLocaleString('zh-CN');
  }

  /* Token totals use decimal units and one fractional digit to stay readable. */
  function formatTokens(value) {
    var count = number(value);
    if (!isFinite(count)) { return '—'; }
    if (Math.abs(count) < 1000) { return formatCount(count); }
    var units = ['K', 'M', 'B'];
    var index = -1;
    do { count /= 1000; index++; } while (Math.abs(count) >= 1000 && index < units.length - 1);
    // Promote values that round up to the next unit, such as 999,950 -> 1.0M.
    if (Math.abs(Number(count.toFixed(1))) >= 1000 && index < units.length - 1) {
      count /= 1000;
      index++;
    }
    return count.toFixed(1) + units[index];
  }

  function usageRetentionText(summary) {
    if (!summary) { return ''; }
    var retention = summary.retention || {};
    var parts = ['按天、按渠道累计 · 长期保留'];
    if (retention.enabled === false) {
      parts.unshift('统计已关闭，已有汇总仍可查看和清空');
    }
    if (retention.days) {
      parts.push(formatCount(retention.days) + ' 天 · ' + formatCount(retention.rows) + ' 项渠道日汇总');
    }
    if (retention.count) {
      parts.push('累计 ' + formatCount(retention.count) + ' 个请求');
    }
    if (retention.oldest) {
      parts.push('最早 ' + formatTimestamp(retention.oldest));
    }
    return parts.join(' · ');
  }

  function usageStat(name) {
    var card = els.usageStats[name];
    if (!card) { return null; }
    return {
      value: card.querySelector('[data-value]'),
      sub: card.querySelector('[data-sub]')
    };
  }

  function setUsageStat(name, value, sub) {
    var nodes = usageStat(name);
    if (!nodes) { return; }
    nodes.value.textContent = value;
    if (sub !== undefined) { nodes.sub.textContent = sub; }
  }

  function usageChannelLabel(entry) {
    var label = element('span', '');
    label.appendChild(entry.name && entry.name !== 'unknown'
      ? element('span', 'mono', String(entry.name))
      : element('span', 'cell-muted', '未知'));
    if (entry.id) { label.appendChild(element('span', 'cell-sub mono', String(entry.id))); }
    return label;
  }

  /* All tables display the same counters; daily channel rows add their date. */
  function usageGroupRows(name, breakdown) {
    var body = els.usageTables[name];
    if (!body) { return; }
    body.textContent = '';
    var rows = Array.isArray(breakdown) ? breakdown : [];
    if (rows.length === 0) {
      var empty = document.createElement('tr');
      var cellNode = element('td', 'cell-muted', '没有数据');
      cellNode.colSpan = name === 'daily-channels' ? 6 : 5;
      empty.appendChild(cellNode);
      body.appendChild(empty);
      return;
    }
    rows.forEach(function (entry) {
      var row = document.createElement('tr');
      if (name === 'daily' || name === 'daily-channels') {
        // A server calendar date must not pass through the browser timezone.
        cell(row, String(entry.day || '—'), 'mono');
      }
      if (name !== 'daily') { cell(row, usageChannelLabel(entry)); }
      cell(row, formatCount(entry.requests), 'num');
      cell(row, formatTokens(entry.prompt_tokens), 'num');
      cell(row, formatTokens(entry.completion_tokens), 'num');
      cell(row, formatTokens(entry.total_tokens), 'num');
      body.appendChild(row);
    });
  }

  function setUsageEmptyText(message) {
    if (!els.usageEmpty) { return; }
    var paragraph = els.usageEmpty.querySelector('[data-empty-text]');
    if (paragraph) { paragraph.textContent = message; }
  }

  function renderUsage() {
    if (!els.usageWindow) { return; }
    if (els.usageWindow.value !== state.usage.window) {
      els.usageWindow.value = state.usage.window;
    }
    var summary = state.usage.summary;
    var tables = document.querySelector('[data-view-panel="usage"] .usage-groups');

    if (!summary) {
      els.usageMeta.textContent = state.usage.error || '暂无数据';
      setUsageStat('requests', '—', '成功 / 失败');
      setUsageStat('prompt', '—', 'prompt');
      setUsageStat('completion', '—', 'completion');
      setUsageStat('total', '—', '输入 + 输出');
      els.usageRetention.textContent = state.usage.error ? '' : usageRetentionText(null);
      ['daily', 'channels', 'daily-channels'].forEach(function (name) { usageGroupRows(name, []); });
      if (tables) { tables.hidden = true; }
      els.usageEmpty.hidden = false;
      setUsageEmptyText(state.usage.error || '还没有用量数据。');
      return;
    }

    var requests = number(summary.requests);
    var measured = number(summary.reported);
    els.usageMeta.textContent = '共 ' + formatCount(requests) + ' 个请求 · 已计量 ' + formatCount(measured) + ' 个';
    if (summary.timezone) { els.usageMeta.textContent += ' · ' + summary.timezone; }
    els.usageRetention.textContent = usageRetentionText(summary);
    setUsageStat('requests', formatCount(requests),
      '成功 ' + formatCount(summary.succeeded) + ' / 失败 ' + formatCount(summary.failed));
    setUsageStat('prompt', formatTokens(summary.prompt_tokens), 'prompt');
    setUsageStat('completion', formatTokens(summary.completion_tokens), 'completion');
    setUsageStat('total', formatTokens(summary.total_tokens), '输入 + 输出');

    var hasRecords = requests > 0;
    if (tables) { tables.hidden = !hasRecords; }
    els.usageEmpty.hidden = hasRecords;
    if (!hasRecords) {
      setUsageEmptyText(summary.retention && summary.retention.enabled === false
        ? '统计已关闭，这个时间范围没有已有汇总。可在「设置 → 运行策略」中开启用量统计。'
        : '这个时间范围还没有用量汇总。用量会按天、按渠道累计。');
      ['daily', 'channels', 'daily-channels'].forEach(function (name) { usageGroupRows(name, []); });
      return;
    }
    var daily = Array.isArray(summary.daily) ? summary.daily : [];
    var dailyChannels = [];
    daily.forEach(function (day) {
      (Array.isArray(day.channels) ? day.channels : []).forEach(function (channel) {
        var entry = Object.assign({}, channel, { day: day.day });
        dailyChannels.push(entry);
      });
    });
    usageGroupRows('daily', daily);
    usageGroupRows('channels', summary.channels);
    usageGroupRows('daily-channels', dailyChannels);
  }

  /* ===== 账号探测 =====
   *
   * 探测记录回答「这个账号还能用吗」：网关用线路自己的密钥问一道随机多位数四则运算题，
   * 按上游的回答分类——回不上来是线路不通，回了但算错是账号在计费却不在干活。三类触发
   * 时机由网关自己安排（启动、空闲、冷却恢复），也可以在这里手动触发一次全量或单条线路
   * 的探测。探测只记录事实，不改熔断状态。
   */

  var PROBE_KIND_LABELS = {
    startup: '启动',
    idle: '空闲',
    recovery: '冷却恢复',
    manual: '手动'
  };

  var PROBE_REASON_LABELS = {
    ok: '正常',
    canceled: '已取消',
    unreachable: '无法连接',
    invalid_proxy: '代理不可用',
    auth_rejected: '鉴权失败',
    rate_limited: '被限流',
    upstream_error: '上游错误',
    bad_status: '状态异常',
    wrong_answer: '答案不正确'
  };

  var PROBE_REASON_VARIANTS = {
    ok: 'success',
    canceled: 'muted',
    rate_limited: 'warning',
    bad_status: 'warning',
    wrong_answer: 'warning',
    auth_rejected: 'danger',
    unreachable: 'danger',
    invalid_proxy: 'danger',
    upstream_error: 'danger'
  };

  function applyProbes(result) {
    if (result && result.ok && result.body) {
      state.probes.targets = Array.isArray(result.body.targets) ? result.body.targets : [];
      state.probes.runs = Array.isArray(result.body.probes) ? result.body.probes : [];
      state.probes.total = number(result.body.total);
      state.probes.retention = result.body.retention || null;
      state.probes.policy = result.body.policy || null;
      state.probes.error = null;
      return;
    }
    state.probes.targets = [];
    state.probes.runs = [];
    state.probes.total = 0;
    state.probes.retention = null;
    state.probes.policy = null;
    state.probes.error = result ? errorMessage(result.body, '读取探测记录失败。') : '读取探测记录失败。';
  }

  function probeBadge(run) {
    var ok = Boolean(run && run.ok);
    var label = ok ? '正常' : (PROBE_REASON_LABELS[run && run.reason] || '异常');
    return badge(label, ok ? 'success' : (PROBE_REASON_VARIANTS[run && run.reason] || 'danger'));
  }

  /* probeScheduleText says how the gateway schedules its own checks, so the
   * records below can be read as "the automatic ones did fire" rather than as
   * "nothing happened". */
  function probeScheduleText(policy) {
    if (!policy) { return ''; }
    if (policy.enabled === false || (!policy.startup && number(policy.idle_seconds) <= 0)) {
      return '自动探测已关闭 · 手动探测可用';
    }
    var parts = [];
    parts.push(policy.startup ? '启动后核对全部线路' : '启动探测已关闭');
    var idle = number(policy.idle_seconds);
    parts.push(idle > 0 ? '空闲 ' + formatIdle(idle) + ' 后核对' : '空闲探测已关闭');
    parts.push(policy.startup || idle > 0 ? '冷却恢复后核对' : '冷却恢复探测已关闭');
    parts.push('并发 ' + number(policy.concurrency));
    return parts.join(' · ');
  }

  function formatIdle(seconds) {
    if (seconds >= 3600) {
      var hours = seconds / 3600;
      return (hours === Math.floor(hours) ? hours : hours.toFixed(1)) + ' 小时';
    }
    if (seconds >= 60) { return Math.round(seconds / 60) + ' 分钟'; }
    return seconds + ' 秒';
  }

  function setProbesEmptyText(message) {
    if (!els.probesEmpty) { return; }
    var paragraph = els.probesEmpty.querySelector('[data-empty-text]');
    if (paragraph) { paragraph.textContent = message; }
  }

  /* renderProbeTargets lays out the lines a probe could ask right now. The list is
   * the live configuration, not the history: a line appears before it is ever
   * probed, with its last answer beside it once there is one. The model shown is the
   * one the probe would send, which is what makes "this line can be checked" a
   * concrete claim rather than a list of names. */
  function renderProbeTargets() {
    if (!els.probesTargetsBody) { return; }
    var targets = state.probes.targets || [];
    els.probesTargetsBody.textContent = '';
    if (els.probesTargetsMeta) {
      els.probesTargetsMeta.textContent = targets.length === 0
        ? '暂无可探测线路'
        : '共 ' + targets.length + ' 条可探测线路';
    }
    if (targets.length === 0) {
      if (els.probesTargetsTable) { els.probesTargetsTable.hidden = true; }
      if (els.probesTargetsEmpty) { els.probesTargetsEmpty.hidden = false; }
      return;
    }
    if (els.probesTargetsTable) { els.probesTargetsTable.hidden = false; }
    if (els.probesTargetsEmpty) { els.probesTargetsEmpty.hidden = true; }

    targets.forEach(function (target) {
      var row = document.createElement('tr');

      var nameCell = document.createElement('td');
      nameCell.appendChild(element('span', 'cell-strong', text(target.channel_name, '#' + target.channel_id)));
      // 同一个上游的几个密钥是几条不同的线路，名字一样，只有密钥标签分得开。
      nameCell.appendChild(element('span', 'cell-muted', lineKeyLabel(target.channel_id)));
      if (target.held) {
        var held = badge('冷却中', 'warning');
        held.title = '这条线路正在冷却或已被停用：自动探测不会按空闲去问它，手动探测仍然可以。';
        nameCell.appendChild(document.createTextNode(' '));
        nameCell.appendChild(held);
      }
      row.appendChild(nameCell);

      cell(row, element('span', 'mono', text(target.model, '—')));

      var last = target.last || null;
      cell(row, last ? probeBadge(last) : element('span', 'cell-muted', '还没有探测'));
      // 0 是「上游没有回答」，不是没有记录：没有探测过的那一格才是「—」。
      cell(row, last ? String(number(last.status)) : '—', 'num');
      cell(row, last ? formatMilliseconds(number(last.latency_ms)) : '—', 'num');
      var when = element('span', 'cell-muted', last ? formatClock(last.at) : '—');
      if (last) { when.title = formatTimestamp(last.at); }
      cell(row, when);

      var actions = document.createElement('td');
      actions.className = 'actions';
      var button = busyButton('btn btn-ghost btn-small', '再探测');
      button.type = 'button';
      button.setAttribute('data-probe-channel', target.channel_id || '');
      setSubmitting(button, Boolean(state.probes.channels[target.channel_id]), '再探测');
      if (!target.channel_id) { button.disabled = true; }
      actions.appendChild(button);
      row.appendChild(actions);

      els.probesTargetsBody.appendChild(row);
    });
  }

  function renderProbes() {
    if (!els.probesBody) { return; }
    var runs = state.probes.runs;
    els.probesMeta.textContent = state.probes.total === 0
      ? '暂无记录'
      : '共 ' + formatCount(state.probes.total) + ' 条';
    els.probesSchedule.textContent = probeScheduleText(state.probes.policy);
    els.probesRetention.textContent = state.probes.retention
      ? '保留最近 ' + formatCount(state.probes.retention.keep) + ' 条'
      : '';
    renderProbeTargets();

    els.probesBody.textContent = '';
    if (state.probes.error) {
      if (els.probesTable) { els.probesTable.hidden = true; }
      els.probesEmpty.hidden = false;
      setProbesEmptyText(state.probes.error);
      return;
    }
    if (runs.length === 0) {
      if (els.probesTable) { els.probesTable.hidden = true; }
      els.probesEmpty.hidden = false;
      setProbesEmptyText('还没有探测记录。可在设置中开启自动探测，也可以点「探测全部线路」立刻检查。');
      return;
    }
    if (els.probesTable) { els.probesTable.hidden = false; }
    els.probesEmpty.hidden = true;

    runs.forEach(function (run) {
      var key = String(run.at) + '|' + run.channel_id + '|' + run.kind;
      var expanded = isExpanded('probes', key);
      var row = document.createElement('tr');
      row.className = 'row-expandable' + (expanded ? ' is-expanded' : '');
      row.setAttribute('data-toggle-group', 'probes');
      row.setAttribute('data-toggle-key', key);

      var timeCell = element('td', 'mono toggle-cell');
      timeCell.appendChild(expandCaret(expanded, run.model));
      timeCell.appendChild(document.createTextNode(formatClock(run.at)));
      timeCell.title = formatTimestamp(run.at);
      row.appendChild(timeCell);

      cell(row, PROBE_KIND_LABELS[run.kind] || text(run.kind));
      cell(row, run.channel_name ? text(run.channel_name) : element('span', 'cell-muted', '—'));
      cell(row, run.model ? element('span', 'mono', run.model) : element('span', 'cell-muted', '—'));
      cell(row, probeBadge(run));
      cell(row, run.status ? String(run.status) : '—', 'num');
      cell(row, formatMilliseconds(run.latency_ms), 'num');
      var detail = element('span', 'cell-muted request-note', text(run.detail, '—'));
      if (run.detail) { detail.title = run.detail; }
      cell(row, detail);

      var actions = expandActionCell('probes', key, expanded, renderProbes);
      var button = busyButton('btn btn-ghost btn-small', '再探测');
      button.type = 'button';
      button.setAttribute('data-probe-channel', run.channel_id || '');
      setSubmitting(button, Boolean(state.probes.channels[run.channel_id]), '再探测');
      if (!run.channel_id) { button.disabled = true; }
      actions.appendChild(button);
      row.appendChild(actions);

      els.probesBody.appendChild(row);
      if (expanded) {
        els.probesBody.appendChild(detailRow(9, probeDetail(run)));
      }
    });
  }

  function probeDiagnosticSections(diagnostics, detail) {
    var sections = [];
    if (detail || (diagnostics && diagnostics.error)) {
      sections.push(['完整错误信息', detail || diagnostics.error]);
    }
    if (detail && diagnostics && diagnostics.error && detail !== diagnostics.error) {
      sections.push(['底层错误信息', diagnostics.error]);
    }
    if (!diagnostics) {
      sections.push(['原始数据', '这条历史记录未保存原始请求和响应；重新探测后可查看完整数据。']);
      return sections;
    }
    sections.push(['接口协议', diagnostics.api || '—']);
    sections.push(['客户端指纹', diagnostics.client_profile || '未指定']);
    sections.push(['探测题目', diagnostics.question || '']);
    sections.push(['参考答案（不影响线路状态）', diagnostics.expected_answer || '']);
    sections.push(['提取的助手答案', diagnostics.answer_found ? diagnostics.answer : '未提取到完整助手答案']);
    var sent = diagnostics.request;
    if (sent) {
      sections.push(['请求', sent.method + ' ' + sent.url + '\nHost: ' + sent.host + '\nContent-Length: ' + sent.content_length]);
      sections.push(['请求头（鉴权信息已脱敏）', JSON.stringify(sent.headers || {}, null, 2)]);
      sections.push(['请求体（原文）', sent.body]);
    } else {
      sections.push(['请求', '请求尚未构建完成，详见错误信息。']);
    }
    var received = diagnostics.response;
    if (received) {
      sections.push(['响应状态', (received.protocol || 'HTTP') + ' ' + received.status + ' · 已接收 ' + received.body_bytes + ' 字节']);
      sections.push(['响应头（鉴权信息已脱敏）', JSON.stringify(received.headers || {}, null, 2)]);
      if (received.trailers && Object.keys(received.trailers).length) {
        sections.push(['响应尾部头', JSON.stringify(received.trailers, null, 2)]);
      }
      if (received.read_error) { sections.push(['响应读取错误', received.read_error]); }
      if (received.body_truncated) { sections.push(['响应完整性', '已达到配置的读取上限；以下保留全部已接收数据，响应未完整读取。']); }
      sections.push(['响应体（原文）', received.body]);
      if (received.body_base64) { sections.push(['响应原始字节（Base64）', received.body_base64]); }
    } else {
      sections.push(['响应', '未收到上游响应。']);
    }
    return sections;
  }

  function probeDiagnosticsDetail(diagnostics, detail) {
    var wrapper = element('div', 'probe-diagnostics');
    probeDiagnosticSections(diagnostics, detail).forEach(function (section) {
      var block = element('div', 'probe-diagnostic-block');
      block.appendChild(element('span', 'cell-strong', section[0]));
      block.appendChild(copyCellButton(section[1], '复制' + section[0]));
      block.appendChild(element('pre', 'mono probe-payload', section[1]));
      wrapper.appendChild(block);
    });
    return wrapper;
  }

  function probeDiagnosticsText(diagnostics, detail) {
    return probeDiagnosticSections(diagnostics, detail).map(function (section) {
      return section[0] + ':\n' + section[1];
    }).join('\n\n');
  }

  function probeDetail(run) {
    var wrapper = element('div', 'detail-panel');
    var facts = element('div', 'detail-facts');
    facts.appendChild(detailFact('线路', text(run.channel_name, run.channel_id)));
    facts.appendChild(detailFact('模型', text(run.model)));
    facts.appendChild(detailFact('结果', PROBE_REASON_LABELS[run.reason] || run.reason));
    var full = '时间: ' + formatTimestamp(run.at) + '\n线路: ' + text(run.channel_name, run.channel_id) +
      '\n模型: ' + text(run.model) + '\n结果: ' + (PROBE_REASON_LABELS[run.reason] || run.reason) +
      '\n触发: ' + (PROBE_KIND_LABELS[run.kind] || run.kind) + '\n状态: ' + number(run.status) +
      '\n耗时: ' + formatMilliseconds(run.latency_ms) + '\n\n' + probeDiagnosticsText(run.diagnostics, run.detail);
    var copy = copyCellButton(full, '复制完整探测详情');
    copy.textContent = '复制详情';
    facts.appendChild(copy);
    wrapper.appendChild(facts);
    wrapper.appendChild(probeDiagnosticsDetail(run.diagnostics, run.detail));
    return wrapper;
  }

  /* Both pages share the background sweep; never promise inline upstream results. */
  function setProbeSweepSubmitting(button, submitting, idleLabel) {
    state.probes.running = submitting;
    if (els.probesRunAll) { setSubmitting(els.probesRunAll, submitting, '探测全部线路'); }
    if (els.upstreamsProbeAll) { setSubmitting(els.upstreamsProbeAll, submitting, '检测全部'); }
    if (button && button !== els.probesRunAll && button !== els.upstreamsProbeAll) {
      setSubmitting(button, submitting, idleLabel);
    }
  }

  function runProbeSweep(button, idleLabel) {
    button = button || els.probesRunAll;
    idleLabel = idleLabel || '探测全部线路';
    if (!button || state.probes.running) { return; }
    setProbeSweepSubmitting(button, true, idleLabel);
    return post('/management/probes/run', {}).then(function (result) {
      setProbeSweepSubmitting(button, false, idleLabel);
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      if (result.ok) {
        showNotice('已开始检测全部线路，结果可在「探测」页查看。');
        state.probes.lastSweep = Date.now();
        refresh();
        return;
      }
      if (result.status === 409) {
        showNotice('上一次检测还在进行中，请稍候；结果可在「探测」页查看。');
        return;
      }
      showBanner('检测失败', errorMessage(result.body, '无法开始检测。'));
    }).catch(function (err) {
      setProbeSweepSubmitting(button, false, idleLabel);
      showBanner('无法连接网关', String(err && err.message ? err.message : err));
    });
  }

  /* Keep the pending state by site, so a configuration repaint cannot re-enable it. */
  function setUpstreamProbeSubmitting(siteID, button, submitting) {
    if (submitting) { state.probes.sites[siteID] = true; }
    else { delete state.probes.sites[siteID]; }
    if (button) { setSubmitting(button, submitting, '检测'); }
    document.querySelectorAll('[data-probe-site]').forEach(function (current) {
      if (Number(current.getAttribute('data-probe-site')) === siteID) {
        setSubmitting(current, submitting, '检测');
      }
    });
  }

  function probeUpstreamNow(row, button) {
    var siteID = Number(row.id);
    if (!Number.isInteger(siteID) || siteID <= 0 || state.probes.sites[siteID]) { return; }
    setUpstreamProbeSubmitting(siteID, button, true);
    return post('/management/probes/run', { site_id: siteID }).then(function (result) {
      setUpstreamProbeSubmitting(siteID, button, false);
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      if (result.ok) {
        var probes = result.body && Array.isArray(result.body.probes) ? result.body.probes : [];
        var healthy = probes.filter(function (entry) { return entry && entry.ok; }).length;
        showNotice('检测完成：' + healthy + ' / ' + probes.length + ' 条线路正常；结果可在「探测」页查看。');
        refresh();
        return;
      }
      showBanner('检测失败', errorMessage(result.body, '无法检测这个上游。'));
    }).catch(function (err) {
      setUpstreamProbeSubmitting(siteID, button, false);
      showBanner('无法连接网关', String(err && err.message ? err.message : err));
    });
  }

  function setChannelProbeSubmitting(channelID, button, submitting) {
    if (submitting) { state.probes.channels[channelID] = true; }
    else { delete state.probes.channels[channelID]; }
    setSubmitting(button, submitting, button.getAttribute('data-probe-label') || '再探测');
    document.querySelectorAll('[data-probe-channel]').forEach(function (current) {
      if (current.getAttribute('data-probe-channel') === channelID) {
        setSubmitting(current, submitting, current.getAttribute('data-probe-label') || '再探测');
      }
    });
  }

  function probeChannelNow(channelID, button) {
    if (!channelID || button.disabled || state.probes.channels[channelID]) { return; }
    setChannelProbeSubmitting(channelID, button, true);
    return post('/management/probes/run', { channel_id: channelID }).then(function (result) {
      setChannelProbeSubmitting(channelID, button, false);
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      if (result.ok) {
        var probes = (result.body && result.body.probes) || [];
        var healthy = probes.filter(function (entry) { return entry && entry.ok; }).length;
        var subject = probes.length === 1 && probes[0] && probes[0].model
          ? '模型「' + probes[0].model + '」检测完成：' : '探测完成：';
        showNotice(subject + healthy + ' / ' + probes.length + ' 条线路正常；结果可在「探测」页查看。');
        refresh();
        return;
      }
      showBanner('探测失败', errorMessage(result.body, '无法探测这条线路。'));
    }).catch(function (err) {
      setChannelProbeSubmitting(channelID, button, false);
      showBanner('无法连接网关', String(err && err.message ? err.message : err));
    });
  }

  function clearProbeLog() {
    openConfirm({
      title: '清空探测记录',
      text: '将删除全部账号探测记录。熔断状态与请求记录不受影响，确认清空？',
      confirmLabel: '清空',
      danger: true,
      run: function () { return remove('/management/probes').then(handleClearedProbes); }
    });
  }

  function handleClearedProbes(result) {
    if (result.ok) {
      var cleared = result.body && typeof result.body.cleared === 'number' ? result.body.cleared : 0;
      showNotice(cleared > 0 ? '已清空 ' + cleared + ' 条探测记录。' : '探测记录已经是空的。');
      refresh();
      return null;
    }
    if (result.status === 401) {
      showAuth('登录状态已失效，请重新登录后继续。');
      return null;
    }
    throw new Error(errorMessage(result.body, '清空探测记录失败。'));
  }

  /* ===== 客户端指纹目录 =====
   *
   * 预设的清单、请求头、可信度与证据都由网关提供，这里只负责铺开：它回答「有
   * 哪些客户端身份可选、它们分别是依据什么写的」。选预设的动作在上游表单里。
   */

  var PROFILE_CONFIDENCE = {
    gateway: { label: '网关自身', variant: 'success' },
    passthrough: { label: '原样透传', variant: 'muted' },
    verified: { label: '已核实', variant: 'success' },
    partial: { label: '部分核实', variant: 'warning' },
    unverified: { label: '未核实', variant: 'muted' }
  };

  function profileHeaderCount(profile) {
    var staticCount = profile && profile.headers ? Object.keys(profile.headers).length : 0;
    var dynamicCount = profile && profile.dynamic ? Object.keys(profile.dynamic).length : 0;
    return staticCount + dynamicCount;
  }

  function shorten(value, limit) {
    var text = String(value === null || value === undefined ? '' : value);
    if (text.length <= limit) { return text; }
    return text.slice(0, limit - 1) + '…';
  }

  // Only the read-only profile panel follows scheduled updates. Never replace
  // the editable policy or a newer manual check with a late cache response.
  var versionRead = 0;
  var readingVersions = false;

  function refreshCachedVersions() {
    var config = state.configuration;
    if (!config || !config.policy || !config.policy['gateway.client_releases.automatic'] ||
        document.hidden || readingVersions || els.profilesCheck.disabled) { return; }
    readingVersions = true;
    var read = ++versionRead;
    return request('/management/client-profiles/versions').then(function (result) {
      if (read !== versionRead || config !== state.configuration || state.view !== 'settings' ||
          state.settingsView !== 'profiles') { return; }
      if (result.status === 401) { showAuth('登录状态已失效，请重新登录后继续。'); return; }
      if (!result.ok || !result.body || !result.body.client_versions) { return; }
      if (JSON.stringify(config.client_versions) !== JSON.stringify(result.body.client_versions)) {
        applyClientVersions(result.body);
      }
    }).catch(function () { /* Keep the last snapshot and retry on the next tick. */ })
      .finally(function () { readingVersions = false; });
  }

  function applyClientVersions(body) {
    state.configuration.client_versions = body.client_versions;
    if (Array.isArray(body.client_profiles)) {
      state.configuration.client_profiles = body.client_profiles;
    }
    renderProfiles();
  }

  function checkClientVersions() {
    var button = els.profilesCheck;
    if (button.disabled || !state.configuration) { return; }
    versionRead++;
    setSubmitting(button, true);
    return post('/management/client-profiles/versions', {}).then(function (result) {
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      if (!state.configuration) { return; }
      var versions = result.body && result.body.client_versions;
      if (!result.ok || !versions) {
        showBanner('版本检查失败', errorMessage(result.body, '无法获取客户端版本。'));
        return;
      }
      applyClientVersions(result.body);
      var ids = Object.keys(versions);
      var successes = ids.filter(function (id) { return versions[id].version && !versions[id].error; }).length;
      var message = successes + ' / ' + ids.length + ' 个客户端已有发布版本（含缓存）。';
      if (successes < ids.length) {
        showBanner('部分版本未能获取', message + '展开对应行可查看原因。');
      } else {
        showNotice(message);
      }
    }).catch(function (err) {
      showBanner('无法连接网关', String(err));
    }).finally(function () {
      setSubmitting(button, false, '检查最新版本');
    });
  }

  function profileVersionCell(release) {
    var node = element('span', 'profile-version');
    if (release.version) { node.appendChild(element('span', 'mono', release.version)); }
    if (release.error) {
      node.appendChild(badge(release.version ? '上次结果' : '查询失败', 'warning'));
    } else if (!release.version) {
      node.appendChild(element('span', 'cell-muted', '未检查'));
    }
    return node;
  }

  function profileDetail(profile, release) {
    var wrapper = element('div', 'detail-panel');
    var facts = element('div', 'detail-facts');
    facts.appendChild(detailFact('ID', profile.id || '—'));
    facts.appendChild(detailFact('静态头', String(profile.headers ? Object.keys(profile.headers).length : 0)));
    var dynamicNames = profile.dynamic ? Object.keys(profile.dynamic) : [];
    facts.appendChild(detailFact('动态头', dynamicNames.length ? dynamicNames.join(', ') : '—'));
    if (release.checked_at) { facts.appendChild(detailFact('最近检查', formatTimestamp(release.checked_at))); }
    if (release.fetched_at) { facts.appendChild(detailFact('上次成功', formatTimestamp(release.fetched_at))); }
    wrapper.appendChild(facts);
    if (release.source) {
      wrapper.appendChild(element('p', 'detail-note', '版本来源：' + release.source));
    }
    if (release.error) {
      var reasons = { unreachable: '无法连接发布源或连接超时', invalid_response: '响应过大或读取失败',
        invalid_source: '发布源地址无效', invalid_version: '未找到有效版本号' };
      wrapper.appendChild(element('p', 'detail-note', '检查失败：' + (reasons[release.error] || release.error)));
    }

    if (profile.headers && Object.keys(profile.headers).length) {
      var table = element('table', 'detail-table');
      var head = document.createElement('thead');
      var headRow = document.createElement('tr');
      ['请求头', '值'].forEach(function (label) {
        var th = document.createElement('th');
        th.textContent = label;
        headRow.appendChild(th);
      });
      head.appendChild(headRow);
      table.appendChild(head);
      var body = document.createElement('tbody');
      Object.keys(profile.headers).sort().forEach(function (name) {
        var row = document.createElement('tr');
        cell(row, element('span', 'mono', name));
        cell(row, element('span', 'mono', shorten(profile.headers[name], 120)));
        body.appendChild(row);
      });
      table.appendChild(body);
      wrapper.appendChild(table);
    }

    if (profile.note) {
      var note = element('p', 'detail-note', profile.note);
      wrapper.appendChild(note);
    }
    if (profile.evidence && profile.evidence.length) {
      var evidence = element('div', 'detail-note');
      evidence.appendChild(element('span', 'cell-muted', '证据出处：'));
      profile.evidence.forEach(function (url) {
        var line = element('div', 'mono', url);
        evidence.appendChild(line);
      });
      wrapper.appendChild(evidence);
    }
    return wrapper;
  }

  function renderProfiles() {
    if (!els.profilesBody) { return; }
    var catalog = (state.configuration && state.configuration.client_profiles) || [];
    els.profilesBody.textContent = '';
    var policy = (state.configuration && state.configuration.policy) || {};
    var automatic = policy['gateway.client_releases.automatic'];
    els.profilesMeta.textContent = catalog.length ? catalog.length + ' 个预设 · ' + (automatic ? '每日自动检查' : '手动检查') : '';
    if (catalog.length === 0) {
      els.profilesEmpty.hidden = false;
      return;
    }
    els.profilesEmpty.hidden = true;

    catalog.forEach(function (profile) {
      var key = String(profile.id || profile.name || '');
      var expanded = isExpanded('profiles', key);
      var row = document.createElement('tr');
      row.className = 'row-expandable';
      row.setAttribute('data-toggle-group', 'profiles');
      row.setAttribute('data-toggle-key', key);
      if (expanded) { row.classList.add('is-expanded'); }

      var nameCell = document.createElement('td');
      nameCell.className = 'toggle-cell';
      nameCell.appendChild(expandCaret(expanded, profile.name || key));
      nameCell.appendChild(element('span', 'cell-strong', (profile.starred ? '★ ' : '') + text(profile.name, key)));
      var id = element('span', 'cell-muted mono', ' ');
      id.textContent = ' ' + key;
      nameCell.appendChild(id);
      row.appendChild(nameCell);

      var release = (state.configuration.client_versions || {})[key] || {};
      if (profile.confidence === 'gateway') {
        var reference = policy['gateway.client_releases.reference'];
        if (reference && reference !== 'none') {
          release = (state.configuration.client_versions || {})[reference] || {};
          var referenceCell = profileVersionCell(release);
          referenceCell.appendChild(element('span', 'cell-muted', '参考 ' + reference));
          cell(row, referenceCell);
        } else {
          cell(row, element('span', 'cell-muted', '本地构建'));
        }
      } else {
        cell(row, profileVersionCell(release));
      }
      var confidence = PROFILE_CONFIDENCE[profile.confidence]
        || { label: text(profile.confidence), variant: 'muted' };
      cell(row, badge(confidence.label, confidence.variant));
      cell(row, String(profileHeaderCount(profile)), 'num');
      var summary = profile.note ? shorten(profile.note, 80) : '—';
      var summaryCell = element('span', 'cell-muted', summary);
      if (profile.note) { summaryCell.title = profile.note; }
      cell(row, summaryCell);

      row.appendChild(expandActionCell('profiles', key, expanded, renderProfiles));
      els.profilesBody.appendChild(row);

      if (expanded) {
        els.profilesBody.appendChild(detailRow(6, profileDetail(profile, release)));
      }
    });
  }

  /* ===== 代理池租约 =====
   *
   * 一行一个账号持有的出口：池子、上游、账号、出口 IP 与代理地址。换 IP 向池子
   * 申请新地址并写回分配表；释放把租约还回去，这个账号下次请求会重新申请。
   * 账号用「令牌 #id / 账号 #id」表示，界面上不出现凭证。
   */

  function applyPoolLeases(result) {
    if (result && result.ok && result.body) {
      state.poolLeases.assignments = Array.isArray(result.body.assignments) ? result.body.assignments : [];
      state.poolLeases.pools = Array.isArray(result.body.pools) ? result.body.pools : [];
      state.poolLeases.sites = result.body.sites || {};
      state.poolLeases.error = null;
      return;
    }
    state.poolLeases.assignments = [];
    state.poolLeases.pools = [];
    state.poolLeases.sites = {};
    state.poolLeases.error = result ? errorMessage(result.body, '读取租约失败。') : '读取租约失败。';
  }

  function leaseOwnerLabel(ownerKey) {
    var value = String(ownerKey || '');
    if (value.charAt(0) === 't') { return '令牌 #' + value.slice(1); }
    if (value.charAt(0) === 'a') { return '账号 #' + value.slice(1); }
    return value || '—';
  }

  function setPoolLeasesEmptyText(message) {
    if (!els.poolLeasesEmpty) { return; }
    var paragraph = els.poolLeasesEmpty.querySelector('[data-empty-text]');
    if (paragraph) { paragraph.textContent = message; }
  }

  function renderPoolLeases() {
    if (!els.poolLeasesBody) { return; }
    var assignments = state.poolLeases.assignments;
    var pools = {};
    state.poolLeases.pools.forEach(function (pool) { pools[pool.id] = pool; });
    var sites = state.poolLeases.sites || {};

    els.poolLeasesMeta.textContent = assignments.length
      ? assignments.length + ' 个租约'
      : '暂无租约';
    els.poolLeasesBody.textContent = '';

    if (state.poolLeases.error) {
      if (els.poolLeasesTable) { els.poolLeasesTable.hidden = true; }
      els.poolLeasesEmpty.hidden = false;
      setPoolLeasesEmptyText(state.poolLeases.error);
      return;
    }
    if (assignments.length === 0) {
      if (els.poolLeasesTable) { els.poolLeasesTable.hidden = true; }
      els.poolLeasesEmpty.hidden = false;
      setPoolLeasesEmptyText('还没有租约。给某个上游选一个代理池，它的账号在第一次请求时会各自申请一个。');
      return;
    }
    if (els.poolLeasesTable) { els.poolLeasesTable.hidden = false; }
    els.poolLeasesEmpty.hidden = true;

    assignments.forEach(function (assignment) {
      var row = document.createElement('tr');
      var pool = pools[assignment.pool_id];
      cell(row, element('span', 'cell-strong', pool ? text(pool.name, '#' + assignment.pool_id) : '#' + assignment.pool_id));
      cell(row, element('span', 'cell-muted', text(sites[String(assignment.site_id)], '#' + assignment.site_id)));
      cell(row, element('span', 'mono', leaseOwnerLabel(assignment.owner_key)));
      cell(row, element('span', 'mono', text(assignment.ipv6)));
      var socks = element('span', 'mono', shorten(assignment.socks_url, 42));
      socks.title = assignment.socks_url || '';
      cell(row, socks);
      cell(row, element('span', 'cell-muted', formatTimestamp(assignment.updated_at)));

      var actions = document.createElement('td');
      actions.className = 'actions';
      var buttons = element('div', 'row-actions');
      var rotate = element('button', 'btn btn-ghost btn-small', '换 IP');
      rotate.type = 'button';
      rotate.setAttribute('data-lease-rotate', assignment.pool_id + '|' + assignment.owner_key);
      buttons.appendChild(rotate);
      var release = element('button', 'btn btn-ghost btn-small btn-danger-text', '释放');
      release.type = 'button';
      release.setAttribute('data-lease-release', assignment.pool_id + '|' + assignment.owner_key);
      buttons.appendChild(release);
      actions.appendChild(buttons);
      row.appendChild(actions);
      els.poolLeasesBody.appendChild(row);
    });
  }

  /* poolLeaseAction parses the pool and account a lease button carries. */
  function poolLeaseAction(value) {
    var parts = String(value || '').split('|');
    if (parts.length !== 2) { return null; }
    return { pool_id: number(parts[0]), owner_key: parts[1] };
  }

  function rotatePoolLease(action, button) {
    setSubmitting(button, true, '换 IP');
    post('/management/pools/rotate', action).then(function (result) {
      setSubmitting(button, false, '换 IP');
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      if (result.ok) {
        var assignment = (result.body && result.body.assignment) || {};
        showNotice('已换 IP：' + (assignment.ipv6 || '') + '（' + leaseOwnerLabel(action.owner_key) + '）');
        refresh();
        return;
      }
      refreshFailure('换 IP 失败', errorMessage(result.body, '池子没有给出新地址。'));
    });
  }

  function releasePoolLease(action, button) {
    setSubmitting(button, true, '释放');
    post('/management/pools/release', action).then(function (result) {
      setSubmitting(button, false, '释放');
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      if (result.ok) {
        showNotice('已释放 ' + leaseOwnerLabel(action.owner_key) + ' 的租约。');
        refresh();
        return;
      }
      refreshFailure('释放租约失败', errorMessage(result.body, '池子没有确认释放。'));
    });
  }

  /* testPoolRow reads the pool's own status, which is what tells a wrong address
   * or a wrong token apart from an empty pool. */
  function testPoolRow(row, button) {
    setSubmitting(button, true, '测试');
    post('/management/pools/test', { pool_id: row.id }).then(function (result) {
      setSubmitting(button, false, '测试');
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      if (result.ok) {
        var body = result.body || {};
        var parts = [text(body.status, '未知')];
        if (typeof body.lease_count === 'number') { parts.push('租约 ' + body.lease_count); }
        if (body.socks_mode) { parts.push('模式 ' + body.socks_mode); }
        if (body.socks_listen) { parts.push('SOCKS5 ' + body.socks_listen); }
        showNotice('池子可用：' + parts.join(' · '));
        return;
      }
      refreshFailure('池子不可用', errorMessage(result.body, '无法读取池子状态。'));
    });
  }

  function clearUsageLog() {
    openConfirm({
      title: '清空用量统计',
      text: '将删除全部日期、全部渠道的 token 用量汇总，历史累计无法恢复。确认清空？',
      confirmLabel: '清空',
      danger: true,
      run: function () { return remove('/management/usage').then(handleClearedUsage); }
    });
  }

  function handleClearedUsage(result) {
    if (result.ok) {
      var cleared = result.body && typeof result.body.cleared === 'number' ? result.body.cleared : 0;
      showNotice(cleared > 0 ? '已清空用量汇总，涉及 ' + formatCount(cleared) + ' 个请求。' : '用量汇总已经是空的。');
      state.usage.summary = null;
      refresh();
      return null;
    }
    if (result.status === 401) {
      showAuth('登录状态已失效，请重新登录后继续。');
      return null;
    }
    throw new Error(errorMessage(result.body, '清空用量统计失败。'));
  }

  /* renderRequestPager says which page is open and how many there are, and offers
   * first, previous, next and last page. The buttons are disabled rather than
   * hidden, so the pager does not jump around as the log grows. */
  function renderRequestPager(total, pages) {
    if (!els.requestsPrev) { return; }
    var page = state.requests.page;
    els.requestsFirst.disabled = total === 0 || page <= 0;
    els.requestsPrev.disabled = total === 0 || page <= 0;
    els.requestsNext.disabled = total === 0 || page >= pages - 1;
    els.requestsLast.disabled = total === 0 || page >= pages - 1;
    els.requestsPageNote.textContent = '';
    // An empty log has no page to name, so it is counted rather than numbered.
    if (total === 0) {
      els.requestsPageNote.appendChild(document.createTextNode('共 0 条'));
      return;
    }
    els.requestsPageNote.appendChild(document.createTextNode('第 ' + (page + 1) + ' / ' + pages + ' 页'));
    els.requestsPageNote.appendChild(element('span', 'pager-total', '（共 ' + total + ' 条）'));
  }

  /* goToRequestPage moves the view to another page of the same filtered log. */
  function goToRequestPage(page) {
    var next = Math.max(0, Math.min(page, requestPages() - 1));
    if (next === state.requests.page) { return; }
    state.requests.page = next;
    refresh();
  }

  function bindRequestPager() {
    if (els.requestsFirst) {
      els.requestsFirst.addEventListener('click', function () { goToRequestPage(0); });
    }
    if (els.requestsPrev) {
      els.requestsPrev.addEventListener('click', function () { goToRequestPage(state.requests.page - 1); });
    }
    if (els.requestsNext) {
      els.requestsNext.addEventListener('click', function () { goToRequestPage(state.requests.page + 1); });
    }
    if (els.requestsLast) {
      els.requestsLast.addEventListener('click', function () { goToRequestPage(requestPages() - 1); });
    }
  }

  /* formatClock renders a record's time as a log line: the time of day is what
   * orders the requests, and the date only matters once the day has changed. */
  function formatClock(value) {
    if (!value) { return '—'; }
    var parsed = new Date(value);
    if (isNaN(parsed.getTime())) { return String(value); }
    var clock = pad(parsed.getHours()) + ':' + pad(parsed.getMinutes()) + ':' + pad(parsed.getSeconds());
    var today = new Date();
    if (parsed.toDateString() === today.toDateString()) { return clock; }
    return pad(parsed.getMonth() + 1) + '-' + pad(parsed.getDate()) + ' ' + clock;
  }

  function formatMilliseconds(ms) {
    var value = number(ms);
    if (value < 0) { return '—'; }
    if (value < 1) { return '<1 毫秒'; }
    if (value < 1000) { return value + ' 毫秒'; }
    return (value / 1000).toFixed(2) + ' 秒';
  }

  function requestStatusBadge(record) {
    var status = number(record.status);
    if (status === 0) {
      // No attempt reached an upstream, so there is no upstream status to show.
      return badge('未转发', 'muted');
    }
    var failed = record.failed || status !== 200 || String(record.error_code || '').trim() !== '';
    var variant = status >= 500 ? 'danger' : (failed ? 'warning' : 'success');
    var node = badge(String(status), variant);
    if (record.error_code) { node.title = record.error_code; }
    return node;
  }

  /* requestResultCell is the result column: the status, plus what made the request
   * when it was not a client. A probe is the gateway's own check, and reading its
   * record as a client request would mislead whoever is looking for a user's
   * failure. */
  function requestResultCell(record) {
    var node = element('span', 'result-cell');
    node.appendChild(requestStatusBadge(record));
    if (record.source === 'probe') {
      var probe = tag('探测');
      probe.title = '这是网关自己的账号探测，不是客户端请求。';
      node.appendChild(probe);
    }
    return node;
  }

  function requestReasoningEffort(record) {
    return typeof record.reasoning_effort === 'string' ? record.reasoning_effort.trim() : '';
  }

  /* Keep the requested spelling, including new levels, so the record says what
   * the caller asked for rather than guessing a model default or an alias. */
  function requestReasoningCell(record) {
    var effort = requestReasoningEffort(record);
    var node = element('span', effort ? 'mono request-reasoning' : 'cell-muted', effort || '未指定');
    node.title = effort ? '客户端请求指定的推理等级：' + effort : '请求未指定推理等级，或这条历史记录未保存；模型默认值未知。';
    return node;
  }

  /* requestLineSummary is the failover path of a request, in the order it was
   * walked: the upstream it was first sent to, then every upstream it was retried
   * on after that. Keys are deliberately not part of it — which key carried an
   * attempt is what the expanded record below is for.
   *
   * It is built from the attempts, so it is the path the request really walked: a
   * line the router skipped — cooling down, held out of rotation, or excluded for
   * this request — was never asked and is not part of it. */
  function requestLineSummary(attempts) {
    var path = [];
    (attempts || []).forEach(function (attempt) {
      var name = attemptLineName(attempt);
      // Consecutive repeats are one step: trying another key of the same upstream
      // is still the same upstream, but coming back to one is a step of its own.
      if (path.length === 0 || path[path.length - 1] !== name) { path.push(name); }
    });
    if (path.length === 0) { return element('span', 'cell-muted', '—'); }

    var node = element('span', 'line-path');
    path.forEach(function (name, index) {
      if (index > 0) { node.appendChild(element('span', 'line-arrow', '→')); }
      node.appendChild(element('span', 'cell-strong', name));
    });
    node.title = '实际请求过的上游，按先后顺序：' + path.join(' → ');
    return node;
  }

  function requestNote(record) {
    var message = String(record.error_message || '').trim();
    if (message === '') {
      // 「已转发」说的是客户端请求被送出去了；探测没有转发可言，正常就是正常。
      if (record.source === 'probe') { return element('span', 'cell-muted', '正常'); }
      return element('span', 'cell-muted', record.failed ? '—' : '已转发');
    }
    var node = element('span', 'cell-muted request-note', message);
    node.title = message;
    return node;
  }

  /* requestDetail is what an expanded request shows: the facts that identify it,
   * every attempt it made in the order it made them, and the one action an operator
   * needs from a record — copying it out whole. */
  function requestDetail(record) {
    var wrapper = element('div', 'detail-panel');
    var facts = element('div', 'detail-facts');
    facts.appendChild(detailFact('请求 ID', text(record.request_id)));
    if (record.source === 'probe') {
      // A probe carries no client key: saying "#0" would suggest one.
      facts.appendChild(detailFact('来源', '账号探测'));
    } else {
      facts.appendChild(detailFact('客户端密钥', record.key_name || ('#' + number(record.key_id))));
    }
    if (record.client_ip) { facts.appendChild(detailFact('来源', record.client_ip)); }
    facts.appendChild(detailFact('接口', text(record.path)));
    facts.appendChild(detailFact('推理等级', requestReasoningEffort(record) || '未指定'));
    if (record.stream) { facts.appendChild(detailFact('流式', '是')); }
    if (record.error_code) { facts.appendChild(detailFact('错误码', record.error_code)); }
    var copy = element('button', 'btn btn-ghost btn-small copy-button', '复制详情');
    copy.type = 'button';
    copy.title = '把这条记录整段复制到剪贴板：ID、接口、推理等级、错误、每次尝试和上游返回。';
    copy.addEventListener('click', function () { copyRequestRecord(record); });
    facts.appendChild(copy);
    wrapper.appendChild(facts);
    wrapper.appendChild(requestAttemptTable(record.attempts || []));
    (record.attempts || []).forEach(function (attempt) {
      if (attempt.diagnostics) {
        wrapper.appendChild(probeDiagnosticsDetail(attempt.diagnostics, attempt.error));
      }
    });
    return wrapper;
  }

  /* copyRequestRecord puts one record on the clipboard as text, which is what an
   * operator pastes into a report or a chat. The upstream's own words are the part
   * that matters, so they travel with it rather than being left to a screenshot. */
  function copyRequestRecord(record) {
    var lines = [];
    lines.push('请求 ID: ' + text(record.request_id));
    lines.push('时间: ' + formatTimestamp(record.at));
    lines.push('来源: ' + (record.source === 'probe' ? '账号探测' : '客户端请求'));
    if (record.source !== 'probe') {
      lines.push('客户端密钥: ' + (record.key_name || ('#' + number(record.key_id))));
    }
    lines.push('接口: ' + text(record.path) + (record.model ? ' · ' + record.model : ''));
    lines.push('推理等级: ' + (requestReasoningEffort(record) || '未指定'));
    lines.push('状态: ' + number(record.status) + ' · 耗时 ' + formatMilliseconds(record.duration_ms));
    if (record.error_code) { lines.push('错误码: ' + record.error_code); }
    if (record.error_message) { lines.push('错误: ' + record.error_message); }
    var attempts = record.attempts || [];
    if (attempts.length > 0) {
      lines.push('尝试:');
      attempts.forEach(function (attempt) {
        var status = number(attempt.status);
        var line = '  #' + number(attempt.number) + ' ' +
          attemptLineName(attempt) + ' · ' +
          text(attempt.model, '—') + ' · ' +
          (status === 0 ? '连接失败' : 'HTTP ' + status) + ' · ' +
          formatMilliseconds(attempt.duration_ms);
        lines.push(line);
        var response = String(attempt.response || '').trim();
        if (response !== '') { lines.push('    上游返回: ' + response); }
        var failure = String(attempt.error || '').trim();
        if (failure !== '') { lines.push('    错误: ' + failure); }
        if (attempt.diagnostics) { lines.push(probeDiagnosticsText(attempt.diagnostics, attempt.error)); }
      });
    }
    writeClipboard(lines.join('\n'), function (copied) {
      if (copied) {
        showNotice('已复制请求 ' + text(record.request_id) + ' 的详情。');
        return;
      }
      showBanner('无法自动复制', '浏览器不允许自动写入剪贴板，请展开记录后手动选中内容复制。');
    });
  }

  function detailFact(label, value) {
    var node = element('span', 'detail-fact');
    node.appendChild(element('span', 'detail-fact-label', label));
    node.appendChild(element('span', 'mono', value));
    return node;
  }

  /* requestAttemptTable is the record of one request's attempts. The upstream's
   * own answer is the column that matters: it is what names the cause. */
  function requestAttemptTable(attempts) {
    var table = element('table', 'data-table detail-table');
    var head = document.createElement('thead');
    var headerRow = document.createElement('tr');
    ['序号', '线路', '上游模型', '状态', '耗时', '上游返回'].forEach(function (label) {
      var th = document.createElement('th');
      th.textContent = label;
      if (label === '序号' || label === '耗时') { th.className = 'num'; }
      headerRow.appendChild(th);
    });
    head.appendChild(headerRow);
    table.appendChild(head);

    var body = document.createElement('tbody');
    attempts.forEach(function (attempt) {
      var row = document.createElement('tr');
      cell(row, '#' + number(attempt.number), 'num');

      var lineCell = document.createElement('td');
      lineCell.appendChild(attemptLine(attempt));
      row.appendChild(lineCell);

      cell(row, attempt.model ? element('span', 'mono', attempt.model) : element('span', 'cell-muted', '—'));

      var statusCell = document.createElement('td');
      var status = number(attempt.status);
      statusCell.appendChild(status === 0
        ? badge('连接失败', 'danger')
        : badge(String(status), attempt.retryable ? 'warning' : 'muted'));
      if (attempt.retryable) { statusCell.appendChild(element('span', 'status-note', '已重试')); }
      row.appendChild(statusCell);

      cell(row, formatMilliseconds(attempt.duration_ms), 'num');
      row.appendChild(attemptResponseCell(attempt));
      body.appendChild(row);
    });
    table.appendChild(body);

    if (attempts.length === 0) {
      var emptyRow = document.createElement('tr');
      cell(emptyRow, element('span', 'cell-muted', '这个请求没有发到上游：当时没有可用的线路。'), 'detail-empty');
      body.appendChild(emptyRow);
    }
    return table;
  }

  /* attemptLine names the line an attempt went out on: the upstream it belongs to
   * and the key that carried it. The failover path is the parent row's business;
   * the key is readable here, which is what this expanded record is for. */
  function attemptLine(attempt) {
    var upstream = attemptLineName(attempt);
    var key = lineKeyLabel(attempt.channel_id);
    var node = element('span', 'line-path');
    node.appendChild(element('span', 'cell-strong', upstream));
    node.appendChild(element('span', 'cell-muted', key));
    node.title = upstream + ' · ' + key;
    return node;
  }

  /* attemptLineName is the upstream an attempt went to, and never nothing: the
   * record exists to say where a failure happened, so a line whose upstream name
   * is not resolvable any more is named by its id rather than left blank. */
  function attemptLineName(attempt) {
    var name = text(attempt.channel_name, '');
    if (name !== '') { return name; }
    var id = String(attempt.channel_id === null || attempt.channel_id === undefined ? '' : attempt.channel_id);
    return id !== '' ? '#' + id : '未知线路';
  }

  /* lineKeyLabel names the key behind a line id: 「令牌 #23」 or 「凭据 #5」 while
   * the line is still configured, and the bare id when it is not. */
  function lineKeyLabel(channelID) {
    var id = String(channelID === null || channelID === undefined ? '' : channelID);
    var lines = channelLines();
    for (var index = 0; index < lines.length; index++) {
      if (lines[index].id === id) { return lines[index].keyLabel; }
    }
    return '#' + id;
  }

  /* attemptResponseCell shows what the upstream said, in full and with a copy
   * button. This text is the reason the record exists: the client never sees it,
   * and it is what an operator pastes into a report. */
  function attemptResponseCell(attempt) {
    var td = document.createElement('td');
    var response = String(attempt.response || '').trim();
    if (response !== '') {
      var node = element('span', 'mono request-response', response);
      td.appendChild(node);
      td.appendChild(copyCellButton(response, '复制上游返回'));
      if (attempt.error) {
        td.appendChild(element('p', 'cell-muted request-response', attempt.error));
        td.appendChild(copyCellButton(attempt.error, '复制错误'));
      }
      if (response.indexOf('client_not_allowed') !== -1) {
        td.appendChild(element('p', 'detail-note', '请核对上游允许的客户端和交互方式。在「设置 → 客户端指纹」查看发布版本，升级实际客户端并检查是否有请求头覆盖其版本。'));
      }
      return td;
    }
    var failure = String(attempt.error || '').trim();
    if (failure !== '') {
      var errorNode = element('span', 'cell-muted request-response', failure);
      td.appendChild(errorNode);
      td.appendChild(copyCellButton(failure, '复制错误'));
      return td;
    }
    td.appendChild(element('span', 'cell-muted', '—'));
    return td;
  }

  /* copyCellButton copies the text the cell already shows. It is the one action a
   * failure record needs: the reason travels with the operator instead of being
   * retyped from a truncated line. */
  function copyCellButton(value, label) {
    var button = element('button', 'btn btn-ghost btn-small copy-button', '复制');
    button.type = 'button';
    button.title = label;
    button.setAttribute('aria-label', label);
    button.addEventListener('click', function () {
      writeClipboard(value, function (copied) {
        if (copied) {
          showNotice('已复制。');
          return;
        }
        showBanner('无法自动复制', '浏览器不允许自动写入剪贴板，请手动选中内容复制。');
      });
    });
    return button;
  }

  /* clearRequestLog empties the log, which is how an operator puts a problem they
   * have already fixed behind them. It goes through the confirm dialog because it
   * is the one thing on this page that cannot be undone. */
  function clearRequestLog() {
    openConfirm({
      title: '清空请求记录',
      text: '将删除全部请求记录，包括每个请求的上游返回内容。确认清空？',
      confirmLabel: '清空',
      danger: true,
      run: function () { return remove('/management/requests').then(handleClearedRequests); }
    });
  }

  function handleClearedRequests(result) {
    if (result.ok) {
      var cleared = result.body && typeof result.body.cleared === 'number' ? result.body.cleared : 0;
      showNotice(cleared > 0 ? '已清空 ' + cleared + ' 条请求记录。' : '请求记录已经是空的。');
      // An emptied log has one empty page, so the view goes back to it.
      state.requests.page = 0;
      refresh();
      return null;
    }
    if (result.status === 401) {
      showAuth('登录状态已失效，请重新登录后继续。');
      return null;
    }
    throw new Error(errorMessage(result.body, '清空请求记录失败。'));
  }

  /* ===== 展开与收起 =====
   *
   * 展开状态存在 state.expanded 里，所以自动刷新重画表格时已经展开的行不会
   * 自己收回去。
   */

  function isExpanded(group, key) {
    return Boolean(state.expanded[group] && state.expanded[group][key]);
  }

  function toggleExpanded(group, key) {
    if (!state.expanded[group]) { state.expanded[group] = {}; }
    if (state.expanded[group][key]) {
      delete state.expanded[group][key];
    } else {
      state.expanded[group][key] = true;
    }
  }

  function expandCaret(expanded, label) {
    var caret = element('span', 'caret' + (expanded ? ' is-open' : ''), expanded ? '▾' : '▸');
    caret.setAttribute('aria-hidden', 'true');
    caret.title = (expanded ? '收起' : '展开') + (label ? '：' + label : '');
    return caret;
  }

  /* expandActionCell is the trailing 展开/收起 button of an expandable row. It
   * repaints through the renderer that drew the table, so a click on one table
   * never redraws another. */
  function expandActionCell(group, key, expanded, render) {
    var td = document.createElement('td');
    td.className = 'actions';
    var button = element('button', 'btn btn-ghost btn-small', expanded ? '收起' : '展开');
    button.type = 'button';
    button.setAttribute('aria-expanded', expanded ? 'true' : 'false');
    button.addEventListener('click', function (event) {
      event.stopPropagation();
      toggleExpanded(group, key);
      (render || renderRouting)();
    });
    td.appendChild(button);
    return td;
  }

  /* detailRow wraps a detail panel in the full-width row it occupies. */
  function detailRow(columns, content) {
    var row = document.createElement('tr');
    row.className = 'detail-row';
    var td = document.createElement('td');
    td.colSpan = columns;
    td.appendChild(content);
    row.appendChild(td);
    return row;
  }

  function setupRowToggles() {
    toggleGroupRow(els.routingBody, 'routes', renderRouting);
    // The routing view nests: a model opens onto its upstreams, and an upstream
    // opens onto its keys. Both live in the same body, so both are wired here.
    toggleGroupRow(els.routingBody, UPSTREAM_GROUP, renderRouting);
    toggleGroupRow(els.upstreamsBody, 'upstreams', renderManagement);
    toggleGroupRow(els.requestsBody, 'requests', renderRequests);
    toggleGroupRow(els.profilesBody, 'profiles', renderProfiles);
    toggleGroupRow(els.probesBody, 'probes', renderProbes);
  }

  /* toggleGroupRow makes a whole row a toggle for its own detail, so an operator
   * can click anywhere on it; a control inside the row keeps its own behaviour. */
  function toggleGroupRow(body, group, render) {
    if (!body) { return; }
    body.addEventListener('click', function (event) {
      var target = event.target;
      if (!target.closest || target.closest('button, input, select, a')) { return; }
      var row = target.closest('[data-toggle-group]');
      if (!row || row.getAttribute('data-toggle-group') !== group || !body.contains(row)) { return; }
      toggleExpanded(group, row.getAttribute('data-toggle-key'));
      render();
    });
  }

  function uniqueValues(values) {
    var seen = {};
    var unique = [];
    values.forEach(function (value) {
      var name = String(value === null || value === undefined ? '' : value).trim();
      if (name === '' || seen[name]) { return; }
      seen[name] = true;
      unique.push(name);
    });
    return unique;
  }

  function number(value) {
    var parsed = typeof value === 'number' ? value : parseFloat(value);
    return isFinite(parsed) ? parsed : 0;
  }

  function renderModels(models, filter) {
    els.modelsCloud.textContent = '';
    els.modelsMeta.textContent = models.length + ' 个可路由';

    var needle = (filter || '').trim().toLowerCase();
    var visible = needle
      ? models.filter(function (model) { return String(model).toLowerCase().indexOf(needle) !== -1; })
      : models;

    els.modelsEmpty.hidden = visible.length !== 0;
    // With no filter the panel is empty because nothing is configured, which is
    // a different situation from a filter that matched nothing.
    if (els.modelsEmptyText) {
      els.modelsEmptyText.textContent = needle
        ? '没有符合筛选条件的模型'
        : '没有可路由的模型';
    }
    els.modelsMeta.textContent = needle
      ? visible.length + ' / ' + models.length + ' 个可路由'
      : models.length + ' 个可路由';

    var fragment = document.createDocumentFragment();
    visible.forEach(function (model) {
      fragment.appendChild(element('span', 'chip', String(model)));
    });
    els.modelsCloud.appendChild(fragment);
  }

  /* ===== Management tables ===== */

  function renderManagement() {
    Object.keys(RESOURCES).forEach(function (resource) {
      var panel = document.querySelector('[data-management="' + resource + '"]');
      if (!panel) { return; }
      var table = panel.querySelector('[data-table]');
      var body = panel.querySelector('[data-body]');
      var emptyState = panel.querySelector('[data-empty]');
      var meta = panel.querySelector('[data-meta]');
      var head = table.querySelector('thead');
      var metadata = RESOURCES[resource];

      body.textContent = '';
      if (head) { head.textContent = ''; }

      if (state.configuration === null) {
        table.hidden = true;
        emptyState.hidden = false;
        setEmptyText(emptyState, resource, state.configurationError || '尚未读取配置。');
        meta.textContent = '';
        return;
      }

      // A resource may declare detail(row): what a row has to show when it is
      // expanded — the upstream table uses it for its lines, because one upstream
      // holds several keys and each of them is a line of its own. The panel itself
      // is built by node() only when the row is open.
      var hasDetail = typeof metadata.detail === 'function';

      var headerRow = document.createElement('tr');
      if (hasDetail) {
        var toggleHeader = document.createElement('th');
        toggleHeader.className = 'toggle-cell';
        headerRow.appendChild(toggleHeader);
      }
      metadata.columns.forEach(function (column) {
        var th = document.createElement('th');
        th.textContent = column.label;
        if (column.title) { th.title = column.title; }
        if (column.className) { th.className = column.className; }
        headerRow.appendChild(th);
      });
      var actionHeader = document.createElement('th');
      actionHeader.className = 'actions';
      actionHeader.textContent = '操作';
      headerRow.appendChild(actionHeader);
      if (!head) {
        head = document.createElement('thead');
        table.insertBefore(head, table.firstChild);
      }
      head.appendChild(headerRow);

      // A resource may declare order(left, right): its table lists the rows in that
      // order instead of the order the API returned them in. The upstream table
      // uses it to lead with the upstream the gateway would try first.
      var rows = resourceRows(resource);
      if (typeof metadata.order === 'function') { rows = rows.slice().sort(metadata.order); }
      meta.textContent = '共 ' + rows.length + ' 条';

      if (rows.length === 0) {
        table.hidden = false;
        emptyState.hidden = false;
        setEmptyText(emptyState, resource, state.emptyText[resource] || '')
        return;
      }
      table.hidden = false;
      emptyState.hidden = true;
      setEmptyText(emptyState, resource, state.emptyText[resource] || '')

      rows.forEach(function (row) {
        var key = String(row.id);
        var detail = hasDetail ? metadata.detail(row) : null;
        var expanded = Boolean(detail) && isExpanded(resource, key);

        var tr = document.createElement('tr');
        if (detail) {
          tr.className = 'row-expandable' + (expanded ? ' is-expanded' : '');
          tr.setAttribute('data-toggle-group', resource);
          tr.setAttribute('data-toggle-key', key);
        }
        if (hasDetail) {
          var toggleCell = document.createElement('td');
          toggleCell.className = 'toggle-cell';
          if (detail) {
            toggleCell.appendChild(expandCaret(expanded, metadata.describe(row)));
          }
          tr.appendChild(toggleCell);
        }
        metadata.columns.forEach(function (column) {
          cell(tr, column.cell(row), column.className);
        });
        tr.appendChild(actionCell(resource, row, metadata));
        body.appendChild(tr);

        if (expanded) {
          body.appendChild(detailRow(metadata.columns.length + (hasDetail ? 2 : 1), detail.node()));
        }
      });
    });
  }

  /* setEmptyText writes the notice line of an empty panel, so the declared text
   * comes back after an error or a transient state has been shown over it. */
  function setEmptyText(emptyState, resource, message) {
    var paragraph = emptyState.querySelector('[data-empty-text]');
    if (!paragraph) { paragraph = emptyState; }
    paragraph.textContent = message;
  }

  function actionCell(resource, row, metadata) {
    var td = document.createElement('td');
    td.className = 'actions';
    var group = element('div', 'row-actions');

    if (metadata.actions.indexOf('detect') !== -1) {
      var detect = busyButton('btn btn-ghost btn-small', '检测');
      detect.title = '检测这个上游每个模型的全部密钥线路，包含停用或冷却的线路；结果可在「探测」页查看。';
      detect.setAttribute('data-probe-site', row.id);
      setSubmitting(detect, Boolean(state.probes.sites[Number(row.id)]), '检测');
      detect.addEventListener('click', function () { probeUpstreamNow(row, detect); });
      group.appendChild(detect);
    }
    if (metadata.actions.indexOf('test') !== -1) {
      var test = element('button', 'btn btn-ghost btn-small', '测试');
      test.type = 'button';
      test.title = '读一次池子的状态，确认管理地址与令牌可用。';
      test.addEventListener('click', function () { testPoolRow(row, test); });
      group.appendChild(test);
    }
    if (metadata.actions.indexOf('probe') !== -1) {
      var probe = element('button', 'btn btn-ghost btn-small', '探测');
      probe.type = 'button';
      probe.title = '向上游确认这个模型的内部渠道和管线，结果写回这一行。';
      probe.addEventListener('click', function () { probePinRow(row, probe); });
      group.appendChild(probe);

      var validate = element('button', 'btn btn-ghost btn-small', '验证');
      validate.type = 'button';
      validate.title = '逐个内部渠道发一次小请求，看看现在哪些还能用。';
      validate.addEventListener('click', function () { validatePinRow(row, validate); });
      group.appendChild(validate);
    }
    if (metadata.actions.indexOf('duplicate') !== -1) {
      var duplicate = element('button', 'btn btn-ghost btn-small', '复制');
      duplicate.type = 'button';
      duplicate.title = '把这个上游的地址、密钥和模型复制成一条新上游，复制时给它一个新名称。';
      duplicate.addEventListener('click', function () { duplicateUpstream(row); });
      group.appendChild(duplicate);
    }
    if (metadata.actions.indexOf('edit') !== -1) {
      var edit = element('button', 'btn btn-ghost btn-small', '编辑');
      edit.type = 'button';
      edit.addEventListener('click', function () { openEditor(resource, row); });
      group.appendChild(edit);
    }
    if (metadata.actions.indexOf('reveal') !== -1) {
      var reveal = element('button', 'btn btn-ghost btn-small', '显示');
      reveal.type = 'button';
      reveal.title = '显示完整密钥；明文只在这次查看期间保留，刷新后重新隐藏。';
      reveal.addEventListener('click', function () { toggleKeyReveal(row, reveal); });
      group.appendChild(reveal);

      var copy = element('button', 'btn btn-ghost btn-small', '复制');
      copy.type = 'button';
      copy.title = '把完整密钥复制到剪贴板，用完可以点「显示」核对。';
      copy.addEventListener('click', function () { copyClientKey(row, copy); });
      group.appendChild(copy);
    }
    if (metadata.actions.indexOf('rotate') !== -1) {
      var rotate = element('button', 'btn btn-ghost btn-small', '轮换');
      rotate.type = 'button';
      rotate.addEventListener('click', function () {
        openConfirm({
          title: '轮换密钥',
          text: '将立即生成新的密钥，旧密钥随即失效。确认轮换「' + metadata.describe(row) + '」？',
          confirmLabel: '轮换',
          danger: false,
          run: function () { return rotateKey(row.id); }
        });
      });
      group.appendChild(rotate);
    }
    if (metadata.actions.indexOf('delete') !== -1) {
      var removeButton = element('button', 'btn btn-ghost btn-small btn-danger-text', '删除');
      removeButton.type = 'button';
      removeButton.addEventListener('click', function () {
        openConfirm({
          title: '删除' + metadata.noun,
          text: '确认删除' + metadata.noun + '「' + metadata.describe(row) + '」？此操作不可撤销。',
          confirmLabel: '删除',
          danger: true,
          run: function () { return deleteRow(resource, row.id); }
        });
      });
      group.appendChild(removeButton);
    }
    td.appendChild(group);
    return td;
  }

  /* ===== Editor ===== */

  /* openEditor renders a form for one resource. A null row creates, an existing
   * row edits: the same fields, but a stored secret starts empty because the
   * gateway only ever sends its mask. */
  function openEditor(resource, row) {
    var metadata = RESOURCES[resource];
    if (!metadata) { return; }
    // The upstream form is the one form the generic renderer cannot build: its
    // keys are a list that is pasted in one go, and its models are picked from
    // what the upstream actually serves.
    if (resource === 'upstreams') {
      openUpstreamEditor(row);
      return;
    }
    var fields = state.configuration && state.configuration.fields
      ? state.configuration.fields[resource] : null;
    if (!Array.isArray(fields) || fields.length === 0) {
      showBanner('无法编辑', '网关没有返回「' + metadata.title + '」的字段定义。');
      return;
    }

    state.editor = { resource: resource, id: row ? row.id : 0, fields: [] };
    els.editorTitle.textContent = (row ? '编辑' : '添加') + metadata.noun;
    els.editorNote.hidden = !metadata.editorNote;
    els.editorNote.textContent = metadata.editorNote || '';
    els.editorFields.textContent = '';
    hideFeedback(els.editorFeedback);
    setSubmitting(els.editorSubmit, false, '保存');

    fields.forEach(function (field) {
      var built = buildField(resource, field, row);
      if (!built) { return; }
      els.editorFields.appendChild(built.wrapper);
      state.editor.fields.push(built);
    });

    els.editorOverlay.hidden = false;
    var firstInput = els.editorFields.querySelector('input:not([type=hidden]), select, textarea');
    if (firstInput) { firstInput.focus(); }
  }

  /* ===== Upstream editor =====
   *
   * The upstream form keeps the same contract as the generic one — the gateway
   * says which fields exist, this file says how each is labelled and which
   * widget it gets — but two fields need more than an input:
   *
   *   keys    one key per line, so a batch copies in at once. The gateway shows
   *           stored keys masked; submitting a mask keeps the key it stands for.
   *   models  picked from what the upstream answers, each with the name that
   *           upstream knows it by. Saving them is what creates the routes.
   */
  function openUpstreamEditor(row) {
    var fields = state.configuration && state.configuration.fields
      ? state.configuration.fields.upstreams : null;
    if (!Array.isArray(fields) || fields.length === 0) {
      showBanner('无法编辑', '网关没有返回「上游」的字段定义。');
      return;
    }

    state.editor = { resource: 'upstreams', id: row ? row.id : 0, fields: [] };
    els.editorTitle.textContent = (row ? '编辑' : '添加') + '上游';
    els.editorNote.hidden = true;
    els.editorFields.textContent = '';
    hideFeedback(els.editorFeedback);
    setSubmitting(els.editorSubmit, false, '保存');

    fields.forEach(function (field) {
      // The mapping is edited per model inside the picker, not as raw JSON, and
      // the platform identifier the schema stores is not read by the gateway, so
      // neither belongs in a form an operator fills in by hand.
      if (field.name === 'model_mapping' || field.name === 'platform') { return; }
      if (field.name === 'models') {
        var picker = createModelPicker(row);
        els.editorFields.appendChild(picker.wrapper);
        state.editor.fields = state.editor.fields.concat(picker.fields);
        return;
      }
      if (field.name === 'keys') {
        var keys = createKeysField(field, row);
        els.editorFields.appendChild(keys.wrapper);
        state.editor.fields.push(keys);
        return;
      }
      var built = buildField('upstreams', field, row);
      if (!built) { return; }
      els.editorFields.appendChild(built.wrapper);
      state.editor.fields.push(built);
    });

    els.editorOverlay.hidden = false;
    var firstInput = els.editorFields.querySelector('input:not([type=hidden]), select, textarea');
    if (firstInput) { firstInput.focus(); }
  }

  /* createKeysField is the batch key input: one key per line. */
  function createKeysField(field, row) {
    var wrapper = element('div', 'field field-editor');
    wrapper.setAttribute('data-field', 'keys');
    var inputID = 'editor-field-upstreams-keys';
    var label = element('label', 'field-label', (FIELDS.upstreams.keys || {}).label || '密钥');
    label.setAttribute('for', inputID);
    wrapper.appendChild(label);

    var stored = upstreamKeyList(row);
    var area = document.createElement('textarea');
    area.id = inputID;
    area.className = 'field-input mono';
    area.rows = 4;
    area.spellcheck = false;
    area.placeholder = '每行一个密钥，可以一次粘贴多个';
    area.value = stored.join('\n');
    wrapper.appendChild(area);

    return {
      name: 'keys', kind: 'json_array', required: false, input: area, wrapper: wrapper,
      read: function () {
        var lines = area.value.split('\n').map(function (line) { return line.trim(); })
          .filter(function (line) { return line !== ''; });
        if (lines.length === 0 && stored.length === 0) {
          throw new FieldError('至少填写一个密钥');
        }
        return lines;
      }
    };
  }

  /* MODEL_VARIANTS are the colon suffixes that are a channel's own arrangement of
   * a model rather than a different model, mirroring the gateway's own list. The
   * set is closed on purpose: a colon also writes the channel group a model is
   * served from, in the shape "cn:deepseek-v4.1-flash", and there the name after
   * it is the model, so a suffix that is not listed here is not read as a variant
   * but as the model behind a group. */
  var MODEL_VARIANTS = {
    free: true, nitro: true, thinking: true, online: true,
    extended: true, floor: true, beta: true, 'self-moderated': true
  };

  /* isModelDecoration reports whether what follows a colon is a channel's own
   * arrangement of the model rather than part of its name, mirroring the
   * gateway: a known variant tag, or nothing at all. */
  function isModelDecoration(suffix) {
    return suffix === '' || Object.prototype.hasOwnProperty.call(MODEL_VARIANTS, suffix);
  }

  /* canonicalModelName is the name a model is exposed by, mirroring the
   * gateway's own rule: case, the channel path before the last "/", a known
   * variant suffix after the last ":", and a trailing "-free" are a channel's
   * own arrangement of the model rather than a different model, and the channel
   * group before the first ":" names the line a platform serves the model from
   * rather than the model, so what follows that colon is the model itself. */
  function canonicalModelName(value) {
    var name = String(value === null || value === undefined ? '' : value).trim().toLowerCase();
    var slash = name.lastIndexOf('/');
    if (slash >= 0) { name = name.slice(slash + 1); }
    var colon = name.lastIndexOf(':');
    if (colon >= 0 && isModelDecoration(name.slice(colon + 1))) { name = name.slice(0, colon); }
    var group = name.indexOf(':');
    if (group > 0 && group < name.length - 1) { name = name.slice(group + 1); }
    if (name.slice(-5) === '-free') { name = name.slice(0, -5); }
    return name;
  }

  /* createModelPicker builds the model section: fetch, filter, select, and name
   * the model the way the upstream knows it. */
  function createModelPicker(row) {
    var wrapper = element('div', 'field field-editor');
    wrapper.setAttribute('data-field', 'models');
    var heading = element('span', 'field-label', (FIELDS.upstreams.models || {}).label || '模型');
    wrapper.appendChild(heading);

    var rows = [];
    var filter = '';
    var storedMapping = parseJSON(row ? row.model_mapping : null);
    var storedModels = parseJSON(row ? row.models : null);
    if (Array.isArray(storedModels)) {
      storedModels.forEach(function (name) {
        addModel(String(name), true, mappingTarget(storedMapping, name));
      });
    }
    var toolbar = element('div', 'picker-toolbar');
    var fetchButton = busyButton('btn btn-ghost btn-small', '获取模型');
    fetchButton.addEventListener('click', function () { fetchModels(fetchButton); });
    var filterInput = document.createElement('input');
    filterInput.type = 'search';
    filterInput.className = 'field-input filter-input';
    filterInput.placeholder = '筛选模型…';
    filterInput.setAttribute('aria-label', '筛选模型');
    filterInput.addEventListener('input', function () {
      filter = filterInput.value.trim().toLowerCase();
      paint();
    });
    // 全选与反选处理的是当前筛出来的那批行：筛选就是 operator 给这批模型划的范围，
    // 按钮跟着它走，筛选时不会顺手改掉看不见的行。
    var bulk = element('div', 'picker-bulk');
    var selectAllButton = busyButton('btn btn-ghost btn-small', '全选');
    selectAllButton.addEventListener('click', function () {
      visibleRows().forEach(function (entry) { entry.checked = true; });
      paint();
    });
    var invertButton = busyButton('btn btn-ghost btn-small', '反选');
    invertButton.addEventListener('click', function () {
      visibleRows().forEach(function (entry) { entry.checked = !entry.checked; });
      paint();
    });
    bulk.appendChild(selectAllButton);
    bulk.appendChild(invertButton);
    var status = element('span', 'picker-status', '已选 ' + rows.length + ' 个');
    toolbar.appendChild(fetchButton);
    toolbar.appendChild(bulk);
    toolbar.appendChild(filterInput);
    toolbar.appendChild(status);
    wrapper.appendChild(toolbar);

    var columns = element('div', 'model-columns');
    columns.appendChild(element('span', ''));
    columns.appendChild(element('span', '', '模型名'));
    columns.appendChild(element('span', '', '上游模型名'));
    wrapper.appendChild(columns);
    var list = element('div', 'model-list');
    wrapper.appendChild(list);

    var manual = element('div', 'picker-manual');
    var manualInput = document.createElement('input');
    manualInput.type = 'text';
    manualInput.className = 'field-input';
    manualInput.placeholder = '手动添加一个模型名';
    manualInput.setAttribute('aria-label', '手动添加的模型名');
    var manualTarget = document.createElement('input');
    manualTarget.type = 'text';
    manualTarget.className = 'field-input';
    manualTarget.placeholder = '上游模型名（可选）';
    manualTarget.setAttribute('aria-label', '手动添加的上游模型名');
    var manualButton = busyButton('btn btn-ghost btn-small', '添加');
    manualButton.addEventListener('click', function () {
      var name = manualInput.value.trim();
      if (!name) { return; }
      addModel(name, true, manualTarget.value.trim());
      manualInput.value = '';
      manualTarget.value = '';
      filter = '';
      filterInput.value = '';
      paint();
    });
    [manualInput, manualTarget].forEach(function (input) {
      input.addEventListener('keydown', function (event) {
        if (event.key === 'Enter') { event.preventDefault(); manualButton.click(); }
      });
    });
    manual.appendChild(manualInput);
    manual.appendChild(manualTarget);
    manual.appendChild(manualButton);
    wrapper.appendChild(manual);

    paint();

    /* addModel files a model under the name it is exposed by, which is its
     * canonical form: the same model listed by another upstream as
     * "cline-free/deepseek-v4.1-flash:free" is one entry, a platform that serves
     * it from a channel group files it as "deepseek-v4.1-flash" rather than as
     * "cn:deepseek-v4.1-flash", and the spelling this upstream uses is carried
     * as the name to send it. */
    function addModel(name, checked, target) {
      var listed = String(name || '').trim();
      if (!listed) { return; }
      var exposed = canonicalModelName(listed);
      if (!target && exposed !== listed) { target = listed; }
      var existing = rows.filter(function (entry) { return entry.name === exposed; })[0];
      if (existing) {
        if (checked) { existing.checked = true; }
        if (target && !existing.target) { existing.target = target; }
        if (existing.spellings.indexOf(listed) < 0) { existing.spellings.push(listed); }
        return false;
      }
      var entry = {
        name: exposed, listed: target || listed, checked: checked === true, target: target || '', unlisted: false,
        // spellings are the ways the upstream writes this model — its channel
        // groups, for a platform that serves it from more than one.
        spellings: [target || listed]
      };
      rows.push(entry);
      rows.sort(function (left, right) { return left.name < right.name ? -1 : (left.name > right.name ? 1 : 0); });
      return true;
    }

    /* refreshEntry points an entry at what the upstream lists now. The spelling
     * is taken over as it is, and the name to send follows it whenever that name
     * was derived from a listing rather than typed: the entry carries none, or it
     * carries a spelling of the previously listed upstream model under another
     * channel path or variant. The exposed name may be an operator-defined alias;
     * refreshing a listing must not replace it. */
    function refreshEntry(entry, spelling) {
      var derived = !entry.target || canonicalModelName(entry.target) === canonicalModelName(entry.listed);
      var changed = entry.listed !== spelling;
      entry.listed = spelling;
      entry.unlisted = false;
      if (derived) {
        var target = spelling === entry.name ? '' : spelling;
        if (target !== entry.target) {
          entry.target = target;
          changed = true;
        }
      }
      return changed;
    }

    /* applyListing rebuilds the list from a probe. Every model the upstream lists
     * now is filed under its canonical name with the spelling the upstream uses
     * now, so a channel that renamed itself stops being asked for by its old
     * name. A model the upstream has just gained stays as it was found, which is
     * unchecked: a selection is a route, and a name that merely appeared in the
     * answer is not the operator asking for it — 全选 and 反选 are there for the
     * times a whole new listing is wanted. One the upstream no longer lists is
     * kept and marked but deselected, because a selection that is left on is a
     * route that cannot be reached. What the operator chose for a model the
     * upstream keeps listing is left alone.
     *
     * Every spelling of one model is remembered, so a model a platform serves
     * from two channel groups says so in its row: one entry carries one name to
     * send, and the group it does not carry is a choice the operator has to be
     * able to see.
     *
     * Returns what changed, for the message the probe reports itself with. */
    function applyListing(models) {
      var seen = Object.create(null);
      var refreshed = 0;
      var added = 0;
      var returned = 0;
      models.forEach(function (name) {
        var spelling = String(name || '').trim();
        if (!spelling) { return; }
        var exposed = canonicalModelName(spelling);
        if (!exposed) { return; }
        if (seen[exposed]) {
          if (seen[exposed].indexOf(spelling) < 0) { seen[exposed].push(spelling); }
          return;
        }
        seen[exposed] = [spelling];
      });
      var unlisted = 0;
      var covered = Object.create(null);
      rows.forEach(function (entry) {
        // 获取列表按实际发往上游的名字匹配，客户端使用的别名不必出现在上游列表里。
        var identity = canonicalModelName(entry.target || entry.name);
        var spellings = seen[identity];
        entry.spellings = spellings || [entry.listed];
        if (!spellings) {
          entry.unlisted = true;
          entry.checked = false;
          unlisted += 1;
          return;
        }
        covered[identity] = true;
        // 上一次没列出、这次又出现的模型恢复勾选：它在原来启用的列表里，当时的取消
        // 勾选是探测做的，不是 operator 选的。
        var returning = entry.unlisted === true;
        if (refreshEntry(entry, spellings[0])) { refreshed += 1; }
        if (returning) {
          entry.checked = true;
          returned += 1;
        }
      });
      Object.keys(seen).forEach(function (identity) {
        if (covered[identity]) { return; }
        var spelling = seen[identity][0];
        if (addModel(spelling, false, '')) { added += 1; }
        var entry = rows.filter(function (candidate) { return candidate.name === identity; })[0];
        if (entry) { entry.spellings = seen[identity]; }
      });
      return {
        refreshed: refreshed, unlisted: unlisted, added: added, returned: returned,
        // 这次列表归并出多少个模型，与上游返回的记录条数不同就在于渠道分组。
        models: Object.keys(seen).length
      };
    }

    function visibleRows() {
      if (!filter) { return rows; }
      return rows.filter(function (entry) {
        return [entry.name, entry.target, entry.listed].some(function (name) {
          return String(name || '').toLowerCase().indexOf(filter) !== -1;
        });
      });
    }

    function paint() {
      list.textContent = '';
      var visible = visibleRows();
      if (visible.length === 0) {
        list.appendChild(element('p', 'picker-empty', rows.length === 0
          ? '还没有模型。'
          : '没有符合筛选条件的模型。'));
      }
      visible.forEach(function (entry) {
        var line = element('div', 'model-line');
        var box = document.createElement('input');
        box.type = 'checkbox';
        box.checked = entry.checked;
        box.setAttribute('aria-label', '选择模型 ' + entry.name);
        box.addEventListener('change', function () {
          entry.checked = box.checked;
          updateStatus();
        });
        line.appendChild(box);
        var label = element('span', 'model-name mono');
        var name = document.createElement('input');
        name.type = 'text';
        name.className = 'field-input model-exposed';
        name.placeholder = '模型名';
        name.setAttribute('aria-label', '模型名');
        name.value = entry.name;
        name.addEventListener('input', function () {
          var exposed = canonicalModelName(name.value);
          if (exposed !== entry.name && !entry.target && entry.name) {
            entry.target = entry.name;
            target.value = entry.target;
          }
          entry.name = exposed;
          box.setAttribute('aria-label', '选择模型 ' + entry.name);
        });
        name.addEventListener('change', function () { name.value = entry.name; });
        label.appendChild(name);
        if (entry.listed && entry.listed !== entry.name) {
          // 上游的写法与暴露的名字不同时说清楚原来叫什么，否则 operator 会觉得
          // 自己勾选的模型被改掉了。
          label.title = '上游列出的名字：' + entry.listed;
          label.appendChild(element('span', 'model-listed', '（上游写法 ' + entry.listed + '）'));
        }
        // 同一个模型由多个渠道分组提供时，一条只带走一个上游模型名；另一种写法
        // 必须看得见，否则 operator 不知道还有别的分组可选。
        var others = (entry.spellings || []).filter(function (spelling) {
          return spelling !== entry.listed && spelling !== entry.target;
        });
        if (others.length > 0) {
          label.title = (label.title ? label.title + '；' : '') + '上游还列出的写法：' + others.join('、');
          label.appendChild(element('span', 'model-listed', '（上游另有 ' + others.join('、') + '）'));
        }
        if (entry.unlisted) {
          // 上一次获取模型时上游没有列出它：条目留着，但要说清楚，否则 operator
          // 会以为它还路由得到。
          label.title = (label.title ? label.title + '；' : '') + '上一次获取模型时上游没有列出它。';
          label.appendChild(element('span', 'model-unlisted', '（上游未列出）'));
        }
        line.appendChild(label);
        var target = document.createElement('input');
        target.type = 'text';
        target.className = 'field-input model-target';
        target.placeholder = '上游模型名（可选）';
        target.setAttribute('aria-label', '上游模型名');
        target.value = entry.target;
        target.addEventListener('input', function () { entry.target = target.value.trim(); });
        line.appendChild(target);
        list.appendChild(line);
      });
      // 全选与反选管的是看得见的那些行，所以标题和可用状态跟着筛选取舍。
      var scope = filter
        ? '筛选出的 ' + visible.length + ' 个模型'
        : '全部 ' + rows.length + ' 个模型';
      selectAllButton.title = '勾选' + scope;
      invertButton.title = '把' + scope + '的勾选状态反过来';
      selectAllButton.disabled = visible.length === 0;
      invertButton.disabled = visible.length === 0;
      updateStatus();
    }

    function updateStatus() {
      var selected = rows.filter(function (entry) { return entry.checked; }).length;
      status.textContent = rows.length === 0
        ? ''
        : '已选 ' + selected + ' / ' + rows.length + ' 个';
    }

    function fetchModels(button) {
      var url = normalizeAPIAddress(editorFieldValue('url'));
      if (!url) {
        showFeedback(els.editorFeedback, '请先填写 API 地址。', 'error');
        return;
      }
      var headers = {};
      var rawHeaders = editorFieldValue('custom_headers');
      if (rawHeaders) {
        var parsedHeaders = parseJSON(rawHeaders);
        if (parsedHeaders && typeof parsedHeaders === 'object' && !Array.isArray(parsedHeaders)) {
          headers = parsedHeaders;
        }
      }
      setSubmitting(button, true, '获取模型');
      status.textContent = '正在向上游查询…';
      hideFeedback(els.editorFeedback);

      // 探测带上表单里的代理，走出去的路径和真实请求一致；密钥留空时网关用已保存
      // 的那个，代理留空时用默认代理。
      post('/management/upstreams/models', {
        id: state.editor ? state.editor.id : 0,
        url: url,
        key: firstKeyLine(),
        proxy_url: editorFieldValue('proxy_url'),
        headers: headers,
        // 探测也带指纹：网关按这个上游实际会用的客户端身份去问模型列表，
        // 拿到的就是那个客户端能看到的清单。
        client_profile: editorFieldValue('client_profile') || ''
      }).then(function (result) {
        setSubmitting(button, false, '获取模型');
        if (result.ok) {
          var models = (result.body && result.body.models) || [];
          // 列表按这次探测重建：勾选保持原样，上游新增的模型不自动勾上，不再提供的
          // 取消勾选并标出，勾选与否由 operator 复核。
          var listing = applyListing(models);
          var endpoint = result.body && result.body.endpoint;
          // 选择计数由 picker 自己维护，探测结果放在反馈区：说清楚是从哪个地址
          // 拿到的，地址写错时一眼就能看出来。
          paint();
          var summary = '上游返回 ' + models.length + ' 个模型' +
            (endpoint ? '（来自 ' + endpoint + '）' : '') + '。';
          if (listing.models < models.length) {
            // 同一个模型由多个渠道分组提供时，记录条数比模型个数多。
            summary += '按渠道分组归并后是 ' + listing.models + ' 个模型。';
          }
          if (listing.added > 0) {
            // 新增的模型不再默认勾选：不说清楚的话，抓完列表看见勾选数没变会以为
            // 探测没生效。
            summary += '上游新增的 ' + listing.added + ' 个模型未勾选，可用「全选」「反选」或逐个勾上。';
          }
          if (listing.returned > 0) {
            summary += '重新出现的 ' + listing.returned + ' 个模型已恢复勾选。';
          }
          if (listing.refreshed > 0) {
            summary += '已按上游现在的写法更新 ' + listing.refreshed + ' 个已有模型。';
          }
          if (listing.unlisted > 0) {
            summary += '另有 ' + listing.unlisted + ' 个条目上游这次没有列出，已取消勾选并标出。';
          }
          showFeedback(els.editorFeedback, summary, 'success');
          return;
        }
        status.textContent = '';
        if (result.status === 401) { showAuth('登录状态已失效，请重新登录后继续。'); return; }
        showFeedback(els.editorFeedback, errorMessage(result.body, '获取模型失败。'), 'error');
      }).catch(function (err) {
        setSubmitting(button, false, '获取模型');
        status.textContent = '';
        showFeedback(els.editorFeedback, '无法连接网关：' + String(err && err.message ? err.message : err), 'error');
      });
    }

    /* firstKeyLine is what the probe presents: the key the operator just typed,
     * or the mask of a stored one, which the gateway resolves itself. */
    function firstKeyLine() {
      var raw = editorFieldValue('keys');
      var lines = String(raw || '').split('\n');
      for (var index = 0; index < lines.length; index++) {
        if (lines[index].trim() !== '') { return lines[index].trim(); }
      }
      return '';
    }

    function selectedModels() {
      var seen = Object.create(null);
      return rows.filter(function (entry) { return entry.checked; }).map(function (entry) {
        if (!entry.name) { throw new FieldError('模型名不能为空。'); }
        if (seen[entry.name]) { throw new FieldError('模型名「' + entry.name + '」重复。'); }
        seen[entry.name] = true;
        return entry.name;
      });
    }

    return {
      wrapper: wrapper,
      fields: [
        {
          name: 'models', kind: 'json_array', required: false, input: list, wrapper: wrapper,
          read: selectedModels
        },
        {
          name: 'model_mapping', kind: 'json_object', required: false, input: list, wrapper: wrapper,
          read: function () {
            var mapping = {};
            var count = 0;
            rows.forEach(function (entry) {
              if (!entry.checked || !entry.target || entry.target === entry.name) { return; }
              mapping[entry.name] = entry.target;
              count += 1;
            });
            return count === 0 ? null : mapping;
          }
        }
      ]
    };
  }

  function mappingTarget(mapping, name) {
    if (!mapping || typeof mapping !== 'object') { return ''; }
    var target = mapping[name];
    return typeof target === 'string' ? target.trim() : '';
  }

  /* editorFieldValue reads the current value of a rendered editor input, which is
   * how the model picker sees the address and the keys typed above it. */
  function editorFieldValue(name) {
    var wrapper = els.editorFields.querySelector('[data-field="' + name + '"]');
    if (!wrapper) { return ''; }
    var input = wrapper.querySelector('input, select, textarea');
    return input ? input.value : '';
  }

  function closeEditor() {
    els.editorOverlay.hidden = true;
    els.editorForm.reset();
    els.editorFields.textContent = '';
    state.editor = null;
  }

  /* buildField turns one server field description into an input, a wrapper and a
   * reader that produces the JSON value to submit. */
  function buildField(resource, field, row) {
    var meta = (FIELDS[resource] && FIELDS[resource][field.name]) || {};
    var wrapper = element('div', 'field field-editor');
    wrapper.setAttribute('data-field', field.name);

    var inputID = 'editor-field-' + resource + '-' + field.name;
    if (field.kind !== 'bool') {
      var label = element('label', 'field-label', meta.label || field.name);
      label.setAttribute('for', inputID);
      wrapper.appendChild(label);
    }

    var input = createInput(resource, field, meta, inputID, row);
    wrapper.appendChild(input.node);

    if (resource !== 'upstreams' && meta.help) {
      wrapper.appendChild(element('p', 'field-help', meta.help));
    }
    if (resource !== 'upstreams' && field.secret && row) {
      wrapper.appendChild(element('p', 'field-help', '当前值：' + (row[field.name] || '未设置') + '，留空表示保持不变。'));
    }

    var clearable = null;
    if (field.secret && field.clearable && row) {
      var clearLabel = element('label', 'checkline');
      clearable = document.createElement('input');
      clearable.type = 'checkbox';
      clearLabel.appendChild(clearable);
      clearLabel.appendChild(element('span', '', '清除该字段'));
      wrapper.appendChild(clearLabel);
    }

    return {
      name: field.name,
      kind: field.kind,
      secret: field.secret,
      required: field.required,
      input: input.node,
      wrapper: wrapper,
      read: function () {
        if (clearable && clearable.checked) { return null; }
        return input.read();
      }
    };
  }

  function createInput(resource, field, meta, inputID, row) {
    var value = row ? row[field.name] : undefined;

    if (field.secret) {
      var secretInput = document.createElement('input');
      secretInput.id = inputID;
      secretInput.className = 'field-input';
      secretInput.type = 'password';
      secretInput.autocomplete = 'new-password';
      secretInput.setAttribute('data-1p-ignore', 'true');
      secretInput.setAttribute('data-lpignore', 'true');
      secretInput.setAttribute('data-bwignore', 'true');
      secretInput.setAttribute('data-form-type', 'other');
      secretInput.spellcheck = false;
      secretInput.value = '';
      secretInput.placeholder = row && row[field.name] ? '留空保持不变' : text(meta.placeholder, '请输入');
      // 浏览器和密码管理器会把本站保存的登录密码填进任何一个密码框，而这里填进去
      // 的会被当成上游/客户端密钥存下来。所以字段先保持只读，聚焦后才可输入，并且
      // 在没有任何输入的情况下出现的内容一律清掉：提交的就是 operator 亲手填的。
      keepUnfilled(secretInput);
      return {
        node: secretInput,
        read: function () { return secretInput.value.trim(); }
      };
    }

    if (meta.type === 'choice_list') {
      return createChoiceList(field, meta, row);
    }

    if (meta.type === 'select' || (field.choices && field.choices.length > 0)) {
      var options = typeof meta.options === 'function'
        ? meta.options()
        : (meta.options || choiceOptions(field, resource));
      var select = document.createElement('select');
      select.id = inputID;
      select.className = 'field-input';
      if (!field.required) {
        var blank = document.createElement('option');
        blank.value = '';
        // A field whose empty value is a real choice says what it means, instead
        // of "not set": an upstream's protocol defaults to the caller's own.
        blank.textContent = meta.blankLabel || '（未设置）';
        select.appendChild(blank);
      }
      options.forEach(function (option) {
        var entry = document.createElement('option');
        entry.value = option.value;
        entry.textContent = option.label;
        select.appendChild(entry);
      });
      var current = value === null || value === undefined ? '' : String(value);
      // A create starts on the value the gateway would store for an omitted
      // field, so the form shows what is about to be saved instead of "not set".
      if (current === '' && !row && field.default_value !== undefined && field.default_value !== null) {
        current = String(field.default_value);
      }
      var known = options.some(function (option) { return String(option.value) === current; });
      if (!known && current !== '') {
        // A value the console does not know is preserved rather than silently
        // replaced, so opening the form cannot rewrite the configuration.
        var unknown = document.createElement('option');
        unknown.value = current;
        unknown.textContent = current + '（未识别）';
        select.appendChild(unknown);
      }
      // A required dropdown has no "not set" choice, so an empty current value means
      // the first choice is what the form is about to save. Assigning '' would leave
      // the control blank and hide a choice the operator has to make.
      if (current === '' && field.required && options.length > 0) {
        select.selectedIndex = 0;
      } else {
        select.value = current;
      }
      return {
        node: select,
        read: function () {
          // "Not set" on an optional dropdown omits the field, so the column
          // default applies rather than an explicit NULL overwriting it. A field
          // whose empty value is a real choice says so, because omitting it
          // would keep the stored value instead of clearing it.
          if (select.value === '' && !field.required && !meta.blankIsValue) { return undefined; }
          return select.value;
        }
      };
    }

    if (meta.type === 'reference') {
      return createReferenceInput(resource, field, meta, inputID, row);
    }

    if (meta.type === 'json' || isJSONKind(field.kind)) {
      var area = document.createElement('textarea');
      area.id = inputID;
      area.className = 'field-input mono';
      area.rows = 3;
      area.placeholder = text(meta.placeholder, '');
      area.value = value === null || value === undefined ? '' : value;
      return {
        node: area,
        read: function () {
          var raw = area.value.trim();
          if (raw === '') { return null; }
          var parsed = parseJSON(raw);
          if (parsed === null || (typeof parsed !== 'object')) {
            throw new FieldError('必须是合法的 JSON，例如 ' + text(meta.placeholder, '{}'));
          }
          return raw;
        }
      };
    }

    if (meta.type === 'datetime' || field.kind === 'time') {
      var dateInput = document.createElement('input');
      dateInput.id = inputID;
      dateInput.className = 'field-input';
      dateInput.type = 'datetime-local';
      dateInput.value = localInputValue(value);
      return {
        node: dateInput,
        read: function () {
          if (!dateInput.value) { return ''; }
          var parsed = new Date(dateInput.value);
          if (isNaN(parsed.getTime())) { throw new FieldError('时间格式不正确'); }
          return parsed.toISOString();
        }
      };
    }

    if (field.kind === 'bool') {
      var toggle = document.createElement('input');
      toggle.id = inputID;
      toggle.type = 'checkbox';
      toggle.className = 'field-checkbox';
      // An untouched flag on a new row shows the schema default, so creating a
      // row does not switch on something the gateway would have left off.
      toggle.checked = row ? value === true : field.default === true;
      var toggleLine = element('label', 'checkline');
      toggleLine.appendChild(toggle);
      toggleLine.appendChild(element('span', '', meta.label || field.name));
      return {
        node: toggleLine,
        read: function () { return toggle.checked; }
      };
    }

    var input = document.createElement('input');
    input.id = inputID;
    input.className = 'field-input';
    input.type = (field.kind === 'int' || field.kind === 'real') || meta.type === 'number' ? 'number' : 'text';
    input.autocomplete = 'off';
    if (input.type === 'number') {
      input.step = meta.step || (field.kind === 'int' ? '1' : 'any');
    }
    input.placeholder = text(meta.placeholder, '');
    input.value = value === null || value === undefined ? '' : value;
    if (meta.normalize) {
      // The address is shown in the form the gateway stores it in, so the
      // operator sees what will be saved before saving it.
      input.addEventListener('blur', function () {
        var normalized = meta.normalize(input.value);
        if (normalized !== '' && normalized !== input.value) { input.value = normalized; }
      });
    }
    return {
      node: input,
      read: function () {
        var raw = input.value.trim();
        if (raw === '') { return ''; }
        if (input.type === 'number') {
          var number = Number(raw);
          if (!isFinite(number)) { throw new FieldError('必须是数字'); }
          return number;
        }
        return meta.normalize ? meta.normalize(raw) : raw;
      }
    };
  }

  /* keepUnfilled keeps a credential field empty until the operator types in it.
   *
   * A browser or a password manager fills a password input as soon as the dialog
   * is rendered — with the console's own login password, since that is the
   * credential saved for this origin — and a value nobody typed would be stored
   * as an upstream or client key. The field is read-only until it is focused,
   * which is what makes both leave it alone, and anything that still appears
   * without a keystroke is cleared. */
  function keepUnfilled(input) {
    input.readOnly = true;
    input.addEventListener('focus', function () { input.readOnly = false; });
    input.addEventListener('blur', function () {
      if (input.value === '') { input.readOnly = true; }
    });
    window.setTimeout(function () {
      if (document.activeElement !== input) { input.value = ''; }
    }, 200);
  }

  /* createChoiceList is the multi-select field: a restriction is picked from the
   * candidates the console already holds instead of being typed as JSON. */
  function createChoiceList(field, meta, row) {
    var entries = [];
    var index = {};
    var filter = '';

    // A candidate keeps the type it arrived with — a route id stays a number,
    // because the gateway reads these lists as ids — while the string form is
    // what identifies an entry for selecting and filtering.
    function add(entry) {
      var key = entry.value === null || entry.value === undefined ? '' : String(entry.value).trim();
      if (key === '' || index[key]) { return; }
      index[key] = true;
      entries.push({
        value: entry.value,
        key: key,
        label: text(entry.label, key),
        detail: text(entry.detail, ''),
        checked: entry.checked === true
      });
    }

    var stored = parseJSON(row ? row[field.name] : null);
    var selected = Array.isArray(stored) ? stored : [];
    var wanted = {};
    selected.forEach(function (value) { wanted[String(value)] = true; });

    var candidates = typeof meta.candidates === 'function' ? meta.candidates() : [];
    candidates.forEach(function (candidate) {
      add({
        value: candidate.value,
        label: candidate.label,
        detail: candidate.detail,
        checked: wanted[String(candidate.value)] === true
      });
    });
    // A stored value with no candidate — a route that was deleted, a model that
    // was renamed — stays selected, so opening the form and saving cannot drop a
    // restriction the operator never touched.
    selected.forEach(function (value) {
      add({
        value: value,
        label: meta.describe ? meta.describe(value) : String(value),
        detail: '不在当前列表中',
        checked: true
      });
    });

    var wrapper = element('div', 'choice-picker');
    var toolbar = element('div', 'picker-toolbar');
    var filterInput = document.createElement('input');
    filterInput.type = 'search';
    filterInput.className = 'field-input filter-input';
    filterInput.placeholder = text(meta.filterPlaceholder, '筛选…');
    filterInput.setAttribute('aria-label', text(meta.filterPlaceholder, '筛选'));
    filterInput.addEventListener('input', function () {
      filter = filterInput.value.trim().toLowerCase();
      paint();
    });
    var clearButton = busyButton('btn btn-ghost btn-small', '清空');
    clearButton.addEventListener('click', function () {
      entries.forEach(function (entry) { entry.checked = false; });
      paint();
    });
    var status = element('span', 'picker-status', '');
    toolbar.appendChild(filterInput);
    toolbar.appendChild(clearButton);
    toolbar.appendChild(status);
    wrapper.appendChild(toolbar);

    var list = element('div', 'choice-list');
    wrapper.appendChild(list);

    if (meta.manual) {
      var manual = element('div', 'picker-manual');
      var manualInput = document.createElement('input');
      manualInput.type = 'text';
      manualInput.className = 'field-input mono';
      manualInput.placeholder = text(meta.manual.placeholder, '');
      var manualButton = busyButton('btn btn-ghost btn-small', text(meta.manual.action, '添加'));
      manualButton.addEventListener('click', function () {
        var value = manualInput.value.trim();
        if (value === '') { return; }
        add({ value: value, label: value, checked: true });
        manualInput.value = '';
        filter = '';
        filterInput.value = '';
        paint();
        list.scrollTop = list.scrollHeight;
      });
      manualInput.addEventListener('keydown', function (event) {
        if (event.key === 'Enter') { event.preventDefault(); manualButton.click(); }
      });
      manual.appendChild(manualInput);
      manual.appendChild(manualButton);
      wrapper.appendChild(manual);
    }

    paint();

    function visible() {
      if (!filter) { return entries; }
      return entries.filter(function (entry) {
        return entry.label.toLowerCase().indexOf(filter) !== -1 ||
          entry.key.toLowerCase().indexOf(filter) !== -1;
      });
    }

    function paint() {
      list.textContent = '';
      var shown = visible();
      if (shown.length === 0) {
        list.appendChild(element('p', 'field-help', entries.length === 0
          ? text(meta.emptyText, '没有可选的条目。')
          : '没有符合筛选条件的条目。'));
      }
      shown.forEach(function (entry) {
        var line = element('label', 'choice-line');
        var box = document.createElement('input');
        box.type = 'checkbox';
        box.checked = entry.checked;
        box.addEventListener('change', function () {
          entry.checked = box.checked;
          paintStatus();
        });
        line.appendChild(box);
        line.appendChild(element('span', 'choice-name mono', entry.label));
        line.appendChild(element('span', 'choice-detail', entry.detail));
        line.title = entry.key;
        list.appendChild(line);
      });
      paintStatus();
    }

    function paintStatus() {
      var count = entries.filter(function (entry) { return entry.checked; }).length;
      status.textContent = entries.length === 0 ? '' : '已选 ' + count + ' / ' + entries.length + ' 个';
    }

    return {
      node: wrapper,
      read: function () {
        var values = entries.filter(function (entry) { return entry.checked; })
          .map(function (entry) { return entry.value; });
        return values.length === 0 ? null : JSON.stringify(values);
      }
    };
  }

  /* createReferenceInput offers the existing rows of another resource as a
   * dropdown, so an operator picks a route by name instead of typing its id. */
  function createReferenceInput(resource, field, meta, inputID, row) {
    var select = document.createElement('select');
    select.id = inputID;
    select.className = 'field-input';
    var blank = document.createElement('option');
    blank.value = '';
    blank.textContent = field.required ? '（请选择）' : '（未设置）';
    select.appendChild(blank);

    function fill() {
      var current = select.value;
      select.textContent = '';
      select.appendChild(blank);
      var target = meta.resource;
      resourceRows(target).forEach(function (candidate) {
        var option = document.createElement('option');
        option.value = String(candidate.id);
        option.textContent = referenceLabel(target, candidate.id);
        select.appendChild(option);
      });
      if (current) { select.value = current; }
    }
    fill();

    var value = row ? row[field.name] : '';
    select.value = value === null || value === undefined ? '' : String(value);

    // A token belongs to an account, so the list is narrowed to the account
    // chosen above; the server refuses a mismatch either way.
    if (meta.dependsOn) {
      var accountSelect = document.querySelector('[data-field="' + meta.dependsOn + '"] select');
      if (accountSelect) {
        accountSelect.addEventListener('change', function () {
          var accountID = accountSelect.value;
          Array.prototype.slice.call(select.querySelectorAll('option')).forEach(function (option) {
            if (!option.value) { return; }
            var token = rowByID('tokens', option.value);
            option.hidden = !!(accountID && token && String(token.account_id) !== String(accountID));
          });
          var selected = rowByID('tokens', select.value);
          if (accountID && selected && String(selected.account_id) !== String(accountID)) {
            select.value = '';
          }
        });
        accountSelect.dispatchEvent(new Event('change'));
      }
    }

    return {
      node: select,
      read: function () { return select.value === '' ? '' : Number(select.value); }
    };
  }

  function isJSONKind(kind) {
    return kind === 'json' || kind === 'json_array' || kind === 'json_object';
  }

  function FieldError(message) {
    this.message = message;
  }

  function submitEditor(event) {
    event.preventDefault();
    if (!state.editor) { return; }
    var editor = state.editor;
    var optionalSecrets = (RESOURCES[editor.resource] || {}).optionalSecrets || [];
    var values = {};

    clearInvalid(els.editorFields);
    for (var index = 0; index < editor.fields.length; index++) {
      var field = editor.fields[index];
      var value;
      try {
        value = field.read();
      } catch (error) {
        markInvalid(field.wrapper);
        showFeedback(els.editorFeedback, (labelFor(field.name) || field.name) + '：' + error.message, 'error');
        field.input.focus();
        return;
      }
      if (field.required && (value === '' || value === null || value === undefined)) {
        // An untouched secret keeps its stored value, and the gateway fills in a
        // secret it can mint, so neither is a missing required field.
        if (field.secret && (editor.id || optionalSecrets.indexOf(field.name) !== -1)) { continue; }
        markInvalid(field.wrapper);
        showFeedback(els.editorFeedback, '「' + (labelFor(field.name) || field.name) + '」必须填写。', 'error');
        field.input.focus();
        return;
      }
      if (value !== undefined) { values[field.name] = value; }
    }

    var path = '/management/configuration/' + editor.resource;
    var call = editor.id ? put(path + '/' + editor.id, values) : post(path, values);
    setSubmitting(els.editorSubmit, true, '保存中…');
    hideFeedback(els.editorFeedback);

    call.then(function (result) {
      setSubmitting(els.editorSubmit, false, '保存');
      if (result.ok) {
        if (result.body && result.body.configuration) { applyConfiguration(result.body.configuration); }
        closeEditor();
        renderManagement();
        var generated = result.body && result.body.generated;
        if (generated && generated.key) {
          openSecret(generated.key, '客户端密钥已创建。请立即复制保存，关闭后只能重新轮换。');
        } else {
          showNotice((editor.id ? '已保存' : '已创建') + '：' + describeResult(result.body, editor.resource));
        }
        refresh();
        return;
      }
      if (result.status === 401) {
        closeEditor();
        showAuth('登录状态已失效，请重新登录后继续。');
        return;
      }
      var field = fieldErrorField(result.body);
      if (field) {
        var wrapper = els.editorFields.querySelector('[data-field="' + field + '"]');
        if (wrapper) {
          markInvalid(wrapper);
          var focusable = wrapper.querySelector('input, select, textarea');
          if (focusable) { focusable.focus(); }
        }
      }
      showFeedback(els.editorFeedback, errorMessage(result.body, '网关拒绝了这次修改。'), 'error');
    }).catch(function (err) {
      setSubmitting(els.editorSubmit, false, '保存');
      showFeedback(els.editorFeedback, '无法连接网关：' + String(err && err.message ? err.message : err), 'error');
    });
  }

  function describeResult(body, resource) {
    var row = body && body.row;
    var metadata = RESOURCES[resource];
    if (row && metadata) { return metadata.describe(row); }
    return RESOURCE_NOUNS[resource] || resource;
  }

  function deleteRow(resource, id) {
    return remove('/management/configuration/' + resource + '/' + id).then(function (result) {
      if (result.ok) {
        if (result.body && result.body.configuration) { applyConfiguration(result.body.configuration); }
        renderManagement();
        showNotice('已删除' + describeCascade(result.body));
        refresh();
        return null;
      }
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return null;
      }
      throw new Error(errorMessage(result.body, '删除失败。'));
    });
  }

  function describeCascade(body) {
    var cascaded = body && body.cascaded;
    if (!cascaded) { return '。'; }
    var parts = [];
    Object.keys(cascaded).forEach(function (resource) {
      if (cascaded[resource] > 0) {
        parts.push('，同时移除 ' + cascaded[resource] + ' 条' + (RESOURCE_NOUNS[resource] || resource));
      }
    });
    return parts.length ? parts.join('') + '。' : '。';
  }

  /* ===== 复制上游 =====
   *
   * 一个上游的密钥只存在网关手里：控制台看到的是掩码，表单提交掩码只是「保持原值」，
   * 所以复制不能由控制台把表单再填一遍——那样建出来的新上游没有密钥。复制走网关：
   * 它读出原上游的地址、密钥、模型和其他设置，用新名称写一条独立的上游，连线路一起
   * 建好，于是复制完就能直接改密钥或改模型，不必重填一遍。 */
  function duplicateUpstream(row) {
    var name = text(row.name, '#' + row.id);
    openConfirm({
      title: '复制上游',
      text: '把「' + name + '」的地址、密钥、模型、优先级和其他设置复制成一条新上游。' +
        '密钥会一起复制，新上游建好后立刻参与选路，可以点「编辑」再改它的密钥或模型。',
      confirmLabel: '复制',
      danger: false,
      field: { label: '新名称', value: nextCopyName(name), placeholder: '新上游的名称' },
      run: function (newName) { return copyUpstream(row.id, newName); }
    });
  }

  /* 默认名称是原名加「（副本）」；已经有了就往后编号，免得两条上游在表里同名分不开。 */
  function nextCopyName(name) {
    var taken = {};
    resourceRows('upstreams').forEach(function (row) { taken[text(row.name, '')] = true; });
    var base = name + '（副本）';
    if (!taken[base]) { return base; }
    for (var index = 2; index < 100; index++) {
      var candidate = name + '（副本 ' + index + '）';
      if (!taken[candidate]) { return candidate; }
    }
    return base;
  }

  function copyUpstream(id, name) {
    return post('/management/configuration/upstreams/' + id + '/duplicate', { name: name }).then(function (result) {
      if (result.ok) {
        if (result.body && result.body.configuration) { applyConfiguration(result.body.configuration); }
        renderManagement();
        renderRouting();
        refresh();
        showNotice('已复制为「' + name + '」，它的地址、密钥和模型与原上游一致，可以点「编辑」再改。');
        return null;
      }
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return null;
      }
      throw new Error(errorMessage(result.body, '复制失败。'));
    });
  }

  function rotateKey(id) {
    return post('/management/configuration/keys/' + id + '/rotate').then(function (result) {
      if (result.ok) {
        if (result.body && result.body.configuration) { applyConfiguration(result.body.configuration); }
        renderManagement();
        var generated = result.body && result.body.generated;
        if (generated && generated.key) {
          openSecret(generated.key, '密钥已轮换。请立即复制保存，旧密钥已经失效。');
        }
        refresh();
        return null;
      }
      if (result.status === 401) {
        showAuth('登录状态已失效，请重新登录后继续。');
        return null;
      }
      throw new Error(errorMessage(result.body, '轮换失败。'));
    });
  }

  /* ===== Runtime policy =====
   *
   * The settings page edits the policy the gateway applies while it runs:
   * whether a failed request may move to another line, how it is retried, and
   * how long a failing line is held out of rotation. The gateway owns the field
   * list, so a policy value added there shows up here without a change to this
   * file; only the labels and the wording of each section live here. */
  var POLICY_SECTION_ORDER = ['request', 'failover', 'retry', 'breaker', 'request_log', 'usage', 'traffic_limit', 'model_sync', 'client_releases', 'probe'];

  var POLICY_SECTIONS = {
    request: {
      title: '上游请求',
      help: '限制单次上游尝试的等待时间。非流式请求按完整响应计时；流式请求等待首个响应后改按静默时限计时；图片和视频生成使用单独时限。'
    },
    failover: {
      title: '故障转移',
      help: '一条线路失败后，请求是否换到别的线路继续。关闭后只在同一条线路上重试，便于观察某个上游本身的失败。'
    },
    retry: {
      title: '错误重试',
      help: '在把失败交给客户端之前，网关自己重试多少次、等多久。只有列表里的状态码会被重试，其余错误立即返回。'
    },
    breaker: {
      title: '故障冷却与恢复',
      help: '连续失败达到阈值后，这条线路被暂时移出选路（熔断），冷却时间每次按倍数增长，到期自动恢复；作用域选「通道禁用」的线路不会自动恢复，需要在概览页手动恢复。这里的作用域是上游自己没有指定时的默认值：上游配置里「Key 冷却模式」给出的作用域优先于它，线路页会显示每条线路实际生效的作用域。'
    },
    request_log: {
      title: '请求记录',
      help: '记录网关服务过的每个请求，包括上游返回的原文。「请求记录」页读的就是它，排查报错靠它；流量大时可以关闭或缩短保留条数。'
    },
    usage: {
      title: '用量统计',
      help: '按服务进程时区的自然日、渠道累计上游自报的输入与输出 token，每天总量由各渠道相加得出。同一天、同一渠道只更新累计值，不保存逐条请求用量；汇总长期保留，不按请求条数裁剪。关闭后停止累计，已有汇总仍可在「用量」页查看和清空。'
    },
    traffic_limit: {
      title: '流量限制',
      help: '按流量统计页所示的自然月总量限制公共代理服务。单位为字节，填 0 表示不限制；超过任一启用的上限后，/v1 公共代理接口返回 503，管理后台和流量查询仍可用。月份按流量统计时区切换。'
    },
    client_releases: {
      title: '客户端版本',
      help: '没有检查记录时立即检查。每次联网检查后，网关会等待 24 小时再自动检查，包括手动发起和查询失败的情况。重启后沿用原计划，查询失败时保留上次成功的版本。'
    },
    model_sync: {
      title: '模型同步',
      help: '只同步状态为启用且已勾选「自动同步模型列表」的上游。获取失败时保留原列表。'
    },
    probe: {
      title: '账号探测',
      help: '用线路自己的密钥问一道随机多位数四则运算题，判断账号还能不能用。「启用自动探测」统一控制启动、空闲和冷却恢复探测；关闭并保存后立即停止全部自动探测，取消等待中和执行中的自动请求。手动探测仍然可用。探测只记录事实，不会改变熔断状态。'
    }
  };

  var POLICY_FIELDS = {
    'gateway.client_releases.automatic': { label: '自动检查客户端版本', help: '默认关闭。也可在「客户端指纹」中手动检查。' },
    'gateway.client_releases.reference': { label: '在线参考渠道', help: '仅用于「Fluxgate 统一版本」。在 X-Fluxgate-Release-Reference 中发送所选渠道和最新发布版本。首次获取成功前省略该头。网关构建号保持不变。' },
    'gateway.model_sync.interval_minutes': { label: '模型同步间隔', unit: 'min', help: '默认 30 分钟，支持 1 到 10080 分钟。保存后生效。' },
    'gateway.request.timeout_seconds': { label: '上游请求超时', unit: 's', help: '每次请求单独计时；超过后本次上游尝试会取消并按超时错误处理。未被环境变量覆盖时默认 120 秒。' },
    'gateway.failover.enabled': { label: '启用故障转移' },
    'gateway.failover.cross_upstream': { label: '允许跨上游转移', help: '关闭后只在同一个上游的不同密钥之间切换，不会换到其它上游。' },
    'gateway.retry.max_attempts': { label: '单次请求最多尝试', unit: 'count' },
    'gateway.retry.max_attempts_per_channel': { label: '单条线路最多尝试', unit: 'count' },
    'gateway.retry.base_backoff_ms': { label: '首次重试等待', unit: 'ms' },
    'gateway.retry.max_backoff_ms': { label: '重试等待上限', unit: 'ms' },
    'gateway.retry.statuses': { label: '重试的状态码', help: '用逗号分隔，例如 408,429,500,502,503,504。' },
    'gateway.breaker.mode': { label: '熔断作用域', help: '决定一次熔断影响多大范围：整条线路、一个密钥、或一个密钥加一个模型。上游自己配置了 Key 冷却模式时，以它给出的作用域为准。' },
    'gateway.breaker.threshold': { label: '连续失败多少次熔断', unit: 'count' },
    'gateway.breaker.base_cooldown_seconds': { label: '首次冷却时间', unit: 's' },
    'gateway.breaker.max_cooldown_seconds': { label: '冷却时间上限', unit: 's' },
    'gateway.breaker.cooldown_multiplier': { label: '冷却倍数', unit: 'x', help: '每多熔断一次，冷却时间乘以此倍数，直到上限。' },
    'gateway.request_log.enabled': { label: '记录请求', help: '关闭后不再记录任何请求，已有的记录仍然可以在「请求记录」页查看和清空。' },
    'gateway.request_log.keep': { label: '保留条数', unit: 'count', help: '只保留最近的这么多条，更早的记录在写入新记录时被删除。' },
    'gateway.usage.enabled': { label: '累计用量', help: '按天、按渠道累计 token 用量。关闭后停止累计，已有汇总仍可在「用量」页查看和清空。' },
    'gateway.traffic_limit.monthly_inbound_bytes': { label: '每月入站上限', unit: 'bytes', help: '入站 = 客户端发来 + 上游返回；超过此字节数后暂停公共代理。0 表示不限制。' },
    'gateway.traffic_limit.monthly_outbound_bytes': { label: '每月出站上限', unit: 'bytes', help: '出站 = 发给客户端 + 发给上游；超过此字节数后暂停公共代理。0 表示不限制。' },
    'gateway.traffic_limit.monthly_total_bytes': { label: '每月总流量上限', unit: 'bytes', help: '总流量 = 入站 + 出站；超过此字节数后暂停公共代理。0 表示不限制。' },
    'gateway.probe.enabled': { label: '启用自动探测', help: '自动探测总开关：关闭并保存后，启动、空闲、冷却恢复均不再探测，已排队和正在执行的自动请求也会取消；手动探测不受影响。' },
    'gateway.probe.startup': { label: '启动后核对线路', help: '自动探测开启时，进程启动后核对全部线路；开启在下次重启后生效，关闭会取消等待中和执行中的启动探测。此项仅控制启动探测；关闭所有自动探测请使用总开关。' },
    'gateway.probe.idle_seconds': { label: '空闲多久后探测', unit: 's', help: '自动探测开启时，一条线路连续这么久没有被调用或探测，就核对一次；0 表示关闭空闲探测。启动探测也关闭时，冷却恢复探测同样停止。' },
    'gateway.probe.concurrency': { label: '探测并发', unit: 'count', help: '同时进行中的探测请求上限：启动探测会一次核对很多账号，不设上限会瞬间打满上游额度。' },
    'gateway.probe.keep': { label: '保留条数', unit: 'count', help: '只保留最近的这么多条探测记录，更早的在写入新记录时被删除。' }
  };

  var POLICY_UNITS = { count: '次', ms: '毫秒', s: '秒', min: '分钟', x: '倍', bytes: '字节' };

  function policyUnit(unit) {
    return POLICY_UNITS[unit] || unit;
  }

  function renderPolicy() {
    if (!els.policyPanels) { return; }
    var configuration = state.configuration;
    var signature = JSON.stringify(configuration
      ? { policy: configuration.policy, fields: configuration.policy_fields }
      : null);
    // The form is rebuilt only when the values behind it changed, so a refresh
    // cannot wipe out what the operator is typing.
    if (signature === state.policySignature) { return; }

    els.policyPanels.textContent = '';
    if (!configuration || !Array.isArray(configuration.policy_fields)) {
      state.policySignature = signature;
      return;
    }
    var bySection = {};
    configuration.policy_fields.forEach(function (field) {
      var section = field.section || 'retry';
      if (!bySection[section]) { bySection[section] = []; }
      bySection[section].push(field);
    });
    POLICY_SECTION_ORDER.forEach(function (name) {
      var fields = bySection[name];
      if (!fields || fields.length === 0) { return; }
      els.policyPanels.appendChild(policySection(name, fields, configuration.policy || {}));
    });
    state.policySignature = signature;
  }

  function policySection(name, fields, values) {
    var meta = POLICY_SECTIONS[name] || { title: name };
    var section = element('section', 'panel');
    section.setAttribute('data-policy-section', name);

    var header = element('header', 'panel-header');
    var title = element('div', 'panel-title');
    var tick = element('span', 'title-tick', '');
    tick.setAttribute('aria-hidden', 'true');
    title.appendChild(tick);
    var heading = document.createElement('h2');
    heading.textContent = meta.title;
    title.appendChild(heading);
    header.appendChild(title);
    section.appendChild(header);

    var body = element('div', 'settings-body');
    if (meta.help) { body.appendChild(element('p', 'panel-help', meta.help)); }

    var form = element('form', 'settings-form');
    form.setAttribute('action', 'about:blank');
    form.setAttribute('autocomplete', 'off');
    var inputs = fields.map(function (field) {
      var widget = policyField(field, values[field.key]);
      form.appendChild(widget.wrapper);
      return { field: field, widget: widget };
    });

    var feedback = element('p', 'settings-feedback');
    feedback.setAttribute('role', 'alert');
    feedback.hidden = true;
    form.appendChild(feedback);

    var actions = element('div', 'settings-actions');
    var save = element('button', 'btn btn-primary', '');
    save.type = 'submit';
    save.appendChild(element('span', 'btn-label', '保存'));
    var restore = element('button', 'btn btn-ghost', '');
    restore.type = 'button';
    restore.appendChild(element('span', 'btn-label', '恢复默认'));
    restore.addEventListener('click', function () {
      submitPolicy(inputs, feedback, restore, '恢复默认', true);
    });
    actions.appendChild(save);
    actions.appendChild(restore);
    form.appendChild(actions);
    form.appendChild(element('p', 'settings-hint',
      '清空某一项表示恢复该进程默认值（由部署时的环境变量决定）。'));
    form.addEventListener('submit', function (event) {
      event.preventDefault();
      submitPolicy(inputs, feedback, save, '保存', false);
    });

    body.appendChild(form);
    section.appendChild(body);
    return section;
  }

  /* policyField renders one policy value. Clearing an input submits null, which
   * is what removes the override rather than storing an empty value. */
  function policyField(field, value) {
    var meta = POLICY_FIELDS[field.key] || {};
    var labelText = (meta.label || field.key);
    if (field.kind !== 'bool' && meta.unit) { labelText += '（' + policyUnit(meta.unit) + '）'; }
    var inputID = 'policy-' + String(field.key).replace(/[.]/g, '-');
    var wrapper = element('div', 'field field-editor');
    wrapper.setAttribute('data-field', field.key);

    function fieldLabel() {
      var label = element('label', 'field-label', labelText);
      label.setAttribute('for', inputID);
      return label;
    }

    var read;
    if (field.kind === 'bool') {
      var toggle = document.createElement('input');
      toggle.type = 'checkbox';
      toggle.className = 'field-checkbox';
      toggle.id = inputID;
      toggle.checked = value === true;
      var line = element('label', 'checkline');
      line.appendChild(toggle);
      line.appendChild(element('span', '', labelText));
      wrapper.appendChild(line);
      read = function () { return toggle.checked; };
    } else if (field.kind === 'choice') {
      var select = document.createElement('select');
      select.id = inputID;
      select.className = 'field-input';
      (field.choices || []).forEach(function (choice) {
        var option = document.createElement('option');
        option.value = choice;
        if (field.key === 'gateway.client_releases.reference') {
          var catalog = (state.configuration && state.configuration.client_profiles) || [];
          var profile = catalog.find(function (entry) { return entry.id === choice; });
          option.textContent = choice === 'none' ? '不发送参考版本' : (profile && profile.name) || choice;
        } else {
          option.textContent = enumLabel('breaker_mode', choice, choice);
        }
        select.appendChild(option);
      });
      var current = value === undefined || value === null ? '' : String(value);
      select.value = current;
      wrapper.appendChild(fieldLabel());
      wrapper.appendChild(select);
      read = function () { return select.value; };
    } else if (field.kind === 'int_list') {
      var list = document.createElement('input');
      list.type = 'text';
      list.id = inputID;
      list.className = 'field-input mono';
      list.placeholder = '408,429,500,502,503,504';
      list.value = Array.isArray(value) ? value.join(',') : '';
      wrapper.appendChild(fieldLabel());
      wrapper.appendChild(list);
      read = function () {
        var raw = list.value.trim();
        if (raw === '') { return null; }
        var codes = [];
        raw.split(',').forEach(function (part) {
          part = part.trim();
          if (part === '') { return; }
          var code = Number(part);
          if (!isFinite(code) || code !== Math.floor(code)) {
            throw new FieldError('状态码必须是整数：' + part);
          }
          codes.push(code);
        });
        return codes.length === 0 ? null : codes;
      };
    } else {
      var number = document.createElement('input');
      number.type = 'number';
      number.id = inputID;
      number.className = 'field-input';
      number.step = field.kind === 'float' ? 'any' : '1';
      if (field.min !== undefined && field.min !== null) { number.min = String(field.min); }
      if (field.max !== undefined && field.max !== null) { number.max = String(field.max); }
      number.value = value === undefined || value === null ? '' : String(value);
      wrapper.appendChild(fieldLabel());
      wrapper.appendChild(number);
      read = function () {
        var raw = number.value.trim();
        if (raw === '') { return null; }
        var parsed = Number(raw);
        if (!isFinite(parsed)) { throw new FieldError('必须是数字'); }
        return parsed;
      };
    }
    if (meta.help) { wrapper.appendChild(element('p', 'field-help', meta.help)); }
    return { wrapper: wrapper, read: read };
  }

  /* submitPolicy writes the values of one section. A restore sends null for
   * every field, which puts the process defaults back. */
  function submitPolicy(inputs, feedback, button, idleLabel, restore) {
    var settings = {};
    for (var index = 0; index < inputs.length; index++) {
      var entry = inputs[index];
      var value;
      try {
        value = restore ? null : entry.widget.read();
      } catch (error) {
        showFeedback(feedback,
          ((POLICY_FIELDS[entry.field.key] || {}).label || entry.field.key) + '：' + error.message, 'error');
        return;
      }
      settings[entry.field.key] = value;
    }

    setSubmitting(button, true, idleLabel);
    hideFeedback(feedback);
    put('/management/policy', { settings: settings }).then(function (result) {
      setSubmitting(button, false, idleLabel);
      if (result.ok) {
        if (result.body && result.body.configuration) { applyConfiguration(result.body.configuration); }
        renderPolicy();
        renderManagement();
        showNotice(restore ? '已恢复默认设置。' : '运行策略已保存，立即生效。');
        return;
      }
      if (result.status === 401) { showAuth('登录状态已失效，请重新登录后继续。'); return; }
      showFeedback(feedback, errorMessage(result.body, '网关拒绝了这次修改。'), 'error');
    }).catch(function (err) {
      setSubmitting(button, false, idleLabel);
      showFeedback(feedback, '无法连接网关：' + String(err && err.message ? err.message : err), 'error');
    });
  }

  /* ===== Confirm and secret dialogs ===== */

  /* 确认框默认只问一句「确定吗」，但有的动作用一次确认就能做完，只是要先给一个
   * 值：复制上游时要一个新名称。带 field 的确认框就把这个输入框显出来，值在点确定
   * 时一起交给 run，所以复制不必再走一遍编辑框。 */
  function openConfirm(options) {
    state.confirm = options;
    els.confirmTitle.textContent = options.title;
    els.confirmText.textContent = options.text;
    var field = options.field || null;
    els.confirmField.hidden = !field;
    els.confirmInput.value = field ? text(field.value, '') : '';
    els.confirmInput.placeholder = field ? text(field.placeholder, '') : '';
    if (field) {
      els.confirmFieldLabel.textContent = text(field.label, '名称');
      els.confirmInput.setAttribute('aria-label', text(field.label, '名称'));
    }
    els.confirmSubmit.querySelector('.btn-label').textContent = options.confirmLabel;
    els.confirmSubmit.className = 'btn ' + (options.danger ? 'btn-danger' : 'btn-primary');
    hideFeedback(els.confirmFeedback);
    els.confirmSubmit.disabled = false;
    els.confirmOverlay.hidden = false;
    if (field) {
      els.confirmInput.focus();
      els.confirmInput.select();
    } else {
      els.confirmSubmit.focus();
    }
  }

  function closeConfirm() {
    els.confirmOverlay.hidden = true;
    els.confirmField.hidden = true;
    els.confirmInput.value = '';
    state.confirm = null;
  }

  function runConfirm() {
    if (!state.confirm) { return; }
    var options = state.confirm;
    var value = null;
    if (options.field) {
      value = els.confirmInput.value.trim();
      // 空名称会让网关建出一条没法辨认的上游，所以在本地就拦住，请求不发出去。
      if (value === '') {
        showFeedback(els.confirmFeedback, '请先填一个名称。', 'error');
        els.confirmInput.focus();
        return;
      }
    }
    els.confirmSubmit.disabled = true;
    // 返回这个 Promise，调用方（和测试）才能等到对话框真正关上。
    return options.run(value).then(function () {
      closeConfirm();
    }).catch(function (err) {
      els.confirmSubmit.disabled = false;
      showFeedback(els.confirmFeedback, String(err && err.message ? err.message : err), 'error');
    });
  }

  function openSecret(value, message) {
    els.secretText.textContent = message;
    els.secretValue.value = value;
    hideFeedback(els.secretFeedback);
    els.secretOverlay.hidden = false;
    els.secretValue.select();
  }

  function closeSecret() {
    els.secretValue.value = '';
    els.secretOverlay.hidden = true;
  }

  function copySecret() {
    var value = els.secretValue.value;
    if (!value) { return; }
    var done = function () { showFeedback(els.secretFeedback, '已复制到剪贴板。', 'success'); };
    var failed = function () {
      els.secretValue.select();
      showFeedback(els.secretFeedback, '浏览器不允许自动复制，请手动复制选中的内容。', 'error');
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(value).then(done).catch(failed);
      return;
    }
    try {
      els.secretValue.select();
      document.execCommand('copy');
      done();
    } catch (error) {
      failed();
    }
  }

  /* ===== Feedback helpers =====
   * Both helpers fill the floating toasts at the bottom-right corner of the
   * viewport. They are out of the document flow, so surfacing a message never
   * shifts the page underneath it, and both dismiss themselves: they report
   * something that has already happened, so there is nothing to close.
   */

  /* 失败提示要读完的错误原文通常比成功回执长，所以多留几秒。 */
  var BANNER_LINGER = 10000;
  var NOTICE_LINGER = 8000;

  /* autoDismiss takes a toast away after its delay. Hovering or focusing it
   * holds it on screen, so a long detail can be read and the retry button can be
   * pressed without the toast vanishing mid-reach. */
  function autoDismiss(node, delay) {
    window.clearTimeout(node.dismissTimer);
    node.dismissTimer = window.setTimeout(function () {
      node.dismissTimer = null;
      node.hidden = true;
    }, delay);
  }

  function holdToast(node) {
    window.clearTimeout(node.dismissTimer);
    node.dismissTimer = null;
  }

  function lingerWhileEngaged(node, delay) {
    node.addEventListener('pointerenter', function () { holdToast(node); });
    node.addEventListener('pointerleave', function () { autoDismiss(node, delay); });
    node.addEventListener('focusin', function () { holdToast(node); });
    node.addEventListener('focusout', function () { autoDismiss(node, delay); });
  }

  function showBanner(title, detail) {
    // 先露出来再写文字：提示是 aria 的 live region，只有在它已经可见时发生的
    // 内容变化才会被读屏播报。
    els.banner.hidden = false;
    els.bannerTitle.textContent = title;
    els.bannerDetail.textContent = detail || '';
    autoDismiss(els.banner, BANNER_LINGER);
  }

  function hideBanner() {
    holdToast(els.banner);
    els.banner.hidden = true;
  }

  /* refreshFailure reports a failure of the automatic refresh. Because the toast
   * dismisses itself and the loop runs every ten seconds, the same failure is
   * announced once per streak: otherwise a gateway that stays unreachable would
   * pop the toast back up on every tick and it would never really be gone. */
  function refreshFailure(title, detail) {
    var signature = title + '\n' + (detail || '');
    if (state.failure === signature) { return; }
    state.failure = signature;
    showBanner(title, detail);
  }

  /* showNotice is the receipt for an action that worked. */
  function showNotice(message) {
    els.notice.hidden = false;
    els.noticeText.textContent = message;
    autoDismiss(els.notice, NOTICE_LINGER);
  }

  function showFeedback(node, message, kind) {
    node.hidden = !message;
    node.textContent = message || '';
    node.className = 'settings-feedback' + (kind ? ' is-' + kind : '');
  }

  function hideFeedback(node) { showFeedback(node, '', ''); }

  function setSubmitting(button, submitting, idleLabel) {
    button.disabled = submitting;
    var label = button.querySelector('.btn-label');
    if (label) { label.textContent = submitting ? '处理中…' : idleLabel; }
  }

  /* busyButton builds a button whose label can be swapped while a request is in
   * flight, which is what tells the operator the click was received. */
  function busyButton(className, label) {
    var button = element('button', className);
    button.type = 'button';
    button.appendChild(element('span', 'btn-label', label));
    return button;
  }

  function markInvalid(wrapper) {
    wrapper.classList.add('is-invalid');
  }

  function clearInvalid(container) {
    var marked = container.querySelectorAll('.is-invalid');
    for (var index = 0; index < marked.length; index++) {
      marked[index].classList.remove('is-invalid');
    }
  }

  /* ===== 自动刷新与倒计时 =====
   *
   * 两个每秒都在走的东西：离下次刷新还有多久（只在会自刷新的视图上），以及每条
   * 冷却中的线路还剩多少时间。后者只有页面确实画出了倒计时才有节点可更新。
   */

  function resetCountdown() {
    state.countdown = REFRESH_MS / 1000;
    setNextRefresh(formatCountdown(state.countdown));
  }

  /* setNextRefresh writes the countdown into every panel that shows one, since
   * more than one view can be live. */
  function setNextRefresh(label) {
    var nodes = document.querySelectorAll('[data-next-refresh]');
    for (var index = 0; index < nodes.length; index++) {
      nodes[index].textContent = label;
    }
  }

  function startAutoRefresh() {
    stopAutoRefresh();
    resetCountdown();
    state.timer = window.setInterval(function () {
      state.countdown -= 1;
      if (state.countdown <= 0) {
        refresh();
        state.countdown = REFRESH_MS / 1000;
      }
      setNextRefresh(formatCountdown(state.countdown));
    }, 1000);
  }

  function stopAutoRefresh() {
    if (state.timer !== null) {
      window.clearInterval(state.timer);
      state.timer = null;
    }
  }

  function startCooldownTicker() {
    if (state.cdTimer !== null) { return; }
    state.cdTimer = window.setInterval(tickCooldowns, 1000);
  }

  function stopCooldownTicker() {
    if (state.cdTimer === null) { return; }
    window.clearInterval(state.cdTimer);
    state.cdTimer = null;
  }

  /* ===== Password change ===== */

  function resetPasswordForm(form, current, next, confirm, feedback) {
    form.reset();
    current.value = '';
    next.value = '';
    confirm.value = '';
    feedback.hidden = true;
    feedback.textContent = '';
    feedback.className = 'settings-feedback';
    var submit = form.querySelector('button[type="submit"]');
    if (submit) {
      submit.disabled = false;
      submit.querySelector('.btn-label').textContent =
        form.id === 'required-password-form' ? '设置密码' : '修改密码';
    }
  }

  function passwordFeedback(feedback, message, kind) {
    feedback.hidden = !message;
    feedback.textContent = message || '';
    feedback.className = 'settings-feedback' + (kind ? ' is-' + kind : '');
  }

  /* submitPasswordChange drives both the settings form and the forced-change
   * form; onDone runs only after the gateway accepted the new password. */
  function submitPasswordChange(form, feedback, onDone) {
    var current = form.querySelector('input[name="current_password"]');
    var next = form.querySelector('input[name="new_password"]');
    var confirm = form.querySelector('input[name="confirm_password"]');
    var submit = form.querySelector('button[type="submit"]');
    var label = submit.querySelector('.btn-label');
    var original = label.textContent;

    feedback.hidden = true;

    if (!current.value || !next.value) {
      passwordFeedback(feedback, '请输入当前密码和新密码。', 'error');
      return;
    }
    if (next.value !== confirm.value) {
      passwordFeedback(feedback, '两次输入的新密码不一致。', 'error');
      confirm.focus();
      return;
    }

    submit.disabled = true;
    label.textContent = '保存中…';

    post('/management/password', {
      current_password: current.value,
      new_password: next.value
    }).then(function (result) {
      if (result.ok) {
        resetPasswordForm(form, current, next, confirm, feedback);
        // Clear the values the browser may have kept before handing control back.
        form.reset();
        current.value = next.value = confirm.value = '';
        onDone();
        return;
      }
      submit.disabled = false;
      label.textContent = original;
      if (result.status === 401) {
        passwordFeedback(feedback, '当前密码不正确。', 'error');
        current.value = '';
        current.focus();
        return;
      }
      if (result.status === 400 && result.body && result.body.error) {
        passwordFeedback(feedback, errorMessage(result.body, '新密码未被接受。'), 'error');
        return;
      }
      if (result.status === 403) {
        // The session is authenticated but still gated: refresh so the forced
        // screen reappears rather than silently failing.
        passwordFeedback(feedback, '请重新登录后再修改密码。', 'error');
        return;
      }
      passwordFeedback(feedback, errorMessage(result.body, '网关返回了预期之外的响应。'), 'error');
    }).catch(function (err) {
      submit.disabled = false;
      label.textContent = original;
      passwordFeedback(feedback, '无法连接网关：' +
        String(err && err.message ? err.message : err), 'error');
    });
  }

  /* ===== Wiring ===== */

  function setSignInSubmitting(submitting) {
    els.authSubmit.disabled = submitting;
    els.authSubmit.querySelector('.btn-label').textContent = submitting ? '登录中…' : '登录';
  }

  function signInError(message) {
    setSignInSubmitting(false);
    els.authError.hidden = false;
    els.authError.textContent = message;
  }

  function bind() {
    els.authForm.addEventListener('submit', function (event) {
      event.preventDefault();
      var username = els.authUsername.value.trim();
      var password = els.authPassword.value;
      if (!username || !password) {
        els.authError.hidden = false;
        els.authError.textContent = '请输入用户名和密码。';
        return;
      }
      els.authError.hidden = true;
      setSignInSubmitting(true);

      post('/management/login', { username: username, password: password }).then(function (result) {
        if (result.ok) {
          els.authPassword.value = '';
          state.username = (result.body && result.body.username) || username;
          // A default-credential account must set a real password before the
          // gateway will serve anything, so the console goes straight there.
          if (result.body && result.body.change_required) {
            showPasswordRequired();
            return;
          }
          showConsole();
          refresh();
          return;
        }
        if (result.status === 429) {
          signInError('失败次数过多，请等待几分钟后重试。');
          return;
        }
        if (result.status === 503) {
          signInError('本网关未配置管理台登录。');
          return;
        }
        if (result.status === 401) {
          signInError('用户名或密码错误。');
          return;
        }
        signInError(errorMessage(result.body, '网关返回了预期之外的响应。'));
      }).catch(function (err) {
        signInError('无法连接网关：' + String(err && err.message ? err.message : err));
      });
    });

    els.requiredForm.addEventListener('submit', function (event) {
      event.preventDefault();
      submitPasswordChange(els.requiredForm, els.requiredFeedback, function () {
        showConsole();
        refresh();
      });
    });
    els.requiredSignout.addEventListener('click', signOut);

    els.passwordForm.addEventListener('submit', function (event) {
      event.preventDefault();
      submitPasswordChange(els.passwordForm, els.passwordFeedback, function () {
        passwordFeedback(els.passwordFeedback, '密码已更新。', 'success');
        refresh();
      });
    });
    els.passwordCancel.addEventListener('click', function () {
      showView('overview');
      refresh();
    });

    els.nav.addEventListener('click', function (event) {
      var button = event.target.closest('[data-view]');
      if (!button) { return; }
      showView(button.getAttribute('data-view'));
      refresh();
    });

    els.settingsNav.addEventListener('click', function (event) {
      var button = event.target.closest('[data-settings-view]');
      if (!button) { return; }
      showSettingsView(button.getAttribute('data-settings-view'));
    });

    document.querySelectorAll('[data-create]').forEach(function (button) {
      button.addEventListener('click', function () {
        openEditor(button.getAttribute('data-create'), null);
      });
    });

    els.refresh.addEventListener('click', refresh);
    els.signout.addEventListener('click', signOut);
    els.bannerRetry.addEventListener('click', refresh);
    lingerWhileEngaged(els.banner, BANNER_LINGER);
    lingerWhileEngaged(els.notice, NOTICE_LINGER);
    if (els.breakersResetAll) {
      els.breakersResetAll.addEventListener('click', resetAllBreakers);
    }
    setupRowToggles();
    els.modelFilter.addEventListener('input', function () {
      renderModels(state.snapshot && state.snapshot.models ? state.snapshot.models : [], els.modelFilter.value);
    });
    if (els.requestsFailed) {
      els.requestsFailed.addEventListener('click', function () {
        state.requests.failedOnly = !state.requests.failedOnly;
        // A new filter is a new list, so it is read from its first page.
        state.requests.page = 0;
        refresh();
      });
    }
    if (els.requestsModel) {
      // The model filter is a server-side filter, so it is applied when the
      // operator stops typing rather than on every keystroke.
      var modelTimer = null;
      els.requestsModel.addEventListener('input', function () {
        window.clearTimeout(modelTimer);
        modelTimer = window.setTimeout(function () {
          state.requests.model = els.requestsModel.value;
          state.requests.page = 0;
          refresh();
        }, 300);
      });
    }
    bindRequestPager();
    if (els.requestsClear) {
      els.requestsClear.addEventListener('click', clearRequestLog);
    }
    if (els.usageWindow) {
      // The window is a server-side question, so changing it reads the totals for
      // that window rather than filtering a list the page already holds.
      els.usageWindow.addEventListener('change', function () {
        state.usage.window = els.usageWindow.value;
        refresh();
      });
    }
    if (els.usageClear) {
      els.usageClear.addEventListener('click', clearUsageLog);
    }
    if (els.trafficPeriod) {
      [els.trafficPeriod, els.trafficDate].forEach(function (input) {
        input.addEventListener('change', function () {
          state.traffic.period = els.trafficPeriod.value;
          state.traffic.date = els.trafficDate.value;
          state.traffic.summary = null;
          state.traffic.error = null;
          renderTraffic();
          refresh();
        });
      });
    }
    if (els.probesRunAll) {
      els.probesRunAll.addEventListener('click', function () { runProbeSweep(); });
    }
    if (els.profilesCheck) { els.profilesCheck.addEventListener('click', checkClientVersions); }
    if (els.probesClear) {
      els.probesClear.addEventListener('click', clearProbeLog);
    }
    if (els.upstreamsProbeAll) {
      els.upstreamsProbeAll.addEventListener('click', function () {
        runProbeSweep(els.upstreamsProbeAll, '检测全部');
      });
    }
    if (els.upstreamsHelp) {
      els.upstreamsHelp.addEventListener('click', openUpstreamHelp);
      els.upstreamsHelpClose.addEventListener('click', function () { closeUpstreamHelp(); });
      els.upstreamsHelpOverlay.addEventListener('click', function (event) {
        if (event.target === els.upstreamsHelpOverlay) { closeUpstreamHelp(); }
      });
    }
    var probesPanel = document.querySelector('[data-view-panel="probes"]');
    if (probesPanel) {
      // 每条记录和每条可探测线路都带着它那条线路的 id：想复查某一个账号时不用再去
      // 路由页找。两处按钮共用一个委托，因为它们是同一个动作。
      probesPanel.addEventListener('click', function (event) {
        var button = event.target.closest('[data-probe-channel]');
        if (!button) { return; }
        probeChannelNow(button.getAttribute('data-probe-channel'), button);
      });
    }
    if (els.poolLeasesBody) {
      els.poolLeasesBody.addEventListener('click', function (event) {
        var rotate = event.target.closest('[data-lease-rotate]');
        if (rotate) {
          var rotateAction = poolLeaseAction(rotate.getAttribute('data-lease-rotate'));
          if (rotateAction) { rotatePoolLease(rotateAction, rotate); }
          return;
        }
        var release = event.target.closest('[data-lease-release]');
        if (release) {
          var releaseAction = poolLeaseAction(release.getAttribute('data-lease-release'));
          if (releaseAction) { releasePoolLease(releaseAction, release); }
        }
      });
    }

    els.editorForm.addEventListener('submit', submitEditor);
    els.editorClose.addEventListener('click', closeEditor);
    els.editorCancel.addEventListener('click', closeEditor);
    els.confirmSubmit.addEventListener('click', runConfirm);
    els.confirmCancel.addEventListener('click', closeConfirm);
    // 带输入框的确认框（复制上游）里，回车就是点确定：名称已经填好，改完直接回车。
    els.confirmInput.addEventListener('keydown', function (event) {
      if (event.key === 'Enter') { event.preventDefault(); runConfirm(); }
    });
    els.secretCopy.addEventListener('click', copySecret);
    els.secretClose.addEventListener('click', closeSecret);

    // Escape closes whichever dialog is on top, which is what a keyboard user
    // expects from a modal.
    document.addEventListener('keydown', function (event) {
      if (upstreamHelpKeydown(event)) { return; }
      if (event.key !== 'Escape') { return; }
      if (!els.editorOverlay.hidden) { closeEditor(); return; }
      if (!els.confirmOverlay.hidden) { closeConfirm(); return; }
      if (!els.secretOverlay.hidden) { closeSecret(); }
    });

    document.addEventListener('visibilitychange', function () {
      // Only the live dashboard refreshes. Asking whether the app and the
      // overview are both visible is what keeps a returning tab from firing an
      // unauthenticated request and reporting a session that never existed.
      if (document.hidden || els.app.hidden) { return; }
      if (state.view === 'overview') { refresh(); }
    });
  }

  /* boot asks the gateway who we are instead of trusting local storage: the
   * session cookie is HTTP-only, so only the server can answer that. */
  function boot() {
    cacheElements();
    bind();

    request('/management/session').then(function (result) {
      if (result.ok && result.body && result.body.authenticated) {
        state.username = result.body.username || '';
        if (result.body.change_required) {
          showPasswordRequired();
          return;
        }
        showConsole();
        refresh();
        return;
      }
      if (result.ok && result.body && result.body.configured === false) {
        showAuth('本网关未配置管理台登录。');
        return;
      }
      showAuth('');
    }).catch(function () {
      showAuth('无法连接网关。');
    });
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', boot);
  } else {
    boot();
  }
})();
