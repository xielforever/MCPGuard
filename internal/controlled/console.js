'use strict';

(() => {
  const ui = globalThis.MCPGuardUI;
  const $ = id => document.getElementById(id);
  const {el, button, badge, stateBadge, notice, panel, table, field, keyValues} = ui;
  const pages = [
    {label: '操作与审批', glyph: 'actions', eyebrow: '受控操作 / CONTROL BRIDGE',
      description: '核对身份、资源与冻结计划，再作出审批决定。', render: renderApprovals},
    {label: '自助访问', glyph: 'key', eyebrow: '自助访问 / SELF-SERVICE',
      description: '查看 v0.2 资源、凭据、撤销与写审批（真实服务端 API）。', render: renderSelfService},
    {label: '资源', glyph: 'database', eyebrow: '资源管理 / RESOURCES',
      description: '查看资源绑定，管理连接器与启用状态。', render: renderResources},
    {label: '规则', glyph: 'rules', eyebrow: '策略管理 / POLICIES',
      description: '拒绝规则优先；工具授权与审批要求分别校验。', render: renderRules},
    {label: '用户与权限', glyph: 'users', eyebrow: '身份与授权 / IDENTITIES',
      description: '维护现有身份、工具授权、资源审批资格和用户组。', render: renderIdentities},
    {label: '本人审计', glyph: 'history', eyebrow: '个人轨迹 / AUDIT',
      description: '按游标读取当前身份的真实审计记录。', render: renderAudit},
    {label: '通知与设置', glyph: 'settings', eyebrow: '通知与接入 / SETTINGS',
      description: '查看通知投递和当前身份接入方式。', render: renderSettings}
  ];
  const tools = ['pg.update_demo_note', 'redis.get_demo_note', 'redis.set_demo_note', 'directory.get_demo_office', 'inventory.reserve_demo', 'k8s.rollout_restart'];
  const connectorTypes = [
    {value: 'postgresql', label: 'PostgreSQL', port: 5432}, {value: 'mysql', label: 'MySQL', port: 3306},
    {value: 'redis', label: 'Redis', port: 6379},
    {value: 'jenkins', label: 'Jenkins'}, {value: 'kubernetes', label: 'Kubernetes'}
  ];
  const connectorTestStates = {
    NOT_TESTED: ['待测试', 'neutral'], PASSED: ['测试通过', 'success'], FAILED: ['测试失败', 'danger']
  };
  const connectorEvents = {
    CREATED: '新增', TEST_PASSED: '测试通过', TEST_FAILED: '测试失败', ENABLED: '启用', DISABLED: '停用',
    UPDATED: '更新配置', GRANTS_UPDATED: '更新授权', ARCHIVED: '归档'
  };
  const connectorProbeCodes = {
    OK: '连接正常', INVALID_INPUT: '配置或参数无效', EGRESS_DENIED: '出口策略拦截',
    TLS_ERROR: 'TLS/证书校验失败', AUTH_FAILED: '认证失败', SCOPE_DENIED: '权限或范围不足',
    TIMEOUT: '连接超时', UNAVAILABLE: '目标不可达或协议错误'
  };
  const circuitStates = {
    CLOSED: ['正常', 'success'], OPEN: ['熔断中', 'danger'], HALF_OPEN: ['半开探测', 'warning']
  };
  const actionStates = new Set(Object.keys(globalThis.MCPGuardUIStateLabels.action));
  let snapshot = null, csrf = '', epoch = 0, page = 0, detail = null, selectedID = '', providerDescriptors = null;
  let detailSeq = 0, stateSeq = 0, pending = null, queueSearch = '';
  let audit = {after: '0', rows: [], loaded: false, ended: false, busy: false};
  let motion = true;
  let seenPendingIds = new Set(), seenPendingWriteIds = new Set(), pendingWriteCount = 0, pollTimer = null;
  const channelKindLabels = {feishu: '飞书', wecom: '企业微信', dingtalk: '钉钉', telegram: 'Telegram', webhook: 'Webhook'};
  const channelTestStates = {NOT_TESTED: ['未测试', 'neutral'], PASSED: ['通过', 'success'], FAILED: ['失败', 'danger']};

  class PublicError extends Error {
    constructor(message, status = 0) { super(message); this.publicMessage = message; this.status = status; }
  }
  function stale() { const error = new PublicError('当前视图已变化，请重新读取。'); error.silent = true; return error; }
  function assertEpoch(value) { if (epoch !== value) throw stale(); }
  function showMessage(text, tone = 'info') {
    $('message').textContent = text;
    $('message').className = 'mg-notice mg-notice--' + tone;
    $('message').hidden = false;
  }
  function resetIdentity() {
    epoch++; stateSeq++; detailSeq++;
    snapshot = null; csrf = ''; detail = null; pending = null; selectedID = ''; providerDescriptors = null; page = 0; queueSearch = '';
    audit = {after: '0', rows: [], loaded: false, ended: false, busy: false};
    seenPendingIds = new Set(); seenPendingWriteIds = new Set(); pendingWriteCount = 0;
    if (pollTimer) { clearInterval(pollTimer); pollTimer = null; }
    ui.closeDialog(); $('confirmDialog').replaceChildren();
    $('content').replaceChildren(); $('summary').replaceChildren(); $('nav').replaceChildren();
    $('recoveryControls').replaceChildren(); $('recoveryControls').hidden = true;
    $('toast').replaceChildren(); $('toast').hidden = true;
    $('password').value = ''; $('username').value = '';
    for (const id of ['workspace', 'logout', 'sidebar', 'pageTools', 'mobileNav']) $(id).hidden = true;
    $('identity').textContent = '独立浏览器登录'; $('identity').removeAttribute('title'); $('version').textContent = '';
    document.body.dataset.auth = 'anonymous'; closeMenu(false);
  }
  function showLogin(text) {
    resetIdentity(); $('bootState').hidden = true; $('login').hidden = false;
    $('page-title').textContent = '登录控制台'; $('pageEyebrow').textContent = '身份校验 / IDENTITY';
    $('pageDescription').textContent = '使用独立浏览器身份，进入受控资源与审批工作区。';
    if (text) showMessage(text, 'warning');
    else $('message').hidden = true;
  }

  async function api(path, options = {}, expectedEpoch = epoch) {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 10000);
    try {
      const response = await fetch('/console/' + path, {
        credentials: 'same-origin', cache: 'no-store', ...options, signal: controller.signal,
        headers: {'Content-Type': 'application/json', ...(csrf ? {'X-CSRF-Token': csrf} : {}), ...options.headers}
      });
      assertEpoch(expectedEpoch);
      if (!response.ok) {
        if (response.status === 401) {
          showLogin(path === 'login' ? '登录未成功，请核对独立登录凭据。' : '浏览器会话已失效，请重新登录。');
          throw stale();
        }
        const messages = {
          400: '请求未通过校验，请检查填写内容。',
          403: '当前身份无权执行此操作，请重新核对权限。',
          404: '对象当前不可用，请重新读取列表。',
          409: '对象或配置版本已变化，请刷新并重新核对后提交。',
          412: '版本校验未通过，请刷新并重新核对后提交。',
          429: '请求过于频繁，请稍后重试。'
        };
        throw new PublicError(messages[response.status] || '服务暂时不可用，请核对当前状态。', response.status);
      }
      const result = await response.json(); assertEpoch(expectedEpoch); return result;
    } catch (error) {
      if (error instanceof PublicError) throw error;
      assertEpoch(expectedEpoch);
      throw new PublicError('连接中断或响应未完整收到，请核对当前状态。');
    } finally { clearTimeout(timeout); }
  }

  function identityName(id) { return snapshot?.users?.find(user => user.id === id)?.name || ui.shortID(id); }
  function resourceName(id) { return snapshot?.resources?.find(resource => resource.id === id)?.name || id || '资源未取得'; }
  function boolBadge(value, yes = '有效', no = '未授权') { return badge(value ? yes : no, value ? 'success' : 'neutral'); }
  function actionBadge(action) {
    if (action.state === 'READY') return badge(action.authorizationSource === 'HUMAN' ? '已批准，待显式恢复' : '已就绪，待显式恢复', 'info');
    return stateBadge('action', action.state);
  }
  function qualified(action) {
    return snapshot && actionStates.has(action.state) && action.state === 'PENDING_APPROVAL' && action.canReview === true &&
      action.requesterId !== snapshot.principalId && new Date(action.expiresAt).getTime() > Date.now();
  }
  function adminRequired(parent, label) { parent.append(notice(label + '需要管理员权限。当前身份可继续使用已授权的操作与本人审计。', 'neutral')); }
  function listPanel(title, description, headers, rows) { const section = panel(title, description); section.append(table(headers, rows, {label: title + '，可横向滚动'})); return section; }

  async function readState() {
    const expected = epoch, sequence = ++stateSeq;
    const next = await api('api/state', {}, expected);
    if (sequence !== stateSeq) throw stale();
    if (snapshot && snapshot.principalId !== next.principalId) { showLogin('浏览器身份已变化，请重新登录。'); throw stale(); }
    snapshot = next; csrf = next.csrf;
    $('bootState').hidden = true; $('login').hidden = true;
    for (const id of ['workspace', 'logout', 'sidebar', 'pageTools', 'mobileNav']) $(id).hidden = false;
    document.body.dataset.auth = 'ready';
    $('identity').textContent = (next.admin ? '管理员' : '当前身份') + ' · ' + identityName(next.principalId) + ' · ' + next.scopeId;
    $('identity').title = '身份 ' + next.principalId;
    $('version').textContent = '配置版本 ' + next.revision;
    seenPendingIds = new Set((next.actions || []).filter(a => a.state === 'PENDING_APPROVAL').map(a => a.actionId));
    pollPendingWrites(expected, false).catch(() => {});
    ensureApprovalPoll();
    renderSummary(); return next;
  }
  async function pollPendingWrites(expected, notifyNew) {
    try {
      const data = await api('api/v2/self-service/write-requests', {}, expected);
      if (epoch !== expected || !snapshot) return;
      const deferred = (data.writeRequests || []).filter(r => r.state === 'DEFERRED');
      const added = notifyNew ? deferred.filter(r => !seenPendingWriteIds.has(r.requestId)) : [];
      seenPendingWriteIds = new Set(deferred.map(r => r.requestId));
      pendingWriteCount = deferred.length;
      renderNav();
      if (added.length > 0) {
        const msg = '有 ' + added.length + ' 笔新的自助高危写操作待审批，请前往「自助访问」处理。';
        showMessage(msg, 'warning');
        ui.toast(msg);
        if (pages[page].render === renderSelfService) renderPage();
      }
    } catch (e) {}
  }
  function renderSummary() {
    if (!snapshot) return;
    const counts = [
      ['当前可见待审批', snapshot.actions.filter(action => action.state === 'PENDING_APPROVAL').length],
      ['当前可见操作', snapshot.actions.length],
      ['已配置资源', snapshot.resources.filter(resource => resource.configured).length + ' / ' + snapshot.resources.length]
    ];
    if (snapshot.admin && Array.isArray(snapshot.connectors)) {
      const enabledCount = snapshot.connectors.filter(c => c.enabled).length;
      const failedCount = snapshot.connectors.filter(c => c.testStatus === 'FAILED').length;
      counts.push(['已启用连接器', enabledCount + ' / ' + snapshot.connectors.length + (failedCount ? '（' + failedCount + ' 异常）' : '')]);
    }
    $('summary').replaceChildren(...counts.map(([label, value]) => { const item = el('div', null, 'summary-item'); item.append(el('span', label), el('strong', value)); return item; }));
  }
  function ensureApprovalPoll() {
    if (pollTimer) return;
    pollTimer = setInterval(async () => {
      if (!snapshot || document.hidden || pending) return;
      const expected = epoch;
      try {
        const next = await api('api/state', {}, expected);
        if (epoch !== expected || !snapshot || snapshot.principalId !== next.principalId) return;
        const currentPending = (next.actions || []).filter(a => a.state === 'PENDING_APPROVAL');
        const added = currentPending.filter(a => !seenPendingIds.has(a.actionId));
        snapshot = next; csrf = next.csrf;
        seenPendingIds = new Set(currentPending.map(a => a.actionId));
        renderSummary();
        renderNav();
        if (added.length > 0) {
          const msg = '有 ' + added.length + ' 笔新的高危操作待审批，请前往「操作与审批」处理。';
          showMessage(msg, 'warning');
          ui.toast(msg);
          if (page === 0 && !selectedID) renderPage();
        }
        await pollPendingWrites(expected, true);
      } catch (e) {}
    }, 30000);
  }
  function renderNav() {
    const pendingCount = snapshot ? (snapshot.actions || []).filter(action => action.state === 'PENDING_APPROVAL').length : 0;
    $('nav').replaceChildren(...pages.map(({label, glyph}, index) => {
      const item = el('button', null, 'nav-item'); item.type = 'button'; item.setAttribute('aria-label', label);
      if (index === page) item.setAttribute('aria-current', 'page');
      item.append(ui.icon(glyph), el('span', label));
      if (index === 0 && pendingCount > 0) {
        const countEl = el('em', pendingCount > 99 ? '99+' : String(pendingCount), 'nav-badge');
        countEl.setAttribute('aria-label', pendingCount + ' 笔待审批');
        item.append(countEl);
      }
      if (index === 1 && pendingWriteCount > 0) {
        const writeEl = el('em', pendingWriteCount > 99 ? '99+' : String(pendingWriteCount), 'nav-badge');
        writeEl.setAttribute('aria-label', pendingWriteCount + ' 笔自助高危写待审批');
        item.append(writeEl);
      }
      item.addEventListener('click', () => navigate(index)); return item;
    }));
  }
  function renderPage() {
    if (!snapshot) return;
    renderNav();
    const {label, eyebrow, description, render} = pages[page];
    $('page-title').textContent = label; $('pageEyebrow').textContent = eyebrow; $('pageDescription').textContent = description;
    $('content').replaceChildren();
    render($('content'));
    renderRecovery();
  }
  function closeMenu(focus) {
    document.body.dataset.menu = 'closed'; $('mobileNav').setAttribute('aria-expanded', 'false'); $('mobileNav').setAttribute('aria-label', '展开主导航');
    if (focus && !$('mobileNav').hidden) $('mobileNav').focus();
  }
  function navigate(index) {
    if (!snapshot) return;
    page = index; detailSeq++; detail = null; selectedID = ''; queueSearch = '';
    history.replaceState(null, '', location.pathname + location.search);
    closeMenu(false); renderPage(); $('page-title').focus();
  }
  function deepLinkID() {
    const id = new URLSearchParams(location.hash.slice(1)).get('action');
    return id && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(id) ? id : '';
  }
  async function refresh() {
    const beforePage = page, beforeID = selectedID;
    await readState();
    if (beforePage !== page) return;
    renderPage();
    if (page === 0 && beforeID) await selectAction(beforeID, false);
  }
  async function selectAction(id, focus = true) {
    if (!snapshot || page !== 0) return;
    const sequence = ++detailSeq, expected = epoch;
    selectedID = id; detail = null;
    history.replaceState(null, '', location.pathname + location.search + '#action=' + encodeURIComponent(id));
    updateQueueSelection();
    $('planSlot').replaceChildren(notice('正在读取当前申请与审批资格…'));
    $('decisionSlot').replaceChildren();
    try {
      const next = await api('api/actions/' + encodeURIComponent(id), {}, expected);
      if (sequence !== detailSeq || page !== 0 || selectedID !== id) throw stale();
      detail = next; renderDetail(); if (focus) $('requestTitle')?.focus({preventScroll: true});
    } catch (error) {
      if (error.silent) return;
      if (sequence === detailSeq && page === 0 && selectedID === id) $('planSlot').replaceChildren(notice(ui.errorText(error), 'warning', '申请尚未读取'));
      throw error;
    }
  }
  function updateQueueSelection() {
    for (const item of document.querySelectorAll('.queue-item')) item.setAttribute('aria-pressed', String(item.dataset.id === selectedID));
  }
  function renderApprovals(parent) {
    const layout = el('div', null, 'review-layout');
    const queue = panel('请求队列', '当前身份可见，最多 100 条。', 'request-queue');
    const search = field(queue, '筛选当前队列', 'search', {placeholder: '工具、状态或安全编号', value: queueSearch});
    const list = el('div', null, 'queue-list'); list.id = 'requestQueue';
    const draw = () => {
      const term = queueSearch.trim().toLowerCase();
      const actions = snapshot.actions.filter(action => [action.toolName, action.actionId, action.state, globalThis.MCPGuardUIStateLabels.action[action.state]?.label].join(' ').toLowerCase().includes(term));
      list.replaceChildren(...actions.map(action => {
        const item = el('button', null, 'queue-item'); item.type = 'button'; item.dataset.id = action.actionId;
        item.setAttribute('aria-pressed', String(action.actionId === selectedID));
        item.append(el('strong', action.toolName), actionBadge(action), el('small', identityName(action.requesterId) + ' · ' + ui.shortID(action.actionId)), el('small', '到期 ' + ui.date(action.expiresAt)));
        item.addEventListener('click', () => selectAction(action.actionId).catch(handleError)); return item;
      }));
      if (!actions.length) list.append(ui.empty(snapshot.actions.length ? '没有匹配的申请' : '暂无可见操作', '新的受控操作出现后，可刷新此列表。'));
    };
    search.addEventListener('input', () => { queueSearch = search.value; draw(); }); draw(); queue.append(list);
    const main = el('div', null, 'panel-stack'); main.id = 'planSlot';
    const decision = el('div'); decision.id = 'decisionSlot';
    layout.append(queue, main, decision); parent.append(layout);
    if (detail && detail.actionId === selectedID) renderDetail();
    else main.append(ui.empty(selectedID ? '正在核对申请' : '选择一条申请', '详情区会显示真实身份、资源、冻结参数和执行状态。', 'actions'));
  }
  function renderDetail() {
    if (!detail || page !== 0 || !$('planSlot')) return;
    const action = detail, name = resourceName(action.resourceId);
    const plan = el('section', null, 'mg-panel request-plan');
    const heading = el('div', null, 'request-heading');
    const titleGroup = el('div'); const title = el('h2', action.toolName); title.id = 'requestTitle'; title.tabIndex = -1;
    titleGroup.append(el('p', '冻结计划 / FROZEN PLAN', 'mg-eyebrow'), title, ui.copyID(action.actionId, '复制操作 ID'));
    heading.append(titleGroup, actionBadge(action)); plan.append(heading);
    const orbitPhase = ({PENDING_APPROVAL: '等待审批', READY: action.authorizationSource === 'HUMAN' ? '已批准' : '已就绪', EXECUTING: '执行中', SUCCEEDED: '已成功', FAILED: '请求失败', DENIED: '已拒绝', CANCELLED: '已取消', EXPIRED: '已到期', OUTCOME_UNKNOWN: '待核对'})[action.state] || '未确认';
    plan.append(ui.orbit({owner: identityName(action.requesterId), resource: name, phase: orbitPhase, description: action.state === 'PENDING_APPROVAL' ? '等待独立审批' : '以服务端状态为准'}));
    const brief = el('div', null, 'request-brief');
    brief.append(keyValues([['申请人', identityName(action.requesterId)], ['目标资源', name], ['数据范围', action.scopeId], ['到期时间', ui.date(action.expiresAt)]])); plan.append(brief);
    plan.append(ui.tabs([
      {label: '冻结参数', render: () => { const box = el('div'); box.append(el('h3', '冻结的请求参数'), notice('只读展示当前计划中的原始参数。修改参数需要原调用者重新申请。', 'neutral'), el('pre', JSON.stringify(action.arguments, null, 2), 'mg-code')); return box; }},
      {label: '状态与派发', render: () => { const box = el('div'); box.append(keyValues([['业务请求', action.requestStatus ? stateBadge('requestStatus', action.requestStatus) : badge('尚未取得结果', 'neutral')], ['派发状态', stateBadge('dispatch', action.dispatchState)], ['副作用状态', stateBadge('sideEffect', action.sideEffectStatus)], ['执行编号', action.executionId ? ui.copyID(action.executionId) : '尚未创建'], ['授权来源', action.authorizationSource === 'HUMAN' ? '独立人工审批' : action.authorizationSource === 'POLICY' ? '策略校验' : '尚未批准']])); box.append(notice('请求结果、派发状态与副作用分别展示。结果待核对时，先从原调用端查询状态。', 'warning')); return box; }},
      {label: '核对依据', render: () => { const box = el('div'); box.append(keyValues([['操作 ID', action.actionId], ['申请人 ID', action.requesterId], ['资源 ID', action.resourceId], ['计划版本', action.revision], ['计划摘要', action.planHash], ['创建时间', ui.date(action.createdAt)]])); box.append(notice('当前接口未提供变更前快照和完整审批历史；以上为本次读取的真实计划依据。', 'neutral')); return box; }}
    ]));
    $('planSlot').replaceChildren(plan);
    const decision = panel('审批决定', '仅对当前冻结计划生效。', 'decision-pane');
    decision.append(keyValues([['当前状态', actionBadge(action)], ['身份核对', action.requesterId === snapshot.principalId ? badge('本人申请', 'warning') : badge('独立身份', 'info')]]));
    if (qualified(action)) {
      decision.append(notice('批准只记录决定。申请人仍需在原调用端显式恢复执行。'));
      const actions = el('div', null, 'decision-actions');
      actions.append(button('批准', trigger => decide(action, 'APPROVE', trigger), {variant: 'primary', icon: 'check', action: 'approve'}), button('拒绝', trigger => decide(action, 'REJECT', trigger), {variant: 'danger', action: 'reject'}));
      decision.append(actions, el('p', '当前决定接口仅记录批准或拒绝，尚不接收审批说明。', 'mg-muted'));
    } else {
      const text = action.requesterId === snapshot.principalId ? '此为本人申请，不能自行审批。' : action.state === 'READY' ? '审批已记录。请由申请人在原调用端核对状态并显式恢复。' : action.state === 'OUTCOME_UNKNOWN' ? '执行结果待核对，请先查询原操作状态。' : '当前申请状态、有效期或身份资格不允许审批。';
      decision.append(notice(text, ['OUTCOME_UNKNOWN', 'PENDING_APPROVAL'].includes(action.state) ? 'warning' : 'neutral'));
    }
    decision.append(button('重新核对申请', () => selectAction(action.actionId, false), {icon: 'refresh'}));
    $('decisionSlot').replaceChildren(decision);
  }

  async function decide(action, vote, trigger) {
    const expected = epoch;
    if (pending) throw new PublicError('上一项提交尚未确认，请先核对或使用原请求重试。');
    if (!qualified(action)) throw new PublicError('审批资格或有效期已变化，请重新读取申请。');
    const confirmed = await ui.confirm({title: vote === 'APPROVE' ? '批准这份冻结计划' : '拒绝这份冻结计划', danger: vote === 'REJECT', confirmLabel: vote === 'APPROVE' ? '确认批准' : '确认拒绝',
      details: [['申请人', identityName(action.requesterId)], ['资源', resourceName(action.resourceId)], ['数据范围', action.scopeId], ['操作 ID', action.actionId], ['计划版本', action.revision], ['到期时间', ui.date(action.expiresAt)]],
      notice: '批准只记录决定，不会立即执行。提交前会再次核对计划版本与审批资格。', returnTo: trigger, canRestore: () => epoch === expected});
    assertEpoch(expected); if (!confirmed) return;
    const current = await api('api/actions/' + encodeURIComponent(action.actionId), {}, expected);
    if (!qualified(current) || current.revision !== action.revision || current.planHash !== action.planHash) {
      if (selectedID === action.actionId && page === 0) { detail = current; renderDetail(); }
      throw new PublicError('计划或审批资格已变化，请重新核对当前申请。', 409);
    }
    await submitCommand({path: 'api/actions/' + action.actionId + '/decision', method: 'POST', body: JSON.stringify({vote, planHash: action.planHash}), revision: action.revision,
      label: vote === 'APPROVE' ? '批准冻结计划' : '拒绝冻结计划', success: vote === 'APPROVE' ? '已批准，等待申请者显式恢复。' : '已拒绝。', target: action.actionId, key: crypto.randomUUID(), epoch: expected});
  }
  function configDetails(payload) {
    const keys = {resource: '资源', principalId: '用户 ID', groupId: '用户组 ID', toolName: '业务工具', scopeId: '数据范围', effect: '规则效果', name: '组名', enabled: '启用', canRead: '业务权限', admin: '控制台管理', allowed: '授权', pattern: '匹配表达式'};
    return Object.entries(payload).filter(([key]) => keys[key]).map(([key, value]) => [keys[key], typeof value === 'boolean' ? value ? '是' : '否' : value]);
  }
  async function configure(payload, trigger, revision) {
    const expected = epoch;
    if (pending) throw new PublicError('上一项提交尚未确认，请先核对或使用原请求重试。');
    const body = JSON.stringify(payload);
    const confirmed = await ui.confirm({title: '核对配置变更', details: [...configDetails(payload), ['配置版本', revision]], confirmLabel: '确认保存',
      notice: '配置变化会使相关旧审批计划失效，后续操作仍会校验当前权限。', returnTo: trigger, canRestore: () => epoch === expected});
    assertEpoch(expected); if (!confirmed) return;
    await submitCommand({path: 'api/config', method: 'PATCH', body, revision, label: '配置变更', success: '已保存。旧审批计划在配置变化后需要重新申请。', target: payload.resource || payload.toolName || payload.name || payload.principalId || payload.groupId, key: crypto.randomUUID(), epoch: expected});
  }
  async function submitCommand(command, retry = false) {
    assertEpoch(command.epoch);
    if (pending && (!retry || pending !== command || command.busy)) throw new PublicError('已有提交待确认，请先处理上一项请求。');
    pending = command; command.busy = true; command.uncertain = false; renderRecovery();
    let response;
    try {
      response = await api(command.path, {method: command.method, body: command.body, headers: {'If-Match': '"' + command.revision + '"', 'Idempotency-Key': command.key}}, command.epoch);
    } catch (error) {
      if (command.epoch !== epoch) throw stale();
      command.busy = false;
      if (!error.status || error.status >= 500) {
        command.uncertain = true; showMessage('提交响应未确认。请核对当前状态；需要重试时使用下方原请求，避免生成重复变更。', 'warning'); renderRecovery(); return;
      }
      pending = null; renderRecovery();
      if ([403, 409, 412].includes(error.status)) {
        // Do not rerender forms here: retain the draft until the user chooses to refresh.
        if (page === 0 && selectedID) await selectAction(selectedID, false).catch(handleError);
      }
      throw error;
    }
    assertEpoch(command.epoch); pending = null; renderRecovery();
    const outcome = typeof command.formatSuccess === 'function' ? command.formatSuccess(response) : {text: command.success, tone: 'success'};
    showMessage(outcome.text, outcome.tone || 'success'); ui.toast(outcome.text);
    try { await refresh(); }
    catch (error) { if (!error.silent) showMessage(outcome.text + ' 列表暂未刷新，请手动核对。', 'warning'); }
  }
  function renderRecovery() {
    const region = $('recoveryControls'); region.replaceChildren(); region.hidden = !pending;
    if (!pending) return;
    if (pending.busy) { region.append(badge('正在提交，请等待当前响应', 'info')); return; }
    const command = pending;
    region.append(button('核对当前状态', async () => { await refresh(); showMessage('已重新读取当前状态。原提交的响应仍待确认，可使用同一请求重试来核对幂等结果。', 'warning'); }, {icon: 'refresh'}),
      button('使用原请求重试', async trigger => {
        const expected = epoch;
        const confirmed = await ui.confirm({title: '重试尚未确认的管理请求', details: [['操作', command.label], ['目标', command.target], ['原版本', command.revision]],
          notice: '复用原请求内容、版本与幂等编号。只核对该管理请求，不恢复业务执行。', confirmLabel: '确认原请求重试', returnTo: trigger, canRestore: () => epoch === expected});
        assertEpoch(expected); if (confirmed) await submitCommand(command, true);
      }));
  }

  function renderResources(parent) {
    if (snapshot.admin && Array.isArray(snapshot.connectors)) renderConnectors(parent);
    const revision = snapshot.revision;
    parent.append(listPanel('资源目录', '“已配置”表示存在配置绑定，不代表本次已探测连接健康。', ['资源', '连接配置', '状态', '操作'], snapshot.resources.map(resource => {
      const title = el('div', null, 'resource-name'); title.append(ui.icon('database'), el('strong', resource.name));
      return [title, boolBadge(resource.configured, '已配置', '未配置'), boolBadge(resource.enabled, '启用', '停用'), snapshot.admin ? button(resource.enabled ? '停用' : '启用', trigger => configure({kind: 'resource', resource: resource.name, enabled: !resource.enabled}, trigger, revision), {small: true}) : '需要管理员权限'];
    })));
  }
  function renderConnectors(parent) {
    const drawer = el('div');
    drawer.hidden = true;
    drawer.setAttribute('aria-live', 'polite');
    let drawerSeq = 0;

    function closeDrawer() {
      drawerSeq++;
      drawer.hidden = true;
      drawer.replaceChildren();
    }

    function openDrawer(title, bodyNode) {
      drawer.hidden = false;
      const bar = el('div', null, 'connector-drawer-bar');
      bar.append(el('strong', title), button('收起', closeDrawer, {small: true}));
      drawer.replaceChildren(bar, bodyNode);
      drawer.scrollIntoView({behavior: motion ? 'smooth' : 'auto', block: 'nearest'});
    }

    async function showAudit(connector) {
      const expected = epoch, sequence = ++drawerSeq;
      openDrawer(connector.name + ' · 审计', notice('正在读取连接器审计…'));
      try {
        const result = await api('api/connectors/' + encodeURIComponent(connector.id) + '/events', {}, expected);
        if (!drawer.isConnected || sequence !== drawerSeq) return;
        openDrawer(connector.name + ' · 审计', listPanel(connector.name + ' · 审计', '', ['事件', '诊断码', '版本', '操作人', '时间'], result.events.map(event => [
          connectorEvents[event.type.replace(/^CONNECTOR_/, '')] || '连接器状态变更',
          event.detailCode ? (connectorProbeCodes[event.detailCode] || event.detailCode) : '—',
          String(event.revision),
          identityName(event.actorId), ui.date(event.at)
        ])));
      } catch (error) {
        if (!error.silent && drawer.isConnected && sequence === drawerSeq) {
          openDrawer(connector.name + ' · 审计', notice(ui.errorText(error), 'warning'));
        }
        throw error;
      }
    }

    async function showMetrics() {
      const expected = epoch, sequence = ++drawerSeq;
      openDrawer('连接器运行时治理指标', notice('正在读取运行时治理指标…'));
      try {
        const result = await api('api/connectors/metrics', {}, expected);
        if (!drawer.isConnected || sequence !== drawerSeq) return;
        const list = Array.isArray(result.metrics) ? result.metrics : [];
        const nameById = id => snapshot.connectors.find(c => c.id === id)?.name || ui.shortID(id);
        if (list.length === 0) {
          openDrawer('连接器运行时治理指标', notice('暂无连接器调用记录。执行工具调用后会展示实时并发、熔断状态与错误诊断。', 'info'));
          return;
        }
        openDrawer('连接器运行时治理指标', listPanel('连接器运行时治理指标', '展示版本、熔断状态、活跃并发、调用与失败/拒绝计数及最近错误码。',
          ['连接器', '版本', '熔断状态', '活跃并发', '总调用', '失败', '拒绝', '最近错误码'],
          list.map(m => {
            const [clabel, ctone] = circuitStates[m.circuitState] || [m.circuitState || '正常', 'neutral'];
            const errCode = m.lastErrorCode ? (connectorProbeCodes[m.lastErrorCode] || m.lastErrorCode) : '—';
            return [nameById(m.connectorId), 'v' + String(m.revision ?? 1), badge(clabel, ctone),
              String(m.inFlight ?? 0), String(m.totalCalls ?? 0), String(m.failures ?? 0),
              String(m.denied ?? 0), errCode];
          })));
      } catch (error) {
        if (!error.silent && drawer.isConnected && sequence === drawerSeq) {
          openDrawer('连接器运行时治理指标', notice(ui.errorText(error), 'warning'));
        }
        throw error;
      }
    }

    async function showEdit(connector) {
      const expected = epoch, sequence = ++drawerSeq;
      openDrawer(connector.name + ' · 编辑配置与轮换凭据', notice('正在读取当前连接器配置…'));
      try {
        const current = await api('api/connectors/' + encodeURIComponent(connector.id), {}, expected);
        if (!drawer.isConnected || sequence !== drawerSeq) return;
        let connection;
        const form = ui.form(connector.name + ' · 编辑配置与轮换凭据', '仅停用态可编辑。保存后会重置测试状态并递增版本号；凭据留空则保留原凭据。', '保存修改', async () => {
          const reqEpoch = epoch;
          if (pending) throw new PublicError('上一项提交尚未确认，请先处理。');
          const payload = {config: connection.readConfig()};
          const creds = connection.readCredentials();
          if (creds.secret || creds.username) payload.credentials = creds;
          connection.clearSecret();
          await submitCommand({
            path: 'api/connectors/' + encodeURIComponent(connector.id),
            method: 'PUT',
            body: JSON.stringify(payload),
            revision: current.revision ?? connector.revision,
            label: '更新连接器配置',
            success: '已更新配置，请重新测试连接。',
            target: connector.name,
            key: crypto.randomUUID(),
            epoch: reqEpoch
          });
        });
        const fields = el('div', null, 'connector-fields');
        form.fields.append(fields);
        connection = renderConnectorFields(fields, connector.type, {editing: true, initialConfig: current.config || {}});
        openDrawer(connector.name + ' · 编辑配置与轮换凭据', form.element);
      } catch (error) {
        if (!error.silent && drawer.isConnected && sequence === drawerSeq) {
          openDrawer(connector.name + ' · 编辑配置与轮换凭据', notice(ui.errorText(error), 'warning'));
        }
        throw error;
      }
    }

    async function showGrants(connector) {
      const expected = epoch, sequence = ++drawerSeq;
      openDrawer(connector.name + ' · 授权管理', notice('正在读取当前连接器授权…'));
      try {
        const current = await api('api/connectors/' + encodeURIComponent(connector.id), {}, expected);
        if (!drawer.isConnected || sequence !== drawerSeq) return;
        const existingPrincipals = new Set(Array.isArray(current.principalIds) ? current.principalIds : []);
        const existingGroups = new Set(Array.isArray(current.groupIds) ? current.groupIds : []);
        const users = snapshot.users.filter(user => user.enabled && user.canRead);
        const groups = (snapshot.groups || []).filter(group => group.enabled);
        const form = ui.form(connector.name + ' · 授权管理', '已预填当前生效授权，支持同时勾选直连 MCP 用户与用户组，提交将原子替换当前授权。', '保存授权', async () => {
          const reqEpoch = epoch;
          if (pending) throw new PublicError('上一项提交尚未确认，请先处理。');
          const principalIds = userChecks.filter(i => i.checked).map(i => i.value);
          const groupIds = groupChecks.filter(i => i.checked).map(i => i.value);
          if (principalIds.length === 0 && groupIds.length === 0) {
            throw new PublicError('请至少勾选一位 MCP 用户或一个用户组。', 400);
          }
          await submitCommand({
            path: 'api/connectors/' + encodeURIComponent(connector.id) + '/grants',
            method: 'PUT',
            body: JSON.stringify({principalIds, groupIds}),
            revision: current.revision ?? connector.revision,
            label: '更新连接器授权',
            success: '已更新连接器授权。',
            target: connector.name,
            key: crypto.randomUUID(),
            epoch: reqEpoch
          });
        });
        const userBox = el('fieldset', null, 'connector-audience');
        userBox.append(el('legend', '直连 MCP 用户'));
        const userList = el('div', null, 'connector-users');
        userBox.append(userList);
        const userChecks = users.map(u => {
          const input = field(userList, u.name, 'checkbox', {checked: existingPrincipals.has(u.id)});
          input.value = u.id;
          return input;
        });
        form.fields.append(userBox);
        let groupChecks = [];
        if (groups.length > 0) {
          const groupBox = el('fieldset', null, 'connector-audience');
          groupBox.append(el('legend', '授权用户组'));
          const groupList = el('div', null, 'connector-users');
          groupBox.append(groupList);
          groupChecks = groups.map(g => {
            const input = field(groupList, g.name, 'checkbox', {checked: existingGroups.has(g.id)});
            input.value = g.id;
            return input;
          });
          form.fields.append(groupBox);
        }
        openDrawer(connector.name + ' · 授权管理', form.element);
      } catch (error) {
        if (!error.silent && drawer.isConnected && sequence === drawerSeq) {
          openDrawer(connector.name + ' · 授权管理', notice(ui.errorText(error), 'warning'));
        }
        throw error;
      }
    }

    const typeLabel = kind => {
      const desc = Array.isArray(providerDescriptors) ? providerDescriptors.find(d => d.kind === kind) : null;
      if (desc?.label) return desc.label;
      return connectorTypes.find(item => item.value === kind)?.label || kind;
    };

    const rows = snapshot.connectors.map(connector => {
      const [label, tone] = connectorTestStates[connector.testStatus] || ['状态待核对', 'neutral'];
      const statusCell = el('div', null, 'table-actions');
      statusCell.append(badge(label, tone));
      if (connector.probeCode && connector.probeCode !== 'OK') {
        statusCell.append(badge(connectorProbeCodes[connector.probeCode] || connector.probeCode, 'warning'));
      }
      const actions = el('div', null, 'table-actions');
      const toggleLabel = connector.enabled ? '停用' : '启用';
      const canEnable = !connector.enabled && connector.testStatus === 'PASSED';
      const test = button('测试连接', trigger => connectorCommand(connector, 'test', trigger), {small: true});
      const toggle = button(toggleLabel, trigger => connectorCommand(connector, 'toggle', trigger), {small: true, variant: canEnable ? 'primary' : undefined});
      const edit = button('编辑', () => showEdit(connector), {small: true});
      const grants = button('授权', () => showGrants(connector), {small: true});
      const history = button('审计', () => showAudit(connector), {small: true});
      const archive = button('归档', trigger => connectorCommand(connector, 'archive', trigger), {small: true, variant: 'danger'});
      test.disabled = connector.enabled;
      edit.disabled = connector.enabled;
      archive.disabled = connector.enabled;
      if (connector.enabled) {
        test.title = '停用后可重新测试';
        edit.title = '停用后可编辑配置';
        archive.title = '停用后可归档';
      }
      toggle.disabled = !connector.enabled && connector.testStatus !== 'PASSED';
      for (const [control, action] of [[test, '测试连接'], [toggle, toggleLabel], [edit, '编辑配置'], [grants, '管理授权'], [history, '查看审计'], [archive, '归档']]) {
        control.setAttribute('aria-label', action + ' ' + connector.name);
      }
      actions.append(test, toggle, edit, grants, history, archive);
      const name = el('span', connector.name);
      name.dataset.connectorId = connector.id;
      return [name, typeLabel(connector.type), statusCell,
        connector.testedAt ? ui.date(connector.testedAt) : '—',
        boolBadge(connector.enabled, '已启用', '已停用'), actions];
    });
    const connectorPanel = listPanel('连接器', '新建后先测试连接，再启用给所选 MCP 用户或用户组。', ['名称', '类型', '测试状态', '最近测试', '启停状态', '操作'], rows);
    const toolbar = el('div', null, 'connector-toolbar');
    toolbar.append(button('查看运行时指标', () => showMetrics(), {small: true}));
    connectorPanel.append(toolbar);
    parent.append(connectorPanel, drawer);
    renderConnectorForm(parent);
  }
  function renderConnectorForm(parent) {
    const users = snapshot.users.filter(user => user.enabled && user.canRead);
    const groups = (snapshot.groups || []).filter(group => group.enabled);
    if (users.length === 0 && groups.length === 0) {
      parent.append(notice('没有可授权的 MCP 用户或用户组。请在「用户与权限」核对现有身份及业务权限。', 'warning'));
      return;
    }
    let connection;
    const form = ui.form('新增连接器', '', '保存连接器', async () => {
      const expected = epoch;
      if (pending) throw new PublicError('上一项提交尚未确认，请先处理。');
      const principalIds = access.filter(input => input.checked).map(input => input.value);
      const groupIds = groupAccess.filter(input => input.checked).map(input => input.value);
      if (principalIds.length === 0 && groupIds.length === 0) throw new PublicError('请至少勾选一位 MCP 用户或一个用户组。', 400);
      const connectorName = name.value.trim();
      if (!connectorName) throw new PublicError('请输入连接器名称。', 400);
      let request;
      try {
        request = api('api/connectors', {
          method: 'POST',
          headers: {'Idempotency-Key': crypto.randomUUID()},
          body: JSON.stringify({name: connectorName, type: type.value, principalIds, groupIds,
            config: connection.readConfig(), credentials: connection.readCredentials()})
        }, expected);
      } finally {
        connection.clearSecret();
      }
      try {
        await request;
      } catch (error) {
        if (error.silent || error.status && error.status < 500) throw error;
        // Resolve an uncertain save through the catalogue. Retrying never retains the submitted secret.
        try { await refresh(); }
        catch (failure) { if (failure.silent) throw failure; }
        assertEpoch(expected);
        throw new PublicError('新增请求的结果尚未确认。请核对连接器列表后再提交。');
      }
      assertEpoch(expected);
      showMessage('已保存连接器。请先测试连接。', 'success');
      try { await refresh(); }
      catch (error) { if (!error.silent) showMessage('已保存连接器，请刷新列表后测试。', 'warning'); }
    });
    const name = field(form.fields, '连接器名称', 'text', {required: true, maxLength: 100});
    const getChoices = () => {
      if (Array.isArray(providerDescriptors) && providerDescriptors.length > 0) {
        return providerDescriptors.map(desc => ({value: desc.kind, label: desc.label || desc.kind, port: desc.defaultPort}));
      }
      return connectorTypes.filter(item => item.value !== 'mysql' || snapshot.mysqlAvailable === true);
    };
    const type = field(form.fields, '连接器类型', 'select', {choices: getChoices()});
    if (!providerDescriptors) {
      const loadEpoch = epoch;
      api('api/connectors/providers', {}, loadEpoch).then(result => {
        if (loadEpoch !== epoch || !Array.isArray(result.providers) || result.providers.length === 0) return;
        providerDescriptors = result.providers;
        if (!type.isConnected) return;
        const prev = type.value;
        type.replaceChildren(...getChoices().map(c => {
          const opt = el('option', c.label);
          opt.value = c.value;
          return opt;
        }));
        if (getChoices().some(c => c.value === prev)) type.value = prev;
        refreshFields();
      }).catch(() => {});
    }
    const fields = el('div', null, 'connector-fields');
    form.fields.append(fields);
    const audience = el('fieldset', null, 'connector-audience');
    audience.append(el('legend', '可使用此连接器的 MCP 用户'));
    const userList = el('div', null, 'connector-users');
    audience.append(userList);
    const access = users.map(user => {
      const input = field(userList, user.name, 'checkbox');
      input.value = user.id;
      return input;
    });
    form.fields.append(audience);
    let groupAccess = [];
    if (groups.length > 0) {
      const groupBox = el('fieldset', null, 'connector-audience');
      groupBox.append(el('legend', '可使用此连接器的用户组（可选）'));
      const groupList = el('div', null, 'connector-users');
      groupBox.append(groupList);
      groupAccess = groups.map(group => {
        const input = field(groupList, group.name, 'checkbox');
        input.value = group.id;
        return input;
      });
      form.fields.append(groupBox);
    }
    function refreshFields() {
      connection?.clearSecret();
      fields.replaceChildren();
      connection = renderConnectorFields(fields, type.value);
    }
    type.addEventListener('change', refreshFields);
    refreshFields();
    parent.append(form.element);
  }
  function renderConnectorFields(parent, type, opts = {}) {
    const editing = Boolean(opts.editing);
    const initial = opts.initialConfig && typeof opts.initialConfig === 'object' ? opts.initialConfig : {};
    const config = [];
    const credentials = [];
    function input(list, key, label, kind, options = {}) {
      const merged = {...options};
      if (Object.prototype.hasOwnProperty.call(initial, key)) {
        if (kind === 'checkbox') merged.checked = Boolean(initial[key]);
        else merged.value = initial[key];
      }
      const control = field(parent, label, kind, merged);
      list.push([key, control]);
      return control;
    }

    const builtinKinds = new Set(['postgresql', 'mysql', 'redis', 'jenkins', 'kubernetes']);
    const descriptor = Array.isArray(providerDescriptors) ? providerDescriptors.find(d => d.kind === type) : null;
    let secretControl = null;

    if (!builtinKinds.has(type) && descriptor) {
      const renderSpec = (list, spec, isCred) => {
        const htmlKind = spec.type === 'boolean' ? 'checkbox' : spec.secret ? 'password' : spec.type || 'text';
        const options = {
          required: editing && isCred ? false : Boolean(spec.required),
          maxLength: spec.maxLength || undefined,
          hint: editing && spec.secret ? '留空则保留原凭据。' : spec.hint || undefined
        };
        if (htmlKind === 'checkbox' && typeof spec.default === 'boolean') options.checked = spec.default;
        else if (spec.default !== undefined && spec.default !== null) options.value = spec.default;
        const ctrl = input(list, spec.key, editing && spec.secret ? spec.label + '（留空保留原凭据）' : spec.label, htmlKind, options);
        if (htmlKind === 'number') {
          if (spec.min !== undefined) ctrl.min = String(spec.min);
          if (spec.max !== undefined) ctrl.max = String(spec.max);
          ctrl.step = '1';
        }
        if (spec.secret) {
          ctrl.autocomplete = 'new-password';
          secretControl = ctrl;
        }
      };
      for (const spec of (descriptor.configFields || [])) renderSpec(config, spec, false);
      for (const spec of (descriptor.credentialFields || [])) renderSpec(credentials, spec, true);
    } else {
      const defaultPort = connectorTypes.find(item => item.value === type)?.port;
      let tls;
      if (defaultPort) {
        input(config, 'host', '主机', 'text', {required: true, maxLength: 253});
        const port = input(config, 'port', '端口', 'number', {required: true, value: defaultPort});
        port.min = '1';
        port.max = '65535';
        port.step = '1';
        tls = input(config, 'tls', '使用 TLS', 'checkbox', {checked: true});
      } else {
        input(config, 'baseUrl', '服务地址', 'url', {required: true, maxLength: 2048});
      }
      if (type === 'postgresql') {
        input(config, 'database', '数据库', 'text', {required: true, maxLength: 63});
        input(config, 'schema', 'Schema', 'text', {required: true, maxLength: 63});
      } else if (type === 'mysql') {
        input(config, 'database', '数据库', 'text', {required: true, maxLength: 64,
          hint: '兼容 MySQL 5.6 / 5.7 / 8.0+；只开放该数据库的表目录与受限只读查询。'});
      } else if (type === 'redis') {
        input(config, 'keyPrefix', '允许的键前缀', 'text', {required: true, maxLength: 256});
        input(config, 'probeKey', '用于测试的键', 'text', {required: true, maxLength: 1024, hint: '使用已存在且符合允许前缀的键。'});
      } else if (type === 'jenkins') {
        input(config, 'folder', '任务目录', 'text', {required: true, maxLength: 512, value: '/', hint: '使用 / 表示根目录。'});
        input(config, 'allowBuilds', '允许提交构建审批', 'checkbox', {hint: '仅具备受控构建权限的 MCP 用户可提交，构建仍需由独立审批人批准。'});
      } else {
        input(config, 'namespace', '命名空间', 'text', {required: true, maxLength: 63});
        input(config, 'allowRestarts', '允许受控滚动重启', 'checkbox', {hint: '仅具备 k8s.rollout_restart 权限的 MCP 用户可提交，仍需独立审批人批准。'});
      }
      if (type !== 'kubernetes') {
        const userRequired = !editing && type !== 'redis';
        const userHint = type === 'redis' ? 'Redis 5.x 无 ACL 时可留空，6.0+ 填写 ACL 用户名。' : undefined;
        const user = input(credentials, 'username', '服务账号', 'text', {required: userRequired, maxLength: 256, hint: userHint});
        user.autocomplete = 'off';
      }
      const secretLabel = defaultPort ? '密码' : type === 'jenkins' ? 'API Token' : 'Bearer Token';
      secretControl = input(credentials, 'secret', editing ? secretLabel + '（留空保留原凭据）' : secretLabel, 'password', {required: !editing, maxLength: type === 'jenkins' ? 1024 : 8192});
      secretControl.autocomplete = 'new-password';
      const certificate = input(config, 'caCertificate', 'CA 证书（可选）', 'textarea', {hint: '仅在使用私有 CA 时填写 PEM 证书。', maxLength: 16384});
      if (tls) {
        const syncTls = () => {
          certificate.disabled = !tls.checked;
          certificate.parentElement.hidden = !tls.checked;
          if (!tls.checked) certificate.value = '';
        };
        tls.addEventListener('change', syncTls);
        syncTls();
      }
    }
    function values(controls) {
      return Object.fromEntries(controls.filter(([, control]) => !control.disabled && (control.type === 'checkbox' || control.value !== ''))
        .map(([key, control]) => [key, control.type === 'checkbox' ? control.checked :
          control.type === 'number' ? control.valueAsNumber : control.value]));
    }
    return {readConfig: () => values(config), readCredentials: () => values(credentials), clearSecret: () => { if (secretControl) secretControl.value = ''; }};
  }
  async function connectorCommand(connector, action, trigger) {
    const expected = epoch, path = 'api/connectors/' + encodeURIComponent(connector.id);
    const test = action === 'test', archive = action === 'archive', enabled = !connector.enabled;
    const label = test ? '测试连接' : archive ? '归档连接器' : enabled ? '启用连接器' : '停用连接器';
    if (!test) {
      const confirmed = await ui.confirm({
        title: label, details: [['连接器', connector.name], ['配置版本', connector.revision]],
        notice: archive ? '归档后连接器将不可用且释放名称，历史审计保留。' : undefined,
        confirmLabel: archive ? '确认归档' : enabled ? '确认启用' : '确认停用', returnTo: trigger, canRestore: () => epoch === expected
      });
      assertEpoch(expected);
      if (!confirmed) return;
    }
    await submitCommand({
      path: test ? path + '/test' : path,
      method: test ? 'POST' : archive ? 'DELETE' : 'PATCH',
      body: test ? '{}' : archive ? undefined : JSON.stringify({enabled}),
      revision: connector.revision,
      label,
      success: test ? '已记录连接测试结果。' : archive ? '连接器已归档。' : enabled ? '连接器已启用。' : '连接器已停用。',
      formatSuccess: test ? result => {
        if (result && result.testStatus === 'PASSED') {
          return {text: connector.name + ' 连接测试通过。', tone: 'success'};
        }
        const diag = result?.probeCode ? (connectorProbeCodes[result.probeCode] || result.probeCode) : '请查看审计记录';
        return {text: connector.name + ' 连接测试失败：' + diag + '。', tone: 'warning'};
      } : undefined,
      target: connector.name, key: crypto.randomUUID(), epoch: expected
    });
  }
  function renderRules(parent) {
    parent.append(notice('拒绝规则优先。受控写入始终需要他人审批；ALLOW 不能授予缺失的工具权限。', 'info'));
    if (!snapshot.admin) { adminRequired(parent, '规则管理'); return; }
    const revision = snapshot.revision;
    parent.append(listPanel('现有规则', '按已保存的真实规则展示。', ['工具', '效果', '匹配表达式', '状态', '操作'], snapshot.rules.map(rule => [rule.toolName, ({DENY: '拒绝', REQUIRE_APPROVAL: '需要审批', ALLOW: '允许'})[rule.effect] || rule.effect,
      el('span', rule.pattern || '全部参数', 'mg-code'), boolBadge(rule.enabled, '启用', '停用'), button(rule.enabled ? '停用' : '启用', trigger => configure({kind: 'rule', id: rule.id, toolName: rule.toolName, effect: rule.effect, pattern: rule.pattern, enabled: !rule.enabled}, trigger, revision), {small: true})])));
    let tool, effect, pattern;
    const form = ui.form('新增规则', '匹配表达式由服务端校验；空表达式匹配全部参数。', '保存规则', trigger => configure({kind: 'rule', id: crypto.randomUUID(), toolName: tool.value, effect: effect.value, pattern: pattern.value, enabled: true}, trigger, revision));
    tool = field(form.fields, '工具', 'select', {choices: tools});
    effect = field(form.fields, '效果', 'select', {choices: [{value: 'DENY', label: '拒绝'}, {value: 'REQUIRE_APPROVAL', label: '需要审批'}, {value: 'ALLOW', label: '允许'}]});
    pattern = field(form.fields, '参数匹配表达式', 'text', {maxLength: 512}); parent.append(form.element);
  }
  function userChoices() { return snapshot.users.map(user => ({value: user.id, label: user.name + ' · ' + user.scopeId})); }
  function showOneTimeSecrets(title, items) {
    const list = el('div', null, 'secret-reveal-list');
    for (const item of items) {
      const row = el('div', null, 'secret-reveal-row');
      const head = el('div', null, 'secret-reveal-head');
      head.append(el('strong', item.label), button('复制', async () => {
        await navigator.clipboard.writeText(String(item.value));
        ui.toast('已复制' + item.label + '。');
      }, {small: true, icon: 'copy'}));
      row.append(head, el('code', item.value, 'mg-code secret-value'));
      list.append(row);
    }
    return ui.confirm({
      title,
      content: list,
      notice: '明文凭据仅在本次展示一次，关闭弹窗后无法再次查看，请立即复制并妥善保存。',
      confirmLabel: '我已妥善保存',
    });
  }
  function renderIdentities(parent) {
    if (!snapshot.admin) { adminRequired(parent, '用户与权限管理'); return; }
    const revision = snapshot.revision;
    const section = panel('现有身份', '支持新建用户、编辑属性、轮换 MCP Token 及管理独立控制台登录账号。');
    const drawer = el('div', null, 'connector-drawer');
    drawer.hidden = true;
    const closeUserDrawer = () => { drawer.hidden = true; drawer.replaceChildren(); };
    const openUserDrawer = (title, bodyNode) => {
      drawer.hidden = false;
      const bar = el('div', null, 'connector-drawer-bar');
      bar.append(el('strong', title), button('收起', closeUserDrawer, {small: true}));
      drawer.replaceChildren(bar, bodyNode);
      drawer.scrollIntoView({behavior: motion ? 'smooth' : 'auto', block: 'nearest'});
    };

    const openCreateDrawer = () => {
      const expected = epoch;
      const enabledGroups = (snapshot.groups || []).filter(g => g.enabled);
      let nameIn, scopeIn, daysIn, canReadIn, adminIn, loginUserIn, loginPassIn, groupChecks = [];
      const form = ui.form('新建用户', '创建后会自动签发一次性 MCP Bearer Token；可选同步开通独立控制台账号。', '创建用户', async () => {
        const body = {
          displayName: nameIn.value.trim(),
          scopeId: scopeIn.value.trim(),
          canRead: canReadIn.checked,
          admin: adminIn.checked,
          expiresInDays: Number(daysIn.value || 90),
          groupIds: groupChecks.filter(c => c.checked).map(c => c.value),
        };
        if (loginUserIn.value.trim()) {
          body.consoleUsername = loginUserIn.value.trim();
          if (loginPassIn.value) body.consolePassword = loginPassIn.value;
        }
        const res = await api('api/users', {method: 'POST', headers: {'If-Match': '"' + revision + '"'}, body: JSON.stringify(body)}, expected);
        closeUserDrawer();
        await refresh();
        const secrets = [{label: 'MCP Bearer Token', value: res.token}];
        if (res.consolePassword) {
          secrets.push({label: '控制台登录账号', value: res.consoleUsername});
          secrets.push({label: '控制台初始密钥', value: res.consolePassword});
        }
        showMessage('已创建用户 ' + body.displayName + '。', 'success');
        await showOneTimeSecrets('新用户凭据已签发', secrets);
      });
      nameIn = field(form.fields, '显示名称', 'text', {required: true, maxLength: 100});
      scopeIn = field(form.fields, '数据范围（scopeId）', 'text', {required: true, maxLength: 32, value: 'demo_scope', hint: '小写字母开头，仅含小写字母、数字和下划线。'});
      daysIn = field(form.fields, 'Token 有效期（天）', 'number', {required: true, min: 1, max: 3650, value: '90'});
      canReadIn = field(form.fields, '允许业务调用（canRead）', 'checkbox', {checked: true});
      adminIn = field(form.fields, '授予控制台管理员', 'checkbox');
      loginUserIn = field(form.fields, '控制台登录用户名（可选）', 'text', {maxLength: 64, hint: '留空则不开通控制台登录；仅含字母、数字及 ._@-。'});
      loginPassIn = field(form.fields, '控制台初始密钥（可选，至少 12 位）', 'password', {maxLength: 128, hint: '留空将由服务端自动生成高强度随机密钥。'});
      if (enabledGroups.length > 0) {
        const gBox = el('fieldset', null, 'connector-audience');
        gBox.append(el('legend', '初始加入用户组（可选）'));
        const gList = el('div', null, 'connector-users');
        gBox.append(gList);
        groupChecks = enabledGroups.map(g => {
          const inp = field(gList, g.name, 'checkbox');
          inp.value = g.id;
          return inp;
        });
        form.fields.append(gBox);
      }
      openUserDrawer('新建用户', form.element);
    };

    const openEditDrawer = user => {
      const expected = epoch;
      const isSelf = user.id === snapshot.principalId;
      let nameIn, scopeIn, daysIn, enabledIn, canReadIn, adminIn;
      const form = ui.form('编辑用户 · ' + user.name, isSelf ? '当前身份不可停用自身或移除自身管理员权限。' : '停用后将立即吊销该用户的 MCP 调用与控制台会话。', '保存修改', async () => {
        const body = {
          displayName: nameIn.value.trim(),
          scopeId: scopeIn.value.trim(),
          enabled: enabledIn.checked,
          canRead: canReadIn.checked,
          admin: adminIn.checked,
        };
        if (daysIn.value && Number(daysIn.value) > 0) body.expiresInDays = Number(daysIn.value);
        await api('api/users/' + encodeURIComponent(user.id), {method: 'PATCH', headers: {'If-Match': '"' + revision + '"'}, body: JSON.stringify(body)}, expected);
        closeUserDrawer();
        await refresh();
        showMessage('已保存用户 ' + body.displayName + ' 的配置。', 'success');
      });
      nameIn = field(form.fields, '显示名称', 'text', {required: true, maxLength: 100, value: user.name});
      scopeIn = field(form.fields, '数据范围（scopeId）', 'text', {required: true, maxLength: 32, value: user.scopeId});
      daysIn = field(form.fields, '顺延有效期（天，留空不修改）', 'number', {min: 1, max: 3650});
      enabledIn = field(form.fields, '身份有效', 'checkbox', {checked: user.enabled, disabled: isSelf});
      canReadIn = field(form.fields, '业务权限有效', 'checkbox', {checked: user.canRead});
      adminIn = field(form.fields, '控制台管理员', 'checkbox', {checked: user.admin, disabled: isSelf});
      openUserDrawer('编辑用户 · ' + user.name, form.element);
    };

    const openRotateTokenDrawer = user => {
      const expected = epoch;
      let daysIn;
      const form = ui.form('轮换 MCP Token · ' + user.name, '轮换后旧 Token 将立即失效，使用旧 Token 的客户端需更新为新 Token。', '确认轮换并签发', async () => {
        const days = Number(daysIn.value) || 90;
        const res = await api('api/users/' + encodeURIComponent(user.id) + '/rotate-token', {
          method: 'POST', headers: {'If-Match': '"' + revision + '"'}, body: JSON.stringify({expiresInDays: days}),
        }, expected);
        closeUserDrawer();
        await refresh();
        showMessage('已为 ' + user.name + ' 签发新 MCP Token（有效期 ' + days + ' 天）。', 'success');
        await showOneTimeSecrets('MCP Token 已轮换', [{label: '新 MCP Bearer Token', value: res.token}]);
      });
      daysIn = field(form.fields, '新 Token 有效期（天）', 'number', {required: true, min: 1, max: 3650, value: 90});
      openUserDrawer('轮换 MCP Token · ' + user.name, form.element);
    };

    const openConsoleLoginDrawer = user => {
      const expected = epoch;
      const isSelf = user.id === snapshot.principalId;
      let enableIn, usernameIn, passwordIn, resetPassIn;
      const form = ui.form('控制台账号 · ' + user.name, '独立浏览器登录账号与 MCP Bearer Token 隔离；修改后将清除该用户的其他控制台会话。', '保存控制台账号', async () => {
        const body = {enabled: enableIn.checked};
        if (enableIn.checked) {
          body.username = usernameIn.value.trim();
          if (passwordIn.value) body.password = passwordIn.value;
          else if (resetPassIn.checked) body.resetPassword = true;
        }
        const res = await api('api/users/' + encodeURIComponent(user.id) + '/console-login', {
          method: 'POST', headers: {'If-Match': '"' + revision + '"'}, body: JSON.stringify(body),
        }, expected);
        closeUserDrawer();
        await refresh();
        if (res.enabled && res.consolePassword) {
          showMessage('已更新 ' + user.name + ' 的控制台登录凭据。', 'success');
          await showOneTimeSecrets('控制台登录凭据已更新', [
            {label: '控制台登录用户名', value: res.consoleUsername},
            {label: '新控制台登录密钥', value: res.consolePassword},
          ]);
        } else if (res.enabled) {
          showMessage('已更新 ' + user.name + ' 的控制台登录用户名（原密钥保持不变）。', 'success');
        } else {
          showMessage('已禁用 ' + user.name + ' 的控制台登录。', 'success');
        }
      });
      enableIn = field(form.fields, '开通独立控制台登录', 'checkbox', {checked: Boolean(user.hasConsoleLogin), disabled: isSelf});
      usernameIn = field(form.fields, '控制台登录用户名', 'text', {maxLength: 64, value: user.consoleUsername || ''});
      passwordIn = field(form.fields, user.hasConsoleLogin ? '新登录密钥（留空保留原密钥）' : '初始登录密钥（留空自动生成随机密钥）', 'password', {maxLength: 128});
      resetPassIn = field(form.fields, '自动重置并生成新随机密钥', 'checkbox', {checked: false});
      const syncFields = () => {
        usernameIn.required = enableIn.checked;
        usernameIn.parentElement.hidden = !enableIn.checked;
        passwordIn.parentElement.hidden = !enableIn.checked;
        resetPassIn.parentElement.hidden = !(enableIn.checked && user.hasConsoleLogin);
        if (!enableIn.checked) resetPassIn.checked = false;
      };
      enableIn.addEventListener('change', syncFields); syncFields();
      openUserDrawer('控制台账号 · ' + user.name, form.element);
    };

    const toggleUser = async (user, trigger) => {
      const next = !user.enabled;
      const ok = await ui.confirm({
        title: next ? '确认重新启用用户' : '确认停用用户',
        details: [['目标用户', user.name], ['目标状态', next ? '有效' : '停用']],
        notice: next ? '启用后该用户可恢复 MCP 调用与登录。' : '停用后该用户的 MCP Token 与控制台会话将立即失效。',
        confirmLabel: next ? '确认启用' : '确认停用',
        danger: !next,
        trigger,
      });
      if (!ok) return;
      await api('api/users/' + encodeURIComponent(user.id), {
        method: 'PATCH',
        headers: {'If-Match': '"' + revision + '"'},
        body: JSON.stringify({displayName: user.name, scopeId: user.scopeId, enabled: next, canRead: user.canRead, admin: user.admin}),
      }, epoch);
      await refresh();
      showMessage((next ? '已启用用户 ' : '已停用用户 ') + user.name + '。', 'success');
    };

    const toolbar = el('div', null, 'section-toolbar');
    toolbar.append(button('新建用户', openCreateDrawer, {variant: 'primary', small: true}));
    section.append(toolbar);

    section.append(table(['用户', '数据范围', '身份状态', '业务权限', '管理权限', '有效期', '控制台账号', '操作'], snapshot.users.map(user => {
      const isSelf = user.id === snapshot.principalId;
      const actions = el('div', null, 'table-actions');
      const isExpired = Boolean(user.expiresAt && new Date(user.expiresAt).getTime() <= Date.now());
      actions.append(
        button('编辑', () => openEditDrawer(user), {small: true}),
        button('轮换 Token', () => openRotateTokenDrawer(user), {small: true}),
        button('控制台账号', () => openConsoleLoginDrawer(user), {small: true}),
        button(user.enabled ? '停用' : '启用', trigger => toggleUser(user, trigger), {small: true, variant: user.enabled ? 'danger' : 'primary', disabled: isSelf}),
      );
      return [
        user.name,
        user.scopeId,
        !user.enabled ? badge('停用', 'neutral') : isExpired ? badge('已过期', 'warning') : badge('有效', 'success'),
        boolBadge(user.canRead),
        user.admin ? badge('管理员', 'info') : badge('普通身份', 'neutral'),
        user.expiresAt ? ui.date(user.expiresAt) : '—',
        user.hasConsoleLogin ? badge(user.consoleUsername || '已开通', 'success') : badge('未开通', 'neutral'),
        actions,
      ];
    }), {label: '现有身份，可横向滚动'}));
    section.append(drawer);
    parent.append(section);

    let user, kind, tool, resource, allowed;
    const grants = ui.form('工具及审批授权', '切换目标时显示其当前直接授权。用户组授权在下方分别管理。', '保存授权', trigger => configure(kind.value === 'grant' ? {kind: 'grant', principalId: user.value, toolName: tool.value, allowed: allowed.checked} : kind.value === 'reviewer' ? {kind: 'reviewer', principalId: user.value, resource: resource.value, allowed: allowed.checked} : {kind: 'member', principalId: user.value, admin: allowed.checked}, trigger, revision));
    user = field(grants.fields, '用户', 'select', {choices: userChoices()});
    kind = field(grants.fields, '权限类型', 'select', {choices: [{value: 'grant', label: '业务工具'}, {value: 'reviewer', label: '资源审批'}, {value: 'member', label: '控制台管理'}]});
    tool = field(grants.fields, '业务工具', 'select', {choices: tools}); resource = field(grants.fields, '审批资源', 'select', {choices: snapshot.resources.map(item => item.name)}); allowed = field(grants.fields, '授权', 'checkbox');
    const fillGrant = () => {
      tool.parentElement.hidden = kind.value !== 'grant'; resource.parentElement.hidden = kind.value !== 'reviewer';
      allowed.checked = kind.value === 'grant' ? Boolean(snapshot.grants.find(item => item.principalId === user.value && item.toolName === tool.value)?.allowed) : kind.value === 'reviewer' ? Boolean(snapshot.reviewers.find(item => item.principalId === user.value && item.resource === resource.value)?.allowed) : Boolean(snapshot.users.find(item => item.id === user.value)?.admin);
      grants.submit.disabled = kind.value === 'member' && user.value === snapshot.principalId;
    };
    for (const input of [user, kind, tool, resource]) input.addEventListener('change', fillGrant); fillGrant();
    parent.append(grants.element);
    parent.append(listPanel('现有工具授权', '直接授予用户的业务工具权限。', ['用户', '工具', '授权'], snapshot.grants.map(grant => [identityName(grant.principalId), grant.toolName, boolBadge(grant.allowed)])),
      listPanel('现有审批授权', '直接授予用户的资源审批资格，仍禁止审批本人申请。', ['用户', '资源', '授权'], snapshot.reviewers.map(grant => [identityName(grant.principalId), grant.resource, boolBadge(grant.allowed)])));
    renderGroups(parent, revision);
  }
  function renderGroups(parent, revision) {
    const groups = snapshot.groups || [], groupName = id => groups.find(group => group.id === id)?.name || ui.shortID(id);
    parent.append(listPanel('用户组', '新组以停用状态创建，完成授权核对后再启用。', ['组名', '状态', '操作'], groups.map(group => [group.name, boolBadge(group.enabled, '启用', '停用'), button(group.enabled ? '停用' : '启用', trigger => configure({kind: 'group', id: group.id, name: group.name, enabled: !group.enabled}, trigger, revision), {small: true})])));
    const grid = el('div', null, 'management-grid'); let name;
    const create = ui.form('创建用户组', '组名会作为普通文本显示。', '创建用户组', trigger => configure({kind: 'group', id: crypto.randomUUID(), name: name.value, enabled: false}, trigger, revision));
    name = field(create.fields, '新组名', 'text', {required: true, maxLength: 100}); grid.append(create.element);
    if (groups.length) {
      let group, kind, user, tool, resource, allowed;
      const form = ui.form('调整用户组配置', '成员、业务工具和资源审批授权分别保存。', '保存组配置', trigger => configure(kind.value === 'groupMember' ? {kind: kind.value, groupId: group.value, principalId: user.value, allowed: allowed.checked} : kind.value === 'groupGrant' ? {kind: kind.value, groupId: group.value, toolName: tool.value, allowed: allowed.checked} : {kind: kind.value, groupId: group.value, resource: resource.value, allowed: allowed.checked}, trigger, revision));
      group = field(form.fields, '用户组', 'select', {choices: groups.map(item => ({value: item.id, label: item.name}))});
      kind = field(form.fields, '操作类型', 'select', {choices: [{value: 'groupMember', label: '组成员'}, {value: 'groupGrant', label: '组工具权限'}, {value: 'groupReviewer', label: '组审批权限'}]});
      user = field(form.fields, '用户', 'select', {choices: userChoices()}); tool = field(form.fields, '工具', 'select', {choices: tools}); resource = field(form.fields, '资源', 'select', {choices: snapshot.resources.map(item => item.name)}); allowed = field(form.fields, '加入或授权', 'checkbox');
      const fill = () => {
        user.parentElement.hidden = kind.value !== 'groupMember'; tool.parentElement.hidden = kind.value !== 'groupGrant'; resource.parentElement.hidden = kind.value !== 'groupReviewer';
        allowed.checked = kind.value === 'groupMember' ? snapshot.groupMembers.some(item => item.groupId === group.value && item.principalId === user.value) : kind.value === 'groupGrant' ? Boolean(snapshot.groupGrants.find(item => item.groupId === group.value && item.toolName === tool.value)?.allowed) : Boolean(snapshot.groupReviewers.find(item => item.groupId === group.value && item.resource === resource.value)?.allowed);
      };
      for (const input of [group, kind, user, tool, resource]) input.addEventListener('change', fill); fill(); grid.append(form.element);
    }
    parent.append(grid, listPanel('用户组成员', '当前已保存的成员关系。', ['用户组', '成员'], (snapshot.groupMembers || []).map(item => [groupName(item.groupId), identityName(item.principalId)])),
      listPanel('用户组授权', '组工具权限与组审批权限分别展示。', ['用户组', '授权类型', '目标', '授权'], [...(snapshot.groupGrants || []).map(item => [groupName(item.groupId), '业务工具', item.toolName, boolBadge(item.allowed)]), ...(snapshot.groupReviewers || []).map(item => [groupName(item.groupId), '资源审批', item.resource, boolBadge(item.allowed)])]));
  }
  function renderAudit(parent) {
    const section = panel('本人审计记录', '仅显示当前身份的事件；序号与游标以十进制字符串传递。');
    const toolbar = el('div', null, 'audit-toolbar');
    const load = button(audit.ended ? '已到当前末尾' : audit.loaded ? '读取下一页' : '读取本人事件', async () => {
      if (audit.busy || audit.ended) return;
      const expected = epoch, current = audit, after = audit.after; current.busy = true;
      try {
        const data = await api('api/audit?after=' + encodeURIComponent(after) + '&limit=25', {}, expected);
        if (current !== audit) throw stale();
        current.rows.push(...data.events); current.after = data.nextAfter; current.loaded = true; current.ended = data.events.length < 25; current.busy = false;
        if (pages[page].render === renderAudit) renderPage();
        showMessage('已读取 ' + data.events.length + ' 条本人事件。', 'success');
      } finally { current.busy = false; }
    }, {disabled: audit.ended || audit.busy, icon: 'history'});
    toolbar.append(el('span', audit.loaded ? '已载入 ' + audit.rows.length + ' 条 · 游标 ' + audit.after : '尚未读取事件', 'mg-muted'), load); section.append(toolbar);
    if (audit.loaded) section.append(table(['序号', '事件', '操作 ID', '时间'], audit.rows.map(event => [el('span', event.seq, 'mg-code'), event.eventType, event.actionId ? ui.copyID(event.actionId) : '—', ui.date(event.createdAt)]), {empty: '当前没有本人事件', label: '本人审计记录，可横向滚动'}));
    else section.append(ui.empty('等待首次读取', '点击读取本人事件后显示真实记录。', 'history'));
    parent.append(section);
  }
  function renderSettings(parent) {
    const grid = el('div', null, 'settings-grid');
    const identity = panel('身份接入', '浏览器会话独立于 coding 客户端的 MCP 身份。');
    identity.append(keyValues([['当前模式', '本机身份'], ['企业 SSO', snapshot.sso === 'PENDING_PROVIDER_SELECTION' ? badge('待选择身份源', 'neutral') : badge('状态待核对', 'warning')], ['身份 ID', ui.copyID(snapshot.principalId)], ['数据范围', snapshot.scopeId]]));
    const dbChannels = Array.isArray(snapshot.notificationChannels) ? snapshot.notificationChannels : [];
    const enabledDbCount = dbChannels.filter(ch => ch.enabled).length;
    const totalEnabled = enabledDbCount + (snapshot.legacyTelegramConfigured ? 1 : 0);
    const notification = panel('高危审批通知渠道', '支持飞书、企业微信、钉钉、Telegram 与自定义 Webhook；审批操作可独立于通知送达进行。');
    notification.append(
      boolBadge(snapshot.notificationConfigured, snapshot.admin ? ('已启用 ' + totalEnabled + ' 个渠道') : '已配置', '尚未启用通知渠道'),
      notice('通知只包含安全摘要和控制台入口，不发送业务参数、登录凭据或审批验证码。', 'neutral')
    );
    grid.append(identity, notification); parent.append(grid);

    if (snapshot.admin) {
      const chPanel = panel('审批通知渠道管理', '渠道密钥使用 Vault 加密落库，保存后不再回显明文；可随时发起连通性测试。');
      const chDrawer = el('div'); chDrawer.hidden = true; chDrawer.setAttribute('aria-live', 'polite');
      const closeChannelDrawer = () => { chDrawer.hidden = true; chDrawer.replaceChildren(); };
      const openChannelDrawer = (title, bodyNode) => {
        chDrawer.hidden = false;
        const bar = el('div', null, 'connector-drawer-bar');
        bar.append(el('strong', title), button('收起', closeChannelDrawer, {small: true}));
        chDrawer.replaceChildren(bar, bodyNode);
        chDrawer.scrollIntoView({behavior: motion ? 'smooth' : 'auto', block: 'nearest'});
      };

      const openChannelForm = existing => {
        const editing = Boolean(existing);
        const expected = epoch;
        let nameIn, kindIn, enabledIn, urlIn, secretIn, clearSecretIn, botTokenIn, chatIdIn;
        const form = ui.form(editing ? ('编辑通知渠道 · ' + existing.name) : '新增通知渠道',
          editing ? 'Webhook URL、Bot Token 与加签密钥留空则保留现有加密配置。' : '仅允许 HTTPS 出站地址，自动拦截内网与元数据地址。',
          editing ? '保存渠道配置' : '创建通知渠道',
          async () => {
            const kind = editing ? existing.kind : kindIn.value;
            const payload = {name: nameIn.value.trim(), enabled: enabledIn.checked};
            if (!editing) payload.kind = kind;
            if (kind === 'telegram') {
              if (botTokenIn.value.trim()) payload.botToken = botTokenIn.value.trim();
              if (chatIdIn.value.trim()) payload.chatId = chatIdIn.value.trim();
            } else {
              if (urlIn.value.trim()) payload.webhookUrl = urlIn.value.trim();
              if (kind !== 'wecom') {
                if (clearSecretIn && clearSecretIn.checked) payload.clearSecret = true;
                else if (secretIn.value) payload.secret = secretIn.value;
              }
            }
            if (editing) {
              await api('api/notification-channels/' + encodeURIComponent(existing.id), {method: 'PATCH', body: JSON.stringify(payload)}, expected);
            } else {
              await api('api/notification-channels', {method: 'POST', body: JSON.stringify(payload)}, expected);
            }
            closeChannelDrawer();
            await refresh();
            showMessage((editing ? '已更新通知渠道 ' : '已创建通知渠道 ') + payload.name + '。', 'success');
          });
        nameIn = field(form.fields, '渠道名称', 'text', {required: true, maxLength: 100, value: existing?.name || '', placeholder: '例如：安全值班飞书群'});
        if (!editing) {
          kindIn = field(form.fields, '渠道类型', 'select', {choices: [
            {value: 'feishu', label: '飞书机器人（交互卡片）'},
            {value: 'wecom', label: '企业微信机器人（Markdown）'},
            {value: 'dingtalk', label: '钉钉机器人（Markdown）'},
            {value: 'telegram', label: 'Telegram Bot'},
            {value: 'webhook', label: '通用 Webhook（JSON + HMAC）'}
          ]});
        }
        urlIn = field(form.fields, 'Webhook URL（HTTPS）', 'url', {maxLength: 2048, placeholder: editing ? '留空则保留原地址' : 'https://...'});
        secretIn = field(form.fields, '加签 / HMAC 密钥（可选）', 'password', {maxLength: 512, placeholder: editing ? (existing.hasSecret ? '已配置，留空保持不变' : '可选，留空不加签') : '可选'});
        if (editing && existing.hasSecret && (existing.kind === 'feishu' || existing.kind === 'dingtalk' || existing.kind === 'webhook')) {
          clearSecretIn = field(form.fields, '清除已有加签密钥', 'checkbox', {checked: false});
        }
        botTokenIn = field(form.fields, 'Telegram Bot Token', 'password', {maxLength: 256, placeholder: editing ? '留空则保留原 Token' : '123456:ABC-DEF...'});
        chatIdIn = field(form.fields, 'Telegram Chat ID', 'text', {maxLength: 128, placeholder: editing ? '留空则保留原 Chat ID' : '-1001234567890'});
        enabledIn = field(form.fields, '启用该通知渠道', 'checkbox', {checked: editing ? existing.enabled : true});

        const syncKindFields = () => {
          const kind = editing ? existing.kind : kindIn.value;
          const isTg = kind === 'telegram';
          const hasSecretField = kind === 'feishu' || kind === 'dingtalk' || kind === 'webhook';
          urlIn.parentElement.hidden = isTg;
          urlIn.required = !isTg && !editing;
          secretIn.parentElement.hidden = !hasSecretField;
          botTokenIn.parentElement.hidden = !isTg;
          botTokenIn.required = isTg && !editing;
          chatIdIn.parentElement.hidden = !isTg;
          chatIdIn.required = isTg && !editing;
        };
        if (kindIn) kindIn.addEventListener('change', syncKindFields);
        syncKindFields();
        openChannelDrawer(editing ? ('编辑渠道 · ' + existing.name) : '新增通知渠道', form.element);
      };

      const testChannel = async (ch, trigger) => {
        if (trigger) trigger.disabled = true;
        try {
          const res = await api('api/notification-channels/' + encodeURIComponent(ch.id) + '/test', {method: 'POST', body: '{}'}, epoch);
          await refresh();
          if (res.ok) showMessage('测试消息已发送至「' + ch.name + '」。', 'success');
          else showMessage('测试发送失败（' + ch.name + '）：' + (res.error || '目标拒绝或不可达'), 'warning');
        } finally { if (trigger) trigger.disabled = false; }
      };

      const toggleChannel = async (ch, trigger) => {
        if (trigger) trigger.disabled = true;
        try {
          await api('api/notification-channels/' + encodeURIComponent(ch.id), {method: 'PATCH', body: JSON.stringify({enabled: !ch.enabled})}, epoch);
          await refresh();
          showMessage((!ch.enabled ? '已启用渠道 ' : '已停用渠道 ') + ch.name + '。', 'success');
        } finally { if (trigger) trigger.disabled = false; }
      };

      const deleteChannel = async (ch, trigger) => {
        const ok = await ui.confirm({
          title: '确认删除通知渠道',
          details: [['渠道名称', ch.name], ['渠道类型', channelKindLabels[ch.kind] || ch.kind]],
          notice: '删除后该渠道将不再接收新的高危审批通知。',
          confirmLabel: '确认删除',
          danger: true,
          trigger,
        });
        if (!ok) return;
        await api('api/notification-channels/' + encodeURIComponent(ch.id), {method: 'DELETE'}, epoch);
        await refresh();
        showMessage('已删除通知渠道 ' + ch.name + '。', 'success');
      };

      const toolbar = el('div', null, 'section-toolbar');
      toolbar.append(button('新增渠道', () => openChannelForm(null), {variant: 'primary', small: true}));
      chPanel.append(toolbar);
      chPanel.append(table(['渠道名称', '类型', '目标摘要', '状态', '最近测试', '最近测试时间', '操作'], dbChannels.map(ch => {
        const [tLabel, tTone] = channelTestStates[ch.lastTestStatus] || ['未测试', 'neutral'];
        const testCell = el('div', null, 'channel-test-cell');
        const testBadge = badge(tLabel, tTone);
        if (ch.lastTestError) testBadge.title = ch.lastTestError;
        testCell.append(testBadge);
        if (ch.lastTestStatus === 'FAILED' && ch.lastTestError) {
          const shortErr = ch.lastTestError.length > 80 ? ch.lastTestError.slice(0, 80) + '…' : ch.lastTestError;
          const errNote = el('small', shortErr, 'channel-test-error');
          errNote.title = ch.lastTestError;
          testCell.append(errNote);
        }
        const actions = el('div', null, 'table-actions');
        actions.append(
          button('测试发送', trigger => testChannel(ch, trigger), {small: true}),
          button('编辑', () => openChannelForm(ch), {small: true}),
          button(ch.enabled ? '停用' : '启用', trigger => toggleChannel(ch, trigger), {small: true}),
          button('删除', trigger => deleteChannel(ch, trigger), {small: true, variant: 'danger'})
        );
        return [
          ch.name,
          badge(channelKindLabels[ch.kind] || ch.kind, 'info'),
          el('span', ch.targetHint || '—', 'mg-code'),
          boolBadge(ch.enabled, '启用', '停用'),
          testCell,
          ch.lastTestedAt ? ui.date(ch.lastTestedAt) : '—',
          actions
        ];
      }), {empty: '尚未配置通知渠道，点击右上角「新增渠道」接入飞书、企微、钉钉、Telegram 或 Webhook。', label: '审批通知渠道列表，可横向滚动'}));
      chPanel.append(chDrawer);
      parent.append(chPanel);
    }

    if (snapshot.hasDbConsoleLogin) {
      let curPass, newPass, confirmPass;
      const pwdForm = ui.form('修改控制台登录密钥', '仅对数据库托管的独立控制台账号生效；修改后将清除其他浏览器会话。', '更新登录密钥', async () => {
        if (newPass.value.length < 12) throw new PublicError('新登录密钥长度至少为 12 位。', 400);
        if (newPass.value !== confirmPass.value) throw new PublicError('两次输入的新登录密钥不一致。', 400);
        await api('api/me/password', {method: 'POST', body: JSON.stringify({currentPassword: curPass.value, newPassword: newPass.value})}, epoch);
        curPass.value = ''; newPass.value = ''; confirmPass.value = '';
        showMessage('控制台登录密钥已更新。', 'success');
      });
      curPass = field(pwdForm.fields, '当前登录密钥', 'password', {required: true, maxLength: 128});
      newPass = field(pwdForm.fields, '新登录密钥（至少 12 位）', 'password', {required: true, maxLength: 128});
      confirmPass = field(pwdForm.fields, '确认新登录密钥', 'password', {required: true, maxLength: 128});
      parent.append(pwdForm.element);
    }
    if (snapshot.admin) parent.append(listPanel('通知投递', '以下是当前管理视图中的真实投递记录。', ['操作 ID', '投递状态', '尝试次数', '下次尝试', '最近错误'], (snapshot.notifications || []).map(item => [ui.copyID(item.actionId), badge(({PENDING: '待投递', SENDING: '投递中', SENT: '已送达', FAILED: '投递失败', SUPERSEDED: '已被后续状态替代'})[item.state] || '状态待核对', item.state === 'SENT' ? 'success' : 'warning'), item.attempts, item.nextAt ? ui.date(item.nextAt) : '—', item.lastError || '—'])));
    else parent.append(notice('通知投递明细需要管理员权限。当前身份仅能查看接入配置状态。', 'neutral'));
  }
  function handleError(error) {
    if (error?.silent) return;
    showMessage(ui.errorText(error), 'warning');
  }

  ui.setErrorHandler(handleError);
  $('navToggle').append(ui.icon('menu')); $('refresh').prepend(ui.icon('refresh'));
  $('navToggle').addEventListener('click', () => {
    const expanded = document.body.dataset.nav !== 'expanded'; document.body.dataset.nav = expanded ? 'expanded' : 'compact';
    $('navToggle').setAttribute('aria-expanded', String(expanded)); $('navToggle').setAttribute('aria-label', expanded ? '收起主导航文字' : '展开主导航文字');
  });
  $('mobileNav').addEventListener('click', () => {
    const open = document.body.dataset.menu !== 'open'; document.body.dataset.menu = open ? 'open' : 'closed';
    $('mobileNav').setAttribute('aria-expanded', String(open)); $('mobileNav').setAttribute('aria-label', open ? '收起主导航' : '展开主导航');
  });
  document.addEventListener('keydown', event => { if (event.key === 'Escape' && !ui.dialogOpen() && document.body.dataset.menu === 'open') closeMenu(true); });
  $('motionToggle').addEventListener('click', () => {
    motion = !motion; document.body.dataset.motion = motion ? 'on' : 'off'; $('motionToggle').setAttribute('aria-pressed', String(motion)); $('motionToggle').textContent = motion ? '暂停背景动效' : '恢复背景动效';
  });
  document.addEventListener('visibilitychange', () => { document.body.dataset.paused = String(document.hidden); });
  $('loginForm').addEventListener('submit', event => {
    event.preventDefault(); if (!$('loginForm').reportValidity()) return;
    ui.runButton($('loginSubmit'), async () => {
      const expected = epoch, username = $('username').value, password = $('password').value;
      try {
        await api('login', {method: 'POST', body: JSON.stringify({username, password})}, expected);
        $('password').value = ''; await readState(); renderPage(); showMessage('已登录。', 'success');
        const id = deepLinkID(); if (id) await selectAction(id, false);
      } finally { $('password').value = ''; }
    });
  });
  $('refresh').addEventListener('click', () => ui.runButton($('refresh'), async () => { await refresh(); if (!pending) showMessage('已读取当前身份下的最新状态。', 'success'); }));
  $('logout').addEventListener('click', () => ui.runButton($('logout'), async () => {
    let confirmed = false;
    try { await api('api/logout', {method: 'POST', body: '{}'}); confirmed = true; }
    finally { showLogin(confirmed ? undefined : '本地视图已清空，服务端退出响应未确认。请重新登录后核对会话。'); if (confirmed) showMessage('已退出。', 'success'); $('username').focus(); }
  }));
  window.addEventListener('hashchange', () => {
    if (!snapshot) return;
    const id = deepLinkID(); if (id) { page = 0; renderPage(); selectAction(id).catch(handleError); }
  });
  window.addEventListener('pageshow', event => {
    if (event.persisted) { showLogin('页面已恢复，请重新确认浏览器身份。'); }
  });
  readState().then(async () => { renderPage(); const id = deepLinkID(); if (id) await selectAction(id, false); }).catch(error => {
    if (error.silent) return;
    showLogin('暂时无法确认浏览器会话，可使用独立凭据重新登录。');
  });

  async function decideWrite(id, approve, trigger) {
    if (trigger) trigger.disabled = true;
    try {
      await api('api/v2/self-service/write-requests/' + encodeURIComponent(id) + '/decisions', {method: 'POST', body: JSON.stringify({approve, reason: ''})});
      showMessage(approve ? '已记录批准决定（派发仍需申请人 resume）。' : '已记录拒绝决定。', 'success');
      await pollPendingWrites(epoch, false);
      if (pages[page].render === renderSelfService) renderPage();
    } catch (error) {
      showMessage(error.publicMessage || '决定未能记录。', 'danger');
    } finally { if (trigger) trigger.disabled = false; }
  }
  async function renderSelfService(parent) {
    parent.append(notice('v0.2 自助访问：数据来自服务端真实 API；不显示原生秘密、包内容或计划正文。', 'info'));
    let resources = [], credentials = [], revocations = [], writes = [];
    try { ({resources} = await api('api/v2/self-service/resources')); } catch (error) { parent.append(notice(error.publicMessage || '读取资源失败。', 'danger')); return; }
    try { ({credentials} = await api('api/v2/self-service/credentials')); } catch (error) {}
    try { ({revocations} = await api('api/v2/self-service/revocations')); } catch (error) {}
    try {
      ({writeRequests: writes} = await api('api/v2/self-service/write-requests'));
      const deferred = (writes || []).filter(r => r.state === 'DEFERRED');
      seenPendingWriteIds = new Set(deferred.map(r => r.requestId));
      pendingWriteCount = deferred.length;
      renderNav();
    } catch (error) {}
    parent.append(listPanel('资源与用量', '计数为当前真实状态；停用资源不影响历史记录。', ['资源', '类型', '状态', '套餐', '绑定', '授予', '凭据', '待批写'], resources.map(row => [row.resourceId, row.kind, boolBadge(row.enabled, '启用', '停用'), String(row.profiles), String(row.bindings), String(row.activeGrants), String(row.activeCredentials), String(row.pendingWrites)])));
    parent.append(listPanel('凭据', '只显示状态与到期；不含包内容或原生秘密。', ['凭据', '主体', '资源', '状态', '到期'], credentials.map(row => [ui.shortID(row.credentialId), ui.shortID(row.subjectId), ui.shortID(row.resourceId), stateBadge(row.state), row.expiresAt])));
    const writePreview = plan => {
      if (!plan) return '备注更新';
      if (plan.indexDefinition) return plan.indexDefinition;
      const target = `${plan.schema}.${plan.table} / ${plan.tenantId} / ${plan.target}（版本 ${plan.expectedVersion}，${plan.expectedStatus}）`;
      if (plan.newAmount) return `订单 ${target}，金额 ${plan.oldAmount} → ${plan.newAmount}，预计 ${plan.affectedRows} 行`;
      return `删除订单 ${target}，预计 ${plan.affectedRows} 行`;
    };
    const claimWriteCode = async (id, trigger) => {
      if (trigger) trigger.disabled = true;
      try {
        const res = await api('api/v2/self-service/write-requests/' + encodeURIComponent(id) + '/authorization-code');
        await showOneTimeSecrets('高危操作一次性授权码', [
          {label: '一次性授权码（仅显示一次，请在原调用端 resume 时提交）', value: res.authorizationCode || ''},
          {label: '有效期至', value: res.expiresAt ? ui.date(res.expiresAt) : '—'}
        ]);
      } catch (error) {
        showMessage(error.publicMessage || '未能领取授权码。', 'warning');
      } finally { if (trigger) trigger.disabled = false; }
    };
    parent.append(listPanel('待批写', '申请人不能自批；高危写操作获批后可在此领取一次性授权码。', ['计划', '状态', '资源', '预览', '操作'], writes.map(row => {
      let actionCell = '—';
      if (row.state === 'DEFERRED') {
        const box = el('div', null, 'table-actions');
        box.append(
          button('批准', trigger => decideWrite(row.requestId, true, trigger), {small: true, variant: 'primary'}),
          button('拒绝', trigger => decideWrite(row.requestId, false, trigger), {small: true, variant: 'danger'})
        );
        actionCell = box;
      } else if (row.state === 'APPROVED' || row.state === 'READY') {
        actionCell = button('领取授权码', trigger => claimWriteCode(row.requestId, trigger), {small: true, variant: 'primary'});
      }
      return [ui.shortID(row.requestId), stateBadge('action', row.state === 'DEFERRED' ? 'PENDING_APPROVAL' : row.state), ui.shortID(row.resourceId), writePreview(row.highRisk), actionCell];
    })));
    parent.append(listPanel('撤销记录', '每次撤销的影响计数来自服务端审计。', ['序号', '级别', '目标', '主体', '资源', '授予', '凭据', '时间'], revocations.map(row => [row.seq, row.kind, ui.shortID(row.targetId), row.subjectId ? ui.shortID(row.subjectId) : '—', row.resourceId ? ui.shortID(row.resourceId) : '—', String(row.grants), String(row.credentials), row.createdAt])));
    let kind, target, reason;
    const form = ui.form('执行撤销', '撤销先提交即生效；影响计数随后出现在上方记录。', '确认撤销', async trigger => {
      trigger.disabled = true;
      try {
        await api('api/v2/self-service/revocations', {method: 'POST', body: JSON.stringify({kind: kind.value, targetId: target.value.trim(), reason: reason.value})});
        showMessage('撤销已提交，记录已刷新。', 'success');
        target.value = ''; reason.value = '';
      } catch (error) { showMessage(error.publicMessage || '撤销未执行。', 'danger'); }
      finally { trigger.disabled = false; }
    });
    kind = field(form.fields, '级别', 'select', {choices: [{value: 'CREDENTIAL', label: '凭据/文件'}, {value: 'GRANT', label: '授权'}, {value: 'PRINCIPAL', label: '主体'}, {value: 'RESOURCE', label: '资源'}]});
    target = field(form.fields, '目标 ID', 'text', {required: true, maxLength: 64});
    reason = field(form.fields, '原因', 'text', {maxLength: 200});
    parent.append(form.element);
  }
})();
