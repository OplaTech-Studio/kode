// Overnight recap (/recap): waiting copy card first (Direction B), morning letter second
// (Direction A reading prose), refused commands third (kept whole, routed through /recap allow),
// and small figures at the end.
import { $, agree, announce, el, icon, makeAxo, sheet, unheardOf, wireHScrollFades } from './ui.js'
import { ask } from './api.js'
import { newKey } from './send.js'
import { showChanges } from './chat.js'

let shown = null // { id, all, data, row, seq, sending, err }

const put = (e, text) => { if (e && e.textContent !== text) e.textContent = text }
const cap = s => s ? s[0].toUpperCase() + s.slice(1) : ''

const byLabels = {
  'the second model': 'Second model',
  'a rule': 'Rule',
  'a hook': 'Hook',
  'the sandbox': 'Sandbox',
  you: 'You',
}

// renderVerbatimCommand shows a refused command letter by letter with every space, tab,
// line break, and escape intact, with no token styling that could alter how it reads.
function renderVerbatimCommand(command) {
  return el('pre', {
    class: 'cmd-slab',
    role: 'region',
    'aria-label': 'Refused command',
    tabindex: '0',
    text: String(command || ''),
  })
}

function copyHeading(copy) {
  const files = (copy.files?.length || 0) + (copy.more || 0)
  const commits = copy.commits || 0
  if (files > 0 && commits > 0) {
    return `${commits} ${commits === 1 ? 'commit' : 'commits'} and ${files} ${files === 1 ? 'file' : 'files'} waiting in a copy`
  }
  if (files > 0) return `${files} ${files === 1 ? 'file' : 'files'} waiting in a copy`
  return `${commits} ${commits === 1 ? 'commit' : 'commits'} waiting in a copy`
}

export function showRecap(id, row) {
  shown = id && { id, all: false, data: null, row: row || null, seq: 0, sending: false, err: '' }
  if (!shown) return
  $('#recap-body').replaceChildren()
  put($('#recap-title'), row?.title || 'Overnight recap')
  put($('#recap-folder'), row?.place || '')
  $('#recap-scroll').scrollTop = 0
  loadRecap(false)
}

export function syncRecapRow(row) {
  if (!shown || !row || row.id !== shown.id) return
  const prev = shown.row
  shown.row = row
  put($('#recap-title'), row.title || 'Overnight recap')
  put($('#recap-folder'), shown.data?.folder || row.place || '')
  const changed = !prev || prev.copyFiles !== row.copyFiles || prev.when !== row.when || prev.state !== row.state || prev.only !== row.only
  if (changed && shown.data) loadRecap(shown.all, true)
}

export function recapOffline() {
  if (shown?.data) draw()
}

async function loadRecap(all, quiet = false) {
  if (!shown) return
  const target = shown
  const seq = ++target.seq
  target.all = !!all
  if (!quiet) {
    target.err = ''
    if (!target.data) {
      $('#recap-body').replaceChildren(
        el('div', { class: 'calm-stage' },
          makeAxo(unheardOf() ? 'sleep' : 'typing', 'axo-calm'),
          el('p', { class: 'calm-sub', role: 'status', text: 'Reading what happened…' })))
    }
  }
  try {
    const q = 'recap?session=' + encodeURIComponent(target.id) + (all ? '&all=1' : '')
    const data = await ask(q, undefined, { quietly: quiet })
    if (shown !== target || target.seq !== seq) return
    target.data = data
    target.err = ''
    draw()
  } catch (problem) {
    if (shown !== target || target.seq !== seq) return
    if (quiet && target.data) return
    target.err = problem.message
    draw()
  }
}

async function sendCommandAndOpenChat(text, label) {
  if (!shown || shown.sending || unheardOf()) return
  const target = shown
  target.sending = true
  draw()
  const key = newKey()
  const go = agreed => ask('send', { session: target.id, key, text, agreed })
  try {
    const res = await go('').catch(async problem => {
      if (problem.code === 'confirm' && await agree(problem.more)) return go(problem.more.title)
      throw problem
    })
    announce(label)
    const nextId = res?.session || target.id
    location.hash = 'chat/' + encodeURIComponent(nextId)
  } catch (problem) {
    if (shown === target) {
      target.err = problem.message
      draw()
    }
  } finally {
    if (shown === target) {
      target.sending = false
      draw()
    }
  }
}

async function openDiff() {
  if (!shown) return
  try {
    await showChanges(shown.id)
  } catch (problem) {
    shown.err = problem.message
    draw()
  }
}

export function openRecapMore(onDevices) {
  if (!shown) return
  const target = shown
  const d = sheet(target.row?.title || 'Overnight recap',
    (target.data?.folder || target.row?.place) && el('p', { class: 'sheet-sub', text: target.data?.folder || target.row?.place }),
    el('div', { class: 'sheet-list' },
      el('button', { type: 'button', class: 'sheet-option', onclick: () => { d.close(); location.hash = 'chat/' + encodeURIComponent(target.id) } },
        el('span', { text: 'Open conversation' }), icon('chevron', 'ic-sm')),
      el('button', { type: 'button', class: 'sheet-option', onclick: () => { d.close(); loadRecap(!target.all) } },
        el('span', { text: target.all ? 'Show since last message' : 'Show the whole session' }), icon('chevron', 'ic-sm')),
      el('button', { type: 'button', class: 'sheet-option', onclick: () => { d.close(); openDiff() } },
        el('span', { text: 'Show what changed' }), icon('chevron', 'ic-sm')),
      onDevices && el('button', { type: 'button', class: 'sheet-option', onclick: () => { d.close(); onDevices() } },
        el('span', { text: 'Devices & appearance' }), icon('chevron', 'ic-sm'))))
}

function draw() {
  if (!shown) return
  const { data, row, err, sending } = shown
  const off = unheardOf()
  const readonly = !!row?.only
  const folder = data?.folder || row?.place || ''
  put($('#recap-title'), row?.title || 'Overnight recap')
  put($('#recap-folder'), folder)

  const body = $('#recap-body')
  if (!data) {
    body.replaceChildren(
      el('div', { class: 'calm-stage' },
        makeAxo(off ? 'sleep' : 'alert', 'axo-calm'),
        el('h1', { class: 'calm-title', text: 'Could not load recap' }),
        el('p', { class: 'calm-sub', text: err || 'Try again in a moment.' }),
        el('button', { type: 'button', class: 'btn btn-primary', text: 'Try again', onclick: () => loadRecap(shown.all) })))
    return
  }

  const nodes = []
  if (err) nodes.push(el('p', { class: 'err', role: 'alert', text: err }))

  // 1. Waiting card first (Direction B): files waiting in a copy, or applied status, or waiting goal/team.
  if (data.copy && !data.copy.applied) {
    const files = data.copy.files || []
    const card = el('article', { class: 'decision-card', 'aria-labelledby': 'recap-copy-heading' },
      el('h1', { class: 'decision-title', id: 'recap-copy-heading', text: copyHeading(data.copy) }),
      files.length > 0 && el('ul', { class: 'recap-file-list' },
        files.map(f => el('li', { class: 'recap-file-row' },
          el('span', { class: 'cut', text: f.path }),
          el('span', { class: 'diff-stat num' },
            f.added > 0 && el('span', { class: 'stat-add', text: `+${f.added}` }),
            f.deleted > 0 && el('span', { class: 'stat-del', text: `\u2212${f.deleted}` }),
            !f.added && !f.deleted && el('span', { class: 'foot', text: 'changed' }))))),
      data.copy.more > 0 && el('p', { class: 'foot', text: `and ${data.copy.more} more ${data.copy.more === 1 ? 'file' : 'files'}` }),
      data.copy.note && el('p', { class: 'recap-applied-sub', text: cap(data.copy.note) }),
      el('button', { type: 'button', class: 'btn btn-primary', text: 'Review diff', onclick: openDiff }),
      el('p', { class: 'recap-copy-where' },
        icon('computer', 'ic-xs'),
        el('span', { text: `To apply to ${folder || 'your folder'}, run /worktrees in kode on the computer.` })))
    nodes.push(el('div', { class: 'stage-deck' },
      el('div', { class: 'stage-perch' },
        makeAxo(off ? 'sleep' : 'idle', 'axo-perch'),
        el('span', { class: 'stage-queue-pill', text: 'Waiting for you' })),
      card))
  } else if (data.copy?.applied) {
    nodes.push(el('div', { class: 'recap-applied-box', role: 'status' },
      el('p', { class: 'settle-line' },
        el('span', { class: 'settle-check' }, icon('check', 'ic-xs')),
        el('span', { text: 'Applied, not committed' })),
      data.copy.note && el('p', { class: 'recap-applied-sub', text: cap(data.copy.note) }),
      el('button', { type: 'button', class: 'flush-link-btn', onclick: openDiff },
        el('span', { text: 'View changes' }), icon('chevron', 'ic-xs'))))
  }

  if (data.waits?.length) {
    for (const w of data.waits) {
      const actionBtn = w.action === 'goal' && !readonly
        ? el('button', {
            type: 'button',
            class: 'flush-link-btn',
            disabled: off || sending,
            onclick: () => sendCommandAndOpenChat('/goal resume', 'Resuming goal'),
          }, el('span', { text: 'Go on with the goal' }), icon('chevron', 'ic-xs'))
        : w.action === 'team'
          ? el('button', {
              type: 'button',
              class: 'flush-link-btn',
              onclick: () => { location.hash = 'team/' + encodeURIComponent(shown.id) },
            }, el('span', { text: 'Open team board' }), icon('chevron', 'ic-xs'))
          : null
      nodes.push(el('div', { class: 'recap-applied-box' },
        el('p', { class: 'recap-wait-text', text: cap(w.text) }),
        actionBtn))
    }
  }

  // 2. Morning letter (Direction A reading prose in New York on Apple WebKit).
  const proseParts = []
  if (data.empty) {
    proseParts.push(el('p', { text: 'Nothing has happened here since you wrote last.' }))
  } else {
    const leadBits = [cap(data.since) + '.']
    if (data.copy && !data.copy.applied) {
      leadBits.push(`This session ran in a separate copy without touching ${folder || 'your folder'}.`)
    }
    proseParts.push(el('p', { text: leadBits.join(' ') }))
    if (data.done?.length) {
      proseParts.push(el('ul', { class: 'recap-done-list' },
        data.done.map(item => el('li', { text: cap(item) }))))
    }
    if (data.failed?.length) {
      proseParts.push(el('ul', { class: 'recap-done-list is-failed' },
        data.failed.map(item => el('li', { text: cap(item) }))))
    }
    if (data.place?.length) {
      for (const p of data.place) proseParts.push(el('p', { text: cap(p) }))
    }
  }

  nodes.push(el('section', { class: 'recap-section' },
    el('h2', { class: 'recap-heading', text: data.all ? 'Whole session' : 'While you were away' }),
    el('div', { class: 'recap-prose' }, ...proseParts),
    !data.copy && data.place?.length > 0 && el('button', { type: 'button', class: 'flush-link-btn', onclick: openDiff },
      el('span', { text: 'Review diff' }), icon('chevron', 'ic-xs')),
    data.before && !data.all && el('button', { type: 'button', class: 'flush-link-btn', onclick: () => loadRecap(true) },
      el('span', { text: 'Show the whole session' }), icon('chevron', 'ic-xs'))))

  // 3. Refused overnight: verbatim command slab + honest policy tag + /recap allow <n> through ConfirmCommand.
  if (data.refused?.length) {
    const refusedItems = data.refused.map(r => {
      const byTag = byLabels[r.by] || (r.by ? cap(r.by) : 'Refused')
      const whyText = [r.why, r.times > 1 ? `(${r.times} times)` : ''].filter(Boolean).join(' ')
      const isRan = r.status === 'you let it run' || r.status === 'it ran later'
      const action = r.allow > 0 && !readonly
        ? el('button', {
            type: 'button',
            class: 'flush-link-btn',
            disabled: off || sending,
            'aria-label': `Let it run after all, number ${r.allow}`,
            onclick: () => sendCommandAndOpenChat('/recap allow ' + r.allow, 'Opening command confirmation'),
          }, el('span', { text: 'Let it run after all' }), icon('chevron', 'ic-xs'))
        : r.status
          ? (isRan
              ? el('p', { class: 'settle-line' },
                  el('span', { class: 'settle-check' }, icon('check', 'ic-xs')),
                  el('span', { text: cap(r.status) + '.' }))
              : el('p', { class: 'team-reply-hint', text: cap(r.status) }))
          : null
      return el('div', { class: 'recap-refused-item' },
        renderVerbatimCommand(r.command),
        whyText && el('p', { class: 'policy-note' },
          el('span', { class: 'policy-note-tag', text: byTag + ':' }),
          document.createTextNode(whyText)),
        action)
    })
    nodes.push(el('section', { class: 'recap-refused' },
      el('h2', { class: 'sessions-label', text: data.all ? 'Refused' : 'Refused overnight' }),
      ...refusedItems,
      data.sandbox && el('p', { class: 'team-reply-hint', text: 'What the sandbox refused: tell kode to run it outside of it, and it asks you first.' })))
  }

  // 4. Figures at the end, small.
  if (data.figures?.length) {
    nodes.push(el('div', { class: 'recap-figures num' },
      data.figures.map(fig => el('p', { text: cap(fig) }))))
  }

  body.replaceChildren(...nodes)
  wireHScrollFades(body)
}
