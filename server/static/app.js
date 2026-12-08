(function() {
  'use strict';

  // ========== MARKDOWN ENGINE (marked + DOMPurify + highlight.js) ==========
  if (typeof marked !== 'undefined') {
    marked.setOptions({ gfm: true, breaks: true });
  }
  if (typeof hljs !== 'undefined') {
    hljs.configure({ ignoreUnescapedHTML: true });
  }

  // 外链在新标签打开（否则会把控制面板顶掉），图片懒加载且不带 referrer
  if (typeof DOMPurify !== 'undefined' && DOMPurify.addHook) {
    DOMPurify.addHook('afterSanitizeAttributes', function (node) {
      if (node.tagName === 'A') {
        node.setAttribute('target', '_blank');
        node.setAttribute('rel', 'noopener noreferrer');
      } else if (node.tagName === 'IMG') {
        node.setAttribute('loading', 'lazy');
        node.setAttribute('referrerpolicy', 'no-referrer');
      }
    });
  }

  // ========== SCROLL PIN ==========
  // 规则：默认跟随最新输出；用户主动向上翻则停在原位；回到底部后恢复跟随。
  // 关键点：程序自身滚动也会触发 scroll 事件，必须用标志位区分——
  // 否则（尤其配合 scroll-behavior:smooth 的动画过程）会把跟随状态误判成「用户翻走了」。
  var messagesPinned = true;
  var suppressScrollSync = false;

  function messagesEl() { return document.getElementById('messages'); }

  // aria-busy 必须反映「当前显示的会话」是否在流式：
  // 后台会话结束不能把前台会话的 busy 提前置 false，否则读屏会在输出未完成时开始播报。
  function updateMessagesBusy() {
    var el = messagesEl();
    if (!el) return;
    var s = getActiveSession();
    var ss = s ? streamStates[s.id] : null;
    el.setAttribute('aria-busy', ss && ss.streaming ? 'true' : 'false');
  }

  function isNearBottom() {
    var el = messagesEl();
    if (!el) return true;
    return (el.scrollHeight - el.scrollTop - el.clientHeight) < 80;
  }

  function updateJumpButton() {
    var btn = document.getElementById('jump-latest');
    if (!btn) return;
    btn.hidden = messagesPinned || !hasAnyStreaming();
  }

  // 程序滚动期间屏蔽 scroll 同步；scroll 事件在下一帧才派发，所以双 rAF 后恢复。
  // 用 try/finally 保证 fn 抛异常时标志位不会永久卡在 true（否则跟随判定彻底失效）。
  function withSuppressedScroll(fn) {
    suppressScrollSync = true;
    try {
      fn();
    } finally {
      requestAnimationFrame(function () {
        requestAnimationFrame(function () { suppressScrollSync = false; });
      });
    }
  }

  // setScrollTop 即时贴底/定位（覆盖 CSS 的 scroll-behavior:smooth）。
  // behavior:'instant' 在三家引擎都已支持，但老版本 Safari 会因非法枚举值抛错，
  // 这里退化为直接赋值，避免流式滚动整条链路被打断。
  function setScrollTop(el, top) {
    if (!el) return;
    if (el.scrollTo) {
      try {
        el.scrollTo({ top: top, behavior: 'instant' });
        return;
      } catch (e) { /* fallthrough */ }
    }
    el.scrollTop = top;
  }

  function scrollToBottom() {
    var el = messagesEl();
    if (!el) return;
    withSuppressedScroll(function () { setScrollTop(el, el.scrollHeight); });
    messagesPinned = true;
    updateJumpButton();
  }

  function restoreScrollTop(top) {
    var el = messagesEl();
    if (!el) return;
    withSuppressedScroll(function () { setScrollTop(el, top); });
  }

  (function bindScrollPin() {
    var el = messagesEl();
    if (!el) return;
    el.addEventListener('scroll', function () {
      if (isNearBottom()) {
        // 不管是谁滚到底部，都恢复跟随
        messagesPinned = true;
      } else if (!suppressScrollSync) {
        messagesPinned = false;
      }
      updateJumpButton();
    }, { passive: true });
  })();

  // ========== 助手展示名称（由服务端 config.json 的 runtime.displayName 注入）==========
  var AGENT_NAME = 'lite-agent';
  function applyAgentName() {
    document.title = AGENT_NAME + ' - 控制面板';
    var nodes = document.querySelectorAll('[data-agent-name]');
    for (var i = 0; i < nodes.length; i++) nodes[i].textContent = AGENT_NAME;
  }
  function loadAgentName() {
    fetch('/api/info', { cache: 'no-store' })
      .then(function(r) { return r.ok ? r.json() : null; })
      .then(function(info) {
        if (!info || !info.displayName) return;
        AGENT_NAME = info.displayName;
        applyAgentName();
        // 欢迎页文案含名称，无消息时重绘一次
        var s = getActiveSession();
        if (!s || !s.messages || s.messages.length === 0) renderMessages();
      })
      .catch(function() {});
  }

  // ========== STATE ==========
  var defaultUrl = (window.location.protocol === 'https:' ? 'wss://' : 'ws://') + window.location.host + '/ws';
  var state = {
    serverUrl: localStorage.getItem('lite_agent_url') || defaultUrl,
    sessions: [],
    activeSessionId: null,
    currentTasks: {},
    ws: null,
    reconnectTimer: null
  };

  var streamStates = {};
  var pendingMessages = {};
  // 空闲超时：只在「长时间无任何事件」时判定失联，而非总时长限制。
  // 任何事件（content/reasoning/tool_call/ask_question…）到达即重置。
  // 注意：服务端心跳是 WebSocket 协议层 ping，JS 收不到；工具执行期间服务端只在
  // tool_call / tool_result 两个时刻发业务消息，所以「有工具在跑」时必须用更宽的阈值，
  // 否则 shell / agent / web_fetch 跑几分钟就会被误判成断线。
  var STREAM_IDLE_TIMEOUT_MS = 120000;
  var STREAM_TOOL_IDLE_TIMEOUT_MS = 15 * 60 * 1000;
  var streamTimers = {};

  // armStreamWatchdog 装配/重置空闲看门狗
  // 等待用户回答提问期间不武装看门狗（此时服务端可能在等任意长时间）
  function armStreamWatchdog(sessionId) {
    if (streamTimers[sessionId]) { clearTimeout(streamTimers[sessionId]); delete streamTimers[sessionId]; }
    if (questionStates[sessionId]) return;
    var ss = getStreamState(sessionId);
    if (!ss.streaming) return;
    var timeout = ss.toolPending ? STREAM_TOOL_IDLE_TIMEOUT_MS : STREAM_IDLE_TIMEOUT_MS;
    streamTimers[sessionId] = setTimeout(function () {
      var cur = getStreamState(sessionId);
      if (!cur.streaming) return;
      console.warn('Stream idle timeout, session:', sessionId, 'toolPending:', !!cur.toolPending);
      finishStream(sessionId, null, '服务端长时间无响应（可能卡在工具执行），请重试或检查服务端日志');
    }, timeout);
  }

  // touchStream 收到任何服务端事件时调用，重置空闲计时
  function touchStream(sessionId) {
    armStreamWatchdog(sessionId);
  }

  var tgState = {
    token: '',        // 仅内存：不写 localStorage，持久化由服务端负责
    hasToken: false,  // 服务端已保存 Token（消息里只给脱敏值）
    status: 'stopped',
    username: '',
    error: ''
  };

  var TOOL_NAMES_ZH = {
    calculator: '计算器', system_info: '系统信息',
    shell: '命令行', shell_job: '后台任务',
    file_edit: '文件编辑', file_write: '文件写入',
    file_diff: '文件对比', file_read: '文件读取',
    code_probe: '代码探查', code_stats: '代码统计',
    lsp: '代码智能', agent: '子Agent',
    task_create: '创建任务', task_update: '更新任务',
    task_list: '任务列表', task_get: '获取任务',
    skill: '技能', ask_user_question: '问题澄清',
    grep: '文本搜索', glob: '文件查找',
    web_fetch: '网页抓取', web_search: '网页搜索'
  };

  var LLM_PROVIDERS = {
    openai:   { base_url: 'https://api.openai.com/v1',       model: 'gpt-4o' },
    deepseek: { base_url: 'https://api.deepseek.com/v1',      model: 'deepseek-flash' },
    moonshot: { base_url: 'https://api.moonshot.cn/v1',       model: 'moonshot-v1-8k' },
    zhipu:    { base_url: 'https://open.bigmodel.cn/api/paas/v4', model: 'glm-4' },
    qwen:     { base_url: 'https://dashscope.aliyuncs.com/compatible-mode/v1', model: 'qwen-turbo' },
    ollama:   { base_url: 'http://localhost:11434/v1',        model: 'llama2' }
  };

  // ========== HELPERS ==========
  function escHtml(s) {
    return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#39;');
  }

  function getActiveSession() {
    for (var i = 0; i < state.sessions.length; i++) {
      if (state.sessions[i].id === state.activeSessionId) return state.sessions[i];
    }
    return null;
  }

  function findSessionByServerId(serverSessionId) {
    if (!serverSessionId) return null;
    for (var i = 0; i < state.sessions.length; i++) {
      if (state.sessions[i].serverSessionId === serverSessionId) return state.sessions[i];
    }
    return null;
  }

  function isActiveStreaming() {
    var s = getActiveSession();
    if (!s) return false;
    var ss = streamStates[s.id];
    return ss && ss.streaming;
  }

  function hasAnyStreaming() {
    for (var key in streamStates) {
      if (streamStates[key] && streamStates[key].streaming) return true;
    }
    return false;
  }

  // 诊断：Console 里执行 __diagSessions() 可查看本地会话与服务端的对应关系，
  // 能直接看出哪些会话缺少 serverId（点开必然空白）
  window.__diagSessions = function () {
    var rows = state.sessions.map(function (s) {
      return {
        '本地id': s.id,
        'serverId': s.serverSessionId || '(空)',
        '本地消息': (s.messages || []).length,
        '服务端计数': s.messageCount,
        'preview': (s.preview || '').slice(0, 18)
      };
    });
    console.table(rows);
    var broken = rows.filter(function (r) { return r['serverId'] === '(空)'; });
    if (broken.length) {
      console.warn('有 ' + broken.length + ' 个会话缺少 serverId，点开可能空白：', broken);
    } else {
      console.log('所有会话都已绑定 serverId');
    }
    return rows;
  };

  // ========== SESSION MANAGEMENT ==========
  // 本地会话 id：Date.now() 在同一毫秒内可能重复（连点/双击「新建任务」），
  // 追加自增序列保证唯一，否则两个条目会共享同一个 id 而被同时标记为 active。
  var sessionSeq = 0;
  function nextLocalSessionId() {
    sessionSeq++;
    return 's_' + Date.now() + '_' + sessionSeq;
  }

  // 清理重复 id 的会话条目。
  // renderSessions 用 `s.id === activeSessionId` 判断高亮，一旦列表里出现两条同 id
  // 的条目，两条都会带上 active（左侧刻度线 + 高亮底色同时出现在多项上）。
  // 这里按 id 去重，保留首次出现的那条（它绑定的是最新的服务端会话）。
  function dedupeSessions() {
    var seen = {};
    var out = [];
    var removed = 0;
    for (var i = 0; i < state.sessions.length; i++) {
      var s = state.sessions[i];
      var key = s.id || ('__anon_' + i);
      if (seen[key]) {
        // 副本可能带着不同的 serverSessionId，别把绑定丢掉
        if (s.serverSessionId && !seen[key].serverSessionId) {
          seen[key].serverSessionId = s.serverSessionId;
        }
        removed++;
        continue;
      }
      seen[key] = s;
      out.push(s);
    }
    if (removed > 0) {
      console.warn('[session] 已清理 ' + removed + ' 条重复 id 的会话条目');
      state.sessions = out;
    }
    return removed;
  }

  window.createSession = function() {
    var s = {
      id: nextLocalSessionId(),
      name: '新任务',
      createdAt: new Date().toISOString(),
      messageCount: 0,
      preview: '',
      messages: [],
      serverSessionId: null
    };
    state.sessions.unshift(s);
    state.activeSessionId = s.id;
    renderSessions();
    renderMessages();
    updateSendButton();
    ensureConnected();
    sendWS({ type: 'new_session', session_id: s.id });
  };

  // 解析会话对应的服务端 id：优先 serverSessionId，其次服务端风格的 id，
  // 最后按 preview 认领（本地与服务端曾出现双条目时）
  function resolveServerSessionId(s) {
    if (!s) return '';
    if (s.serverSessionId) return s.serverSessionId;
    if (s.id && s.id.indexOf('s_') !== 0) return s.id;
    if (s.preview) {
      for (var i = 0; i < state.sessions.length; i++) {
        var o = state.sessions[i];
        if (o !== s && o.serverSessionId && o.preview === s.preview) return o.serverSessionId;
      }
    }
    return '';
  }

  // 本地没有内容就向服务端拉一次历史；同一会话 8 秒内不重复请求
  var loadingSessions = {};
  function ensureLoadById(sid) {
    if (!sid || loadingSessions[sid]) return;
    loadingSessions[sid] = true;
    sendWS({ type: 'load_session', session_id: sid });
    setTimeout(function () { delete loadingSessions[sid]; }, 8000);
  }
  function ensureSessionLoaded(s) {
    if (!s || (s.messages && s.messages.length > 0)) return;
    ensureLoadById(resolveServerSessionId(s));
  }

  window.switchSession = function(id) {
    var alreadyActive = state.activeSessionId === id;
    if (!alreadyActive) {
      state.activeSessionId = id;
      messagesPinned = true;
      renderSessions();
      // renderMessages 内部会在会话仍在流式时重建流式容器引用，这里不必重复处理
      renderMessages();
    }
    var s = getActiveSession();
    // 关键：即便点的是「已经是当前」的会话，只要本地没内容也要拉一次历史。
    // 页面初始化会自动选中列表第一个会话但从不加载，旧逻辑在这里提前 return，
    // 导致那个会话点开永远空白。
    ensureSessionLoaded(s);
    // 切回存在未回答提问的会话时重新挂载卡片
    if (s && questionStates[s.id]) {
      mountQuestionCard(s.id);
      startQuestionTicker();
    }
    var taskSid = s ? resolveServerSessionId(s) : '';
    if (taskSid) {
      requestTasks(taskSid);
    } else {
      renderTasks();
    }
    updateSendButton();
    // 移动端选完会话就把抽屉收起来
    window.closeDrawer();
  };

  window.deleteSession = function(id) {
    var idx = -1;
    for (var i = 0; i < state.sessions.length; i++) {
      if (state.sessions[i].id === id) { idx = i; break; }
    }
    if (idx < 0) return;
    var s = state.sessions[idx];
    // 清理与会话相关的一切外部状态，避免卡片/定时器/任务缓存泄漏
    if (questionStates[id]) clearQuestion(id);
    if (streamStates[id]) delete streamStates[id];
    if (pendingMessages[id]) delete pendingMessages[id];
    if (streamTimers[id]) { clearTimeout(streamTimers[id]); delete streamTimers[id]; }
    var serverSid = resolveServerSessionId(s);
    // 如果还有其他本地记录指向同一个服务端会话，说明这只是重复条目：
    // 只移除本地这条，绝不下发 delete_session，否则会误删服务端真实历史。
    var sharesServer = false;
    if (serverSid) {
      for (var k = 0; k < state.sessions.length; k++) {
        if (k !== idx && resolveServerSessionId(state.sessions[k]) === serverSid) {
          sharesServer = true;
          break;
        }
      }
    }
    if (serverSid) {
      delete state.currentTasks[serverSid];
      delete loadingSessions[serverSid];
    }
    state.sessions.splice(idx, 1);
    if (state.activeSessionId === id) {
      state.activeSessionId = state.sessions.length > 0 ? state.sessions[0].id : null;
    }
    renderSessions();
    renderMessages();
    renderTasks();
    updateSendButton();
    if (serverSid && !sharesServer) {
      sendWS({ type: 'delete_session', session_id: serverSid });
      // 服务端可能拒绝删除（例如它还是服务端的 active 会话）；
      // 跟一次列表刷新，使本地列表与服务端收敛，而不是等用户手动刷新页面
      sendWS({ type: 'list_sessions' });
    }
  };

  window.clearSession = function() {
    var s = getActiveSession();
    if (!s) return;
    if (streamStates[s.id] && streamStates[s.id].streaming) {
      stopSessionStreaming(s.id);
    }
    // 旧提问属于旧会话，清空对话后必须一并丢弃，否则卡片会挂在新会话上
    if (questionStates[s.id]) clearQuestion(s.id);
    if (s.serverSessionId) delete state.currentTasks[s.serverSessionId];
    s.messages = [];
    s.messageCount = 0;
    s.preview = '';
    s.serverSessionId = null;
    if (pendingMessages[s.id]) delete pendingMessages[s.id];
    if (streamTimers[s.id]) { clearTimeout(streamTimers[s.id]); delete streamTimers[s.id]; }
    renderMessages();
    renderTasks();
    sendWS({ type: 'new_session', session_id: s.id });
  };

  window.deleteCurrentSession = function() {
    if (!state.activeSessionId) return;
    var target = state.activeSessionId;
    confirmAction('确定要删除此任务吗？删除后无法恢复。', function () {
      deleteSession(target);
    });
  };

  window.sendHint = function(text) {
    document.getElementById('input').value = text;
    sendMessage();
  };

  // ========== TASK PANEL ==========
  function requestTasks(serverSessionId) {
    if (serverSessionId) {
      sendWS({ type: 'get_tasks', session_id: serverSessionId });
    } else {
      sendWS({ type: 'get_tasks' });
    }
  }

  function renderTasks() {
    var s = getActiveSession();
    // 与 requestTasks 保持一致：用 resolveServerSessionId 解析，
    // 否则 serverSessionId 尚未绑定时任务面板永远为空
    var sid = s ? resolveServerSessionId(s) : '';
    var tasks = (sid && state.currentTasks[sid]) || [];
    var list = document.getElementById('task-list');
    var count = document.getElementById('task-count');
    count.textContent = tasks.length;

    var pending = 0, inProgress = 0, completed = 0;
    for (var i = 0; i < tasks.length; i++) {
      if (tasks[i].status === 'pending') pending++;
      else if (tasks[i].status === 'in_progress') inProgress++;
      else if (tasks[i].status === 'completed') completed++;
    }
    count.title = '待处理:' + pending + ' 进行中:' + inProgress + ' 已完成:' + completed;

    if (tasks.length === 0) {
      list.innerHTML = '<div class="empty-state compact">暂无子任务</div>';
    } else {
      var html = '';
      for (var i = 0; i < tasks.length; i++) {
        var t = tasks[i];
        var cls = 'task-item';
        if (t.status === 'completed') cls += ' completed';
        var iconCls = 'task-status-icon ' + t.status;
        var iconTitle = t.status === 'pending' ? '待处理' : t.status === 'in_progress' ? '进行中' : '已完成';
        html += '<div class="' + cls + '" title="' + escHtml(t.subject) + '">';
        html += '<span class="' + iconCls + '" title="' + iconTitle + '"></span>';
        html += '<div class="task-info"><div class="task-subject">' + escHtml(t.subject) + '</div></div>';
        html += '<span class="task-id">#' + escHtml(t.id) + '</span>';
        html += '</div>';
      }
      list.innerHTML = html;
    }
  }

  // 会话列表持久化：状态变更后防抖写入，避免常驻定时器无条件序列化
  var persistTimer = null;
  function persistSessions() {
    if (persistTimer) clearTimeout(persistTimer);
    persistTimer = setTimeout(function () {
      persistTimer = null;
      var local = [];
      for (var i = 0; i < state.sessions.length; i++) {
        local.push({
          id: state.sessions[i].id,
          name: state.sessions[i].name,
          createdAt: state.sessions[i].createdAt,
          messageCount: state.sessions[i].messageCount,
          preview: state.sessions[i].preview,
          serverSessionId: state.sessions[i].serverSessionId
        });
      }
      try { localStorage.setItem('lite_agent_sessions', JSON.stringify(local)); } catch (e) {}
    }, 300);
  }

  function renderSessions() {
    // 渲染前先去重：历史 localStorage 里可能已经存了重复条目，
    // 只靠修复生成逻辑不会自动收敛掉它们。
    dedupeSessions();
    var list = document.getElementById('session-list');
    // 重建列表时保住键盘焦点，否则每轮刷新都会把焦点扔回 body
    var prevFocusId = null;
    var af = document.activeElement;
    if (af && af.classList && af.classList.contains('session-open') && list.contains(af)) {
      prevFocusId = af.getAttribute('data-id');
    }
    if (state.sessions.length === 0) {
      list.innerHTML = '<div class="empty-state">暂无任务<br>点击「新建任务」开始</div>';
    } else {
      var html = '';
      for (var i = 0; i < state.sessions.length; i++) {
        var s = state.sessions[i];
        var activeClass = s.id === state.activeSessionId ? ' active' : '';
        var ss = streamStates[s.id];
        var isStreaming = ss && ss.streaming;
        html += '<div class="session-item' + activeClass + '">';
        html += '<button type="button" class="session-open" data-action="switch-session" data-id="' + escHtml(s.id) + '">';
        html += '<span class="info"><span class="name">';
        if (isStreaming) html += '<span class="spinner-dot"></span>';
        html += escHtml(s.name) + '</span>';
        html += '<span class="meta">' + s.messageCount + ' 条消息</span></span>';
        html += '</button>';
        html += '<button type="button" class="delete-btn" data-action="delete-session" data-id="' + escHtml(s.id) + '" title="删除" aria-label="删除任务"><svg class="icon icon-12" aria-hidden="true" focusable="false"><use href="#i-close"/></svg></button>';
        html += '</div>';
      }
      list.innerHTML = html;
    }
    var active = getActiveSession();
    document.getElementById('current-session-title').textContent = active ? active.name : '选择或创建一个任务';
    renderCollapsedIcons();
    if (prevFocusId) {
      var items = list.querySelectorAll('.session-open');
      for (var k = 0; k < items.length; k++) {
        if (items[k].getAttribute('data-id') === prevFocusId) {
          try { items[k].focus(); } catch (e) {}
          break;
        }
      }
    }
    persistSessions();
  }

  function renderMessages(forceBottom) {
    var container = document.getElementById('messages');
    var s = getActiveSession();
    // 重绘前记住滚动状态：只有用户本来就在底部（或显式要求）时才跳到底部
    var prevTop = container.scrollTop;
    var shouldPin = forceBottom ? true : messagesPinned;
    // 记住已展开的思考块，重建后恢复，避免用户展开的内容被折叠
    var openedReasoning = [];
    var existingDt = container.querySelectorAll('details.reasoning-block');
    for (var di = 0; di < existingDt.length; di++) {
      if (existingDt[di].open) openedReasoning.push(di);
    }
    if (!s || !s.messages || s.messages.length === 0) {
      container.innerHTML = '<div class="welcome"><div class="icon"><svg class="icon-hero" aria-hidden="true" focusable="false"><use href="#i-spark"/></svg></div><h2>' + escHtml(AGENT_NAME) + ' 控制面板</h2><p>通过 WebSocket 连接到 ' + escHtml(AGENT_NAME) + ' 服务，创建多个并行任务，实时查看 AI 执行过程</p><div class="hints"><span class="hint" data-action="send-hint" data-text="帮我分析这个项目的代码结构" role="button" tabindex="0">分析项目结构</span><span class="hint" data-action="send-hint" data-text="帮我写一个 HTTP 服务器" role="button" tabindex="0">编写代码</span><span class="hint" data-action="send-hint" data-text="统计所有 Go 文件的代码行数" role="button" tabindex="0">代码统计</span></div></div>';
    } else {
      var html = '';
      for (var i = 0; i < s.messages.length; i++) {
        html += renderMessage(s.messages[i], i);
      }
      container.innerHTML = html;
      highlightCode(container);
      if (shouldPin) {
        scrollToBottom();
      } else {
        messagesPinned = false;
        restoreScrollTop(prevTop);
        updateJumpButton();
      }
    }
    // 恢复思考块展开状态
    if (openedReasoning.length) {
      var freshDt = container.querySelectorAll('details.reasoning-block');
      for (var dj = 0; dj < openedReasoning.length; dj++) {
        var dtNode = freshDt[openedReasoning[dj]];
        if (dtNode) dtNode.open = true;
      }
    }
    // 待回答问题：作为流内卡片追加在消息末尾（纯展示，不写入 s.messages）
    var pendingQ = getActiveQuestion();
    if (pendingQ) {
      var welcomeEl = container.querySelector('.welcome');
      if (welcomeEl && welcomeEl.parentNode) welcomeEl.parentNode.removeChild(welcomeEl);
      container.insertAdjacentHTML('beforeend', buildQuestionCardHtml(pendingQ));
      if (messagesPinned) setScrollTop(container, container.scrollHeight);
    }
    // 整表重绘会把流式容器换成新节点，而 streamStates 里还指着旧节点；
    // 不同步的话后续增量会写进已脱离文档的 DOM，页面上看不到输出。
    if (s && streamStates[s.id] && streamStates[s.id].streaming) {
      rebuildStreamDOM(s.id);
    }
    updateMessagesBusy();
    updateSendButton();
  }

  // appendMessageEl 只增量追加一条消息，不重建整段对话。
  // 全量重绘的代价是 O(历史消息数)：每条 assistant 消息都要重新 marked.parse +
  // DOMPurify.sanitize，所有代码块的 data-hl 标记也随旧节点一起销毁、被重新高亮。
  // 会话越长，发一条新消息越慢；这里把“消息增长”路径降为 O(1)。
  // 返回 false 表示当前 DOM 与数据不一致，由调用方退回全量重绘。
  function appendMessageEl(s, msg, idx) {
    var container = document.getElementById('messages');
    if (!container) return false;
    // 容器还停在欢迎页但会话已有历史：当前 DOM 不是这个会话，不能盲目追加
    if (container.querySelector('.welcome') && s.messages.length > 1) return false;

    var holder = document.createElement('div');
    holder.innerHTML = renderMessage(msg, idx);
    var el = holder.firstElementChild;
    if (!el) return false;

    var welcome = container.querySelector('.welcome');
    if (welcome) welcome.remove();

    // 待回答的提问卡片必须始终排在消息末尾
    var qCard = document.getElementById('q-inline');
    if (qCard && qCard.parentNode === container) container.insertBefore(el, qCard);
    else container.appendChild(el);
    highlightCode(el);
    return true;
  }

  function convertHistoryMessages(rawMessages) {
    var frontMessages = [];
    for (var i = 0; i < rawMessages.length; i++) {
      var raw = rawMessages[i];
      if (raw.role === 'user') {
        frontMessages.push({ role: 'user', content: raw.content || '', reasoning: '', toolCalls: [] });
      } else if (raw.role === 'assistant') {
        var toolCalls = [];
        var segments = [];
        if (raw.reasoning_content) segments.push({ type: 'reasoning', content: raw.reasoning_content });
        if (raw.content) segments.push({ type: 'text', content: raw.content });
        if (raw.tool_calls && raw.tool_calls.length > 0) {
          for (var t = 0; t < raw.tool_calls.length; t++) {
            var tc = raw.tool_calls[t];
            var args = {};
            try {
              if (tc.function && tc.function.arguments) {
                args = typeof tc.function.arguments === 'string' ? JSON.parse(tc.function.arguments) : tc.function.arguments;
              }
            } catch(e) { args = { _raw: tc.function ? tc.function.arguments : '' }; }
            var tcObj = { name: tc.function ? tc.function.name : 'unknown', args: args, result: undefined, error: false };
            toolCalls.push(tcObj);
            segments.push({ type: 'tool_call', name: tcObj.name, args: tcObj.args, result: undefined, error: false });
          }
        }
        frontMessages.push({ role: 'assistant', content: raw.content || '', reasoning: raw.reasoning_content || '', toolCalls: toolCalls, segments: segments, _done: true });
      } else if (raw.role === 'tool') {
        for (var j = frontMessages.length - 1; j >= 0; j--) {
          if (frontMessages[j].role === 'assistant') {
            var tcList = frontMessages[j].toolCalls;
            var segList = frontMessages[j].segments;
            for (var k = tcList.length - 1; k >= 0; k--) {
              if (tcList[k].result === undefined) { tcList[k].result = raw.content || ''; tcList[k].error = (raw.content && raw.content.indexOf('错误') === 0); break; }
            }
            for (var k2 = segList.length - 1; k2 >= 0; k2--) {
              if (segList[k2].type === 'tool_call' && segList[k2].result === undefined) { segList[k2].result = raw.content || ''; segList[k2].error = (raw.content && raw.content.indexOf('错误') === 0); break; }
            }
            break;
          }
        }
      }
    }
    return frontMessages;
  }

  function renderMessage(m, idx) {
    var html = '';
    if (m.role === 'user') {
      html += '<div class="msg user"><div class="bubble">' + escHtmlBr(m.content) + '</div></div>';
    } else if (m.role === 'assistant') {
      html += '<div class="msg assistant" id="msg-' + idx + '">';
      if (m.segments && m.segments.length > 0) {
        for (var s = 0; s < m.segments.length; s++) {
          var seg = m.segments[s];
          if (seg.type === 'reasoning' && seg.content) {
            html += '<details class="reasoning-block"><summary>思考过程</summary>' + escHtmlBr(seg.content) + '</details>';
          } else if (seg.type === 'text' && seg.content) {
            html += '<div class="bubble md-block">' + renderMarkdown(seg.content) + '</div>';
          } else if (seg.type === 'tool_call') {
            var zhName = TOOL_NAMES_ZH[seg.name] || seg.name;
            var intent = (seg.args && seg.args.intent) ? seg.args.intent : '';
            html += '<div class="tool-card' + (seg.open ? ' open' : '') + '" data-seg-index="' + s + '">';
            html += '<div class="tool-card-header" data-action="toggle-tool-card" role="button" tabindex="0"><span class="tool-icon"><svg class="icon icon-12" aria-hidden="true" focusable="false"><use href="#i-terminal"/></svg></span>';
            html += '<div class="tool-info"><span class="tool-name">' + escHtml(zhName) + '</span>';
            if (intent) html += '<span class="tool-intent">· ' + escHtml(intent) + '</span>';
            html += '</div><span class="tool-arrow"><svg class="icon icon-10" aria-hidden="true" focusable="false"><use href="#i-chevron-down"/></svg></span></div>';
            html += '<div class="tool-card-body"><div class="tool-body-label">参数</div><pre>' + escHtml(JSON.stringify(seg.args, null, 2)) + '</pre>';
            if (seg.result !== undefined) {
              html += '<div class="tool-result"><div class="tool-result-label">结果</div><pre class="' + (seg.error ? 'error' : 'success') + '">' + escHtml(seg.result) + '</pre></div>';
            }
            html += '</div></div>';
          }
        }
      } else {
        if (m.content) html += '<div class="bubble md-block">' + renderMarkdown(m.content) + '</div>';
        if (m.toolCalls && m.toolCalls.length > 0) {
          for (var t = 0; t < m.toolCalls.length; t++) {
            var tc = m.toolCalls[t];
            var zhName = TOOL_NAMES_ZH[tc.name] || tc.name;
            var intent = (tc.args && tc.args.intent) ? tc.args.intent : '';
            html += '<div class="tool-card' + (tc.open ? ' open' : '') + '" data-tool-index="' + t + '">';
            html += '<div class="tool-card-header" data-action="toggle-tool-card" role="button" tabindex="0"><span class="tool-icon"><svg class="icon icon-12" aria-hidden="true" focusable="false"><use href="#i-terminal"/></svg></span>';
            html += '<div class="tool-info"><span class="tool-name">' + escHtml(zhName) + '</span>';
            if (intent) html += '<span class="tool-intent">· ' + escHtml(intent) + '</span>';
            html += '</div><span class="tool-arrow"><svg class="icon icon-10" aria-hidden="true" focusable="false"><use href="#i-chevron-down"/></svg></span></div>';
            html += '<div class="tool-card-body"><div class="tool-body-label">参数</div><pre>' + escHtml(JSON.stringify(tc.args, null, 2)) + '</pre>';
            if (tc.result !== undefined) {
              html += '<div class="tool-result"><div class="tool-result-label">结果</div><pre class="' + (tc.error ? 'error' : 'success') + '">' + escHtml(tc.result) + '</pre></div>';
            }
            html += '</div></div>';
          }
        }
      }
      html += '</div>';
    }
    return html;
  }

  function escHtmlBr(text) {
    if (!text) return '';
    return escHtml(text).replace(/\n/g, '<br>');
  }

  // markdown 渲染（marked + DOMPurify 防 XSS），流式与完成共用同一路径
  function renderMarkdown(text) {
    if (!text) return '';
    if (typeof marked === 'undefined') return escHtmlBr(text);
    var raw;
    try {
      raw = marked.parse(text);
    } catch (e) {
      return escHtmlBr(text);
    }
    // 拿不到消毒器时宁可不渲染富文本，也不能把未消毒 HTML 交给 innerHTML
    if (typeof DOMPurify === 'undefined') return escHtmlBr(text);
    try {
      return DOMPurify.sanitize(raw, { ADD_ATTR: ['target', 'rel'] });
    } catch (e) {
      return escHtmlBr(text);
    }
  }

  // highlight.js 129KB，只有真的渲染代码块时才需要：按需注入，失败则静默降级。
  var hljsLoading = null;
  var hljsFailed = false;

  function ensureHljs() {
    if (typeof hljs !== 'undefined') return Promise.resolve();
    if (hljsLoading) return hljsLoading;
    hljsLoading = new Promise(function (resolve) {
      var s = document.createElement('script');
      s.src = 'vendor/highlight.min.js';
      s.onload = function () {
        if (typeof hljs !== 'undefined') hljs.configure({ ignoreUnescapedHTML: true });
        resolve();
      };
      s.onerror = function () { hljsFailed = true; resolve(); };
      document.head.appendChild(s);
    });
    return hljsLoading;
  }

  // 代码高亮分片执行。
  // 一次渲染几百个代码块（打开 365 条历史消息就是这种情况）会长时间占住
  // 主线程，页面看起来像“卡死”。这里先同步处理几个，剩下的一帧几个慢慢补。
  function highlightCode(root) {
    if (!root) return;
    if (typeof hljs === 'undefined') {
      if (hljsFailed || !root.querySelector('pre code')) return;
      ensureHljs().then(function () { highlightCode(root); });
      return;
    }
    var nodes = root.querySelectorAll('pre code:not([data-hl])');
    if (!nodes.length) return;
    var queue = Array.prototype.slice.call(nodes);
    var idx = 0;

    function slice() {
      var processed = 0;
      while (idx < queue.length && processed < 6) {
        var el = queue[idx++];
        if (el.getAttribute('data-hl') === '1') continue;
        el.setAttribute('data-hl', '1');
        try { hljs.highlightElement(el); } catch (e) {}
        processed++;
      }
      if (idx < queue.length) {
        if (window.requestIdleCallback) requestIdleCallback(slice, { timeout: 200 });
        else setTimeout(slice, 16);
      }
    }
    slice();
  }

  // ========== WEBSOCKET ==========
  var reconnectAttempts = 0;
  var maxReconnectAttempts = 10;
  var connecting = false;
  var wsOutbox = [];
  var WS_OUTBOX_MAX = 100;

  function ensureConnected() {
    if (state.ws && state.ws.readyState === WebSocket.OPEN) return;
    if (connecting) return;
    connect();
  }

  function connect() {
    if (state.reconnectTimer) { clearTimeout(state.reconnectTimer); state.reconnectTimer = null; }
    if (connecting) return;
    connecting = true;

    if (state.ws) { try { state.ws.close(); } catch(e) {} state.ws = null; }
    setStatus('connecting');
    var ws = new WebSocket(state.serverUrl);
    state.ws = ws;

    ws.onopen = function() {
      if (state.ws !== ws) return;
      connecting = false;
      reconnectAttempts = 0;
      setStatus('connected');
      if (wsOutbox.length > 0) {
        for (var i = 0; i < wsOutbox.length; i++) {
          try { ws.send(wsOutbox[i]); } catch(e) { console.error('[ws] outbox send error:', e); }
        }
        wsOutbox = [];
      }
    };

    ws.onmessage = function(event) {
      if (state.ws !== ws) return;
      try { handleServerMessage(JSON.parse(event.data)); } catch(e) { console.error('JSON parse error:', e); }
    };

    ws.onclose = function() {
      connecting = false;
      if (state.ws !== ws) return;
      setStatus('disconnected');
      state.ws = null;
      // 连接已断，之后不可能再收到 done/content：立即收尾所有流式状态。
      // 否则 isActiveStreaming() 会永久为 true，后续发消息会被静默丢弃。
      abortStuckStreams();
      if (state.sessions.length > 0 && reconnectAttempts < maxReconnectAttempts) {
        var delay = Math.min(3000 * Math.pow(2, reconnectAttempts), 30000);
        reconnectAttempts++;
        state.reconnectTimer = setTimeout(connect, delay);
      }
    };

    ws.onerror = function() { connecting = false; setStatus('disconnected'); };
  }

  function isWsOpen() {
    return !!(state.ws && state.ws.readyState === WebSocket.OPEN);
  }

  function sendWS(obj) {
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) {
      // 断线期间不无限制堆积：超出上限时丢弃最旧的请求
      if (wsOutbox.length >= WS_OUTBOX_MAX) wsOutbox.shift();
      wsOutbox.push(JSON.stringify(obj));
      ensureConnected();
      return;
    }
    state.ws.send(JSON.stringify(obj));
  }

  function handleServerMessage(msg) {
    var serverSid = msg.session_id || '';
    var targetSession = serverSid ? findSessionByServerId(serverSid) : null;

    if (!targetSession && serverSid) {
      var activeS = getActiveSession();
      if (activeS && streamStates[activeS.id] && streamStates[activeS.id].streaming) {
        targetSession = activeS;
        activeS.serverSessionId = serverSid;
      }
    }

    switch (msg.type) {
      case 'connected':
        setStatus('connected');
        sendWS({ type: 'list_sessions' });
        sendLLMConfig();
        requestTelegramConfig();
        if (msg.session) {
          var s = getActiveSession();
          if (s && s.messages.length === 0 && msg.session.message_count > 0) {
            if (s.serverSessionId !== msg.session.id) {
              s.serverSessionId = msg.session.id;
            }
            ensureLoadById(msg.session.id);
          } else if (!s) {
            // 列表非空但 activeSessionId 失效时会走到这里：
            // 服务端会话 id 可能已在本地存在，push 前必须查重，否则会产生第二条同 id 条目。
            var existedSess = getSessionById(msg.session.id);
            if (existedSess) {
              state.activeSessionId = existedSess.id;
            } else {
              state.sessions.push({
                id: msg.session.id, name: msg.session.preview ? msg.session.preview.slice(0, 30) : msg.session.id,
                createdAt: msg.session.created_at, messageCount: msg.session.message_count,
                preview: msg.session.preview, messages: [], serverSessionId: msg.session.id
              });
              state.activeSessionId = msg.session.id;
            }
            renderSessions();
            if (msg.session.message_count > 0) ensureLoadById(msg.session.id);
          } else if (s) {
            if (!s.serverSessionId || s.serverSessionId !== msg.session.id) {
              s.serverSessionId = msg.session.id;
              renderSessions();
            }
            if (s.messages.length === 0 && msg.session.message_count > 0) {
              ensureLoadById(msg.session.id);
            }
          }
        }
        requestTasks();
        // 重连后若服务端仍有未回答的提问，直接恢复卡片
        if (msg.questions && msg.questions.length) {
          var cs = getActiveSession();
          if (cs) showQuestion(cs.id, msg.questions, msg.question_id, msg.expires_at, msg.created_at);
        }
        break;

      case 'content':
        if (targetSession) { touchStream(targetSession.id); appendContent(targetSession.id, msg.content); }
        break;
      case 'reasoning':
        if (targetSession) { touchStream(targetSession.id); appendReasoning(targetSession.id, msg.content); }
        break;
      case 'tool_call':
        if (targetSession) { touchStream(targetSession.id); appendToolCall(targetSession.id, msg.tool_call); }
        break;
      case 'tool_call_progress':
        if (targetSession) { touchStream(targetSession.id); updateToolCallProgress(targetSession.id, msg.tool_call_progress); }
        break;
      case 'tool_result':
        if (targetSession) { touchStream(targetSession.id); updateToolResult(targetSession.id, msg.result); }
        break;
      case 'ask_question':
        if (targetSession && msg.questions) {
          showQuestion(targetSession.id, msg.questions, msg.question_id, msg.expires_at, msg.created_at);
        }
        break;
      case 'question_cleared':
        if (targetSession) handleQuestionCleared(targetSession.id, msg);
        break;
      case 'done':
        if (targetSession) finishStream(targetSession.id, msg.response, null);
        break;
      case 'error':
        if (targetSession && streamStates[targetSession.id] && streamStates[targetSession.id].streaming) {
          finishStream(targetSession.id, null, msg.error);
        } else if (!targetSession) {
          var activeS = getActiveSession();
          if (activeS && streamStates[activeS.id] && streamStates[activeS.id].streaming) {
            finishStream(activeS.id, null, msg.error);
          }
        }
        toast(msg.error, 'error');
        break;

      case 'session_info':
        if (msg.session) {
          var infoTarget = targetSession;
          if (!infoTarget && msg.client_session_id) {
            infoTarget = getSessionById(msg.client_session_id);
          }
          if (!infoTarget) {
            for (var pi = 0; pi < state.sessions.length; pi++) {
              if (state.sessions[pi].serverSessionId === null) { infoTarget = state.sessions[pi]; break; }
            }
          }
          if (infoTarget) {
            infoTarget.serverSessionId = msg.session.id;
            infoTarget.messageCount = msg.session.message_count;
            infoTarget.preview = msg.session.preview || '';
            infoTarget.name = msg.session.preview ? msg.session.preview.slice(0, 30) : '新任务';
            renderSessions();
            flushPendingMessages(infoTarget.id);
            requestTasks(msg.session.id);
          }
        }
        break;

      case 'session_loaded':
        if (msg.session && msg.messages) {
          delete loadingSessions[msg.session.id];
          var sl = targetSession;
          // 兜底：本地会话缺 server id（id 为 s_ 开头且 serverSessionId 为空）时，
          // 按 preview 认领这条历史，否则会新建副本导致当前会话说永远不渲染
          if (!sl && msg.session.preview) {
            for (var pi2 = 0; pi2 < state.sessions.length; pi2++) {
              var cand = state.sessions[pi2];
              if (!cand.serverSessionId && cand.messages.length === 0 && cand.preview === msg.session.preview) {
                sl = cand;
                sl.serverSessionId = msg.session.id;
                break;
              }
            }
          }
          if (!sl) {
            sl = {
              id: msg.session.id, name: msg.session.preview ? msg.session.preview.slice(0, 30) : msg.session.id,
              createdAt: msg.session.created_at, messageCount: msg.session.message_count,
              preview: msg.session.preview || '', messages: [], serverSessionId: msg.session.id
            };
            var found = false;
            for (var si = 0; si < state.sessions.length; si++) {
              if (state.sessions[si].id === sl.id) { state.sessions[si] = sl; found = true; break; }
            }
            if (!found) state.sessions.push(sl);
            if (!state.activeSessionId) state.activeSessionId = sl.id;
          }
          // 本地已有内容时不用历史覆盖，避免二次加载把用户刚发的消息冲掉
          if (sl.messages.length === 0) {
            sl.messages = convertHistoryMessages(msg.messages);
          }
          sl.messageCount = Math.max(msg.session.message_count || 0, sl.messages.length);
          sl.serverSessionId = msg.session.id;
          sl.preview = msg.session.preview || '';
          sl.name = msg.session.preview ? msg.session.preview.slice(0, 30) : '新任务';
          renderSessions();
          if (sl.id === state.activeSessionId) renderMessages();
          requestTasks(sl.serverSessionId);
        }
        // 会话中存在未回答的提问（如刷新页面后）：恢复卡片以便继续回答
        if (msg.questions && msg.questions.length) {
          var qTarget = targetSession || getActiveSession();
          if (qTarget) showQuestion(qTarget.id, msg.questions, msg.question_id, msg.expires_at, msg.created_at);
        }
        break;

      case 'session_list':
        if (msg.sessions) {
          // 以服务端列表为准重建会话列表。
          // 旧逻辑是「增量合并 + 按 preview 猜」，本地一旦残留拿不到 server id 的
          // 孤儿会话就会永远留在侧栏，点开永远空白（服务端对应会话是另一个条目）。
          // 现在改为：服务端每个会话复用本地对象（保留已加载的 messages），
          // 本地对不上服务端、又不在流式中的条目直接丢弃。
          var localBySid = {};
          var localByPreview = {};
          for (var a = 0; a < state.sessions.length; a++) {
            var ls = state.sessions[a];
            if (ls.serverSessionId) localBySid[ls.serverSessionId] = ls;
            else if (ls.preview) localByPreview[ls.preview] = ls;
          }

          var rebuilt = [];
          var claimed = {};
          for (var i = 0; i < msg.sessions.length; i++) {
            var si = msg.sessions[i];
            var reuse = localBySid[si.id];
            if (!reuse && si.preview) reuse = localByPreview[si.preview];
            // 一个本地对象只能认领一个服务端会话：
            // 否则两个 preview 相同的服务端会话会复用同一个对象并被 push 两次，
            // 列表里出现两条同 id 条目，表现为「多个会话同时被选中」。
            if (reuse && claimed[reuse.id]) reuse = null;
            if (reuse) {
              claimed[reuse.id] = true;
              reuse.serverSessionId = si.id;
              reuse.messageCount = si.message_count;
              reuse.preview = si.preview;
              reuse.name = si.preview ? si.preview.slice(0, 30) : si.id;
              if (!reuse.messages) reuse.messages = [];
              rebuilt.push(reuse);
            } else {
              rebuilt.push({
                id: si.id,
                name: si.preview ? si.preview.slice(0, 30) : si.id,
                createdAt: si.created_at,
                messageCount: si.message_count,
                preview: si.preview,
                messages: [],
                serverSessionId: si.id
              });
            }
          }

          // 保留仍在流式输出的本地会话（刚新建、服务端列表可能还没反映）
          for (var b = 0; b < state.sessions.length; b++) {
            var keep = state.sessions[b];
            if (claimed[keep.id]) continue;
            var ks = streamStates[keep.id];
            if (ks && ks.streaming) rebuilt.unshift(keep);
          }

          state.sessions = rebuilt;

          // activeSessionId 若已不存在，回退到第一个
          var stillExists = false;
          for (var c = 0; c < state.sessions.length; c++) {
            if (state.sessions[c].id === state.activeSessionId) { stillExists = true; break; }
          }
          if (!stillExists) {
            state.activeSessionId = state.sessions.length > 0 ? state.sessions[0].id : null;
          }

          renderSessions();
          // 列表刷新后确保当前会话已加载（重复请求由 loadingSessions 挡住）
          if (state.activeSessionId) ensureSessionLoaded(getActiveSession());
        }
        break;


      case 'status':
        if (msg.status) {
          document.getElementById('server-addr').textContent = msg.status.active_connections + ' 连接 · ' + msg.status.uptime;
        }
        break;

      case 'tasks':
        if (serverSid) {
          state.currentTasks[serverSid] = msg.tasks || [];
        }
        var activeS = getActiveSession();
        if (activeS && activeS.serverSessionId === serverSid) {
          renderTasks();
        }
        break;

      case 'llm_config':
        if (msg.llm_config) {
          if (msg.llm_config.base_url) {
            llmState.baseUrl = msg.llm_config.base_url;
            localStorage.setItem('lite_agent_base_url', llmState.baseUrl);
          }
          if (msg.llm_config.model) {
            llmState.model = msg.llm_config.model;
            localStorage.setItem('lite_agent_model', llmState.model);
          }
          if (msg.llm_config.provider) {
            llmState.provider = msg.llm_config.provider;
            localStorage.setItem('lite_agent_provider', llmState.provider);
          }
          // 服务端返回的是脱敏 key（sk-1****abcd），不能当成真实 key 回填到输入框，
          // 否则用户点「保存并连接」时会把星号当 key 提交。这里只用它提示「已配置」。
          llmState.apiKey = '';
          var keyInput = document.getElementById('cfg-api-key');
          if (keyInput) {
            keyInput.value = '';
            keyInput.placeholder = msg.llm_config.api_key ? '已配置（留空则保持不变）' : 'sk-...';
          }
          updateConfigModalIfOpen();
        }
        break;

      case 'telegram_config':
        if (msg.telegram_config) {
          tgState.status = msg.telegram_config.status || 'stopped';
          tgState.username = msg.telegram_config.username || '';
          tgState.error = msg.telegram_config.error || '';
          // 服务端返回的 token 是脱敏值，只当作“已配置”标记，绝不回填输入框
          tgState.hasToken = !!msg.telegram_config.token;
          updateTgStatusUI();
        }
        break;
      case 'mcp_config':
        if (msg.mcp_config) {
          mcpState.servers = msg.mcp_config.servers || [];
          // 标记已从服务端拿到配置：未加载成功前禁止回传，否则会清空用户已有 MCP 配置
          mcpState.loaded = true;
          mcpState.dirty = false;
          if (mcpLoadTimer) { clearTimeout(mcpLoadTimer); mcpLoadTimer = null; }
          renderMCPServers();
        }
        break;
    }
  }

  // ========== PER-SESSION STREAMING ==========

  function getStreamState(sessionId) {
    if (!streamStates[sessionId]) {
      streamStates[sessionId] = {
        msgIdx: -1, containerEl: null, segEls: [], cursorEl: null,
        progressEl: null, streaming: false, rafPending: false, toolPending: false
      };
    }
    return streamStates[sessionId];
  }

  function isSessionVisible(sessionId) {
    return sessionId === state.activeSessionId;
  }

  function getSessionById(sessionId) {
    for (var i = 0; i < state.sessions.length; i++) {
      if (state.sessions[i].id === sessionId) return state.sessions[i];
    }
    return null;
  }

  function ensureStreamMsg(sessionId) {
    var s = getSessionById(sessionId);
    if (!s) return null;
    var ss = getStreamState(sessionId);
    ss.streaming = true;
    updateMessagesBusy();
    var visible = isSessionVisible(sessionId);

    var lastMsg = s.messages[s.messages.length - 1];
    if (!lastMsg || lastMsg.role !== 'assistant' || lastMsg._done) {
      s.messages.push({ role: 'assistant', content: '', reasoning: '', toolCalls: [], segments: [], _done: false });
      ss.msgIdx = s.messages.length - 1;
      ss.segEls = [];
      ss.cursorEl = null;
      ss.progressEl = null;

      if (visible) {
        var container = document.getElementById('messages');
        var welcome = container.querySelector('.welcome');
        if (welcome) welcome.remove();
        var div = document.createElement('div');
        div.className = 'msg assistant streaming';
        div.id = 'msg-' + ss.msgIdx;
        div.innerHTML = '<div class="stream-container" id="stream-' + sessionId + '-' + ss.msgIdx + '"></div>';
        container.appendChild(div);
        ss.containerEl = document.getElementById('stream-' + sessionId + '-' + ss.msgIdx);
        messagesPinned = true;
      } else {
        ss.containerEl = null;
      }
    } else {
      ss.msgIdx = s.messages.length - 1;
      if (visible && !ss.containerEl) {
        ss.containerEl = document.getElementById('stream-' + sessionId + '-' + ss.msgIdx);
        if (ss.containerEl) {
          ss.containerEl.replaceChildren();
          ss.segEls = [];
          ss.cursorEl = null;
          ss.progressEl = null;
        }
      }
    }
    updateSendButton();
    return s.messages[s.messages.length - 1];
  }

  function removeEl(el) {
    if (el && el.parentNode) el.parentNode.removeChild(el);
  }

  function createToolCardEl(seg, segIndex) {
    var zhName = TOOL_NAMES_ZH[seg.name] || seg.name;
    var intent = (seg.args && seg.args.intent) ? seg.args.intent : '';
    var card = document.createElement('div');
    card.className = 'tool-card' + (seg.open ? ' open' : '');
    card.setAttribute('data-tool-name', seg.name);
    if (segIndex !== undefined && segIndex !== null) card.setAttribute('data-seg-index', segIndex);
    var headerHtml = '<div class="tool-card-header" data-action="toggle-tool-card" role="button" tabindex="0">' +
      '<span class="tool-icon"><svg class="icon icon-12" aria-hidden="true" focusable="false"><use href="#i-terminal"/></svg></span>' +
      '<div class="tool-info"><span class="tool-name">' + escHtml(zhName) + '</span>';
    if (intent) headerHtml += '<span class="tool-intent">· ' + escHtml(intent) + '</span>';
    headerHtml += '</div><span class="tool-arrow"><svg class="icon icon-10" aria-hidden="true" focusable="false"><use href="#i-chevron-down"/></svg></span></div>';
    var resultHtml;
    if (seg.result !== undefined) {
      resultHtml = '<div class="tool-result"><div class="tool-result-label">结果</div><pre class="' + (seg.error ? 'error' : 'success') + '">' + escHtml(seg.result) + '</pre></div>';
    } else {
      resultHtml = '<div class="tool-result"><div class="tool-result-label">结果</div><pre class="success pending">执行中...</pre></div>';
    }
    card.innerHTML = headerHtml +
      '<div class="tool-card-body"><div class="tool-body-label">参数</div>' +
      '<pre>' + escHtml(JSON.stringify(seg.args, null, 2)) + '</pre>' +
      resultHtml + '</div>';
    return card;
  }

  function createSegEl(seg, segIndex) {
    if (seg.type === 'reasoning') {
      var d = document.createElement('details');
      d.className = 'reasoning-block';
      d.open = true;
      var sum = document.createElement('summary');
      sum.textContent = '思考过程';
      var rc = document.createElement('div');
      rc.className = 'reasoning-content';
      d.appendChild(sum);
      d.appendChild(rc);
      return d;
    }
    if (seg.type === 'text') {
      var b = document.createElement('div');
      b.className = 'bubble md-block';
      return b;
    }
    if (seg.type === 'tool_call') {
      return createToolCardEl(seg, segIndex);
    }
    return document.createElement('div');
  }

  // 把光标放到最后一个段的合适位置（文本末尾）
  function updateCursor(sessionId) {
    var ss = streamStates[sessionId];
    if (!ss || !ss.containerEl || !ss.streaming) return;
    var s = getSessionById(sessionId);
    var cur = s && s.messages[ss.msgIdx];
    if (!cur || !cur.segments || cur.segments.length === 0) {
      removeEl(ss.cursorEl);
      return;
    }
    if (!ss.cursorEl) {
      ss.cursorEl = document.createElement('span');
      ss.cursorEl.className = 'stream-cursor';
    }
    var lastEl = ss.segEls[cur.segments.length - 1];
    if (lastEl && lastEl.classList.contains('md-block')) {
      var target = lastEl.lastElementChild;
      if (target && /^(P|LI|H1|H2|H3|H4|H5|H6|TD|TH|BLOCKQUOTE|DIV)$/.test(target.tagName)) {
        target.appendChild(ss.cursorEl);
      } else {
        lastEl.appendChild(ss.cursorEl);
      }
    } else if (lastEl) {
      lastEl.appendChild(ss.cursorEl);
    }
  }

  // —— 流式 Markdown 增量渲染 ——
  // 长文本时把已稳定的前缀缓存起来，只重新解析正在增长的尾部，
  // 避免每帧对整段做 marked.parse（那是 O(n²)）。
  function findStableCut(text) {
    if (text.length < 1200) return 0;
    var idx = text.lastIndexOf('\n\n');
    if (idx < 800) return 0;
    var head = text.slice(0, idx);
    // 代码围栏未闭合时不能切，否则尾部会被当成新的代码块
    var fences = (head.match(/```/g) || []).length;
    if (fences % 2 !== 0) {
      var lastFence = head.lastIndexOf('```');
      var prevFence = lastFence > 0 ? head.lastIndexOf('```', lastFence - 1) : -1;
      if (prevFence < 0) return 0;
      var nl = head.indexOf('\n', lastFence);
      return nl >= 0 ? nl + 1 : 0;
    }
    // 切点落在列表中间时不切，否则会把一个列表拆成两个
    var rest = text.slice(idx + 2, idx + 60);
    if (/^\s{0,3}([-*+]|\d+\.)\s/.test(rest)) return 0;
    return idx + 2;
  }

  function renderMarkdownInto(segEl, text) {
    var cache = segEl._mdCache;
    if (!cache) { cache = segEl._mdCache = { cut: 0, html: '' }; }
    // 文本变短（重新生成/回退）时缓存失效
    if (text.length < cache.cut) { cache.cut = 0; cache.html = ''; }
    var cut = findStableCut(text);
    if (cut > cache.cut) {
      cache.html = renderMarkdown(text.slice(0, cut));
      cache.cut = cut;
    }
    var tail = text.slice(cache.cut);
    segEl.innerHTML = cache.html + (tail ? renderMarkdown(tail) : '');
  }

  // 渲染一帧：补齐段 DOM、只更新变化的文本段、高亮、光标、滚动
  function flushStreamRender(sessionId) {
    var ss = streamStates[sessionId];
    if (!ss || !ss.streaming || !ss.containerEl) return;
    var s = getSessionById(sessionId);
    var cur = s && s.messages[ss.msgIdx];
    if (!cur) return;
    var segs = cur.segments || [];

    // 1. 数据新增的段，补齐对应 DOM（与 segEls 索引一一对应）
    for (var i = ss.segEls.length; i < segs.length; i++) {
      var el = createSegEl(segs[i], i);
      ss.segEls[i] = el;
      ss.containerEl.appendChild(el);
    }

    // 2. 仅重渲染内容发生变化的 text / reasoning 段（增量，避免重复高亮与重排）
    for (var j = 0; j < segs.length; j++) {
      var seg = segs[j];
      var segEl = ss.segEls[j];
      if (!segEl) continue;
      var content = seg.content || '';
      var len = content.length;
      if (segEl._srcLen === len) continue;
      if (seg.type === 'text') {
        // 长文本流式时把重解析频率限制在 ~16fps；短文本仍逐帧渲染
        var now = Date.now();
        if (len > 1200 && segEl._parseAt && now - segEl._parseAt < 60) continue;
        segEl._parseAt = now;
        renderMarkdownInto(segEl, content);
        highlightCode(segEl);
      } else if (seg.type === 'reasoning') {
        var rc = segEl.querySelector('.reasoning-content');
        if (rc) rc.textContent = content;
      }
      segEl._srcLen = len;
    }

    // 3. 光标定位到最后一段
    updateCursor(sessionId);

    // 4. 仅当用户贴近底部时自动跟随
    if (messagesPinned) scrollToBottom();
    else updateJumpButton();
  }

  // 用 requestAnimationFrame 合并高频 chunk，每帧最多渲染一次
  function scheduleStreamRender(sessionId) {
    var ss = streamStates[sessionId];
    if (!ss || ss.rafPending) return;
    ss.rafPending = true;
    requestAnimationFrame(function() {
      var s2 = streamStates[sessionId];
      if (!s2) return;
      s2.rafPending = false;
      flushStreamRender(sessionId);
    });
  }

  function rebuildStreamDOM(sessionId) {
    var ss = streamStates[sessionId];
    if (!ss || !ss.streaming) return;
    var s = getSessionById(sessionId);
    if (!s) return;
    var cur = s.messages[ss.msgIdx];
    if (!cur) return;
    var msgEl = document.getElementById('msg-' + ss.msgIdx);
    if (!msgEl) return;
    var containerId = 'stream-' + sessionId + '-' + ss.msgIdx;
    msgEl.className = 'msg assistant streaming';
    msgEl.innerHTML = '<div class="stream-container" id="' + containerId + '"></div>';
    ss.containerEl = document.getElementById(containerId);
    ss.segEls = [];
    ss.cursorEl = null;
    ss.progressEl = null;
    flushStreamRender(sessionId);
  }

  function appendReasoning(sessionId, chunk) {
    var cur = ensureStreamMsg(sessionId);
    if (!cur) return;
    cur.reasoning += chunk;
    if (!cur.segments) cur.segments = [];
    var lastSeg = cur.segments[cur.segments.length - 1];
    if (lastSeg && lastSeg.type === 'reasoning') { lastSeg.content += chunk; }
    else { cur.segments.push({ type: 'reasoning', content: chunk }); }
    scheduleStreamRender(sessionId);
  }

  function appendContent(sessionId, chunk) {
    var cur = ensureStreamMsg(sessionId);
    if (!cur) return;
    cur.content += chunk;
    if (!cur.segments) cur.segments = [];
    var lastSeg = cur.segments[cur.segments.length - 1];
    if (lastSeg && lastSeg.type === 'text') { lastSeg.content += chunk; }
    else { cur.segments.push({ type: 'text', content: chunk }); }
    scheduleStreamRender(sessionId);
  }

  function updateToolCallProgress(sessionId, progress) {
    if (!progress) return;
    var cur = ensureStreamMsg(sessionId);
    if (!cur) return;
    var ss = getStreamState(sessionId);
    if (!ss.containerEl) return;
    if (!ss.progressEl) {
      ss.progressEl = document.createElement('div');
      ss.progressEl.className = 'tool-progress-indicator';
      ss.containerEl.appendChild(ss.progressEl);
    }
    var kb = (progress.args_bytes / 1024).toFixed(1);
    var zhName = TOOL_NAMES_ZH[progress.name] || progress.name;
    ss.progressEl.innerHTML = '<span class="spinner-dot"></span> ' + escHtml(zhName) + ': 生成参数中... ' + kb + 'KB';
    if (messagesPinned) scrollToBottom();
  }

  function appendToolCall(sessionId, tc) {
    var cur = ensureStreamMsg(sessionId);
    if (!cur) return;
    var ss = getStreamState(sessionId);
    removeEl(ss.progressEl);
    ss.progressEl = null;
    cur.toolCalls.push({ name: tc.name, args: tc.args, result: undefined, error: false, open: false });
    if (!cur.segments) cur.segments = [];
    cur.segments.push({ type: 'tool_call', name: tc.name, args: tc.args, result: undefined, error: false, open: false });
    // 工具已开始执行：服务端到 tool_result 前不会再发任何业务消息，
    // 此时必须放宽空闲看门狗，否则长命令会被误判为断线。
    ss.toolPending = true;
    armStreamWatchdog(sessionId);
    scheduleStreamRender(sessionId);
  }

  function updateToolResult(sessionId, result) {
    var cur = ensureStreamMsg(sessionId);
    if (!cur) return;
    var text = (result === undefined || result === null) ? '' : String(result);
    var ss = getStreamState(sessionId);
    var errFlag = text.indexOf('错误') === 0;
    if (cur.toolCalls && cur.toolCalls.length > 0) {
      var lastTc = cur.toolCalls[cur.toolCalls.length - 1];
      lastTc.result = text;
      lastTc.error = errFlag;
    }
    if (cur.segments) {
      for (var i = cur.segments.length - 1; i >= 0; i--) {
        if (cur.segments[i].type === 'tool_call' && cur.segments[i].result === undefined) {
          cur.segments[i].result = text;
          cur.segments[i].error = errFlag;
          var segEl = ss.segEls[i];
          if (segEl) {
            var resultPre = segEl.querySelector('.tool-result pre');
            if (resultPre) {
              resultPre.textContent = text;
              resultPre.style.opacity = '1';
              resultPre.className = errFlag ? 'error' : 'success';
            }
          }
          break;
        }
      }
    }
    // 工具结束，回到常规空闲阈值
    ss.toolPending = false;
    armStreamWatchdog(sessionId);
    if (messagesPinned) scrollToBottom();
  }

  function finishStream(sessionId, response, error) {
    var ss = getStreamState(sessionId);
    var idx = ss.msgIdx;
    var wasVisible = isSessionVisible(sessionId);
    ss.streaming = false;
    updateMessagesBusy();
    ss.rafPending = false;
    ss.toolPending = false;
    removeEl(ss.cursorEl);
    ss.cursorEl = null;
    removeEl(ss.progressEl);
    ss.progressEl = null;
    ss.msgIdx = -1;
    ss.containerEl = null;
    ss.segEls = [];
    if (streamTimers[sessionId]) { clearTimeout(streamTimers[sessionId]); delete streamTimers[sessionId]; }

    var s = getSessionById(sessionId);
    if (!s) return;

    // 流结束（取消/超时/出错）时清理仍未回答的问题，避免卡片永久悬挂
    if (questionStates[sessionId]) clearQuestion(sessionId);

    var lastMsg = s.messages[s.messages.length - 1];
    if (lastMsg && lastMsg.role === 'assistant') {
      lastMsg._done = true;
      if (response !== undefined && response !== null && response !== '') lastMsg.content = response;
    }
    if (error) {
      s.messages.push({ role: 'assistant', content: '执行出错：' + error, reasoning: '', toolCalls: [], segments: [], _done: true });
    }

    if (wasVisible) {
      var msgEl = document.getElementById('msg-' + idx);
      if (error || !msgEl || !lastMsg || lastMsg.role !== 'assistant') {
        renderMessages();
      } else {
        // 增量渲染由 rAF 驱动：最后一个分片可能还没上屏就收到了 done，
        // 旧逻辑只回填已存在的 .bubble，短回答（单分片）会得到一整条空白气泡。
        // 这里直接按数据重建这一条消息，保证内容一定完整上屏。
        var holder = document.createElement('div');
        holder.innerHTML = renderMessage(lastMsg, idx);
        var freshMsg = holder.firstElementChild;
        if (freshMsg && msgEl.parentNode) {
          msgEl.parentNode.replaceChild(freshMsg, msgEl);
          highlightCode(freshMsg);
          if (messagesPinned) scrollToBottom();
        } else {
          renderMessages();
        }
      }
    }

    s.messageCount = s.messages.length;
    var firstUser = null;
    for (var i = 0; i < s.messages.length; i++) {
      if (s.messages[i].role === 'user') { firstUser = s.messages[i]; break; }
    }
    s.preview = firstUser ? firstUser.content.slice(0, 50) : '';
    if (s.preview) s.name = s.preview.slice(0, 30);
    renderSessions();
    updateSendButton();
  }

  // 连接断开时把所有仍标记为 streaming 的会话收尾。
  // 只做状态复位，不追加错误消息（避免断线刷屏），下一次渲染会带走残留光标。
  function abortStuckStreams() {
    var changed = false;
    for (var sid in streamStates) {
      var ss = streamStates[sid];
      if (!ss || !ss.streaming) continue;
      changed = true;
      ss.streaming = false;
      ss.rafPending = false;
      removeEl(ss.cursorEl);
      ss.cursorEl = null;
      removeEl(ss.progressEl);
      ss.progressEl = null;
      ss.msgIdx = -1;
      ss.containerEl = null;
      ss.segEls = [];
      if (streamTimers[sid]) { clearTimeout(streamTimers[sid]); delete streamTimers[sid]; }
      var sess = getSessionById(sid);
      if (sess && sess.messages.length) {
        var last = sess.messages[sess.messages.length - 1];
        if (last && last.role === 'assistant' && !last._done) {
          last._done = true;
          if (!last.content) last.content = '（连接中断，此回复未完整接收）';
        }
      }
    }
    if (changed) {
      renderSessions();
      updateSendButton();
    }
    updateMessagesBusy();
    // 流结束后按钮应自动隐藏（updateJumpButton 内部看 hasAnyStreaming）
    updateJumpButton();
  }

  function stopSessionStreaming(sessionId) {
    var s = getSessionById(sessionId);
    if (!s) return;
    var sid = resolveServerSessionId(s);
    if (!sid) return;
    sendWS({ type: 'cancel', session_id: sid });
  }

  window.stopStreaming = function() {
    var s = getActiveSession();
    if (!s) return;

    // 提问等待中：收敛到 cancelActiveQuestion，避免两处取消逻辑分叉
    if (getActiveQuestion()) {
      window.cancelActiveQuestion();
      return;
    }

    var ss = streamStates[s.id];
    if (ss && ss.streaming) {
      stopSessionStreaming(s.id);
      finishStream(s.id, null, '用户停止生成');
    }
  };

  function updateSendButton() {
    var sendBtn = document.getElementById('send-btn');
    var stopBtn = document.getElementById('stop-btn');
    var streaming = isActiveStreaming();
    var pending = !!getActiveQuestion();

    // 提问等待期间输入框保持可用：可直接输入自然语言作答
    sendBtn.style.display = 'block';
    sendBtn.disabled = streaming;
    stopBtn.style.display = (streaming || pending) ? 'block' : 'none';
    stopBtn.title = pending && !streaming ? '取消该提问' : '停止生成';
    stopBtn.textContent = (pending && !streaming) ? '取消提问' : '停止';
    var inputEl = document.getElementById('input');
    if (inputEl) {
      inputEl.placeholder = pending
        ? '可直接输入自然语言回答，也可点选上方选项…'
        : '输入消息，Enter 发送，Shift+Enter 换行...';
    }
  }

  // ========== ASK USER QUESTION（内联卡片，仅展示，不写入消息数据） ==========
  // 待回答问题按会话保存在内存中，不进入 session.messages
  var questionStates = {};
  var questionTicker = null;

  function getActiveQuestion() {
    if (!questionStates) return null;
    var s = getActiveSession();
    if (!s) return null;
    return questionStates[s.id] || null;
  }

  // showQuestion 展示提问卡片
  // questionId 为服务端生成的提问标识，回答问题时会回传用于匹配
  // expiresAt 为过期时间（RFC3339，空表示不超时）
  // createdAt 为提问创建时间（RFC3339）：刷新/重连后用服务端时间计算已等待时长，避免重新计时
  function showQuestion(sessionId, questions, questionId, expiresAt, createdAt) {
    questionStates[sessionId] = {
      sessionId: sessionId,
      questionId: questionId || '',
      expiresAt: expiresAt || '',
      createdAt: parseServerTime(createdAt),
      questions: questions,
      currentIdx: 0,
      answers: {},
      customText: {}
    };
    // 等待回答期间：暂停空闲看门狗，并结束「正在流式输出」的外观
    if (streamTimers[sessionId]) { clearTimeout(streamTimers[sessionId]); delete streamTimers[sessionId]; }
    pauseStreamAppearance(sessionId);
    if (isSessionVisible(sessionId)) mountQuestionCard(sessionId);
    startQuestionTicker();
    updateSendButton();
  }

  // parseServerTime 解析服务端 RFC3339 时间，失败时回退当前时间
  function parseServerTime(value) {
    if (!value) return Date.now();
    var ms = Date.parse(value);
    if (isNaN(ms)) return Date.now();
    // 防止服务端与本地时钟偏差导致出现负数等待时长
    return Math.min(ms, Date.now());
  }

  // cancelActiveQuestion 主动取消当前提问（服务端会回填占位结果，会话不卡死）
  window.cancelActiveQuestion = function() {
    var qs = getActiveQuestion();
    if (!qs) return;
    if (!isWsOpen()) {
      toast('连接已断开，无法取消提问', 'error');
      ensureConnected();
      return;
    }
    var s = getSessionById(qs.sessionId);
    var sid = s ? resolveServerSessionId(s) : '';
    if (sid) {
      sendWS({ type: 'cancel', session_id: sid });
    }
    clearQuestion(qs.sessionId);
    var ss = getStreamState(qs.sessionId);
    ss.streaming = false;
    updateMessagesBusy();
    toast('已取消该提问');
    updateSendButton();
  };

  // pauseStreamAppearance 暂停流式外观但保留已渲染内容（用于提问等待）
  function pauseStreamAppearance(sessionId) {
    var ss = getStreamState(sessionId);
    removeEl(ss.cursorEl);
    ss.cursorEl = null;
    removeEl(ss.progressEl);
    ss.progressEl = null;
    ss.streaming = false;
    ss.rafPending = false;
    updateMessagesBusy();
    ss.msgIdx = -1;
    ss.containerEl = null;
    ss.segEls = [];
  }

  function clearQuestion(sessionId) {
    delete questionStates[sessionId];
    var el = document.getElementById('q-inline');
    // 全局只有一个 #q-inline，只有它确实属于该会话时才移除，
    // 否则多个会话同时有提问时会误删当前正在看的那张卡片
    if (el && el.parentNode && el.getAttribute('data-q-session') === sessionId) {
      el.parentNode.removeChild(el);
    }
    if (Object.keys(questionStates).length === 0) stopQuestionTicker();
    updateSendButton();
  }

  // handleQuestionCleared 服务端通知提问已结束（已回答/已过期/已取消/无提问）
  function handleQuestionCleared(sessionId, msg) {
    var qs = questionStates[sessionId];
    // 忽略旧提问的清理消息，避免误删当前卡片
    if (qs && msg.question_id && qs.questionId && msg.question_id !== qs.questionId) return;

    var reason = msg.reason || '';
    if (reason === 'none') return; // 查询结果：当前无待回答提问

    if (qs) clearQuestion(sessionId);

    if (reason === 'expired') {
      toast('提问已超时未被回答，Agent 已自动跳过并继续执行', 'error');
    } else if (reason === 'cancelled') {
      toast('提问已取消');
    }

    // 服务端会（或已经）继续执行，前端回到「执行中」状态
    if (reason === 'answered' || reason === 'expired') {
      var ss = getStreamState(sessionId);
      if (!ss.streaming) {
        ss.streaming = true;
        armStreamWatchdog(sessionId);
      }
    }
    updateMessagesBusy();
    updateSendButton();
  }

  // startQuestionTicker / stopQuestionTicker 只刷新「已等待时长」文本，不重建卡片
  function startQuestionTicker() {
    if (questionTicker) return;
    questionTicker = setInterval(function () {
      var s = getActiveSession();
      var qs = s ? questionStates[s.id] : null;
      var el = document.getElementById('q-elapsed');
      if (!qs || !el) return;
      el.textContent = formatElapsed(Date.now() - qs.createdAt);
    }, 1000);
  }

  function stopQuestionTicker() {
    if (questionTicker) { clearInterval(questionTicker); questionTicker = null; }
  }

  function formatElapsed(ms) {
    var sec = Math.max(0, Math.floor(ms / 1000));
    if (sec < 60) return sec + ' 秒';
    var min = Math.floor(sec / 60);
    return min + ' 分 ' + (sec % 60) + ' 秒';
  }

  function buildQuestionCardHtml(qs) {
    var q = qs.questions[qs.currentIdx];
    var isLast = qs.currentIdx >= qs.questions.length - 1;

    var progressHtml = '';
    for (var i = 0; i < qs.questions.length; i++) {
      var dotCls = 'q-progress-dot';
      if (i === qs.currentIdx) dotCls += ' active';
      else if (qs.answers[qs.questions[i].question]) dotCls += ' answered';
      if (qs.questions.length > 1) {
        progressHtml += '<span class="' + dotCls + '" data-action="nav-question" data-index="' + i + '" role="button" tabindex="0" title="第' + (i+1) + '题"></span>';
      }
    }

    var optionsHtml = '';
    var selectedValue = qs.answers[q.question] || '';
    var selectedList = selectedValue ? selectedValue.split(', ') : [];
    var isMulti = q.multi_select;
    var isOtherSelected = selectedList.indexOf('__other__') >= 0;

    for (var j = 0; j < q.options.length; j++) {
      var opt = q.options[j];
      var isSelected = selectedList.indexOf(opt.label) >= 0;
      var cardCls = 'option-card';
      if (isSelected) cardCls += ' selected';
      var indicatorHtml;
      if (isMulti) {
        indicatorHtml = '<div class="opt-check">' + (isSelected ? '✓' : '') + '</div>';
      } else {
        indicatorHtml = '<div class="opt-radio"></div>';
      }
      optionsHtml +=
        '<div class="' + cardCls + '" data-action="select-option" data-index="' + j + '" data-nav-group="1" role="' + (isMulti ? 'checkbox' : 'radio') + '" aria-checked="' + (isSelected ? 'true' : 'false') + '" tabindex="0">' +
        indicatorHtml +
        '<div class="opt-body">' +
        '<div class="opt-label">' + escHtml(opt.label) + '</div>' +
        '<div class="opt-desc">' + escHtml(opt.description || '') + '</div>' +
        '</div></div>';
    }

    var otherCardCls = 'option-card other-option';
    if (isOtherSelected) otherCardCls += ' selected';
    optionsHtml +=
      '<div class="' + otherCardCls + '" data-action="select-other" data-nav-group="1" role="' + (isMulti ? 'checkbox' : 'radio') + '" aria-checked="' + (isOtherSelected ? 'true' : 'false') + '" tabindex="0">' +
      (isMulti
        ? '<div class="opt-check">' + (isOtherSelected ? '✓' : '') + '</div>'
        : '<div class="opt-radio"></div>') +
      '<div class="opt-body">' +
      '<div class="opt-label">自定义答案</div>' +
      '<div class="opt-desc">输入你自己的答案</div>' +
      '<div class="custom-input-wrap' + (isOtherSelected ? ' visible' : '') + '">' +
      '<input type="text" class="q-custom-input" placeholder="输入自定义答案..." value="' + escHtml(qs.customText[q.question] || '') + '">' +
      '</div>' +
      '</div></div>';

    var typeHint = isMulti ? '（可多选）' : '（单选）';

    var navHtml = '<button class="btn-cancel" data-action="cancel-question">取消提问</button>';
    if (qs.questions.length > 1) {
      navHtml += '<button class="btn-back' + (qs.currentIdx === 0 ? ' is-invisible' : '') + '" data-action="nav-prev" type="button">上一题</button>';
    }
    if (isLast) {
      navHtml += '<button class="btn-submit" data-action="submit-answers" id="q-submit-btn">提交答案</button>';
    } else {
      navHtml += '<button class="btn-next" data-action="nav-next">下一题</button>';
    }

    return '<div class="msg question-inline" id="q-inline" data-q-session="' + escHtml(qs.sessionId) + '">' +
      '<div class="question-card">' +
      '<h2><span class="q-icon"><svg class="icon icon-12" aria-hidden="true" focusable="false"><use href="#i-spark"/></svg></span> 需要你的选择</h2>' +
      '<div class="q-subtitle"><span class="q-waiting-dot"></span>Agent 正在等待你的回答（已等待 <span id="q-elapsed">' + formatElapsed(Date.now() - qs.createdAt) + '</span>），也可直接在下方输入框用自然语言回答</div>' +
      (qs.questions.length > 1 ? '<div class="q-progress">' + progressHtml + '</div>' : '') +
      '<div class="q-block">' +
      '<span class="q-header">' + escHtml(q.header) + '</span>' +
      '<div class="q-text">' + escHtml(q.question) + '</div>' +
      '<div class="q-type-hint">' + typeHint + '</div>' +
      '<div class="q-options" role="' + (isMulti ? 'group' : 'radiogroup') + '">' + optionsHtml + '</div>' +
      '</div>' +
      '<div class="q-navigation">' + navHtml + '</div>' +
      '</div></div>';
  }

  // 原地替换卡片（保持消息流位置，不影响流式输出）
  function renderQuestionCard(sessionId) {
    var qs = questionStates[sessionId];
    if (!qs) return;
    var holder = document.createElement('div');
    holder.innerHTML = buildQuestionCardHtml(qs);
    var node = holder.firstChild;
    var old = document.getElementById('q-inline');
    if (old && old.parentNode) {
      old.parentNode.replaceChild(node, old);
    } else {
      var container = document.getElementById('messages');
      if (container) container.appendChild(node);
    }
    var q = qs.questions[qs.currentIdx];
    var sel = qs.answers[q.question] || '';
    if (sel === '__other__' || sel.indexOf('__other__') >= 0) {
      setTimeout(function() {
        var input = node.querySelector('.custom-input-wrap.visible input');
        if (input) input.focus();
      }, 60);
    }
  }

  function mountQuestionCard(sessionId) {
    var container = document.getElementById('messages');
    if (!container) return;
    var welcome = container.querySelector('.welcome');
    if (welcome) welcome.parentNode.removeChild(welcome);
    renderQuestionCard(sessionId);
    if (messagesPinned) scrollToBottom();
  }

  window.selectOption = function(idx, cardEl) {
    var qs = getActiveQuestion();
    if (!qs) return;
    var q = qs.questions[qs.currentIdx];
    var opt = q.options[idx];

    if (q.multi_select) {
      var selected = qs.answers[q.question] || '';
      var selectedList = selected ? selected.split(', ') : [];
      var pos = selectedList.indexOf(opt.label);
      if (pos >= 0) {
        selectedList.splice(pos, 1);
      } else {
        var otherPos = selectedList.indexOf('__other__');
        if (otherPos >= 0) selectedList.splice(otherPos, 1);
        selectedList.push(opt.label);
      }
      qs.answers[q.question] = selectedList.join(', ');
    } else {
      qs.answers[q.question] = opt.label;
    }

    delete qs.customText[q.question];

    renderQuestionCard(qs.sessionId);
  };

  window.selectOtherOption = function(cardEl) {
    var qs = getActiveQuestion();
    if (!qs) return;
    var q = qs.questions[qs.currentIdx];

    if (q.multi_select) {
      var selected = qs.answers[q.question] || '';
      var selectedList = selected ? selected.split(', ') : [];
      var pos = selectedList.indexOf('__other__');
      if (pos >= 0) {
        selectedList.splice(pos, 1);
        delete qs.customText[q.question];
      } else {
        selectedList.push('__other__');
      }
      qs.answers[q.question] = selectedList.join(', ');
    } else {
      if (qs.answers[q.question] === '__other__') {
        delete qs.answers[q.question];
      } else {
        qs.answers[q.question] = '__other__';
      }
    }

    renderQuestionCard(qs.sessionId);
  };

  window.updateCustomText = function(text) {
    var qs = getActiveQuestion();
    if (!qs) return;
    var q = qs.questions[qs.currentIdx];
    qs.customText[q.question] = text;
  };

  window.navigateToQuestion = function(idx) {
    var qs = getActiveQuestion();
    if (!qs) return;
    qs.currentIdx = idx;
    renderQuestionCard(qs.sessionId);
  };

  window.navigateQuestion = function(delta) {
    var qs = getActiveQuestion();
    if (!qs) return;
    var newIdx = qs.currentIdx + delta;
    if (newIdx >= 0 && newIdx < qs.questions.length) {
      qs.currentIdx = newIdx;
      renderQuestionCard(qs.sessionId);
    }
  };

  window.goNextOrSubmit = function() {
    var qs = getActiveQuestion();
    if (!qs) return;
    if (qs.currentIdx < qs.questions.length - 1) {
      navigateQuestion(1);
    } else {
      submitQuestionAnswers();
    }
  };

  // collectAnswers 把「选项态 + 自定义文本」归一化成服务端需要的 {题面: 答案}。
  // overrideIndex >= 0 时，用 overrideText 覆盖该题（输入框自然语言作答），
  // 其余题继续用用户已选的答案，不能把所有题都改成同一段文本。
  function collectAnswers(qs, overrideIndex, overrideText) {
    var out = {};
    for (var i = 0; i < qs.questions.length; i++) {
      var q = qs.questions[i];
      if (i === overrideIndex) {
        out[q.question] = overrideText;
        continue;
      }
      var answer = qs.answers[q.question] || '';
      if (q.multi_select) {
        var parts = answer ? answer.split(', ') : [];
        var finalParts = [];
        for (var p = 0; p < parts.length; p++) {
          if (parts[p] === '__other__') {
            var customText = qs.customText[q.question] || '';
            if (customText) finalParts.push(customText);
          } else {
            finalParts.push(parts[p]);
          }
        }
        out[q.question] = finalParts.join(', ');
      } else if (answer === '__other__') {
        out[q.question] = qs.customText[q.question] || '(自定义答案)';
      } else {
        out[q.question] = answer;
      }
      if (!out[q.question]) out[q.question] = '(未回答)';
    }
    return out;
  }

  window.submitQuestionAnswers = function() {
    var qs = getActiveQuestion();
    if (!qs) return;

    // 断线时保留卡片，避免答案进入内存队列后丢失
    if (!isWsOpen()) {
      toast('连接已断开，答案未提交；重连后再试', 'error');
      ensureConnected();
      return;
    }

    var finalAnswers = collectAnswers(qs, -1, '');

    var s = getSessionById(qs.sessionId);
    var serverSid = s ? resolveServerSessionId(s) : '';
    // 回传 question_id，服务端据此校验答案是否属于当前提问
    sendWS({ type: 'answer_question', session_id: serverSid, question_id: qs.questionId || '', answers: finalAnswers });

    clearQuestion(qs.sessionId);

    // 服务端会从暂停点继续执行，前端恢复「执行中」状态并重新武装空闲看门狗
    var ss = getStreamState(qs.sessionId);
    ss.streaming = true;
    armStreamWatchdog(qs.sessionId);
    updateMessagesBusy();
    updateSendButton();
  }

  // ========== USER INPUT ==========

  function flushPendingMessages(frontendSessionId) {
    var queue = pendingMessages[frontendSessionId];
    if (!queue || queue.length === 0) return;
    var target = getSessionById(frontendSessionId);
    if (!target || !target.serverSessionId) return;
    for (var i = 0; i < queue.length; i++) {
      sendWS({ type: 'chat', content: queue[i].content, session_id: target.serverSessionId });
    }
    delete pendingMessages[frontendSessionId];
  }

  // IME 安全回车：中文/日文/韩文输入法用 Enter 确认候选词，此时 isComposing 为 true。
  // Safari 存在 compositionend 早于确认键 keydown 的事件顺序问题（WebKit bug 165004），
  // 因此额外用 keyCode === 229 与 compositionend 时间戳兜底。
  var lastCompositionEndAt = null;

  window.onInputKey = function(e) {
    if (e.key !== 'Enter' || e.shiftKey) return true;
    e.preventDefault();
    if (e.isComposing || e.keyCode === 229) return false;
    if (lastCompositionEndAt !== null && Math.abs(e.timeStamp - lastCompositionEndAt) < 50) return false;
    sendMessage();
    return false;
  };

  window.sendMessage = function() {
    var input = document.getElementById('input');
    var text = input.value.trim();
    if (!text) return;

    // 断线时不发送：消息只会进内存队列（wsOutbox），刷新/关页就凭空消失，
    // 服务端从未收到也不会产生回复。保留输入内容，重连后再发。
    if (!isWsOpen()) {
      toast('连接已断开，消息未发送；重连后再试', 'error');
      ensureConnected();
      return;
    }

    // 提问等待中：允许直接输入自然语言作答（服务端会把它作为该提问的答案）
    var activeQuestion = getActiveQuestion();

    if (!activeQuestion && isActiveStreaming()) {
      toast('正在生成回复，请等待完成或点击「停止」', 'error');
      return;
    }

    input.value = '';
    input.style.height = 'auto';

    if (!state.activeSessionId) {
      createSession();
    }

    var s = getActiveSession();
    if (!s) return;

    // 作答场景：把输入框文本作为「当前题」的答案，其余题保留用户已选项
    if (activeQuestion) {
      var curQ = activeQuestion.questions[activeQuestion.currentIdx] || activeQuestion.questions[0] || {};
      var finalAnswers = collectAnswers(activeQuestion, activeQuestion.currentIdx, text);
      var serverSid = resolveServerSessionId(s);
      sendWS({ type: 'answer_question', session_id: serverSid, question_id: activeQuestion.questionId || '', answers: finalAnswers });

      // 本地记录为一条用户消息，保持对话记录完整
      var echo = '↩ 回答' + (curQ.header ? '「' + curQ.header + '」' : '') + '：' + text;
      var echoMsg = { role: 'user', content: echo, reasoning: '', toolCalls: [] };
      s.messages.push(echoMsg);
      s.messageCount = s.messages.length;
      s.preview = text.slice(0, 50);
      clearQuestion(s.id);

      var qss = getStreamState(s.id);
      qss.streaming = true;
      armStreamWatchdog(s.id);
      updateMessagesBusy();
      // 只追加这条回答，不重解析上面整段历史
      if (!appendMessageEl(s, echoMsg, s.messages.length - 1)) renderMessages();
      renderSessions();
      updateSendButton();
      messagesPinned = true;
      scrollToBottom();
      return;
    }

    var userMsg = { role: 'user', content: text, reasoning: '', toolCalls: [] };
    s.messages.push(userMsg);
    s.messageCount = s.messages.length;
    s.preview = text.slice(0, 50);
    s.name = text.slice(0, 30);

    var ss = getStreamState(s.id);
    ss.streaming = true;
    updateMessagesBusy();

    // 空闲看门狗：有事件到达会不断重置，不会因总时长限制而误判超时
    armStreamWatchdog(s.id);

    // 只追加这一条（O(1)），不再为新增一条消息重绘并重解析整段历史
    if (!appendMessageEl(s, userMsg, s.messages.length - 1)) renderMessages();
    renderSessions();
    messagesPinned = true;
    scrollToBottom();
    updateSendButton();

    ensureConnected();
    sendChatForSession(s, text);
  };

  // sendChatForSession 发消息时确保带上服务端 session id。
  // 本地还没拿到 serverSessionId（刚建会话、session_info 未回）时先暂存，
  // 收到 session_info 后由 flushPendingMessages 补发；3 秒内仍没拿到则按
  // 旧行为发空 id（服务端会回退到 activeSessionID），避免消息卡住不行。
  function sendChatForSession(s, text) {
    var sid = resolveServerSessionId(s);
    if (sid) {
      sendWS({ type: 'chat', content: text, session_id: sid });
      return;
    }
    if (!pendingMessages[s.id]) pendingMessages[s.id] = [];
    pendingMessages[s.id].push({ content: text });
    setTimeout(function () {
      var queued = pendingMessages[s.id];
      if (!queued || queued.length === 0) return;
      delete pendingMessages[s.id];
      for (var i = 0; i < queued.length; i++) {
        // 仍然没有 id：交给服务端按 activeSessionID 分配
        sendWS({ type: 'chat', content: queued[i].content, session_id: '' });
      }
    }, 3000);
  }

  // ========== SIDEBAR COLLAPSE ==========
  var sidebarCollapsed = localStorage.getItem('lite_agent_sidebar_collapsed') === 'true';
  var taskPanelCollapsed = localStorage.getItem('lite_agent_task_panel_collapsed') === 'true';

  // 移动端抽屉：只在窄屏使用，桌面端是常驻侧栏。
  // 关闭态把侧栏设为 inert（等效原生 dialog 的不可交互），打开态把主区域设为 inert，
  // 这样不可见的控件不会被 Tab 命中，背后内容也不会被误操作。
  var drawerMQ = window.matchMedia('(max-width: 640px)');

  function isMobileDrawer() { return drawerMQ.matches; }

  function setDrawerState(open) {
    var sb = document.getElementById('sidebar');
    var bd = document.getElementById('drawer-backdrop');
    var main = document.getElementById('main');
    var menuBtn = document.querySelector('.mobile-menu-btn');
    if (!sb) return;
    sb.classList.toggle('drawer-open', open);
    if (bd) bd.classList.toggle('show', open);
    if (isMobileDrawer()) {
      sb.inert = !open;
      if (main) main.inert = open;
    } else {
      // 桌面端侧栏常驻：任何时候都不能 inert
      sb.inert = false;
      if (main) main.inert = false;
    }
    if (menuBtn) menuBtn.setAttribute('aria-expanded', open ? 'true' : 'false');
  }

  // 断点变化时必须清理 inert，否则从窄屏拉到桌面会留下一个不可交互的主区域
  function onDrawerBreakpointChange() {
    var sb = document.getElementById('sidebar');
    var main = document.getElementById('main');
    if (!sb) return;
    if (!isMobileDrawer() || !sb.classList.contains('drawer-open')) {
      sb.inert = false;
      if (main) main.inert = false;
    }
  }
  if (drawerMQ.addEventListener) drawerMQ.addEventListener('change', onDrawerBreakpointChange);
  else if (drawerMQ.addListener) drawerMQ.addListener(onDrawerBreakpointChange);

  window.toggleDrawer = function () {
    var sb = document.getElementById('sidebar');
    if (!sb) return;
    var open = !sb.classList.contains('drawer-open');
    setDrawerState(open);
    if (open) {
      var first = sb.querySelector('.session-open, [data-action="new-session"]');
      if (first) { try { first.focus(); } catch (e) {} }
    }
  };

  window.closeDrawer = function () {
    var sb = document.getElementById('sidebar');
    // 桌面端 switchSession 也会调用：不是打开态就直接返回，避免抢焦点
    if (!sb || !sb.classList.contains('drawer-open')) return;
    setDrawerState(false);
    if (isMobileDrawer()) {
      var menuBtn = document.querySelector('.mobile-menu-btn');
      if (menuBtn) { try { menuBtn.focus(); } catch (e) {} }
    }
  };

  window.toggleSidebar = function() {
    sidebarCollapsed = !sidebarCollapsed;
    var sidebar = document.getElementById('sidebar');
    if (sidebarCollapsed) {
      sidebar.classList.add('collapsed');
    } else {
      sidebar.classList.remove('collapsed');
    }
    localStorage.setItem('lite_agent_sidebar_collapsed', sidebarCollapsed);
    renderCollapsedIcons();
  };

  window.toggleTaskPanel = function() {
    taskPanelCollapsed = !taskPanelCollapsed;
    var panel = document.getElementById('task-panel');
    if (taskPanelCollapsed) {
      panel.classList.add('collapsed');
    } else {
      panel.classList.remove('collapsed');
    }
    localStorage.setItem('lite_agent_task_panel_collapsed', taskPanelCollapsed);
  };

  function renderCollapsedIcons() {
    var container = document.getElementById('sidebar-collapsed-icons');
    if (!container) return;
    if (!sidebarCollapsed) { container.replaceChildren(); return; }

    var html = '';
    // 新建任务图标
    html += '<button type="button" class="sidebar-collapsed-icon" data-action="new-session" title="新建任务" aria-label="新建任务"><svg class="icon" aria-hidden="true" focusable="false"><use href="#i-plus"/></svg></button>';

    // 各 session 图标（最多显示 8 个）
    var max = Math.min(state.sessions.length, 8);
    for (var i = 0; i < max; i++) {
      var s = state.sessions[i];
      var activeClass = s.id === state.activeSessionId ? ' active' : '';
      var label = s.name ? s.name.charAt(0).toUpperCase() : '?';
      var ss = streamStates[s.id];
      var countBadge = '';
      if (ss && ss.streaming) {
        countBadge = '<span class="icon-count">●</span>';
      }
      html += '<button type="button" class="sidebar-collapsed-icon' + activeClass + '" data-action="switch-session" data-id="' + escHtml(s.id) + '" title="' + escHtml(s.name) + '" aria-label="切换到 ' + escHtml(s.name) + '">';
      html += escHtml(label) + countBadge + '</button>';
    }
    if (state.sessions.length > 8) {
      html += '<div class="sidebar-collapsed-icon" title="还有 ' + (state.sessions.length - 8) + ' 个任务">…</div>';
    }
    container.innerHTML = html;
  }

  function applyCollapsedState() {
    var sidebar = document.getElementById('sidebar');
    var panel = document.getElementById('task-panel');
    if (sidebarCollapsed) sidebar.classList.add('collapsed');
    if (taskPanelCollapsed) panel.classList.add('collapsed');
    renderCollapsedIcons();
  }

  // ========== STATUS ==========
  function setStatus(status) {
    var dot = document.getElementById('status-dot');
    var text = document.getElementById('status-text');
    var btn = document.getElementById('reconnect-btn');
    dot.className = 'dot';
    if (status === 'connected') { text.textContent = '已连接'; }
    else if (status === 'connecting') { dot.classList.add('connecting'); text.textContent = '连接中...'; }
    else { dot.classList.add('disconnected'); text.textContent = '未连接'; }
    if (btn) btn.hidden = (status !== 'disconnected');
  }

  // 重连 10 次失败后不再自动重试，给用户一个主动恢复入口
  window.reconnectNow = function() {
    reconnectAttempts = 0;
    connecting = false;
    if (state.reconnectTimer) { clearTimeout(state.reconnectTimer); state.reconnectTimer = null; }
    if (state.ws) { try { state.ws.close(); } catch (e) {} state.ws = null; }
    connect();
  };

  // ========== EVENT DELEGATION ==========
  // 所有交互统一用 data-action / data-action-change 声明，不再写内联 onclick：
  // 一是便于将来上 CSP，二是键盘可达性可以在这里集中处理。
  var ACTION_MAP = {
    'toggle-sidebar': function () { window.toggleSidebar(); },
    'toggle-drawer': function () { window.toggleDrawer(); },
    'close-drawer': function () { window.closeDrawer(); },
    'new-session': function () { window.createSession(); },
    'switch-session': function (el) { window.switchSession(el.getAttribute('data-id')); },
    'delete-session': function (el) { window.deleteSession(el.getAttribute('data-id')); },
    'toggle-task-panel': function () { window.toggleTaskPanel(); },
    'show-config': function () { window.showConfig(); },
    'clear-session': function () { window.clearSession(); },
    'delete-current-session': function () { window.deleteCurrentSession(); },
    'stop-streaming': function () { window.stopStreaming(); },
    'send-message': function () { window.sendMessage(); },
    'send-hint': function (el) { window.sendHint(el.getAttribute('data-text') || ''); },
    'reconnect': function () { window.reconnectNow(); },
    'toggle-tg-token': function (el) { window.toggleTgToken(el); },
    'start-telegram': function () { window.startTelegramBot(); },
    'stop-telegram': function () { window.stopTelegramBot(); },
    'close-config': function () { window.closeConfig(); },
    'save-config': function () { window.saveConfig(); },
    'provider-change': function (el) { window.onProviderChange(el); },
    'show-mcp-form': function (el) { window.showMCPServerForm(parseInt(el.getAttribute('data-index'), 10)); },
    'close-mcp-form': function () { window.closeMCPServerForm(); },
    'save-mcp-form': function () { window.saveMCPServer(); },
    'toggle-mcp-server': function (el) {
      window.toggleMCPServer(parseInt(el.getAttribute('data-index'), 10), el.checked);
    },
    'delete-mcp-server': function (el) { window.deleteMCPServer(parseInt(el.getAttribute('data-index'), 10)); },
    'toggle-mcp-tools': function (el) { window.toggleToolList(parseInt(el.getAttribute('data-index'), 10)); },
    'add-env-row': function () { window.addEnvRow('', ''); },
    'remove-env-row': function (el) { if (el.parentElement) el.parentElement.remove(); },
    'toggle-tool-card': function (el) {
      // 用户正在选中文字时不切换展开态，避免打断复制
      if (window.getSelection && String(window.getSelection())) return;
      var card = el.parentElement;
      if (!card) return;
      var open = card.classList.toggle('open');
      // 把展开态写回数据模型：任何一次全量重绘（切会话 / done / 载入历史）都据此恢复
      var msgEl = card.closest ? card.closest('.msg.assistant') : null;
      var s = getActiveSession();
      if (!msgEl || !s) return;
      var msgIdx = parseInt(String(msgEl.id || '').replace('msg-', ''), 10);
      var msg = isNaN(msgIdx) ? null : s.messages[msgIdx];
      if (!msg) return;
      var segIdx = parseInt(card.getAttribute('data-seg-index'), 10);
      if (!isNaN(segIdx) && msg.segments && msg.segments[segIdx]) {
        msg.segments[segIdx].open = open;
      }
      var tcIdx = parseInt(card.getAttribute('data-tool-index'), 10);
      if (!isNaN(tcIdx) && msg.toolCalls && msg.toolCalls[tcIdx]) {
        msg.toolCalls[tcIdx].open = open;
      }
    },
    'reload-mcp-config': function () { requestMCPConfig(); },
    'select-option': function (el) { window.selectOption(parseInt(el.getAttribute('data-index'), 10), el); },
    'select-other': function (el) { window.selectOtherOption(el); },
    'nav-question': function (el) { window.navigateToQuestion(parseInt(el.getAttribute('data-index'), 10)); },
    'nav-prev': function () { window.navigateQuestion(-1); },
    'nav-next': function () { window.goNextOrSubmit(); },
    'submit-answers': function () { window.submitQuestionAnswers(); },
    'cancel-question': function () { window.cancelActiveQuestion(); },
    'jump-latest': function () { scrollToBottom(); },
    'confirm-no': function () { window.closeConfirm(false); },
    'confirm-yes': function () { window.closeConfirm(true); }
  };

  function runAction(el, e) {
    var fn = ACTION_MAP[el.getAttribute('data-action')];
    if (fn) fn(el, e);
  }

  document.addEventListener('click', function (e) {
    var t = e.target;
    if (!t || !t.closest) return;
    // 表单控件自身负责交互，不向上冒泡成卡片/会话的点击
    if (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.tagName === 'SELECT') return;
    var el = t.closest('[data-action]');
    if (!el) return;
    runAction(el, e);
  });

  document.addEventListener('change', function (e) {
    var t = e.target;
    if (!t || !t.closest) return;
    var el = t.closest('[data-action-change]');
    if (!el) return;
    var fn = ACTION_MAP[el.getAttribute('data-action-change')];
    if (fn) fn(el, e);
  });

  // 非原生控件上的 Enter / Space 等价于点击
  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Enter' && e.key !== ' ' && e.key !== 'Spacebar') return;

    // 自定义答案输入框里回车 = 下一题/提交
    if (e.target && e.target.classList && e.target.classList.contains('q-custom-input')) {
      e.preventDefault();
      window.goNextOrSubmit();
      return;
    }

    var el = e.target && e.target.closest ? e.target.closest('[data-action]') : null;
    if (!el) return;
    var tag = el.tagName;
    if (tag === 'BUTTON' || tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || tag === 'A') return;
    e.preventDefault();
    el.click();
  });

  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape') return;
    var sb = document.getElementById('sidebar');
    if (sb && sb.classList.contains('drawer-open')) window.closeDrawer();
  });

  // 自定义答案输入框的内容同步
  document.addEventListener('input', function (e) {
    var t = e.target;
    if (t && t.classList && t.classList.contains('q-custom-input')) {
      window.updateCustomText(t.value);
    }
  });

  // 选项组内方向键移动焦点
  document.addEventListener('keydown', function (e) {
    var dir = 0;
    if (e.key === 'ArrowDown' || e.key === 'ArrowRight') dir = 1;
    else if (e.key === 'ArrowUp' || e.key === 'ArrowLeft') dir = -1;
    if (!dir) return;
    var el = e.target && e.target.closest ? e.target.closest('[data-nav-group]') : null;
    if (!el) return;
    var items = Array.prototype.filter.call(el.parentNode.children, function (c) {
      return c.hasAttribute && c.hasAttribute('data-action');
    });
    var idx = items.indexOf(el);
    if (idx < 0) return;
    e.preventDefault();
    var next = items[(idx + dir + items.length) % items.length];
    if (next) next.focus();
  });

  // ========== DIALOG INFRASTRUCTURE ==========
  // 三处弹层统一用原生 <dialog> + showModal()：背景 inert、焦点陷阱、Esc 关闭、
  // 焦点归还、top layer 都由浏览器负责。这里只补原生没覆盖的两件事：
  // 点遮罩关闭（Safari 尚不支持 closedby="any"）与关闭时的业务回调。

  function dialogById(id) { return document.getElementById(id); }

  // ::backdrop 的点击事件 target 就是 dialog 本身，但点 dialog 自身的内边距
  // 同样也是 dialog，必须用坐标判断，否则按在留白处也会被当成“点遮罩”关掉。
  function bindLightDismiss(dialog, onDismiss) {
    if (!dialog) return;
    var pressedOutside = false;
    function isOutside(e) {
      var r = dialog.getBoundingClientRect();
      return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
    }
    dialog.addEventListener('pointerdown', function (e) { pressedOutside = isOutside(e); });
    dialog.addEventListener('pointerup', function (e) {
      var outside = pressedOutside && isOutside(e);
      pressedOutside = false;
      if (outside) onDismiss();
    });
  }

  function openDialog(dialog) {
    if (!dialog) return;
    if (typeof dialog.showModal === 'function') {
      if (!dialog.open) dialog.showModal();
    } else {
      dialog.setAttribute('open', ''); // 极老浏览器兜底：至少能显示
    }
  }

  function closeDialog(dialog) {
    if (!dialog) return;
    if (typeof dialog.close === 'function') {
      if (dialog.open) dialog.close();
    } else {
      dialog.removeAttribute('open');
    }
  }

  function bindDialogs() {
    var confirmModal = dialogById('confirm-modal');
    // Esc / 浏览器返回手势关闭确认框时，必须丢弃待执行回调（等价于“取消”）
    if (confirmModal) {
      confirmModal.addEventListener('cancel', function () { confirmCallback = null; });
    }
    bindLightDismiss(confirmModal, function () { window.closeConfirm(false); });
    bindLightDismiss(dialogById('config-modal'), function () { window.closeConfig(); });
    bindLightDismiss(dialogById('mcp-server-modal'), function () { window.closeMCPServerForm(); });
  }


  // ========== CONFIRM DIALOG ==========
  var confirmCallback = null;

  window.confirmAction = function (message, onConfirm) {
    confirmCallback = onConfirm || null;
    document.getElementById('confirm-message').textContent = message;
    // 破坏性操作默认聚焦「取消」：由取消按钮上的 autofocus 交给浏览器处理
    openDialog(dialogById('confirm-modal'));
  };

  window.closeConfirm = function (ok) {
    var cb = confirmCallback;
    confirmCallback = null;
    closeDialog(dialogById('confirm-modal'));
    if (ok && cb) cb();
  };

  // ========== CONFIG ==========
  var llmState = {
    provider: localStorage.getItem('lite_agent_provider') || '',
    apiKey: '',
    baseUrl: localStorage.getItem('lite_agent_base_url') || '',
    model: localStorage.getItem('lite_agent_model') || ''
  };

  window.showConfig = function() {
    document.getElementById('cfg-url').value = state.serverUrl;
    document.getElementById('cfg-provider').value = llmState.provider || 'custom';
    document.getElementById('cfg-base-url').value = llmState.baseUrl;
    document.getElementById('cfg-api-key').value = llmState.apiKey;
    document.getElementById('cfg-model').value = llmState.model;
    openDialog(dialogById('config-modal'));

    // 服务端只回脱敏 Token，不能回填输入框（否则会把掩码当真实值提交）；
    // 留空表示“沿用已保存的 Token”。
    document.getElementById('cfg-tg-token').value = '';
    updateTgStatusUI();

    // sendWS 在未连接时会自动排队并在连接建立后补发，这里不再用 readyState 做前置判断：
    // 否则在首次访问（弹层早于连接完成打开）时两个请求都发不出去，
    // 导致 MCP 列表永远停在“加载中”、保存时又把空列表写回服务端。
    if (!llmState.baseUrl) {
      sendWS({ type: 'get_llm_config' });
    }
    sendWS({ type: 'get_telegram_config' });
    requestMCPConfig();
  };
  window.closeConfig = function() { closeDialog(dialogById('config-modal')); };

  window.onProviderChange = function(el) {
    var p = (el && el.value) || document.getElementById('cfg-provider').value;
    var preset = LLM_PROVIDERS[p];
    if (preset) {
      document.getElementById('cfg-base-url').value = preset.base_url;
      document.getElementById('cfg-model').value = preset.model;
    }
  };

  window.saveConfig = function() {
    var oldUrl = state.serverUrl;
    state.serverUrl = document.getElementById('cfg-url').value.trim();
    localStorage.setItem('lite_agent_url', state.serverUrl);

    llmState.provider = document.getElementById('cfg-provider').value;
    llmState.baseUrl = document.getElementById('cfg-base-url').value.trim();
    llmState.apiKey = document.getElementById('cfg-api-key').value.trim();
    llmState.model = document.getElementById('cfg-model').value.trim();
    localStorage.setItem('lite_agent_provider', llmState.provider);
    localStorage.setItem('lite_agent_base_url', llmState.baseUrl);
    localStorage.setItem('lite_agent_model', llmState.model);

    // Bot Token 不再写 localStorage：只保留在内存，随启动请求发给服务端。
    // 顺手清掉旧版本可能留下的明文残留。
    tgState.token = document.getElementById('cfg-tg-token').value.trim();
    try { localStorage.removeItem('lite_agent_tg_token'); } catch (e) {}

    closeConfig();

    if (state.serverUrl !== oldUrl) {
      reconnectAttempts = 0;
      connecting = false;
      if (state.ws) { try { state.ws.close(); } catch(e) {} state.ws = null; }
      connect();
    }

    sendLLMConfig();
    sendMCPConfig();
  };

  function sendLLMConfig() {
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) return;
    if (!llmState.baseUrl && !llmState.apiKey && !llmState.model) return;
    sendWS({
      type: 'set_llm_config',
      llm_config: {
        provider: llmState.provider,
        api_key: llmState.apiKey,
        base_url: llmState.baseUrl,
        model: llmState.model
      }
    });
  }

  function updateConfigModalIfOpen() {
    var modal = document.getElementById('config-modal');
    if (modal && modal.open) {
      document.getElementById('cfg-base-url').value = llmState.baseUrl || '';
      document.getElementById('cfg-model').value = llmState.model || '';
      document.getElementById('cfg-provider').value = llmState.provider || 'custom';
      updateTgStatusUI();
    }
  }

  // ========== TELEGRAM BOT ==========
  function updateTgStatusUI() {
    var tokenInput = document.getElementById('cfg-tg-token');
    var statusEl = document.getElementById('tg-status');
    var statusText = document.getElementById('tg-status-text');
    var startBtn = document.getElementById('tg-start-btn');
    var stopBtn = document.getElementById('tg-stop-btn');

    // 不回填 Token：服务端返回的是脱敏值，回填后保存会把掩码当真实 Token 提交
    tokenInput.placeholder = tgState.hasToken ? '已配置（留空则保持不变）' : '123456:ABC-DEF';

    statusEl.hidden = false;
    statusEl.className = 'telegram-status ' + tgState.status;
    if (tgState.status === 'running') {
      statusText.textContent = tgState.username ? '运行中 @' + tgState.username : '运行中';
      startBtn.disabled = true;
      stopBtn.disabled = false;
    } else if (tgState.status === 'error') {
      statusText.textContent = '错误: ' + (tgState.error || '未知错误');
      startBtn.disabled = false;
      stopBtn.disabled = true;
    } else {
      statusText.textContent = '已停止';
      startBtn.disabled = false;
      stopBtn.disabled = true;
    }
  }

  window.toggleTgToken = function(btn) {
    var input = document.getElementById('cfg-tg-token');
    if (!btn) btn = input.nextElementSibling;
    if (input.type === 'password') {
      input.type = 'text';
      if (btn) btn.textContent = '隐藏';
    } else {
      input.type = 'password';
      if (btn) btn.textContent = '显示';
    }
  };

  window.startTelegramBot = function() {
    var tokenInput = document.getElementById('cfg-tg-token');
    var token = tokenInput.value.trim();
    if (!token && !tgState.hasToken) {
      toast('请先输入 Telegram Bot Token', 'error');
      return;
    }

    // 只有用户真的输入了新 Token 才回传；留空 = 沿用服务端已保存的 Token
    if (token) {
      tgState.token = token;
      sendWS({
        type: 'set_telegram_config',
        telegram_config: { token: token, status: 'stopped', username: '', error: '' }
      });
      tokenInput.value = '';
    }

    sendWS({ type: 'start_telegram_bot' });

    tgState.status = 'running';
    tgState.error = '';
    updateTgStatusUI();
    toast('正在启动 Telegram Bot...', 'success');
  };

  window.stopTelegramBot = function() {
    sendWS({ type: 'stop_telegram_bot' });
    tgState.status = 'stopped';
    updateTgStatusUI();
    toast('Telegram Bot 已停止', 'success');
  };

  function requestTelegramConfig() {
    sendWS({ type: 'get_telegram_config' });
  }

  // ========== MCP SERVERS ==========

  // loaded: 是否已成功从服务端拿到配置。未加载成功前绝不能回传（会把用户已有配置清空）。
  // dirty: 本地是否已改过（用于未加载却强行新增的场景）。
  var mcpState = { servers: [], loaded: false, dirty: false };
  var mcpLoadTimer = null;

  // requestMCPConfig 拉取服务端 MCP 配置；失败/超时给出可重试的提示，
  // 避免列表无条件停在“加载中...”。
  function requestMCPConfig() {
    var list = document.getElementById('mcp-server-list');
    if (list && !mcpState.loaded) {
      list.innerHTML = '<div class="empty-state compact">加载中...</div>';
    }
    if (mcpLoadTimer) { clearTimeout(mcpLoadTimer); mcpLoadTimer = null; }
    mcpLoadTimer = setTimeout(function () {
      mcpLoadTimer = null;
      if (mcpState.loaded) return;
      var l = document.getElementById('mcp-server-list');
      if (l) {
        l.innerHTML = '<div class="empty-state compact">配置加载超时，' +
          '<span class="link-button" data-action="reload-mcp-config" role="button" tabindex="0">点击重试</span></div>';
      }
    }, 5000);
    sendWS({ type: 'get_mcp_config' });
  }

  // markMCPDirty 标记本地改动，已加载过时立即落盘（与「保存后立即生效」一致）
  function markMCPDirty() {
    mcpState.dirty = true;
    if (mcpState.loaded) sendMCPConfig();
  }

  function renderMCPServers() {
    var list = document.getElementById('mcp-server-list');
    if (!list) return;
    if (!mcpState.servers || mcpState.servers.length === 0) {
      list.innerHTML = mcpState.loaded
        ? '<div class="empty-state compact">暂无配置，点击下方按钮添加。</div>'
        : '<div class="empty-state compact">加载中...</div>';
      return;
    }
    var html = '';
    for (var i = 0; i < mcpState.servers.length; i++) {
      var srv = mcpState.servers[i];
      var disabled = !!srv.disabled;
      var argCount = (srv.args && srv.args.length) ? srv.args.length : 0;
      var envCount = srv.env ? Object.keys(srv.env).length : 0;
      var badges = '';
      if (argCount > 0) badges += '<span class="card-badge">' + argCount + ' 个参数</span>';
      if (envCount > 0) badges += '<span class="card-badge">' + envCount + ' 个环境变量</span>';

      var toolsHtml = '';
      var hasTools = srv.tools && srv.tools.length > 0;
      if (hasTools) {
        var tHtml = '';
        for (var t = 0; t < srv.tools.length; t++) {
          var tool = srv.tools[t];
          tHtml += '<div class="mcp-tool-item">' +
            '<div class="tool-name">' + escHtml(tool.name) + '</div>' +
            (tool.description ? '<div class="tool-desc">' + escHtml(tool.description) + '</div>' : '') +
            '</div>';
        }
        toolsHtml = '<div class="mcp-tool-list" id="mcp-tools-' + i + '">' +
          '<div class="mcp-tool-toggle" data-action="toggle-mcp-tools" data-index="' + i + '" role="button" tabindex="0">' +
          '<span class="mcp-tools-arrow" id="mcp-tools-arrow-' + i + '"><svg class="icon icon-10" aria-hidden="true" focusable="false"><use href="#i-chevron-right"/></svg></span> 工具列表 (' + srv.tools.length + ')' +
          '</div>' +
          '<div id="mcp-tools-body-' + i + '" hidden>' + tHtml + '</div>' +
          '</div>';
      } else if (!disabled) {
        toolsHtml = '<div class="mcp-tool-list">' +
          '<div class="mcp-tool-empty">暂无工具缓存（连接后自动获取）</div>' +
          '</div>';
      }

      html += '<div class="mcp-server-card' + (disabled ? ' disabled' : '') + '">' +
        '<div class="card-header">' +
        '<span class="card-name">' + escHtml(srv.name) + '</span>' +
        '<span class="card-cmd">' + escHtml(srv.command) + '</span>' +
        badges +
        '<label class="mcp-toggle" title="' + (disabled ? '已禁用' : '已启用') + '">' +
        '<input type="checkbox" ' + (disabled ? '' : 'checked') + ' data-action-change="toggle-mcp-server" data-index="' + i + '">' +
        '<span class="slider"></span>' +
        '<span class="toggle-label">' + (disabled ? '禁用' : '启用') + '</span>' +
        '</label>' +
        '<div class="card-actions">' +
        '<button type="button" data-action="show-mcp-form" data-index="' + i + '" title="编辑" aria-label="编辑 MCP 服务器"><svg class="icon icon-12" aria-hidden="true" focusable="false"><use href="#i-pencil"/></svg></button>' +
        '<button type="button" class="btn-delete" data-action="delete-mcp-server" data-index="' + i + '" title="删除" aria-label="删除 MCP 服务器"><svg class="icon icon-12" aria-hidden="true" focusable="false"><use href="#i-close"/></svg></button>' +
        '</div>' +
        '</div>' +
        toolsHtml +
        '</div>';
    }
    list.innerHTML = html;
  }

  window.toggleMCPServer = function(index, enabled) {
    mcpState.servers[index].disabled = !enabled;
    renderMCPServers();
    markMCPDirty();
  };

  window.toggleToolList = function(index) {
    var body = document.getElementById('mcp-tools-body-' + index);
    var arrow = document.getElementById('mcp-tools-arrow-' + index);
    if (!body || !arrow) return;
    var open = !body.hidden;
    body.hidden = open;
    arrow.classList.toggle('rotated', !open);
    var listEl = document.getElementById('mcp-tools-' + index);
    if (listEl) listEl.classList.toggle('open', !open);
  };

  window.showMCPServerForm = function(index) {
    var modal = document.getElementById('mcp-server-modal');
    document.getElementById('mcp-edit-index').value = index;
    if (index === -1) {
      document.getElementById('mcp-form-title').textContent = '添加 MCP 服务器';
      document.getElementById('mcp-name').value = '';
      document.getElementById('mcp-command').value = '';
      document.getElementById('mcp-args').value = '';
      document.getElementById('mcp-env-list').replaceChildren();
    } else {
      var srv = mcpState.servers[index];
      document.getElementById('mcp-form-title').textContent = '编辑 MCP 服务器';
      document.getElementById('mcp-name').value = srv.name || '';
      document.getElementById('mcp-command').value = srv.command || '';
      document.getElementById('mcp-args').value = (srv.args || []).join('\n');
      document.getElementById('mcp-env-list').replaceChildren();
      if (srv.env) {
        var keys = Object.keys(srv.env);
        for (var i = 0; i < keys.length; i++) {
          addEnvRow(keys[i], srv.env[keys[i]]);
        }
      }
    }
    openDialog(modal);
  };

  window.closeMCPServerForm = function() {
    closeDialog(dialogById('mcp-server-modal'));
  };

  window.addEnvRow = function(key, val) {
    var list = document.getElementById('mcp-env-list');
    var row = document.createElement('div');
    row.className = 'env-kv-row';
    row.innerHTML =
      '<input type="text" placeholder="KEY" aria-label="环境变量名" value="' + escHtml(key || '') + '">' +
      '<span class="kv-sep">=</span>' +
      '<input type="text" placeholder="value" aria-label="环境变量值" value="' + escHtml(val || '') + '" class="env-value">' +
      '<button type="button" class="btn-del-env" data-action="remove-env-row" aria-label="删除环境变量"><svg class="icon icon-12" aria-hidden="true" focusable="false"><use href="#i-close"/></svg></button>';
    list.appendChild(row);
  };

  window.saveMCPServer = function() {
    var name = document.getElementById('mcp-name').value.trim();
    var command = document.getElementById('mcp-command').value.trim();
    if (!name) { toast('服务器名称不能为空', 'error'); return; }
    if (!command) { toast('命令不能为空', 'error'); return; }

    var argsRaw = document.getElementById('mcp-args').value;
    var args = argsRaw.split('\n').map(function(s) { return s.trim(); }).filter(function(s) { return s !== ''; });

    var env = {};
    var rows = document.getElementById('mcp-env-list').querySelectorAll('.env-kv-row');
    for (var i = 0; i < rows.length; i++) {
      var inputs = rows[i].querySelectorAll('input');
      var k = inputs[0].value.trim();
      var v = inputs[1].value;
      if (k) env[k] = v;
    }

    var srv = { name: name, command: command };
    if (args.length > 0) srv.args = args;
    if (Object.keys(env).length > 0) srv.env = env;

    var idx = parseInt(document.getElementById('mcp-edit-index').value, 10);
    if (idx === -1) {
      mcpState.servers.push(srv);
    } else {
      srv.disabled = mcpState.servers[idx].disabled;
      srv.tools = mcpState.servers[idx].tools;
      mcpState.servers[idx] = srv;
    }

    closeMCPServerForm();
    renderMCPServers();
    markMCPDirty();
  };

  window.deleteMCPServer = function(index) {
    var srv = mcpState.servers[index];
    var name = srv ? srv.name : '';
    mcpState.servers.splice(index, 1);
    renderMCPServers();
    markMCPDirty();
    if (name) toast('已删除 MCP 服务器：' + name);
  };

  function sendMCPConfig() {
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) return;
    // 关键保护：未拿到服务端配置副本就回传，会把 ~/.lite-agent/mcp.json 里
    // 用户已有的服务器全部清掉，因此宁可不保存也要拒绝。
    if (!mcpState.loaded) {
      if (mcpState.dirty) toast('MCP 配置尚未加载完成，改动未保存，请重新打开设置后重试', 'error');
      return;
    }
    sendWS({ type: 'set_mcp_config', mcp_config: { servers: mcpState.servers } });
  }

  // ========== TOAST ==========
  // 通知放进 popover="manual" 容器：top layer 保证原生 <dialog> 打开时提示仍然可见，
  // manual 模式又不会被误关。不支持 popover 的浏览器退化为普通 fixed 容器。
  var toastRegionEl = null;

  function getToastRegion() {
    if (!toastRegionEl) toastRegionEl = document.getElementById('toast-region');
    return toastRegionEl;
  }

  function toast(msg, type) {
    var region = getToastRegion();
    if (!region) return;

    var el = document.createElement('div');
    el.className = 'toast ' + (type || '');
    el.setAttribute('role', type === 'error' ? 'alert' : 'status');

    var text = document.createElement('span');
    text.className = 'toast-text';
    text.textContent = msg;

    var close = document.createElement('button');
    close.type = 'button';
    close.className = 'toast-close';
    close.setAttribute('aria-label', '关闭通知');
    close.textContent = '×';

    el.appendChild(text);
    el.appendChild(close);
    region.appendChild(el);

    if (typeof region.showPopover === 'function') {
      try { if (!region.matches(':popover-open')) region.showPopover(); } catch (e) {}
    }

    var timer = setTimeout(remove, 4000);
    function remove() {
      clearTimeout(timer);
      if (el.parentNode) el.parentNode.removeChild(el);
      if (!region.children.length && typeof region.hidePopover === 'function') {
        try { region.hidePopover(); } catch (e) {}
      }
    }
    close.addEventListener('click', remove);
    // 指针或键盘焦点停留在通知上时暂停自动消失
    el.addEventListener('pointerenter', function () { clearTimeout(timer); });
    el.addEventListener('pointerleave', function () { timer = setTimeout(remove, 2000); });
    el.addEventListener('focusin', function () { clearTimeout(timer); });
    el.addEventListener('focusout', function () { timer = setTimeout(remove, 2000); });
  }

  // ========== INIT ==========
  document.addEventListener('DOMContentLoaded', function() {
    bindDialogs();
    try {
      var saved = localStorage.getItem('lite_agent_sessions');
      if (saved) {
        state.sessions = JSON.parse(saved);
        for (var i = 0; i < state.sessions.length; i++) {
          if (!state.sessions[i].messages) state.sessions[i].messages = [];
        }
      }
    } catch(e) {}
    if (state.sessions.length > 0) {
      state.activeSessionId = state.sessions[0].id;
    }
    renderSessions();
    renderMessages();
    applyCollapsedState();
    loadAgentName();

    if (!localStorage.getItem('lite_agent_url') && !localStorage.getItem('lite_agent_base_url')) {
      showConfig();
    }

    connect();

    // 启动时自动选中第一个会话，这里必须主动拉一次历史，
    // 否则那个会话在用户点击前永远是空白（且点击会被 alreadyActive 短路）
    ensureSessionLoaded(getActiveSession());

    var input = document.getElementById('input');
    input.addEventListener('keydown', onInputKey);
    // Safari 的确认键 keydown 可能早于 compositionend（WebKit bug 165004），记时间戳兜底
    input.addEventListener('compositionend', function (e) { lastCompositionEndAt = e.timeStamp; });
    // field-sizing 不支持的浏览器才需要 JS 兜底自适应高度
    if (!(window.CSS && CSS.supports && CSS.supports('field-sizing', 'content'))) {
      input.addEventListener('input', function() {
        input.style.height = 'auto';
        input.style.height = Math.min(input.scrollHeight, 160) + 'px';
      });
    }

    var inputForm = document.getElementById('input-form');
    if (inputForm) {
      inputForm.addEventListener('submit', function (e) {
        e.preventDefault();
        sendMessage();
      });
    }

    // 移动端侧栏初始为关闭：设为 inert，避免 Tab 进入视口外的控件
    setDrawerState(false);

    // 启动时落盘一次，之后由状态变更触发防抖写入
    persistSessions();

    var header = document.querySelector('.sidebar-header');
    header.style.cursor = 'pointer';
    header.addEventListener('dblclick', showConfig);
  });

})();
