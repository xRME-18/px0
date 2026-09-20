// Pull-request review surface.  The normal px0 editor remains the default;
// this module owns the focused PR mode shown when the server advertises a
// loaded immutable pull request revision.
import { $, S, api, apiPost, apiPostJson, esc } from './state.js';
import { showToast } from './ui.js';

const prState = {
  ctx: null,
  files: [],
  comments: [],
  active: 0,
  drafts: [],
  viewed: {},
  openComposer: null,
  stale: false,
  contextLines: 3,
  agentOpen: false,
  agentMessages: [],
  agentLoaded: false,
  agentBusy: false,
  agentAbort: null,
  agentAvailable: true,
  activeAnchor: null,
};

const prRoot = $('#pr-review');

function pr_storageKey() {
  return prState.ctx ? `px0.review.${prState.ctx.spec.owner}/${prState.ctx.spec.repo}#${prState.ctx.spec.number}@${prState.ctx.headSha}` : '';
}

function pr_loadLocalState() {
  const key = pr_storageKey();
  if (!key) return;
  try {
    const saved = JSON.parse(localStorage.getItem(key) || '{}');
    if (Array.isArray(saved.drafts)) prState.drafts = saved.drafts.filter(x => x && x.path && x.line && x.side && x.body);
    if (saved.viewed && typeof saved.viewed === 'object') prState.viewed = saved.viewed;
    if (Array.isArray(saved.agentMessages)) prState.agentMessages = saved.agentMessages.filter(x => x && (x.role === 'user' || x.role === 'assistant' || x.role === 'error') && typeof x.text === 'string').slice(-20);
  } catch {}
}

function pr_saveLocalState() {
  const key = pr_storageKey();
  if (!key) return;
  try { localStorage.setItem(key, JSON.stringify({ drafts: prState.drafts, viewed: prState.viewed, agentMessages: prState.agentMessages.slice(-20) })); } catch {}
}

function pr_statusLabel(status) {
  const labels = { added: ['A', 'added'], modified: ['M', 'modified'], removed: ['D', 'deleted'], deleted: ['D', 'deleted'], renamed: ['R', 'renamed'], copied: ['C', 'copied'] };
  return labels[status] || ['M', status || 'changed'];
}

function pr_fileCommentCount(path) {
  return prState.comments.filter(c => c.path === path && !c.inReplyTo).length + prState.drafts.filter(c => c.path === path).length;
}

function pr_contextLabel() {
  return prState.contextLines >= 1000 ? 'all' : String(prState.contextLines);
}

function pr_renderHeader() {
  const h = $('#pr-header');
  if (!h || !prState.ctx) return;
  const c = prState.ctx;
  const viewed = Object.values(prState.viewed).filter(Boolean).length;
  const stale = prState.stale ? '<div class="pr-stale">This pull request changed on GitHub. Restart px0 to load the new revision before submitting.</div>' : '';
  h.innerHTML = `
    <div class="pr-title-block">
      <div class="pr-title">${esc(c.spec.owner + '/' + c.spec.repo)} #${c.spec.number} · ${esc(c.title || '(untitled)')}</div>
      <div class="pr-subtitle">${esc(c.author || 'unknown')} · ${esc(c.headRef)} → ${esc(c.baseRef)} · <code>${esc(c.headSha.slice(0, 12))}</code> · ${prState.files.length} files · ${viewed}/${prState.files.length} viewed</div>
    </div>
    <div class="pr-header-actions">
      <button class="pr-btn" id="pr-refresh" title="Check whether the pull request changed">Refresh</button>
      <a class="pr-btn" href="${esc(c.htmlUrl || '#')}" target="_blank" rel="noopener">GitHub</a>
      ${prState.agentAvailable ? `<button class="pr-btn" id="pr-agent-open">${prState.agentOpen ? 'Hide agent' : 'Ask agent'}</button>` : ''}
      <button class="pr-btn primary" id="pr-submit">Submit review <span class="pr-draft-count">${prState.drafts.length ? '(' + prState.drafts.length + ')' : ''}</span></button>
    </div>`;
  const alerts = $('#pr-alerts');
  if (alerts) alerts.innerHTML = stale;
  $('#pr-refresh')?.addEventListener('click', pr_refresh);
  $('#pr-agent-open')?.addEventListener('click', pr_toggleAgent);
  $('#pr-submit')?.addEventListener('click', pr_openSubmit);
}

function pr_renderFiles() {
  const el = $('#pr-files');
  if (!el) return;
  const viewed = Object.values(prState.viewed).filter(Boolean).length;
  el.innerHTML = `<div class="pr-files-toolbar"><span>Changed files</span><span class="grow"></span><span class="pr-progress">${viewed}/${prState.files.length}</span></div>`;
  for (let i = 0; i < prState.files.length; i++) {
    const f = prState.files[i];
    const [code, label] = pr_statusLabel(f.status);
    const row = document.createElement('div');
    row.className = 'pr-file' + (i === prState.active ? ' active' : '') + (prState.viewed[f.path] ? ' viewed' : '');
    row.dataset.index = i;
    row.title = f.previousPath ? `${f.previousPath} → ${f.path}` : f.path;
    row.innerHTML = `<span class="pr-file-status ${label}">${code}</span><span class="pr-file-name"></span><span class="pr-file-stats">+${f.additions} −${f.deletions}${pr_fileCommentCount(f.path) ? ' · ' + pr_fileCommentCount(f.path) : ''}</span>`;
    row.querySelector('.pr-file-name').textContent = f.path;
    row.setAttribute('role', 'button');
    row.setAttribute('tabindex', '0');
    row.addEventListener('click', () => pr_selectFile(i));
    row.addEventListener('keydown', e => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); pr_selectFile(i); } });
    el.append(row);
  }
}

function pr_parseDiff(text) {
  if (!text) return [];
  const hunks = [];
  const re = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@[ \t]?(.*)$/;
  let oldLine = 0, newLine = 0, current = null;
  for (const line of text.split('\n')) {
    const match = re.exec(line);
    if (match) {
      oldLine = +match[1]; newLine = +match[3];
      current = { oldStart: oldLine, newStart: newLine, section: match[5] || '', rows: [] };
      hunks.push(current);
      continue;
    }
    if (!current || line === '' || line.startsWith('\\')) continue;
    const kind = line[0], body = line.slice(1);
    if (kind === '+') current.rows.push({ type: 'add', oldLine: null, newLine: newLine++, line: newLine - 1, side: 'RIGHT', text: body });
    else if (kind === '-') current.rows.push({ type: 'del', oldLine: oldLine++, newLine: null, line: oldLine - 1, side: 'LEFT', text: body });
    else current.rows.push({ type: 'ctx', oldLine: oldLine++, newLine: newLine++, line: newLine - 1, side: 'RIGHT', text: body });
  }
  return hunks;
}

function pr_commentFor(path, row) {
  const roots = prState.comments.filter(c => c.path === path && c.line === row.line && (c.side || 'RIGHT') === row.side && !c.inReplyTo);
  const rootIDs = new Set(roots.map(c => c.id));
  return roots.concat(prState.comments.filter(c => c.path === path && c.inReplyTo && rootIDs.has(c.inReplyTo)));
}

function pr_commentsForRow(path, row) {
  const comments = pr_commentFor(path, row);
  // GitHub can anchor a comment on the old side of an unchanged context line.
  // Context rows have both line numbers, so render both sides without
  // duplicating a thread whose old/new line happens to be identical.
  if (row.type === 'ctx' && row.oldLine != null) comments.push(...pr_commentFor(path, { line: row.oldLine, side: 'LEFT' }));
  const seen = new Set();
  return comments.filter(c => {
    if (seen.has(c.id)) return false;
    seen.add(c.id);
    return true;
  });
}

function pr_makeComment(path, row) {
  const box = document.createElement('div');
  box.className = 'pr-composer';
  const textarea = document.createElement('textarea');
  textarea.placeholder = `Comment on ${path}:${row.line} (${row.side})`;
  textarea.autocomplete = 'off';
  box.append(textarea);
  const actions = document.createElement('div');
  actions.className = 'pr-compose-actions';
  actions.innerHTML = '<button class="pr-btn" data-pr-cancel>Cancel</button><button class="pr-btn primary" data-pr-save>Add draft comment</button>';
  box.append(actions);
  actions.querySelector('[data-pr-cancel]').addEventListener('click', () => { box.remove(); prState.openComposer = null; });
  actions.querySelector('[data-pr-save]').addEventListener('click', () => {
    const body = textarea.value.trim();
    if (!body) { textarea.focus(); return; }
    prState.drafts.push({ path, line: row.line, side: row.side, body });
    prState.openComposer = null;
    pr_saveLocalState();
    pr_renderHeader(); pr_renderFiles();
    pr_renderDiff();
    showToast('✓', 'Draft comment added');
  });
  return box;
}

function pr_renderComment(c) {
  const el = document.createElement('div');
  el.className = 'pr-inline-comment' + (c.inReplyTo ? ' reply' : '');
  const outdated = c.outdated ? '<span class="pr-comment-outdated">outdated</span>' : '';
  el.innerHTML = `<div class="pr-comment-author">${c.inReplyTo ? '↳ ' : ''}${esc(c.user || 'reviewer')} · ${esc(c.createdAt ? new Date(c.createdAt).toLocaleString() : '')}${outdated}</div><div class="pr-comment-body"></div>`;
  el.querySelector('.pr-comment-body').textContent = c.body || '';
  return el;
}

function pr_renderDraft(c) {
  const el = document.createElement('div');
  el.className = 'pr-inline-comment';
  el.innerHTML = '<div class="pr-comment-author">Draft comment <button class="pr-btn" data-pr-remove>remove</button></div><div class="pr-comment-body"></div>';
  el.querySelector('.pr-comment-body').textContent = c.body;
  el.querySelector('[data-pr-remove]').addEventListener('click', () => {
    const i = prState.drafts.indexOf(c);
    if (i >= 0) prState.drafts.splice(i, 1);
    pr_saveLocalState(); pr_renderHeader(); pr_renderFiles(); pr_renderDiff();
  });
  return el;
}

function pr_renderDiff() {
  const f = prState.files[prState.active];
  const head = $('#pr-diff-head'), content = $('#pr-diff-content');
  if (!f || !head || !content) return;
  head.innerHTML = `<span class="pr-diff-path"></span><span class="pr-diff-meta">${f.status} · +${f.additions} −${f.deletions}</span><span class="grow"></span><button id="pr-context" class="pr-btn" title="Show more unchanged lines between additions">Context: ${pr_contextLabel()} lines</button>`;
  head.querySelector('.pr-diff-path').textContent = f.previousPath ? `${f.previousPath} → ${f.path}` : f.path;
  head.querySelector('#pr-context')?.addEventListener('click', () => {
    prState.contextLines = prState.contextLines === 3 ? 80 : prState.contextLines === 80 ? 1000 : 3;
    pr_renderDiff();
  });
  content.replaceChildren();
  const requestId = f.path + ':' + prState.contextLines;
  api('/api/pr/diff', { path: f.path, context: prState.contextLines }).then(j => {
    if (prState.files[prState.active]?.path + ':' + prState.contextLines !== requestId) return;
    const hunks = pr_parseDiff(j.diff || '');
    if (!hunks.length) {
      const empty = document.createElement('div'); empty.className = 'pr-empty';
      empty.textContent = f.patch ? 'This file is binary or too large for a line diff.' : 'No textual patch was returned by GitHub for this file.';
      content.append(empty); return;
    }
    const frag = document.createDocumentFragment();
    for (const h of hunks) {
      const section = document.createElement('section'); section.className = 'pr-hunk';
      const title = document.createElement('div'); title.className = 'pr-hunk-title';
      title.textContent = `@@ -${h.oldStart} +${h.newStart} @@${h.section ? ' ' + h.section : ''}`;
      section.append(title);
      for (const row of h.rows) {
        const line = document.createElement('div'); line.className = 'pr-row ' + row.type;
        const oldEl = document.createElement('div'); oldEl.className = 'pr-ln'; oldEl.textContent = row.oldLine ?? '';
        const newEl = document.createElement('div'); newEl.className = 'pr-ln'; newEl.textContent = row.newLine ?? '';
        const mark = document.createElement('div'); mark.className = 'pr-mark'; mark.textContent = row.type === 'add' ? '+' : row.type === 'del' ? '−' : ' ';
        const code = document.createElement('div'); code.className = 'pr-code'; code.textContent = row.text;
        const commentBtn = document.createElement('button'); commentBtn.className = 'pr-comment-btn'; commentBtn.textContent = '+'; commentBtn.title = 'Draft inline comment'; commentBtn.setAttribute('aria-label', `Draft inline comment on ${f.path}:${row.line}`);
        commentBtn.addEventListener('click', () => {
          prState.activeAnchor = { path: f.path, line: row.line, side: row.side };
          if (prState.openComposer) prState.openComposer.remove();
          const composer = pr_makeComment(f.path, row);
          line.after(composer); prState.openComposer = composer; composer.querySelector('textarea').focus();
        });
        line.addEventListener('click', e => {
          if (e.target !== commentBtn) prState.activeAnchor = { path: f.path, line: row.line, side: row.side };
        });
        line.append(oldEl, newEl, mark, code, commentBtn); section.append(line);
        for (const c of pr_commentsForRow(f.path, row)) section.append(pr_renderComment(c));
        for (const c of prState.drafts.filter(d => d.path === f.path && d.line === row.line && d.side === row.side)) section.append(pr_renderDraft(c));
      }
      frag.append(section);
    }
    content.append(frag);
  }).catch(e => {
    if (prState.files[prState.active]?.path + ':' + prState.contextLines !== requestId) return;
    const empty = document.createElement('div'); empty.className = 'pr-empty'; empty.textContent = 'Unable to load diff: ' + e.message; content.append(empty);
  });
}

function pr_selectFile(index) {
  if (index < 0 || index >= prState.files.length) return;
  prState.active = index;
  prState.viewed[prState.files[index].path] = true;
  pr_saveLocalState();
  pr_renderHeader(); pr_renderFiles(); pr_renderDiff();
}

async function pr_refresh() {
  try {
    const j = await apiPostJson('/api/pr/refresh', {});
    prState.stale = !!j.stale;
    if (!prState.stale) {
      const activePath = prState.files[prState.active]?.path;
      if (Array.isArray(j.files)) {
        prState.files = j.files;
        const next = prState.files.findIndex(f => f.path === activePath);
        prState.active = next >= 0 ? next : 0;
      }
      if (Array.isArray(j.comments)) prState.comments = j.comments;
      pr_loadLocalState();
      pr_renderFiles();
      pr_renderDiff();
    }
    pr_renderHeader();
    if (prState.stale) showToast('!', 'Pull request changed; drafts were kept locally');
    else showToast('✓', 'Pull request is still at the reviewed revision');
  } catch (e) { showToast('!', e.message); }
}

function pr_toggleAgent() {
  prState.agentOpen = !prState.agentOpen;
  const panel = $('#pr-agent');
  if (panel) panel.hidden = !prState.agentOpen;
  pr_renderHeader();
  if (prState.agentOpen && !prState.agentLoaded) pr_loadAgentHarnesses();
}

function pr_agentMessage(role, text) {
  const el = $('#pr-agent-messages');
  if (!el) return;
  const item = document.createElement('div');
  item.className = 'pr-agent-message ' + role;
  const label = document.createElement('div');
  label.className = 'pr-agent-message-label';
  label.textContent = role === 'user' ? 'You' : role === 'assistant' ? 'Assistant' : 'Error';
  const body = document.createElement('div');
  body.className = 'pr-agent-message-body';
  body.textContent = text;
  item.append(label, body);
  el.append(item);
  el.scrollTop = el.scrollHeight;
}

function pr_renderAgentMessages() {
  const el = $('#pr-agent-messages');
  if (!el) return;
  el.replaceChildren();
  for (const message of prState.agentMessages) pr_agentMessage(message.role, message.text);
}

function pr_populateAgentMeta(data) {
  const harness = $('#pr-agent-harness'), model = $('#pr-agent-model');
  if (!harness || !model) return;
  const ready = (data.harnesses || []).filter(h => h.installed);
  harness.replaceChildren();
  if (!ready.length) {
    const option = document.createElement('option'); option.value = ''; option.textContent = 'No installed harness'; harness.append(option);
    harness.disabled = true; model.replaceChildren(); model.hidden = true;
    return;
  }
  for (const h of ready) {
    const option = document.createElement('option'); option.value = h.name; option.textContent = h.name;
    if (h.name === data.selected) option.selected = true;
    harness.append(option);
  }
  harness.disabled = !!data.pinned;
  const active = ready.find(h => h.name === harness.value) || ready[0];
  model.replaceChildren();
  for (const value of (active?.models || [])) {
    const option = document.createElement('option'); option.value = value; option.textContent = value;
    if (value === data.model) option.selected = true;
    model.append(option);
  }
  model.hidden = !model.options.length;
  model.disabled = false;
}

async function pr_loadAgentHarnesses() {
  try {
    const data = await api('/api/pr/agent/harnesses');
    prState.agentLoaded = true;
    pr_populateAgentMeta(data);
    // A fresh manager may not have a persisted selection even when one or
    // more harnesses are installed. Pick the first available harness so the
    // first question is useful immediately instead of failing with "no
    // harness selected" after the browser's native select picked an option.
    if (!data.selected) {
      const first = (data.harnesses || []).find(h => h.installed);
      if (first) {
        try {
          const selected = await apiPost('/api/pr/agent/select', { name: first.name, model: first.models?.[0] || '' });
          pr_populateAgentMeta(selected);
        } catch (e) {
          prState.agentMessages.push({ role: 'error', text: e.message });
        }
      }
    }
    pr_renderAgentMessages();
  } catch (e) {
    prState.agentMessages.push({ role: 'error', text: e.message });
    pr_saveLocalState(); pr_renderAgentMessages();
  }
}

async function pr_selectAgent() {
  const name = $('#pr-agent-harness')?.value || '';
  const model = $('#pr-agent-model')?.value || '';
  if (!name) return;
  try {
    const data = await apiPost('/api/pr/agent/select', { name, model });
    pr_populateAgentMeta(data);
    showToast('✓', 'Review assistant selected');
  } catch (e) { showToast('!', e.message); }
}

async function pr_askAgent() {
  const input = $('#pr-agent-input'), ask = $('#pr-agent-ask');
  if (prState.agentBusy) {
    prState.agentAbort?.abort();
    return;
  }
  const question = input?.value.trim() || '';
  if (!question) return;
  const file = prState.files[prState.active];
  const controller = new AbortController();
  prState.agentAbort = controller;
  prState.agentBusy = true;
  prState.agentMessages.push({ role: 'user', text: question });
  pr_agentMessage('user', question);
  pr_saveLocalState();
  if (input) { input.value = ''; input.disabled = true; }
  if (ask) { ask.disabled = false; ask.textContent = 'Cancel'; }
  try {
    const data = await apiPostJson('/api/pr/agent/ask', {
      question,
      path: file?.path || '',
      line: prState.activeAnchor?.path === file?.path ? prState.activeAnchor.line : 0,
      side: prState.activeAnchor?.path === file?.path ? prState.activeAnchor.side : '',
      expectedBaseSha: prState.ctx.baseSha,
      expectedHeadSha: prState.ctx.headSha,
      drafts: prState.drafts,
      history: prState.agentMessages.slice(0, -1).filter(m => m.role === 'user' || m.role === 'assistant').slice(-8),
    }, { signal: controller.signal });
    prState.agentMessages.push({ role: 'assistant', text: data.answer || '(empty answer)' });
    pr_agentMessage('assistant', data.answer || '(empty answer)');
    pr_saveLocalState();
  } catch (e) {
    if (e.name !== 'AbortError') {
      if (e.body?.stale) {
        prState.stale = true;
        pr_renderHeader();
      }
      prState.agentMessages.push({ role: 'error', text: e.message });
      pr_agentMessage('error', e.message);
      pr_saveLocalState();
    }
  } finally {
    prState.agentBusy = false;
    prState.agentAbort = null;
    if (input) input.disabled = false;
    if (ask) { ask.disabled = false; ask.textContent = 'Ask'; }
    input?.focus();
  }
}

function pr_setupAgentPanel() {
  $('#pr-agent-close')?.addEventListener('click', () => {
    prState.agentOpen = false;
    const panel = $('#pr-agent'); if (panel) panel.hidden = true;
    pr_renderHeader();
  });
  $('#pr-agent-ask')?.addEventListener('click', pr_askAgent);
  $('#pr-agent-input')?.addEventListener('keydown', e => {
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') { e.preventDefault(); pr_askAgent(); }
  });
  $('#pr-agent-harness')?.addEventListener('change', pr_selectAgent);
  $('#pr-agent-model')?.addEventListener('change', pr_selectAgent);
}

function pr_openSubmit() {
  if (document.querySelector('#pr-submit-modal')) return;
  const modal = document.createElement('div'); modal.id = 'pr-submit-modal';
  modal.innerHTML = `<div class="pr-submit-dialog" role="dialog" aria-modal="true"><h2>Submit review</h2><textarea id="pr-submit-body" placeholder="Summary (optional for approval)"></textarea><div class="pr-submit-options"><label for="pr-submit-event">Decision</label><select id="pr-submit-event"><option value="COMMENT">Comment</option><option value="APPROVE">Approve</option><option value="REQUEST_CHANGES">Request changes</option></select><span class="grow"></span><span>${prState.drafts.length} inline draft${prState.drafts.length === 1 ? '' : 's'}</span></div><div class="pr-submit-footer"><button class="pr-btn" data-pr-close>Cancel</button><button class="pr-btn primary" data-pr-confirm>Submit to GitHub</button></div></div>`;
  document.body.append(modal);
  modal.querySelector('[data-pr-close]').addEventListener('click', () => modal.remove());
  modal.querySelector('[data-pr-confirm]').addEventListener('click', () => pr_submitReview(modal));
  modal.addEventListener('click', e => { if (e.target === modal) modal.remove(); });
}

async function pr_submitReview(modal) {
  const event = $('#pr-submit-event').value;
  const body = $('#pr-submit-body').value.trim();
  const comments = prState.drafts.map(c => ({ path: c.path, body: c.body, line: c.line, side: c.side }));
  const button = modal.querySelector('[data-pr-confirm]'); button.disabled = true; button.textContent = 'Submitting…';
  try {
    if (prState.stale) throw Object.assign(new Error('Pull request changed; restart px0 before submitting'), { body: { stale: true } });
    const j = await apiPostJson('/api/pr/review', { baseSha: prState.ctx.baseSha, headSha: prState.ctx.headSha, event, body, comments });
    prState.comments = j.comments || prState.comments;
    prState.drafts = [];
    pr_saveLocalState(); modal.remove(); pr_renderHeader(); pr_renderFiles(); pr_renderDiff();
    showToast('✓', 'Review submitted to GitHub', 3500);
  } catch (e) {
    button.disabled = false; button.textContent = 'Submit to GitHub';
    if (e.body?.stale) { prState.stale = true; pr_renderHeader(); }
    showToast('!', e.message, 5000);
  }
}

export function initPR() {}

export async function bootPR() {
  if (!prRoot || !S.meta?.pr) return false;
  const p = S.meta.pr;
  prState.ctx = p.context;
  prState.files = Array.isArray(p.files) ? p.files : [];
  prState.comments = Array.isArray(p.comments) ? p.comments : [];
  prState.agentAvailable = p.agent !== false;
  pr_loadLocalState();
  pr_setupAgentPanel();
  pr_renderAgentMessages();
  document.body.classList.add('pr-mode');
  for (const selector of ['#side', '#resizer', '#right-side', '#right-resizer', '#viewport', '#mdview', '#diffview', '#imgview', '#empty', '#minimap-hits']) $(selector)?.setAttribute('hidden', '');
  prRoot.hidden = false;
  const agentPanel = $('#pr-agent'); if (agentPanel) agentPanel.hidden = !prState.agentOpen;
  pr_renderHeader();
  pr_renderFiles();
  if (prState.files.length === 0) {
    const empty = $('#pr-diff-content'); if (empty) empty.innerHTML = '<div class="pr-empty">No changed files were returned for this pull request.</div>';
  } else {
    pr_renderDiff();
  }
  return true;
}
