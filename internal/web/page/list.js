// Home Focus Stage (one question at a time + Calm Stage), the quiet borderless Sessions list,
// and the New Session bottom sheet.
import { $, agree, ago, asksAgain, calm, el, icon, makeAxo, named, onSheetClose, pastTense, renderFileChips, sends, sheet, unheardOf, until, was, wide } from './ui.js'
import { ask } from './api.js'
import { attached, newKey } from './send.js'
import { setNewSessionDrop } from './drop.js'
import { MODE_SPECS } from './choosers.js'
import { answeredElsewhere, answering, answerKey, byThisPage, compactHomeFallback, leftWords, question } from './ask.js'
import { commandMenu, menuKey, suggest } from './commands.js'
import { teamRow } from './team.js'

const waits = r => r.state === 'works' && /^((?:goes on|looks again) at \d+:\d+): (.*)/s.exec(r.now)
const today = r => !r.when || new Date(r.when).toDateString() === new Date().toDateString() || Date.now() - r.when < 6 * 36e5
const unmet = r => r.state === 'done' && r.now.startsWith('goal stopped')
const canStage = r => r.state === 'asks' && !r.byTeam && !r.only

// Cache of full PageQuestion objects fetched via GET /api/question or synced from open chat.
const qCache = new Map() // id -> { key, q }
const qRefused = new Map() // id -> asksId for older sessions that refuse /api/question
const qRetries = new Map() // id -> { asksId, count, timer }
let qApiMissing = false
const fetching = new Set()

function clearQRetry(id) {
  const r = qRetries.get(id)
  if (!r) return
  clearTimeout(r.timer)
  qRetries.delete(id)
}

// Focus Stage state: pin the top card so SSE list updates never swap a question under the user's finger.
let pinnedId = null
let stagedQ = null // { sessionId, id } of the live question card shown on Home
let lastCardKey = ''
let lastOff = false
let settleNote = ''
let settleTimer = 0
let celebrating = false
let lastArgs = null

// syncQuestion lets chat.js share a live PageQuestion with the Home Focus Stage immediately.
export function syncQuestion(sessionId, q) {
  if (q && q.id) qCache.set(sessionId, { key: q.id, q })
  else qCache.delete(sessionId)
  if (lastArgs && pinnedId === sessionId) renderStage(...lastArgs, null)
}

export function clearList() {
  qCache.clear()
  qRefused.clear()
  for (const id of [...qRetries.keys()]) clearQRetry(id)
  known.clear()
  teams.clear()
  pinnedId = null
  stagedQ = null
  lastCardKey = ''
  lastOff = false
  lastArgs = null
  $('#focus-stage')?.replaceChildren()
  $('#rows')?.replaceChildren()
}

function rescueWords(sessionId, qId) {
  const words = leftWords(sessionId, qId)
  if (!words) return
  const key = 'draft:' + sessionId
  const cur = localStorage.getItem(key) || ''
  localStorage.setItem(key, [cur, words].filter(Boolean).join('\n\n'))
}

async function fetchQuestion(row) {
  if (!row.asksId) return
  const cached = qCache.get(row.id)
  if (cached && cached.q?.id === row.asksId) return
  if (qRefused.get(row.id) === row.asksId) return
  const pending = qRetries.get(row.id)
  if (pending && pending.asksId === row.asksId && pending.timer) return
  if (qApiMissing || fetching.has(row.id) || unheardOf()) return
  fetching.add(row.id)
  try {
    const res = await ask('question?session=' + encodeURIComponent(row.id), undefined, { quietly: true })
    const q = res?.id ? res : res?.question?.id ? res.question : null
    if (q) {
      clearQRetry(row.id)
      qRefused.delete(row.id)
      qCache.set(row.id, { key: q.id, q })
      if (lastArgs) renderStage(...lastArgs, null)
    }
  } catch (problem) {
    if (problem.code === 'path') {
      qApiMissing = true
      clearQRetry(row.id)
    } else if (problem.code === 'refused') {
      qRefused.set(row.id, row.asksId)
      clearQRetry(row.id)
    } else if (problem.code === 'answered' || problem.code === 'gone') {
      qCache.delete(row.id)
      clearQRetry(row.id)
    } else {
      const prev = qRetries.get(row.id)
      const count = prev && prev.asksId === row.asksId ? prev.count : 0
      if (count < 2) {
        clearQRetry(row.id)
        const delay = count === 0 ? 1500 : 3000
        const timer = setTimeout(() => {
          const cur = qRetries.get(row.id)
          if (!cur || cur.asksId !== row.asksId) return
          cur.timer = 0
          const live = lastArgs?.[0]?.find(r => r.id === row.id && canStage(r) && r.asksId === row.asksId)
          if (live && !unheardOf()) fetchQuestion(live)
        }, delay)
        qRetries.set(row.id, { asksId: row.asksId, count: count + 1, timer })
      }
    }
  } finally {
    fetching.delete(row.id)
  }
}

function showSettle(phrase, clearedAll, approved) {
  settleNote = phrase || ''
  clearTimeout(settleTimer)
  if (settleNote) {
    settleTimer = setTimeout(() => {
      settleNote = ''
      if (lastArgs) renderStage(...lastArgs, null)
    }, 3600)
  }
  if (clearedAll && approved) {
    celebrating = true
    setTimeout(() => {
      celebrating = false
      if (lastArgs) renderStage(...lastArgs, null)
    }, 2200)
  }
}

function syncSettleLine(stage) {
  const existing = stage.querySelector(':scope > .settle-line')
  if (!settleNote) {
    existing?.remove()
    return null
  }
  if (existing) {
    const label = existing.lastElementChild
    if (label && label.textContent !== settleNote) label.textContent = settleNote
    return existing
  }
  const line = el('p', { class: 'settle-line', role: 'status' },
    el('span', { class: 'settle-check' }, icon('check', 'ic-xs')),
    el('span', { text: settleNote }))
  stage.append(line)
  return line
}

function renderStage(rows, open, team, machine, transitionOpts) {
  const stage = $('#focus-stage')
  if (!stage) return
  const waiting = rows.filter(canStage)
  const waitingById = new Map(waiting.map(r => [r.id, r]))
  for (const [id, item] of qCache) {
    const w = waitingById.get(id)
    if (!w || !w.asksId || item.q?.id !== w.asksId) qCache.delete(id)
  }
  for (const [id, asksId] of qRefused) {
    const w = waitingById.get(id)
    if (!w || w.asksId !== asksId) qRefused.delete(id)
  }
  for (const [id, item] of qRetries) {
    const w = waitingById.get(id)
    if (!w || w.asksId !== item.asksId) clearQRetry(id)
  }
  if (stagedQ && !waiting.some(r => r.id === stagedQ.sessionId && r.asksId === stagedQ.id)) {
    const prev = stagedQ
    stagedQ = null
    if ($('#sheet')?.open && $('#sheet').dataset.forQuestion === prev.id) $('#sheet').close()
    if (prev.sessionId !== open && !answering.has(answerKey(prev.sessionId, prev.id))) {
      const mine = byThisPage(prev.id)
      if (mine) {
        mine.then(yes => {
          if (yes) leftWords(prev.sessionId, prev.id)
          else {
            rescueWords(prev.sessionId, prev.id)
            answeredElsewhere()
          }
        })
      } else {
        rescueWords(prev.sessionId, prev.id)
        answeredElsewhere()
      }
    }
  }
  const openQ = $('#sheet')?.open && $('#sheet').dataset.forQuestion
  if (openQ && !waiting.some(r => qCache.get(r.id)?.q?.id === openQ) && !rows.some(r => r.id === open && r.state === 'asks')) $('#sheet').close()
  if (!waiting.some(r => r.id === pinnedId)) pinnedId = waiting[0]?.id || null
  const top = waiting.find(r => r.id === pinnedId) || null
  const entry = top && top.asksId ? qCache.get(top.id) : null
  const cached = entry && entry.q?.id === top.asksId ? entry.q : null
  if (top && top.asksId && !cached) fetchQuestion(top)

  const off = unheardOf()
  const workingCount = rows.filter(r => r.state === 'works' && !waits(r) && !asksAgain(r.now)).length
  const openOnRight = wide.matches && top && open === top.id
  const cardKey = top
    ? cached
      ? JSON.stringify(['q', top.id, cached.id, cached.digest, wide.matches, !!openOnRight])
      : JSON.stringify(['fb', top.id, top.now || '', wide.matches, !!openOnRight])
    : JSON.stringify(['calm', off, celebrating, workingCount, rows.length === 0, machine])

  if (!transitionOpts && cardKey === lastCardKey) {
    if (top) {
      const deck = stage.querySelector(':scope > .stage-deck:not(.stage-outgoing)')
      const pill = deck?.querySelector('.stage-queue-pill')
      const pillText = waiting.length > 1 ? `1 of ${waiting.length}` : 'Needs you'
      if (pill && pill.textContent !== pillText) pill.textContent = pillText
      const origin = deck?.querySelector('.decision-origin-text')
      const titleText = top.title || top.id
      if (origin && origin.textContent !== titleText) origin.textContent = titleText
      if (off !== lastOff) {
        deck?.syncOffline?.()
        lastOff = off
      }
    }
    syncSettleLine(stage)
    return
  }
  lastCardKey = cardKey
  lastOff = off

  const sessionsSection = $('#sessions-section')
  let outgoing = null, oldHeight = 0
  if (transitionOpts && !calm.matches) {
    oldHeight = stage.getBoundingClientRect().height
    const existing = stage.querySelector('.stage-deck')
    if (existing) {
      const liveTransform = getComputedStyle(existing).transform
      existing.getAnimations().forEach(a => a.cancel())
      outgoing = existing
      outgoing.classList.add('stage-outgoing')
      outgoing.setAttribute('aria-hidden', 'true')
      outgoing.dataset.startTransform = liveTransform === 'none' ? 'translateY(0px) scale(1)' : liveTransform
    }
  }

  stage.replaceChildren()
  let incoming = null
  if (top) {
    if (cached) {
      stagedQ = { sessionId: top.id, id: cached.id }
      incoming = question(top.id, cached, (why, meta) => {
        qCache.delete(top.id)
        if (stagedQ?.id === cached.id) stagedQ = null
        const [curRows, curOpen, curTeam, curMachine] = lastArgs || [rows, open, team, machine]
        if (why) {
          rescueWords(top.id, cached.id)
          answeredElsewhere(why)
          lastCardKey = ''
          const nextRows = curRows.map(r => r.id === top.id && r.asksId === cached.id ? { ...r, asksId: '' } : r)
          if (lastArgs) {
            lastArgs = [nextRows, curOpen, curTeam, curMachine]
            renderStage(...lastArgs, null)
          }
          return
        }
        const remaining = curRows.filter(r => canStage(r) && r.id !== top.id)
        if (meta?.phrase) showSettle(meta.phrase, remaining.length === 0, meta.approved)
        const nextRows = curRows.map(r => r.id === top.id ? { ...r, state: 'works', now: '', asksId: '' } : r)
        pinnedId = remaining[0]?.id || null
        lastCardKey = ''
        if (lastArgs) {
          lastArgs[0] = nextRows
          renderStage(...lastArgs, { approved: meta ? meta.approved : true })
          drawRows(nextRows, curOpen, curTeam, pinnedId)
        }
      }, { home: true, title: top.title, queueTotal: waiting.length, openOnRight })
    } else {
      stagedQ = null
      incoming = compactHomeFallback(top, waiting.length, openOnRight)
    }
    stage.append(incoming)
  } else {
    stagedQ = null
    const mood = off ? 'sleep' : celebrating ? 'happy' : workingCount > 0 ? 'typing' : 'idle'
    const heading = rows.length === 0 ? 'No sessions yet' : 'Nothing waits for you'
    const sub = off
      ? 'Waiting for network on this device.'
      : rows.length === 0
        ? 'Start one with + above, or with kode on the computer.'
        : workingCount > 1
          ? `${workingCount} sessions working quietly below.`
          : workingCount === 1
            ? 'One session is working quietly below.'
            : `All sessions are quiet on ${machine || 'this computer'}.`
    incoming = el('div', { class: 'calm-stage' },
      makeAxo(mood, 'axo-calm'),
      el('h1', { class: 'calm-title', text: heading }),
      el('p', { class: 'calm-sub', text: sub }))
    stage.append(incoming)
  }

  const settleEl = syncSettleLine(stage)

  if (transitionOpts && !calm.matches) {
    const newHeight = stage.getBoundingClientRect().height
    const deltaY = oldHeight - newHeight
    if (outgoing) {
      stage.append(outgoing)
      const startT = outgoing.dataset.startTransform || 'translateY(0px) scale(1)'
      const endT = transitionOpts.approved ? 'translateY(-20px) scale(0.975)' : 'translateY(14px) scale(0.98)'
      const outAnim = outgoing.animate(
        [{ opacity: 1, transform: startT }, { opacity: 0, transform: endT }],
        { duration: 150, easing: 'cubic-bezier(0.32, 0, 0.67, 0)', fill: 'forwards' })
      outAnim.finished.then(() => outgoing.remove(), () => outgoing.remove())
    }
    if (incoming) {
      incoming.animate(
        [{ opacity: 0, transform: 'translateY(14px) scale(0.985)' }, { opacity: 1, transform: 'translateY(0px) scale(1)' }],
        { delay: 155, duration: 260, easing: 'cubic-bezier(0.2, 0.9, 0.25, 1.02)', fill: 'backwards' })
    }
    if (settleEl) {
      settleEl.animate(
        [{ opacity: 0, transform: 'translateY(8px)' }, { opacity: 1, transform: 'translateY(0px)' }],
        { delay: 165, duration: 240, easing: 'cubic-bezier(0.22, 1, 0.36, 1)', fill: 'backwards' })
    }
    if (sessionsSection && Math.abs(deltaY) > 2) {
      sessionsSection.getAnimations().forEach(a => a.cancel())
      sessionsSection.animate(
        [{ transform: `translateY(${deltaY}px)` }, { transform: 'translateY(0px)' }],
        { delay: 150, duration: 260, easing: 'cubic-bezier(0.22, 1, 0.36, 1)', fill: 'backwards' })
    }
  }
}

// known are the rows on the screen. They change in place: a new one under the finger would
// lose the tap.
const known = new Map()
const teams = new Map()

const put = (e, text) => { if (e.textContent !== text) e.textContent = text }

function row(r, open) {
  let e = known.get(r.id)
  if (!e) {
    const title = el('span', { class: 'session-row-title named' })
    const dot = el('span', { class: 'pulse-dot', 'aria-hidden': 'true' })
    const subText = el('span', { class: 'session-row-status cut' })
    const placeEl = el('span', { class: 'session-row-place cut' })
    const sub = el('span', { class: 'session-row-sub' }, dot, subText, placeEl)
    const whenEl = el('span', { class: 'session-row-when foot num' })
    const a = el('a', { class: 'row session-row', href: '#chat/' + encodeURIComponent(r.id) },
      el('span', { class: 'session-row-main' }, title, sub),
      el('span', { class: 'session-row-right' }, whenEl, el('span', { class: 'session-row-chevron' }, icon('chevron', 'ic-sm'))))
    e = { a, title, dot, subText, placeEl, whenEl }
    known.set(r.id, e)
  }
  named(e.title, r.title)
  put(e.whenEl, r.when ? ago(r.when) : '')
  const off = unheardOf()
  const [, later, why] = waits(r) || []
  const again = asksAgain(r.now)
  const isUnmet = unmet(r)

  let dataState = r.state
  let showDot = false
  let placeLabel = r.place ? '· ' + r.place : ''
  e.next = null

  if (again) {
    dataState = 'later'
    placeLabel = ''
    e.next = () => put(e.subText, `${again} · ${r.place} · ${off ? was('asks again') : `asks again by itself ${r.next ? until(r.next) : ''}`.trim()}`)
    e.next()
  } else if (later) {
    dataState = 'later'
    placeLabel = ''
    put(e.subText, `${why} · ${r.place} · ${off ? was(later) : later}`)
  } else if (r.state === 'works') {
    dataState = 'works'
    showDot = !off
    put(e.subText, off ? pastTense(r.now || 'Working') : (r.now || 'Working'))
  } else if (r.state === 'asks') {
    dataState = 'asks'
    put(e.subText, r.only ? r.now : `Next · ${r.now || 'Needs you'}`)
  } else if (r.copyFiles > 0) {
    dataState = 'recap'
    put(e.subText, `${r.copyFiles} ${r.copyFiles === 1 ? 'file' : 'files'} waiting in a copy`)
  } else if (r.state === 'wrong' || isUnmet) {
    dataState = 'broken'
    const clean = r.now.replace(/^goal (.*?) ?[;·] \/goal resume .*$/s, 'Goal $1')
    put(e.subText, clean || 'Stopped before it was done')
  } else {
    dataState = 'done'
    if (r.now) {
      put(e.subText, r.now)
    } else {
      placeLabel = ''
      put(e.subText, r.place || (r.only ? 'Open in a terminal' : 'Done'))
    }
  }

  put(e.placeEl, placeLabel)
  const wantHref = (dataState === 'recap' ? '#recap/' : '#chat/') + encodeURIComponent(r.id)
  if (e.a.getAttribute('href') !== wantHref) e.a.setAttribute('href', wantHref)
  if (e.a.dataset.state !== dataState) e.a.dataset.state = dataState
  const dotHidden = !showDot
  if (e.dot.hidden !== dotHidden) e.dot.hidden = dotHidden
  const isCurrent = r.id === open
  if (e.a.hasAttribute('aria-current') !== isCurrent) {
    if (isCurrent) e.a.setAttribute('aria-current', 'true')
    else e.a.removeAttribute('aria-current')
  }
  return e.a
}

setInterval(() => known.forEach(e => e.next?.()), 1000)

// Freeze row order briefly while a pointer is down so taps never land on a shifted row.
let held = 0, late = null
const release = after => {
  clearTimeout(held)
  held = setTimeout(() => { held = 0; late?.() }, after)
}
$('#rows')?.addEventListener('pointerdown', () => release(2000))
for (const end of ['pointerup', 'pointercancel']) addEventListener(end, () => { if (held) release(0) })

const todayHead = el('h3', { class: 'part', text: 'Today' })
const earlierHead = el('h3', { class: 'part', text: 'Earlier' })

function drawRows(rows, open, team, topId) {
  const nav = $('#rows'), section = $('#sessions-section')
  if (!nav) return
  const out = []
  const seen = new Set()
  const seenTeams = new Set()
  const pushTeam = r => {
    seenTeams.add(r.id)
    if (r.byTeam || r.state !== 'asks' || r.id === topId) seen.add(r.id)
    const e = teamRow(r, teams.get(r.id))
    teams.set(r.id, e)
    const isCurrent = r.id === team || (r.byTeam && r.id === open)
    if (e.a.hasAttribute('aria-current') !== isCurrent) {
      if (isCurrent) e.a.setAttribute('aria-current', 'true')
      else e.a.removeAttribute('aria-current')
    }
    out.push(e.a)
  }
  const pushRow = r => {
    seen.add(r.id)
    out.push(row(r, open))
  }

  // Order matching Direction B: active working -> teams -> copy waiting -> stopped/broken -> waiting/scheduled -> next asks -> done
  const buckets = [
    { match: r => !r.team && r.state === 'works' && !waits(r) && !asksAgain(r.now) },
    { match: r => !!r.team, asTeam: true },
    { match: r => !r.team && r.copyFiles > 0 && r.state !== 'asks' },
    { match: r => !r.team && (r.state === 'wrong' || unmet(r)) },
    { match: r => !r.team && (waits(r) || asksAgain(r.now)) },
    { match: r => r.state === 'asks' && !r.byTeam && r.id !== topId },
  ]
  for (const { match, asTeam } of buckets) {
    for (const r of rows) {
      if (asTeam ? seenTeams.has(r.id) : (seen.has(r.id) || r.id === topId)) continue
      if (!match(r)) continue
      if (asTeam) pushTeam(r)
      else pushRow(r)
    }
  }

  const doneRows = rows.filter(r => !seen.has(r.id) && r.id !== topId)
  if (rows.length > 10) {
    const doneToday = doneRows.filter(today)
    const doneEarlier = doneRows.filter(r => !today(r))
    if (doneEarlier.length > 0) {
      if (doneToday.length > 0) {
        out.push(todayHead)
        doneToday.forEach(pushRow)
      }
      out.push(earlierHead)
      doneEarlier.forEach(pushRow)
    } else {
      doneRows.forEach(pushRow)
    }
  } else {
    doneRows.forEach(pushRow)
  }

  for (const id of teams.keys()) if (!rows.some(r => r.id === id && r.team)) teams.delete(id)
  for (const id of known.keys()) if (!rows.some(r => r.id === id)) known.delete(id)

  const empty = out.length === 0
  if (section && section.hidden !== empty) section.hidden = empty
  if (out.length !== nav.children.length || out.some((e, i) => nav.children[i] !== e)) {
    const focused = document.activeElement
    const keepSet = new Set(out)
    for (const child of [...nav.children]) if (!keepSet.has(child)) child.remove()
    out.forEach((node, i) => {
      const cur = nav.children[i]
      if (cur !== node) nav.insertBefore(node, cur || null)
    })
    if (nav.contains(focused)) focused.focus({ preventScroll: true })
    if (wide.matches) known.get(open)?.a.scrollIntoView({ block: 'nearest' })
  }
}

export function drawList(rows, open, team, machine = 'this computer') {
  lastArgs = [rows, open, team, machine]
  late = held ? () => drawList(rows, open, team, machine) : null
  if (held) return
  renderStage(rows, open, team, machine, null)
  drawRows(rows, open, team, pinnedId)

  const asks = rows.filter(r => r.state === 'asks').length
  document.title = asks ? `(${asks}) kode` : 'kode'
  if (asks) navigator.setAppBadge?.(asks).catch(() => {})
  else navigator.clearAppBadge?.().catch(() => {})
}

// openNew asks what a new session should do, in which folder, and in what permission mode.
export async function openNew() {
  const want = el('textarea', { class: 'sheet-field', rows: 3, id: 'want', placeholder: 'What should kode work on?', 'aria-label': 'What should kode work on?', onkeydown: e => menuKey(e) || sends(() => start.click())(e) })
  const pics = []
  const picsBar = el('div', { class: 'composer-files', id: 'new-files' })
  const dropBox = el('div', { class: 'new-drop-box', id: 'new-drop-box' },
    picsBar,
    want,
    el('p', { class: 'drop-hint', 'aria-hidden': 'true', text: 'Drop pictures to attach' }))
  let pickedMode = localStorage.getItem('draft:new-mode') || 'default'
  if (!MODE_SPECS.some(m => m.id === pickedMode)) pickedMode = 'default'
  let pickedFolder = ''
  let noFolders = false
  const copies = new Set()
  const where = el('p', { class: 'foot' })
  const folderWrap = el('div')
  const modePills = el('div', { class: 'pill-group', role: 'group', 'aria-label': 'Mode' })
  const places = {}
  const commands = () => pickedFolder && suggest(places[pickedFolder] ||= { folder: pickedFolder }, want)
  const sayFolder = () => {
    where.textContent = !pickedFolder ? '' : copies.has(pickedFolder)
      ? 'kode works in a copy of the last commit, without what is not committed yet. Nothing changes in the folder itself until you apply it on the computer.'
      : 'kode works in the folder itself.'
  }
  const renderModes = () => {
    modePills.replaceChildren(...MODE_SPECS.map(m => el('button', {
      type: 'button',
      class: 'pill-choice',
      'data-mode': m.id,
      'aria-pressed': String(pickedMode === m.id),
      text: m.label,
      onclick: () => { pickedMode = m.id; localStorage.setItem('draft:new-mode', m.id); renderModes() },
    })))
  }
  renderModes()

  const wrong = el('p', { class: 'err', role: 'alert' })
  const renderPics = () => renderFileChips(picsBar, pics, i => { pics.splice(i, 1); renderPics() })
  const addPics = async (list, opts) => {
    try {
      pics.push(...await attached([...list], pics, opts))
      wrong.textContent = ''
    } catch (problem) {
      wrong.textContent = problem.message
    }
    renderPics()
  }
  want.onpaste = e => { if (e.clipboardData?.files?.length) { e.preventDefault(); addPics(e.clipboardData.files, { picturesOnly: true }) } }

  const start = el('button', { type: 'button', class: 'btn btn-primary', text: 'Start' })
  start.onclick = async () => {
    const text = want.value.trim()
    if (!text && !pics.length) {
      wrong.textContent = 'Say what kode should do, or attach a picture.'
      return want.focus()
    }
    start.disabled = true
    wrong.textContent = ''
    const images = pics.map(f => f.data)
    const picsSig = pics.map(f => f.name + ':' + f.data.length).join(',')
    const last = JSON.parse(localStorage.getItem('starting') || '{}')
    const key = last.text === text && last.folder === pickedFolder && (last.pics || '') === picsSig ? last.key : newKey()
    localStorage.setItem('starting', JSON.stringify({ key, text, folder: pickedFolder, pics: picsSig }))
    const go = agreed => ask('start', { folder: pickedFolder, key, text, mode: pickedMode, images, agreed }, { time: images.length ? 170000 : 30000, large: images.length > 0 })
    try {
      const { session } = await go('').catch(async problem => {
        if (problem.code !== 'confirm') throw problem
        if (await agree(problem.more)) return go(problem.more.title)
        openNew()
        throw problem
      })
      localStorage.removeItem('draft:new')
      localStorage.removeItem('draft:new-mode')
      localStorage.removeItem('starting')
      if (d.open) d.close()
      location.hash = 'chat/' + encodeURIComponent(session)
    } catch (problem) {
      wrong.textContent = problem.code === 'lost' && navigator.onLine ? 'kode did not answer, so this may have begun already. Tap Start again: it begins once.' : problem.message
    }
    start.disabled = false
  }
  want.value = localStorage.getItem('draft:new') || ''
  want.oninput = () => { localStorage.setItem('draft:new', want.value); commands() }
  const d = sheet('New session',
    el('div', {}, dropBox, ...commandMenu('Start')),
    el('p', { class: 'sheet-label', text: 'Folder' }),
    folderWrap,
    where,
    el('p', { class: 'sheet-label', text: 'Permission mode' }),
    modePills,
    wrong,
    start)
  setNewSessionDrop({
    box: dropBox,
    canSend: () => !noFolders,
    whyNot: () => wrong.textContent || 'No folder is ready for a new session yet.',
    onDrop: list => addPics(list, { picturesOnly: true }),
    onError: msg => { wrong.textContent = msg },
  })
  onSheetClose(() => setNewSessionDrop(null))
  want.focus()
  start.disabled = true
  let folders
  while (!folders && d.open && want.isConnected) {
    try {
      folders = (await ask('folders')).folders
      wrong.textContent = ''
    } catch (problem) {
      wrong.textContent = problem.message
      if (problem.code !== 'lost') return
      await new Promise(done => setTimeout(done, 2000))
    }
  }
  if (folders) {
    if (!folders.length) {
      noFolders = true
      wrong.textContent = 'Start kode in a folder on the computer first, and say something to it. Then sessions can begin there from here.'
      start.disabled = true
      return
    }
    folders.filter(f => f.copy).forEach(f => copies.add(f.path))
    pickedFolder = folders[0].path
    const labelOf = f => folders.filter(o => o.name === f.name).length > 1 ? f.path : f.name
    if (folders.length > 5) {
      const select = el('select', {
        class: 'line',
        'aria-label': 'Folder',
        onchange: () => { pickedFolder = select.value; sayFolder(); commands() },
      }, folders.map(f => el('option', { value: f.path, text: labelOf(f) })))
      select.value = pickedFolder
      folderWrap.replaceChildren(el('div', { class: 'pick' }, select, icon('down', 'ic-xs')))
    } else {
      const folderPills = el('div', { class: 'pill-group', role: 'group', 'aria-label': 'Folder' })
      const renderFolders = () => {
        folderPills.replaceChildren(...folders.map(f => el('button', {
          type: 'button',
          class: 'pill-choice',
          'data-folder': f.path,
          'aria-pressed': String(pickedFolder === f.path),
          text: labelOf(f),
          onclick: () => { pickedFolder = f.path; renderFolders(); sayFolder(); commands() },
        })))
      }
      renderFolders()
      folderWrap.replaceChildren(folderPills)
    }
    sayFolder()
    commands()
    start.disabled = false
  }
}
