// Direction B team board: blocked task focus card with inline reply through the lead,
// segmented progress bar, quiet Working / Waiting / Done lists, and Team spend sheet.
import { $, ago, agree, announce, clock, el, icon, makeAxo, pet, sheet, unheardOf } from './ui.js'
import { ask } from './api.js'
import { newKey } from './send.js'

const groupLabels = { waiting: 'Waiting', working: 'Working', blocked: 'Blocked', done: 'Done' }

let shown = null // { id, board, place, readonly, sentReply, stuckNode, stuckKey, slow }

const time = at => new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false })
const soFar = t => t.all ? `${t.done || 0} of ${t.all} done` : 'Planning'
const put = (e, text) => { if (e && e.textContent !== text) e.textContent = text }
const replyDraftKey = (sessionId, taskId) => `draft:team:${sessionId}:${taskId}`
const replySendKey = (sessionId, taskId) => `sending:team:${sessionId}:${taskId}`

function costLabel(board) {
  if (typeof board.costUsd === 'number' && board.costUsd > 0) return `$${board.costUsd.toFixed(2)}`
  const first = board.facts?.[0] || ''
  if (first.startsWith('$')) return first
  if (board.costUsd === 'unknown' || first || board.team?.some(m => m.usage || m.costUsd !== undefined)) return 'Spend'
  return ''
}

function formatUSD(v) {
  return `$${Number(v || 0).toFixed(2)}`
}

// showTeam opens the board of session id, or none for null.
export function showTeam(id, row) {
  clearTimeout(shown?.slow)
  shown = id && { id, board: null, place: row?.place || '', readonly: row?.only || '', sentReply: {}, stuckNode: null, stuckKey: '', drawKey: '' }
  if (!shown) return
  $('#team-body').replaceChildren()
  put($('#goal'), row?.team?.goal || 'Agent team')
  put($('#kind'), row?.team ? soFar(row.team) : '')
  $('#team-cost').hidden = true
  $('#talkto').hidden = false
  $('#team-scroll').scrollTop = 0
  const nobody = () => {
    if (!shown || shown.id !== id || shown.board) return
    if ($('#team .lost').textContent) {
      shown.slow = setTimeout(nobody, 2000)
      return
    }
    $('#team-body').replaceChildren(
      el('div', { class: 'calm-stage' },
        makeAxo('idle', 'axo-calm'),
        el('h1', { class: 'calm-title', text: 'No team here yet' }),
        el('p', { class: 'calm-sub', text: 'No team is known in this conversation.' }),
        el('button', { type: 'button', class: 'flush-link-btn', onclick: () => { location.hash = 'chat/' + encodeURIComponent(id) } },
          el('span', { text: 'Open conversation' }), icon('chevron', 'ic-xs'))))
  }
  shown.slow = setTimeout(nobody, 6000)
}

export function syncTeamRow(row) {
  if (!shown || !row || row.id !== shown.id) return
  const nextPlace = row.place || '', nextOnly = row.only || ''
  if (shown.place !== nextPlace || shown.readonly !== nextOnly) {
    shown.place = nextPlace
    shown.readonly = nextOnly
    if (shown.board) draw()
  }
}

export function teamOffline() {
  if (shown?.board) draw()
}

// takeBoard brings the board up to date. news has the parts that changed, null for one that is gone.
export function takeBoard({ session, board: news }, row) {
  if (!shown || session !== shown.id) return
  clearTimeout(shown.slow)
  shown.board = { ...(shown.board || {}), ...news }
  if (row) {
    shown.place = row.place || shown.place
    shown.readonly = row.only || ''
  }
  draw()
}

const agentOf = (board, name) => (board.team || []).find(m => m.name === name)
const does = (board, t) => t.group === 'working' && agentOf(board, t.owner)?.state || ''

function stageDots(stages) {
  if (!stages?.length) return null
  return el('span', { class: 'dots', role: 'img', 'aria-label': stages.map(s => s.says).join(', ') },
    ...stages.map(s => el('i', { class: s.state, title: s.says })))
}

function buildStuckCard(board, stuck, blockedCount) {
  const off = unheardOf()
  const owner = stuck.owner || ''
  const ownerAgent = owner ? agentOf(board, owner) : null
  const ownerLook = ownerAgent ? ownerAgent.look : null
  const key = JSON.stringify([shown.id, stuck.id, stuck.title, owner, ownerLook, stuck.note, stuck.stages, blockedCount, off, shown.readonly, !!board.over, !!shown.sentReply[stuck.id]])
  if (shown.stuckNode && shown.stuckKey === key) return shown.stuckNode

  const draftKey = replyDraftKey(shown.id, stuck.id)
  const sendKey = replySendKey(shown.id, stuck.id)
  const prevInput = shown.stuckNode?.querySelector('.team-reply-input')
  const wasFocused = prevInput && document.activeElement === prevInput
  const selStart = wasFocused ? prevInput.selectionStart : null
  const selEnd = wasFocused ? prevInput.selectionEnd : null
  const initialDraft = prevInput ? prevInput.value : (localStorage.getItem(draftKey) || '')

  const replyInput = el('input', {
    type: 'text',
    class: 'team-reply-input',
    value: initialDraft,
    placeholder: owner ? `Reply to ${owner}…` : 'Reply to team lead…',
    'aria-label': owner ? `Reply to ${owner}` : 'Reply to team lead',
    disabled: off,
  })
  const errEl = el('p', { class: 'err', role: 'alert' })
  const sendBtn = el('button', {
    type: 'submit',
    class: 'team-reply-send',
    text: 'Send',
    disabled: off || !initialDraft.trim(),
  })

  let sending = false
  const syncSend = () => {
    sendBtn.disabled = sending || unheardOf() || !replyInput.value.trim()
  }
  replyInput.addEventListener('input', () => {
    if (replyInput.value) localStorage.setItem(draftKey, replyInput.value)
    else localStorage.removeItem(draftKey)
    errEl.textContent = ''
    syncSend()
  })

  const submitReply = async e => {
    e.preventDefault()
    const reply = replyInput.value.trim()
    if (!reply || sending || unheardOf()) return
    sending = true
    errEl.textContent = ''
    syncSend()
    const text = `Task #${stuck.id} (${stuck.title})${owner ? ` for ${owner}` : ''}: ${reply}`
    const prev = JSON.parse(localStorage.getItem(sendKey) || '{}')
    const idemp = prev.text === text && prev.key ? prev.key : newKey()
    localStorage.setItem(sendKey, JSON.stringify({ key: idemp, text }))
    const targetId = shown.id
    const go = agreed => ask('send', { session: targetId, key: idemp, text, agreed })
    try {
      await go('').catch(async problem => {
        if (problem.code === 'confirm' && await agree(problem.more)) return go(problem.more.title)
        throw problem
      })
      localStorage.removeItem(draftKey)
      localStorage.removeItem(sendKey)
      replyInput.value = ''
      if (shown?.id === targetId) {
        shown.sentReply[stuck.id] = reply
        announce(owner ? `Replied to ${owner}` : 'Replied to team lead')
        shown.stuckKey = ''
        shown.drawKey = ''
        draw()
      }
    } catch (problem) {
      errEl.textContent = problem.code === 'lost' && navigator.onLine
        ? 'kode did not answer, so this may have arrived. Tap Send again: it counts once.'
        : problem.message
    } finally {
      sending = false
      syncSend()
    }
  }

  const pillText = [owner, '#' + stuck.id].filter(Boolean).join(' · ') + (blockedCount > 1 ? ` · 1 of ${blockedCount}` : '')
  const canReply = !shown.readonly && !board.over
  const sent = shown.sentReply[stuck.id]

  const card = el('article', { class: 'decision-card', 'aria-labelledby': 'team-stuck-heading' },
    el('button', { type: 'button', class: 'team-title-btn', onclick: () => openTask(stuck.id) },
      el('h1', { class: 'decision-title', id: 'team-stuck-heading', text: stuck.title })),
    stuck.note && el('p', { class: 'policy-note' },
      el('span', { class: 'policy-note-tag', text: owner ? `${owner} asks:` : 'Blocked:' }),
      document.createTextNode(stuck.note)),
    stageDots(stuck.stages),
    canReply && el('form', { class: 'team-reply-row', onsubmit: submitReply }, replyInput, sendBtn),
    canReply && errEl,
    canReply
      ? (sent
          ? el('p', { class: 'settle-line', role: 'status' },
              el('span', { class: 'settle-check' }, icon('check', 'ic-xs')),
              el('span', { text: owner ? `Sent through the team lead to ${owner}.` : 'Sent to the team lead.' }))
          : el('p', { class: 'team-reply-hint', text: owner ? `Sent through the team lead to ${owner}.` : 'Sent to the team lead.' }))
      : shown.readonly && el('p', { class: 'team-reply-hint', text: shown.readonly }))

  const deck = el('div', { class: 'stage-deck' },
    el('div', { class: 'stage-perch' },
      makeAxo(off ? 'sleep' : 'stuck', 'axo-perch', ownerLook),
      el('span', { class: 'stage-queue-pill num', text: pillText })),
    card)

  shown.stuckNode = deck
  shown.stuckKey = key
  if (wasFocused && canReply) {
    requestAnimationFrame(() => {
      if (!replyInput.isConnected) return
      replyInput.focus({ preventScroll: true })
      if (selStart !== null) try { replyInput.setSelectionRange(selStart, selEnd) } catch {}
    })
  }
  return deck
}

function draw() {
  const { board } = shown
  if (!board) return
  const off = unheardOf()
  const nextDrawKey = JSON.stringify([board, shown.readonly, off, shown.sentReply])
  if (shown.drawKey === nextDrawKey) return
  shown.drawKey = nextDrawKey
  put($('#goal'), board.goal || 'Agent team')
  $('#goal').title = board.goal || ''
  put($('#kind'), soFar(board))

  const cost = costLabel(board)
  const costBtn = $('#team-cost'), chatBtn = $('#talkto')
  if (cost) {
    put(costBtn, cost)
    costBtn.hidden = false
    chatBtn.hidden = true
  } else {
    costBtn.hidden = true
    chatBtn.hidden = false
  }

  const tasks = board.tasks || []
  const blocked = tasks.filter(t => t.group === 'blocked')
  const workingTasks = tasks.filter(t => t.group === 'working')
  const waitingTasks = tasks.filter(t => t.group === 'waiting')
  const doneTasks = tasks.filter(t => t.group === 'done')

  const nodes = []
  if (blocked.length > 0) {
    nodes.push(buildStuckCard(board, blocked[0], blocked.length))
  } else {
    shown.stuckNode = null
    shown.stuckKey = ''
    const workingAgents = board.working || workingTasks.length
    const mood = off ? 'sleep' : board.over ? 'happy' : workingAgents > 0 ? 'typing' : 'idle'
    const sub = board.over
      ? `${board.done || 0} of ${board.all || 0} tasks done.`
      : workingAgents > 0
        ? `${workingAgents} ${workingAgents === 1 ? 'agent' : 'agents'} working · ${board.done || 0} of ${board.all || 0} done.`
        : `${board.done || 0} of ${board.all || 0} tasks done.`
    nodes.push(el('div', { class: 'calm-stage' },
      makeAxo(mood, 'axo-calm'),
      el('h1', { class: 'calm-title', text: board.over ? 'Team finished' : 'No one is stuck' }),
      el('p', { class: 'calm-sub', text: sub })))
  }

  if (board.notice) {
    nodes.push(el('p', { class: 'team-notice' + (board.over ? '' : ' is-warn'), text: board.notice }))
  }

  // Segmented progress bar
  const total = board.all || 0, doneCount = board.done || 0, blockedCount = board.blocked || blocked.length
  const restCount = Math.max(0, total - doneCount - blockedCount)
  if (total > 0) {
    const bar = el('div', {
      class: 'progress-track',
      role: 'progressbar',
      'aria-valuemin': '0',
      'aria-valuemax': String(total),
      'aria-valuenow': String(doneCount),
      'aria-label': `${doneCount} of ${total} tasks done${blockedCount ? `, ${blockedCount} waiting for you` : ''}`,
    })
    if (doneCount > 0) {
      const seg = el('span', { class: 'progress-fill-done' })
      seg.style.flex = `${doneCount} 0 0`
      bar.append(seg)
    }
    if (blockedCount > 0) {
      const seg = el('span', { class: 'progress-fill-stuck' })
      seg.style.flex = `${blockedCount} 0 0`
      bar.append(seg)
    }
    if (restCount > 0) {
      const seg = el('span', { class: 'progress-fill-rest' })
      seg.style.flex = `${restCount} 0 0`
      bar.append(seg)
    }
    nodes.push(el('div', { class: 'team-progress' },
      bar,
      el('div', { class: 'team-meta-row num' },
        el('span', { text: `${doneCount} of ${total} tasks done` }),
        el('span', { text: blockedCount > 0 ? `${blockedCount} waiting for you` : board.over ? 'Finished' : 'All clear' }))))
  }

  // Additional blocked tasks beyond the hero card
  if (blocked.length > 1) {
    nodes.push(el('section', {},
      el('h2', { class: 'sessions-label', text: `Also waiting · ${blocked.length - 1}` }),
      el('ul', { class: 'worker-list' },
        blocked.slice(1).map(t => {
          const owner = agentOf(board, t.owner)
          return el('li', { class: 'worker-row' },
            el('button', { type: 'button', class: 'worker-btn', onclick: () => openTask(t.id) },
              makeAxo(off ? 'sleep' : 'stuck', 'axo-row', owner?.look ?? null),
              el('div', { class: 'worker-main' },
                el('span', { class: 'worker-name', text: t.owner ? `${t.owner} · #${t.id}` : `#${t.id}` }),
                el('span', { class: 'worker-task', text: t.note ? `${t.title} — ${t.note}` : t.title }))))
        }))))
  }

  // Working section: active agents matched with their working tasks, plus any unowned working tasks
  const workerRows = []
  const shownTaskIds = new Set()
  const activeAgents = (board.team || []).filter(m => m.state !== 'ended' && !m.rests && m.pose !== 'stuck')
  for (const m of activeAgents) {
    const task = workingTasks.find(t => t.owner === m.name || (t.parts || []).some(p => p.owner === m.name && p.group === 'working'))
    if (task) shownTaskIds.add(task.id)
    const isFailed = m.pose === 'error' || m.state === 'failed'
    const mood = off ? 'sleep' : isFailed ? 'alert' : 'typing'
    const subtitle = task ? task.title : m.state || 'Working'
    workerRows.push(el('li', { class: 'worker-row' + (isFailed ? ' is-failed' : '') },
      el('button', { type: 'button', class: 'worker-btn', onclick: () => task ? openTask(task.id) : openAgent(m) },
        makeAxo(mood, 'axo-row', m.look),
        el('div', { class: 'worker-main' },
          el('span', { class: 'worker-name', text: m.name }),
          el('span', { class: 'worker-task', text: subtitle }),
          stageDots(task?.stages)))))
  }
  for (const t of workingTasks) {
    if (shownTaskIds.has(t.id)) continue
    const owner = agentOf(board, t.owner)
    workerRows.push(el('li', { class: 'worker-row' },
      el('button', { type: 'button', class: 'worker-btn', onclick: () => openTask(t.id) },
        makeAxo(off ? 'sleep' : 'typing', 'axo-row', owner?.look ?? null),
        el('div', { class: 'worker-main' },
          el('span', { class: 'worker-name', text: t.owner || `#${t.id}` }),
          el('span', { class: 'worker-task', text: t.note ? `${t.title} · ${t.note}` : t.title }),
          stageDots(t.stages)))))
  }
  if (workerRows.length > 0) {
    nodes.push(el('section', {},
      el('h2', { class: 'sessions-label', text: 'Working' }),
      el('ul', { class: 'worker-list' }, ...workerRows)))
  }

  // Waiting section (only when tasks are queued/pending)
  if (waitingTasks.length > 0) {
    nodes.push(el('section', {},
      el('h2', { class: 'sessions-label', text: `Waiting · ${waitingTasks.length}` }),
      el('ul', { class: 'worker-list' },
        waitingTasks.map(t => el('li', { class: 'worker-row' },
          el('button', { type: 'button', class: 'worker-btn', onclick: () => openTask(t.id) },
            el('span', { class: 'worker-mark num', text: '#' + t.id }),
            el('div', { class: 'worker-main' },
              el('span', { class: 'worker-name', text: t.title }),
              t.note && el('span', { class: 'worker-task', text: t.note }))))))))
  }

  // Done section
  if (doneTasks.length > 0) {
    nodes.push(el('section', {},
      el('h2', { class: 'sessions-label', text: `Done · ${board.done || doneTasks.length}` }),
      el('ul', { class: 'worker-list' },
        doneTasks.map(d => el('li', { class: 'worker-row is-done' },
          el('button', { type: 'button', class: 'worker-btn', onclick: () => openTask(d.id) },
            el('span', { class: 'settle-check' }, icon('check', 'ic-sm')),
            el('div', { class: 'worker-main' },
              el('span', { class: 'worker-name', text: d.title }),
              (d.owner || d.note) && el('span', { class: 'worker-task', text: [d.owner, d.note].filter(Boolean).join(' · ') })))))),
      board.more > 0 && el('p', { class: 'foot', text: `and ${board.more} more` })))
  }

  const body = $('#team-body')
  const keepFirst = shown.stuckNode && nodes[0] === shown.stuckNode && body.firstChild === shown.stuckNode
  if (keepFirst) {
    while (body.children.length > 1) body.lastElementChild.remove()
    body.append(...nodes.slice(1))
  } else {
    body.replaceChildren(...nodes)
  }
}

export function openTeamCostSheet() {
  if (!shown?.board) return
  const b = shown.board, lead = shown.id
  const label = costLabel(b)
  const members = b.team || []
  const unknownPrice = b.costUsd === 'unknown' || members.some(m => m.costUsd === 'unknown') || (b.facts || []).some(f => /price unknown/i.test(f))
  const limitFact = (b.facts || []).slice(1).join(' · ')
  const memberCost = members.reduce((sum, m) => sum + (typeof m.costUsd === 'number' ? m.costUsd : 0), 0)
  const remainder = typeof b.costUsd === 'number' && b.costUsd > 0 && !unknownPrice && members.length > 0 ? b.costUsd - memberCost : 0

  const rows = members.map(m => {
    const hasNum = typeof m.costUsd === 'number' && m.costUsd > 0
    const right = hasNum ? formatUSD(m.costUsd) : m.costUsd === 'unknown' ? 'Price unknown' : m.usage || (m.state !== 'ended' ? 'Working…' : '—')
    const sub = (hasNum || m.costUsd === 'unknown') && m.usage ? m.usage : m.state || ''
    return el('div', { class: 'sheet-option' },
      el('span', { class: 'sheet-option-text' },
        el('span', { class: 'cost-agent-name' }, makeAxo(m.state === 'ended' ? 'idle' : m.pose === 'stuck' ? 'stuck' : 'typing', 'axo-row', m.look), el('span', { text: m.name })),
        sub && el('span', { class: 'sheet-option-desc', text: sub })),
      el('span', { class: 'num', text: right }))
  })
  if (remainder >= 0.01) {
    rows.push(el('div', { class: 'sheet-option' },
      el('span', { class: 'sheet-option-text' },
        el('span', { text: 'Team lead & other' }),
        el('span', { class: 'sheet-option-desc', text: 'Included in team total' })),
      el('span', { class: 'num', text: formatUSD(remainder) })))
  }

  const d = sheet(label.startsWith('$') ? `Team spend · ${label}` : 'Team spend',
    unknownPrice && el('p', { class: 'sheet-sub', text: 'Model pricing is not set; token usage is shown where recorded.' }),
    limitFact && el('p', { class: 'sheet-sub num', text: limitFact }),
    rows.length > 0 ? el('div', { class: 'sheet-list' }, ...rows) : el('p', { class: 'sheet-sub', text: 'No per-agent usage recorded yet.' }),
    el('button', { type: 'button', class: 'btn btn-quiet', text: 'Open conversation with lead', onclick: () => { d.close(); location.hash = 'chat/' + encodeURIComponent(lead) } }))
}

function openAgent(m) {
  const lead = shown.id
  const log = (shown.board.log || []).filter(e => e.from === m.name || e.to === m.name).slice(-6)
  const d = sheet(m.name,
    el('p', { class: 'sub', text: [m.state || (m.rests ? 'idle' : 'working'), m.usage].filter(Boolean).join(' · ') }),
    m.detail && el('p', { class: 'about', text: m.detail }),
    log.length > 0 && el('div', { class: 'items' }, ...log.map(e => el('div', {}, el('span', { text: `${time(e.at)} ${[e.to && 'to ' + e.to, e.tag].filter(Boolean).join(', ')}` }, el('span', { class: 'foot', text: e.text || '' }))))),
    el('button', { type: 'button', class: 'btn btn-primary main', text: 'Write to the lead', onclick: () => { d.close(); toLead(lead, `${m.name}:\n`) } }))
}

// openTask shows all there is to know of a task, and what its agent has done last.
function openTask(id) {
  const t = shown.board.tasks?.find(task => task.id === id), lead = shown.id
  if (!t) return
  const mine = new Set([t.owner, ...(t.parts || []).map(p => p.owner)].filter(Boolean)), asks = e => t.note && e.text?.includes(t.note)
  const log = (shown.board.log || []).filter(e => mine.has(e.from) && !(e.to && asks(e)) || mine.has(e.to)).slice(-6)
  const asked = t.group === 'blocked' && t.note
  const state = [groupLabels[t.group] || t.group, t.owner, !asked && (t.note || does(shown.board, t))].filter(Boolean).join(', ')
  const said = ['owner: ' + t.owner, 'note: ' + t.note, t.note?.replace('after', 'after:'), t.title]
  const about = (t.detail || '').split('\n').filter(line => !said.includes(line)).join('\n')
  const d = sheet(`#${t.id} ${t.title}`, asked && el('p', { class: 'asked', text: asked }), el('p', { class: 'sub', text: state }), about && el('p', { class: 'about', text: about }),
    t.stages && el('div', { class: 'items stages' }, ...t.stages.map(s => el('div', {}, el('span', { class: 'dots', 'aria-hidden': 'true' }, el('i', { class: s.state })), el('span', { text: s.says })))),
    t.parts && el('div', { class: 'items' }, ...t.parts.map(p => el('div', {}, el('span', { text: `${p.id} ${p.title}` }, el('span', { class: 'foot', text: [groupLabels[p.group] || p.group, p.owner].filter(Boolean).join(', ') }))))),
    log.length > 0 && el('div', { class: 'items' }, ...log.map(e => el('div', {}, el('span', { text: `${time(e.at)} ${[e.to && 'to ' + e.to, e.tag].filter(Boolean).join(', ')}` }, el('span', { class: 'foot', text: asks(e) ? '' : e.text || '' }))))),
    el('p', { class: 'sub', text: asked ? `Answer on the board or in the conversation. The lead passes it on${t.owner ? ' to ' + t.owner : ''}.` : 'To change what this agent does, write to the lead in the conversation.' }),
    el('button', { type: 'button', class: 'btn btn-primary main', text: 'Write to the lead', onclick: () => { d.close(); toLead(lead, `Task #${t.id}, ${t.title}:\n`) } }))
}

// toLead opens the conversation with the lead, where about stands in the field when that is empty.
function toLead(lead, about) {
  const draft = 'draft:' + lead
  if (!localStorage.getItem(draft)?.trim()) localStorage.setItem(draft, about)
  history.pushState(null, '', '#chat/' + encodeURIComponent(lead))
  dispatchEvent(new HashChangeEvent('hashchange'))
  const field = $('#text')
  field?.focus({ preventScroll: true })
  field?.setSelectionRange(field.value.length, field.value.length)
}

const atWork = (n, who = '') => `${n}${who} ${unheardOf() ? n === 1 ? 'was ' : 'were ' : ''}at work`

// teamRow is a team at work in the list of the sessions.
export function teamRow(r, e) {
  const t = r.team
  e ||= { a: el('a', { class: 'row session-row teamrow', href: '#team/' + encodeURIComponent(r.id) }), now: '' }
  const when = r.when && !t.working ? ago(r.when) : ''
  const meta = [r.place, when].filter(Boolean).join(' · ')
  const off = unheardOf()
  const now = JSON.stringify([t, meta, off])
  if (e.now === now) return e
  e.now = now
  const wants = t.blocked
    ? (t.blocked === 1 && t.stuckBy ? `${t.stuckBy} is stuck · ${soFar(t)}` : `${t.blocked} blocked · ${soFar(t)}`)
    : t.notice && `Paused · ${soFar(t)}`
  const nextState = wants ? 'stuck' : t.working ? 'works' : 'done'
  e.a.title = t.goal
  if (e.a.dataset.state !== nextState) e.a.dataset.state = nextState
  e.a.replaceChildren(
    el('span', { class: 'session-row-main' },
      el('span', { class: 'session-row-title cut', text: t.goal }),
      el('span', { class: 'session-row-sub' },
        !wants && t.working && !off && el('span', { class: 'pulse-dot', 'aria-hidden': 'true' }),
        el('span', { class: 'session-row-status cut', text: wants || `${atWork(t.working || 0)} · ${soFar(t)}` }),
        meta && el('span', { class: 'session-row-place cut', text: '· ' + meta }))),
    el('span', { class: 'session-row-right' },
      (t.looks?.length || t.others) && el('span', { class: 'crew', 'aria-hidden': 'true' }, ...(t.looks || []).map(look => pet(look, 'idle')), t.others && el('span', { class: 'foot num', text: '+' + t.others })),
      el('span', { class: 'session-row-chevron' }, icon('chevron', 'ic-sm'))))
  return e
}

// beside is the line over a conversation that leads to its team, or to the agents that work beside it.
export function beside(status, id) {
  const e = $('#beside'), agents = status.agents || [], n = agents.filter(a => a.works).length
  const text = n ? atWork(n, n === 1 ? ' agent' : ' agents') : status.team || ''
  e.hidden = !text
  if (e.textContent !== text) e.replaceChildren(el('span', { class: 'cut', text }), icon('next'))
  e.onclick = () => { if (n) openAgents(); else location.hash = 'team/' + encodeURIComponent(id) }
  latest = agents
  if (list?.isConnected && $('#sheet').open) fill()
}
setInterval(() => { if (list?.isConnected) list.querySelectorAll('.when').forEach((e, i) => put(e, since(latest[i]))) }, 1000)

let latest = [], list = null

const took = ms => ms < 6e4 ? Math.round(ms / 1000) + 's' : ms < 36e5 ? Math.floor(ms / 6e4) + 'm' : `${Math.floor(ms / 36e5)}h ${Math.floor(ms / 6e4) % 60}m`

const since = a => took(a.works ? clock() - a.began : a.took || 0)

function openAgents() {
  list = el('div', { class: 'items' })
  fill()
  sheet('Agents', list)
}

const fill = () => list.replaceChildren(...latest.map(a => el('div', {}, a.works ? el('i', { class: 'spin', 'aria-hidden': 'true' }) : icon('yes'), el('span', { text: a.name }, el('span', { class: 'foot', text: a.title || '' }), el('span', { class: 'foot', text: a.does })),
  el('span', { class: 'foot num when', text: since(a) }))))
