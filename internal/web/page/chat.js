// One conversation: Direction A reading in Direction B frame, inline approvals,
// and the composer with separate Mode and Model choosers.
import { $, agree, announce, asksAgain, briefly, calm, clock, closeSheet, composes, copies, el, icon, makeAxo, mouse, named, onSheetClose, pastTense, renderFileChips, sends, settle, sheet, shortModelName, sure, until, was } from './ui.js'
import { wasKeyboardOpenFor } from './keyboard.js'
import { setChatDrop } from './drop.js'
import { ask } from './api.js'
import { block, diff, markdown } from './blocks.js'
import { answeredElsewhere, answering, answerKey, byThisPage, leftWords, question } from './ask.js'
import { attached, newKey, withFiles } from './send.js'
import { beside } from './team.js'
import { commandMenu, menuKey, offersOf, suggest } from './commands.js'
import { closePopovers, isChooserOpen, modeLabel, openModeChooser, openModelChooser, rememberModel } from './choosers.js'
import { syncQuestion } from './list.js'

const shownAtOnce = 40 // groups; what is older comes when the user scrolls up to it
export const modes = [['default', 'Ask first (default)'], ['acceptEdits', 'Accept edits'], ['plan', 'Plan'], ['auto', 'Auto']]

const known = new Map()
const empty = id => ({ id, entries: [], status: {}, place: '', files: [], mine: [], read: [], failed: null, from: null, dirty: 0, expanded: new Set(), models: [] })
export const talkOf = id => {
  if (!known.has(id)) known.set(id, empty(id))
  return known.get(id)
}

let open = null // the conversation on the screen
let row = null // and its row in the list
let noticeTimer = 0

function showNotice(msg) {
  const e = $('#composer-notice')
  if (e) e.textContent = msg
  clearTimeout(noticeTimer)
  if (msg) {
    noticeTimer = setTimeout(() => {
      const cur = $('#composer-notice')
      if (cur && cur.textContent === msg) cur.textContent = ''
    }, 4500)
  }
}

export function take(event, place) {
  const t = talkOf(event.session)
  if (event.cut === 0) t.fresh = true
  if (event.cut !== undefined && event.cut < t.entries.length) {
    t.entries.length = event.cut
    t.dirty = Math.min(t.dirty, event.cut)
    for (const m of t.mine) m.at = Math.min(m.at, event.cut)
  }
  for (const s of event.set || []) {
    const blocks = s.from ? (t.entries[s.i]?.blocks || []).slice(0, s.from).concat(s.blocks || []) : s.blocks || []
    t.entries[s.i] = { ...s, blocks }
    t.dirty = Math.min(t.dirty, s.i)
    if (s.kind === 'shown' && s.what.startsWith('/recap allow ') || s.what === 'changes') t.dirty = 0
    if (s.kind === 'me' || s.kind === 'shown') arrived(t, { i: s.i, text: s.kind === 'me' ? s.text : s.what }, s.kind === 'me' && event.cut === undefined)
  }
  if (event.status) {
    t.status = event.status
    t.said = null
  }
  const asks = event.asks !== undefined ? event.asks : (!event.more && t.fresh && t.asks ? {} : undefined)
  if (!event.more) t.fresh = false
  if (asks) {
    const prev = t.asks
    const prevKey = prev ? answerKey(t.id, prev.id) : ''
    const gone = prev && prev.id !== asks.id && !answering.has(prevKey) && prev, mine = gone ? byThisPage(gone.id) : null
    if (prev && prev.id !== asks.id && $('#sheet')?.open && $('#sheet').dataset.forQuestion === prev.id) $('#sheet').close()
    if (gone && !mine && t === open) answeredElsewhere()
    if (prev && answering.has(prevKey)) t.answered = true
    t.asks = asks.id ? asks : null
    syncQuestion(t.id, t.asks)
    t.over = !t.asks && !mine
    mine?.then(yes => {
      if (yes) leftWords(t.id, gone.id)
      else if (t === open) answeredElsewhere()
      t.over = !t.asks && !yes
      if (t === open) dock()
    })
    const runs = t.entries.findIndex(ongoing)
    if (runs >= 0) t.dirty = Math.min(t.dirty, runs)
  }
  if (place) t.place = place
  if (t === open && !event.more) draw()
}

function arrived(t, s, fresh) {
  t.read = t.read.filter(r => Date.now() - r.at < 3000).concat({ text: s.text, at: Date.now() })
  let i = t.mine.findIndex(m => s.i >= m.at && m.text === s.text)
  if (i < 0 && fresh) i = t.mine.findIndex(m => m.sent && s.i >= m.at && !(t === open && row?.waiting || []).includes(m.text))
  if (i >= 0) t.mine.splice(i, 1)
  if (t.failed && s.i >= t.failed.at && t.failed.text === s.text) notLost(t)
}

function notLost(t) {
  const wasFailed = t.failed
  t.failed = null
  localStorage.removeItem('sending:' + t.id)
  t.files = t.files.filter(f => !wasFailed.files.includes(f))
  const rest = text => text === wasFailed.say ? '' : wasFailed.say && text.startsWith(wasFailed.say + '\n') ? text.slice(wasFailed.say.length).trim() : text
  const draft = rest(localStorage.getItem('draft:' + t.id) || '')
  if (draft) localStorage.setItem('draft:' + t.id, draft)
  else localStorage.removeItem('draft:' + t.id)
  if (t !== open || !$('#text')) return
  write(rest($('#text').value))
  files()
  wrong('')
}

function groups(entries) {
  const out = []
  entries.forEach((e, i) => {
    const last = out.at(-1), kind = e.kind === 'step' && /^(refused|declined)$/.test(e.state) ? 'refused' : e.kind
    if (kind === 'step' && last?.kind === 'step') last.n++
    else out.push({ kind, at: i, n: 1 })
  })
  return out
}

const ofFiles = did => n => `${did} ${n} ${n === 1 ? 'file' : 'files'}`
const counted = {
  Read: ofFiles('read'), Edited: ofFiles('edited'), Wrote: ofFiles('wrote'), Deleted: ofFiles('deleted'), Moved: ofFiles('moved'),
  Ran: n => `ran ${n} ${n === 1 ? 'command' : 'commands'}`, 'You ran': n => `you ran ${n} ${n === 1 ? 'command' : 'commands'}`,
  Searched: n => n === 1 ? 'searched' : `searched ${n} times`, Agent: n => `started ${n} ${n === 1 ? 'agent' : 'agents'}`, Planned: () => 'planned', Asked: () => 'asked you', Listed: () => 'listed files', Waited: () => 'waited', Used: n => `used ${n} ${n === 1 ? 'skill' : 'skills'}`, Fetched: n => `fetched ${n} ${n === 1 ? 'page' : 'pages'}`,
  Typed: n => n === 1 ? 'typed into it' : `typed ${n} times`, Stopped: n => `stopped ${n} ${n === 1 ? 'command' : 'commands'}`,
}
const tried = { Read: 'read', Edited: 'edit', Wrote: 'write', Deleted: 'delete', Moved: 'move', Ran: 'command', 'You ran': 'command', Searched: 'search', Agent: 'agent', Fetched: 'page', Used: 'skill' }
const doing = { Read: 'Reading', Edited: 'Editing', Wrote: 'Writing', Deleted: 'Deleting', Moved: 'Moving', Ran: 'Running', 'You ran': 'Running', Searched: 'Searching', Listed: 'Listing', Agent: 'Agent at work:', Fetched: 'Fetching', Waited: 'Waiting for', Stopped: 'Stopping', Typed: 'Typing', Planned: 'Planning', Asked: 'Asking you', Used: 'Using' }
const atWork = s => away ? onIt(s).replace(/^(?=[A-Z][a-z]+ing\b)./, c => 'Was ' + c.toLowerCase()).replace(/^Agent at/, 'Agent was at') : onIt(s)
const ongoing = s => s.state === 'runs' || s.state === 'checked'
const wanted = { Read: 'read', Edited: 'edit', Wrote: 'write', Deleted: 'delete', Moved: 'move', Ran: 'run', Fetched: 'open', Typed: 'type into' }
const onIt = s => s.state === 'checked' ? s.what : open.asks?.options && wanted[s.what] ? `Wants to ${wanted[s.what]}` : doing[s.what] || s.what
const bare = s => (s.how || '').replace(/ {2}[+]\d+( -\d+)?$/, '')

function summary(steps) {
  const by = new Map(), failed = new Map(), runs = steps.filter(ongoing)
  for (const s of steps) {
    if (ongoing(s)) continue
    if (s.state === 'failed') {
      const what = tried[s.what] || 'step'
      failed.set(what, (failed.get(what) || 0) + 1)
      continue
    }
    const what = counted[s.what] || s.what.includes(' ') ? s.what : ''
    by.set(what, (by.get(what) || []).concat(bare(s)))
  }
  const fileSet = new Set(['Read', 'Edited', 'Wrote'])
  const words = [...by].map(([what, on]) => what === 'Wrote to' ? `wrote to ${[...new Set(on.map(how => how.split(':')[0]))].join(' and ')}` : what && !counted[what] ? what[0].toLowerCase() + what.slice(1) : what ? counted[what](fileSet.has(what) ? new Set(on).size : on.length) : `${on.length} other ${on.length === 1 ? 'step' : 'steps'}`)
  for (const [what, n] of failed) words.push(`${n} ${what}${n === 1 ? '' : what.endsWith('ch') ? 'es' : 's'} failed`)
  if (runs.length > 1) words.push(`${runs.length} steps at work`)
  else for (const s of runs) words.push(`${atWork(s).replace(/^./, c => c.toLowerCase())} ${bare(s)}`.trim())
  const line = words.join(', ')
  return line[0].toUpperCase() + line.slice(1)
}

const step = s => {
  const bad = s.state === 'failed', name = tried[s.what] || 'step'
  return el('li', { class: bad ? 'bad' : null }, bad ? `${name[0].toUpperCase()}${name.slice(1)} failed` : ongoing(s) ? atWork(s) : s.what, ongoing(s) && !atWork(s).startsWith('Wants') && el('span', { class: 'spin', role: 'img', 'aria-label': s.state }),
    el('code', { class: s.what === 'Wrote to' ? null : 'cut', text: bad ? bare(s) : s.how }), s.text && el('span', { class: bad ? 'foot' : 'foot printed', text: s.text }))
}

function steps(list) {
  const items = el('ol'), words = el('span')
  const e = el('details', { class: 'steps' }, el('summary', {}, icon('chevron', 'ic-xs'), words), items)
  e.update = now => {
    words.textContent = summary(now)
    if (e.open) items.replaceChildren(...now.map(step))
    e.list = now
  }
  e.addEventListener('toggle', () => { if (e.open) items.replaceChildren(...e.list.map(step)) })
  e.update(list)
  return e
}

function currentModelName() {
  return open?.model || open?.status.model || row?.model || ''
}

function text(entry, at) {
  const inside = el('div', { class: 'it' })
  const modelEl = el('span', { class: 'answer-foot-model' })
  const showLessBtn = el('button', {
    type: 'button',
    class: 'flush-action past-less',
    text: 'Show less',
    hidden: true,
    onclick: () => {
      open?.expanded.delete(at)
      e.classList.remove('is-expanded')
      syncPastState()
    },
  })
  const foot = el('div', { class: 'answer-foot' },
    el('div', { class: 'answer-foot-actions' }, copies('Copy the answer', () => markdown(e.made), { label: 'Copy answer', flush: true }), showLessBtn),
    modelEl)
  const readFullBtn = el('button', {
    type: 'button',
    class: 'past-toggle',
    text: 'Read in full',
    hidden: true,
    onclick: () => {
      open?.expanded.add(at)
      e.classList.add('is-expanded')
      syncPastState()
    },
  })
  const e = el('div', { class: 'said-all' }, inside, readFullBtn, foot)

  const syncPastState = () => {
    const isPast = e.classList.contains('is-past')
    const isExpanded = isPast && (open?.expanded.has(at) || false)
    const isAnswer = e.classList.contains('answer')
    const longPast = isPast && e.isLong
    const modelName = e.entryModel ? shortModelName(e.entryModel) : (!isPast ? shortModelName(currentModelName()) : '')
    const key = `${isPast}|${isExpanded}|${isAnswer}|${longPast}|${modelName}`
    if (e.pastKey === key) return
    e.pastKey = key
    if (e.classList.contains('is-expanded') !== isExpanded) e.classList.toggle('is-expanded', isExpanded)
    const clamped = longPast && !isExpanded
    if (e.classList.contains('is-clamped') !== clamped) e.classList.toggle('is-clamped', clamped)
    const hideReadFull = !(longPast && !isExpanded && isAnswer)
    if (readFullBtn.hidden !== hideReadFull) readFullBtn.hidden = hideReadFull
    const hideShowLess = !(longPast && isExpanded)
    if (showLessBtn.hidden !== hideShowLess) showLessBtn.hidden = hideShowLess
    if (modelEl.textContent !== modelName) modelEl.textContent = modelName
  }
  e.syncPast = syncPastState

  e.update = now => {
    now.blocks.forEach((b, i) => {
      if (e.made?.[i] === b) return
      const made = block(b)
      if (inside.children[i]) inside.children[i].replaceWith(made)
      else inside.append(made)
    })
    while (inside.children.length > now.blocks.length) inside.lastElementChild.remove()
    e.made = now.blocks
    e.entryModel = now.model || ''
    const rawLen = (now.blocks || []).reduce((n, b) => {
      if (b.s) return n + b.s.map(s => s.t).join('').length
      if (b.k === 'code') return n + (b.lines || []).length * 40
      if (b.k === 'table') return n + (b.rows || []).length * 50
      return n + 120
    }, 0)
    e.isLong = (now.blocks || []).length > 1 || rawLen > 180
    syncPastState()
  }
  e.update(entry)
  return e
}

function me(e) {
  const attachedFiles = []
  const cleaned = (e.text || '').replace(/(?:^|\n\n)([^\n]{0,200}\.\w{1,10}|[^\s:]{1,200}):\n(`{3,})\n([\s\S]*?)\n\2(?=\n\n|$)/g, (all, name, fence, inside) => {
    attachedFiles.push({ name, inside })
    return ''
  })
  const imageTag = e.images ? el('span', { class: 'msg-file-tag' }, icon('image', 'ic-xs'), el('span', { text: e.images === 1 ? '1 picture' : `${e.images} pictures` })) : null
  const fileDetails = attachedFiles.map(f => el('details', { class: 'file-change' }, el('summary', {}, icon('chevron', 'ic-xs'), el('span', { class: 'cut', text: f.name })), el('pre', { class: 'box', text: f.inside })))
  const said = el('div', { text: cleaned }), long = cleaned.length > 1500 || cleaned.split('\n').length > 18
  const all = long && el('button', { type: 'button', class: 'link', text: 'Show all of it', onclick: () => { said.classList.toggle('long'); all.textContent = said.classList.contains('long') ? 'Show all of it' : 'Show less' } })
  if (long) said.className = 'long'
  return el('div', { class: 'me' }, imageTag && el('div', { class: 'msg-attachments' }, imageTag), cleaned && said, all, fileDetails)
}

const recapOpens = /^(since you wrote "|the whole session, )/

function recap(bodyText, entry) {
  const since = open.entries.slice(open.entries.indexOf(entry) + 1).findLast(e => e.what === 'changes' && e.text.startsWith('its changes '))
  const [head, ...rows] = bodyText.split('\n'), out = [el('p', { class: 'foot', text: upper(head) })]
  const does = (name, act) => out.push(el('button', { type: 'button', class: 'link', text: name, onclick: act }))
  let part = ''
  for (const r of rows) {
    const line = r.trim(), n = /^ {2}(\d+)\. /.exec(r)?.[1], says = line.replace(/^\d+\. /, n ? '' : '$&').replace(/ · \/goal resume [^·]*$/, '')
    if (!line || line.startsWith('/recap allow ')) continue
    if (since && r.startsWith(' ') && part === 'where its changes are') {
      out.push(el('p', { text: upper(since.text) }))
      part = ''
      continue
    }
    if (!part && r.startsWith(' ')) continue
    if (line.startsWith('/recap all ')) does('Show the whole session', () => sendOnce('/recap all'))
    else if (!r.startsWith(' ')) out.push(el('h2', { text: upper(part = line) }))
    else out.push(el('p', { text: part !== 'refused' && /^[a-z]+[ ,]/.test(says) ? upper(says) : says }))
    if (n) out.push(letsRun(n))
    if (/ · \/goal resume [^·]*$/.test(line)) does('Go on with the goal', () => sendOnce('/goal resume'))
    if (r.startsWith(' ') && /^(where )?its changes/.test(part)) does('Show what changed', openChanges)
  }
  return el('div', { class: 'box recap' }, out)
}

const upper = s => s[0].toUpperCase() + s.slice(1)
const openChanges = () => showChanges(open.id).catch(problem => wrong(problem.message))

// letting is what the button of letsRun sends, which nobody has typed.
const letting = /^\/recap allow \d+$/

// letsRun is the button for the refused command with number n, and a word in its place once it has run,
// or cannot any more as it was: kode has said why.
const letsRun = n => {
  const came = open.entries.filter(e => e.kind === 'shown' && e.what === '/recap allow ' + n).map(e => e.text)
  if (came.some(text => text.startsWith('it ran once'))) return el('span', { class: 'foot', text: 'You have let it run.' })
  if (came.some(text => / has changed since: tell kode to do it again| as it was then: tell kode to do it again/.test(text))) return el('span', { class: 'foot', text: 'It cannot run as it was any more.' })
  return el('button', { type: 'button', class: 'link', text: 'Let it run after all', 'aria-label': `Let it run after all, number ${n}`, onclick: () => sendOnce('/recap allow ' + n) })
}

let once = { say: '', at: 0 }
function sendOnce(say) {
  if (!$('#text') || once.say === say && Date.now() - once.at < 3000 || row?.waiting?.includes(say)) return
  once = { say, at: Date.now() }
  send(say)
}

const deeds = { Edited: 'the edit of ', Wrote: 'the new text of ', Deleted: 'deleting ', Moved: 'moving ', Read: 'reading ', Fetched: 'opening ', Typed: 'typing into ' }

function make(kind, entries, at) {
  const e = entries[0]
  if (kind === 'step') return steps(entries)
  if (kind === 'refused') return el('p', { class: 'said no' }, icon('no', 'ic-xs'), el('span', {}, e.state === 'declined' ? 'You said no to ' + (deeds[e.what] || '') : 'Not allowed: ', el('code', { text: bare(e) || e.what }), e.text && el('span', { class: 'foot', text: e.text })))
  if (kind === 'text') return text(e, at)
  if (kind === 'me') return me(e)
  if (kind === 'shown') return el('div', { class: 'shown' }, el('p', { class: 'foot', text: e.what }), e.state === 'markdown' ? el('div', { class: 'it' }, e.blocks.map(block)) : /^\/recap(\s|$)/.test(e.what) && recapOpens.test(e.text) ? recap(e.text, e) : el('pre', { class: 'box', tabindex: 0, text: e.text }))
  if (kind === 'fail') {
    return el('div', { class: 'broken-block', role: 'status' },
      el('div', { class: 'broken-head' }, makeAxo('alert', 'axo-inline'), el('span', { class: 'broken-title', text: 'Answer stopped early' })),
      el('p', { class: 'broken-sub', text: `${e.text} Nothing is lost: what was done is saved.` }),
      el('div', { class: 'broken-actions' },
        el('button', { type: 'button', class: 'btn btn-primary', onclick: () => send('Go on.') }, icon('retry', 'ic-xs'), el('span', { text: 'Try again' }))))
  }
  if (e.what === 'allow') return el('p', { class: 'after' }, letsRun(/\d+$/.exec(e.text)?.[0]))
  const end = goalEnds.exec(e.text)
  if (e.what === 'changes' && !e.text.startsWith('its changes ')) return el('div', { class: 'noted' }, el('p', { class: 'said' }, el('span', { text: e.text })), el('button', { type: 'button', class: 'btn btn-quiet', text: 'Show what changed', onclick: openChanges }))
  return end ? goalEnd(e.state, ...end.slice(1)) : el('p', { class: e.state === 'no' ? 'said no' : 'said' }, e.state && icon(e.state, 'ic-xs'), el('span', { text: e.text }))
}

const goalEnds = /^goal (reached|stopped|not reached)((?:[,:] [^\n]*?)?) · (\d+ turns?[^\n]*?)(?: · \/goal resume ([^\n]*))?(?:\nits changes are ([^]*?)(?: · \/diff (?:session )?shows [^·]*)?)?$/

function goalEnd(state, how, why, took, resume, changes) {
  const is = why.startsWith(',') ? how + why : how === 'stopped' ? 'stopped, not reached' : how
  return el('div', { class: 'goal-end' }, el('p', { class: how === 'not reached' ? 'said no' : 'said' }, icon(state || 'stop', 'ic-xs'), el('b', { text: 'Goal ' + is })),
    why.startsWith(':') && el('p', { text: upper(why.slice(2)) }),
    changes && el('p', { text: upper(changes.replace(/^in ([^\n]*?), not committed: /, 'changed in $1, not committed: ')) }),
    resume?.startsWith('gives it ') && el('p', { class: 'resume', text: 'Going on ' + resume }),
    el('p', { class: 'foot num', text: took }),
    changes && el('button', { type: 'button', class: 'btn btn-quiet', text: 'Show what changed', onclick: openChanges }),
    resume && el('button', { type: 'button', class: 'btn btn-quiet resume', text: 'Go on with the goal', onclick: () => sendOnce('/goal resume') }))
}

function mayGoOn() {
  const all = document.querySelectorAll('#talk .goal-end')
  all.forEach((e, i) => e.querySelectorAll('.resume').forEach(r => { r.hidden = i < all.length - 1 || !!open.status.goal || !!row?.only || !!open.status.only }))
}

const box = () => $('#scroll')
const holdsText = () => { const s = getSelection(); return !s.isCollapsed && $('#talk').contains(s.anchorNode) }
const atEnd = () => box().scrollHeight - box().scrollTop - box().clientHeight < 80
const askInView = () => {
  const askEl = $('#chat-ask')
  if (!askEl) return atEnd()
  const sr = box().getBoundingClientRect(), ar = askEl.getBoundingClientRect()
  return ar.top < sr.bottom - 48
}
function scrollToEnd() {
  const scroller = box()
  const askEl = $('#chat-ask')
  if (askEl && askEl.scrollHeight > scroller.clientHeight - 40) {
    askEl.scrollIntoView({ block: 'start', behavior: 'instant' })
  } else {
    scroller.scrollTop = scroller.scrollHeight
  }
}

function draw(first) {
  const t = open, talk = $('#talk'), stay = !first && (!atEnd() || holdsText())
  let all = groups(t.entries)
  if (!all.length) t.from = null
  else if (t.from === null || t.from > all.length || !stay && all.length - t.from > 3 * shownAtOnce) t.from = Math.max(0, all.length - shownAtOnce)
  const earlier = t.from
  all = all.slice(t.from)
  if (first) talk.replaceChildren()
  const drawn = [...talk.children].filter(c => c.at !== undefined), kids = drawn.filter(c => c.at >= (all[0]?.at ?? 0))
  drawn.slice(0, drawn.length - kids.length).forEach(k => k.remove())
  const anchor = () => $('#chat-ask') || $('#tail')
  all.forEach((g, i) => {
    const now = t.entries.slice(g.at, g.at + g.n), kid = kids[i]
    if (kid && kid.at === g.at && kid.kind === g.kind) {
      if (g.at + g.n <= t.dirty && kid.n === g.n) return
      if (kid.update) {
        if (g.kind === 'step') kid.update(now)
        else kid.update(now[0])
      } else kid.replaceWith(put(make(g.kind, now, g.at), g))
      kid.n = g.n
      return
    }
    const made = put(make(g.kind, now, g.at), g)
    if (kid) kid.replaceWith(made)
    else talk.insertBefore(made, anchor())
  })
  kids.slice(all.length).forEach(k => k.remove())
  markAnswers()
  t.dirty = t.entries.length
  dock()
  beside(open.status, open.id)
  const prevEarlier = $('#earlier')
  if (earlier && !prevEarlier) talk.prepend(el('button', { type: 'button', class: 'link', id: 'earlier', text: 'Show what came before', onclick: more }))
  else if (!earlier && prevEarlier) prevEarlier.remove()
  mayGoOn()
  tail(t)
  face()
  readAloud(t, first)
  if (!stay) scrollToEnd()
  $('#new')?.toggleAttribute('hidden', open.asks ? askInView() : !stay || atEnd())
}

function readAloud(t, first) {
  const all = t.entries.length, whole = Math.max(0, all - (t.status.inTurn ? 1 : 0)), from = t.aloud
  t.aloud = from <= all ? Math.max(from, whole) : whole
  if (first || !from || from >= whole) return
  const news = [...$('#talk').children].filter(c => c.at >= from && c.at < whole && /^(text|note|shown|fail)$/.test(c.kind)).map(c => (c.kind === 'text' ? c.querySelector('.it') : c)?.innerText.trim()).filter(Boolean)
  if (news.length) $('#aloud').textContent = news.join('\n').slice(0, 4000)
}

const setClass = (node, cls, on) => { if (node.classList.contains(cls) !== on) node.classList.toggle(cls, on) }

function markAnswers() {
  const shown = [...$('#talk').children].filter(c => c.at !== undefined)
  let lastMe = -1
  shown.forEach((c, i) => { if (c.kind === 'me') lastMe = i })
  shown.forEach((c, i) => {
    const isAnswer = c.kind === 'text' && shown[i + 1]?.kind !== 'step' && (!!shown[i + 1] || !open.status.inTurn)
    setClass(c, 'answer', isAnswer)
    const isPast = lastMe > 0 && i < lastMe
    setClass(c, 'is-past', isPast)
    setClass(c, 'turn-sep', lastMe > 0 && i === lastMe - 1)
    c.syncPast?.()
  })
}

function put(e, g) {
  Object.assign(e, { at: g.at, kind: g.kind, n: g.n })
  return e
}

function more() {
  const button = $('#earlier')
  if (!button || !open) return
  const before = box().scrollHeight - box().scrollTop, endAt = open.from
  open.from = Math.max(0, endAt - shownAtOnce)
  button.after(...groups(open.entries).slice(open.from, endAt).map(g => put(make(g.kind, open.entries.slice(g.at, g.at + g.n), g.at), g)))
  if (!open.from) button.remove()
  markAnswers()
  box().scrollTop = box().scrollHeight - before
}

function tail(t) {
  let e = $('#tail')
  if (!e) {
    e = el('div', { id: 'tail', class: 'tail' })
    $('#talk').append(e)
  }
  t.mine = t.mine.filter(m => !stale(m))
  const seen = t.read.filter(r => Date.now() - r.at < 3000).map(r => r.text)
  const listed = (row?.waiting || []).filter(s => {
    const i = seen.indexOf(s)
    return i < 0 || !seen.splice(i, 1)
  })
  const waiting = listed.map(s => ({ text: s, sent: true }))
  for (const m of t.mine) {
    const i = listed.indexOf(m.text)
    if (i >= 0) listed.splice(i, 1)
    else waiting.push({ text: m.text, sent: !!m.sent })
  }
  const working = t.status.inTurn && t.status.state !== 'needs_input' || waiting.some(m => m.sent) && !t.status.inTurn
  const goal = t.status.goal, rests = goal && !working && !t.status.inTurn
  const later = /^(goes on|looks again) at \d+:\d+/.exec(t.status.summary || '')?.[0], pause = t.status.waiting === 'provider' || !t.status.inTurn && t.status.state === 'working' && later
  const again = t.status.waiting === 'provider' && asksAgain(t.status.summary)
  const rowActive = !t.status.state && row?.state === 'works' && !asksAgain(row.now) && !/^(goes on|looks again) at /.test(row.now)
  const besideTeam = !working && !goal && !pause && (t.status.state === 'working' || rowActive)
  const liveSummary = (t.status.summary && !asksAgain(t.status.summary) && !/^(goes on|looks again) at /.test(t.status.summary) ? t.status.summary : '') || (rowActive ? row.now : '')
  const activeText = besideTeam
    ? (t.status.team ? `the team ${away ? 'was' : 'is'} at work` : liveSummary ? (away ? pastTense(liveSummary) : liveSummary) : `what it has started ${away ? 'was' : 'is'} at work`)
    : again ? `${again}. kode ${away ? was('asks again') : 'asks again'} by itself`
    : pause ? away && later ? was(later) : later || t.status.summary
    : working ? (t.status.state === 'queued' ? (away ? 'Waited for its turn' : 'Waits for its turn') : liveSummary ? (away ? pastTense(liveSummary) : liveSummary) : (away ? 'Was working' : 'Working'))
    : rests && (away ? 'Was working' : goal.now)
  const said = t.entries.some(e => e.kind === 'note' && e.state === 'no' && e.text.startsWith(t.status.summary))
  const limit = t.status.waiting === 'limit' && !t.status.summary.startsWith('goal ') && !said
  const out = away && cut(), key = JSON.stringify([waiting, working, t.status.state, t.status.waiting, goal, activeText, out, !!t.asks])
  if (e.key === key) return
  e.key = key
  const end = atEnd() && !holdsText() // a second message that waits stood below the question, out of sight
  const showBusy = !t.asks && (working || goal || pause || besideTeam)
  e.replaceChildren(...waiting.flatMap(m => [me({ ...m, text: letting.test(m.text) ? 'Let the refused command run after all' : m.text }), el('p', { class: 'foot wait', text: !m.sent ? out ? 'Not there yet, as ' + out : 'Sending' : !t.status.inTurn ? 'Sent' : letting.test(m.text) ? 'kode asks you about it after this turn' : /^\/[\w-]+(\s|$)/.test(m.text) ? 'Read after this turn' : 'Read after this step' })]),
    ...limit ? [el('p', { class: 'said' }, el('span', { text: t.status.summary }))] : [],
    ...showBusy ? [el('p', { class: 'busy live-line' }, activeText && makeAxo(away ? 'sleep' : 'typing', 'axo-inline'), el('span', {},
      activeText && activeText[0].toUpperCase() + activeText.slice(1), working && !pause && el('span', { class: 'num', id: 'clock' }), again && !away && el('span', { id: 'again' }), later && !t.status.inTurn && !away && [' ', el('button', { type: 'button', class: 'link', text: 'Go on now', onclick: () => send('Go on.') })],
      goal && el('span', { class: 'foot cut', text: `Goal, ${goal.turn}: ${goal.goal}` })))] : [])
  tick()
  if (end) box().scrollTop = box().scrollHeight
}

let away = false
const cut = () => !navigator.onLine ? 'there is no network' : away ? 'the computer does not answer' : ''
export function unheard(yes) {
  if (away && !yes && broke && broke === $('#wrong')?.textContent) wrong('')
  const news = away !== yes
  away = yes
  if (!open) return
  outdated(open)
  if (news) {
    beside(open.status, open.id)
    const runs = open.entries.findIndex(ongoing)
    if (runs >= 0) open.dirty = Math.min(open.dirty, runs)
    if (open.asks) $('#chat-ask')?.syncOffline?.()
    if (runs >= 0) draw()
  }
  tail(open)
  if (open.failed?.says && open.failed.says === $('#wrong')?.textContent) tellUnsent(open.failed)
}

const stale = m => m.sent && Date.now() - m.sent > 120000

function tick() {
  if (open?.mine.some(stale)) tail(open)
  const again = $('#again')
  if (again) again.textContent = open?.status.next ? ' ' + until(open.status.next) : ''
  const e = $('#clock')
  if (!e || !open) return
  const since = open.status.since
  const s = Math.max(0, Math.floor((clock() - since) / 1000))
  e.textContent = since ? `, ${s >= 60 ? Math.floor(s / 60) + 'm ' : ''}${String(s % 60).padStart(s >= 60 ? 2 : 1, '0')}s` : ''
}
setInterval(tick, 1000)

export function show(id) {
  closePopovers(false)
  if (open) keep()
  open = id ? talkOf(id) : null
  setChatDrop(open ? { onDrop: list => add(list, { picturesOnly: true }), onError: msg => wrong(msg) } : null)
  $('#aloud').textContent = ''
  if (!open) {
    $('#talk').replaceChildren()
    $('#dock').replaceChildren()
    $('#dock').classList.remove('ask-jump')
    $('#dock').hidden = false
    $('#title').textContent = $('#where').textContent = ''
    $('#beside').hidden = true
    return
  }
  stuck = true
  open.from = null
  open.dirty = 0
  $('#dock').replaceChildren()
  $('#dock').classList.remove('ask-jump')
  $('#dock').hidden = false
  const t = open
  offersOf(t, ({ models }) => { t.models = models || [] })
  draw(true)
}

let missing = 0
let waiters = []

let listenAnew = () => {}
export const onLost = f => { listenAnew = f }
const heardAnew = () => new Promise(done => {
  waiters.push(() => setTimeout(done, 300))
  setTimeout(done, 4000)
  listenAnew()
})

const queued = s => (row?.waiting || []).filter(one => one === s).length

export function told(r) {
  const before = row
  row = r || null
  outdated(open)
  named($('#title'), r?.title || '')
  $('#where').textContent = r?.place || ''
  $('#more').hidden = !r
  clearTimeout(missing)
  waiters.splice(0).forEach(f => f())
  if (!open) return
  if (open.failed && queued(open.failed.text) > (open.failed.before || 0)) notLost(open)
  if (row && open.mode === row.mode) open.mode = null
  if (r === null && !open.entries.length) missing = setTimeout(() => { open.gone = true; dock() }, 3000)
  if (row && open.gone) {
    open.gone = false
    dock()
  }
  if (before?.only !== row?.only || before?.mode !== row?.mode || before?.model !== row?.model) dock()
  mayGoOn()
  tail(open)
  face()
}

// outdated corrects what the page has last heard of t itself, where the list has heard more since and
// nobody answers any more: a goal that is reached looked as if it were at work. Once the computer is
// there again it tells only what has changed, so what it had said counts again if nothing comes.
function outdated(t) {
  if (!t) return
  if (!away && navigator.onLine) {
    const said = t.said
    if (said) setTimeout(() => {
      if (t.said !== said || away) return
      t.status = said
      t.said = null
      if (t === open) tail(t)
    }, 2000)
    return
  }
  if (row?.state !== 'done' || !t.status.inTurn && !t.status.goal) return
  t.said = t.status
  t.status = { ...t.status, inTurn: false, goal: undefined, state: 'completed', waiting: undefined, summary: row.now }
}

// keep saves what is in the field, and what has left it and is not sent yet.
const keep = () => {
  const field = $('#text')
  if (!field || !open) return
  const draft = field.value || open.mine.findLast(m => !m.sent)?.say
  if (draft) localStorage.setItem('draft:' + open.id, draft)
  else localStorage.removeItem('draft:' + open.id)
}

function write(s) {
  const field = $('#text')
  if (!field) return
  field.value = s
  field.dispatchEvent(new Event('input'))
}

const works = () => open?.status.inTurn
const goesOn = () => works() || open?.status.state === 'working'
const hasMessage = () => $('#text')?.value.trim() || open?.files.length

function face() {
  const go = $('#go'), cap = $('#send-cap')
  if (!go || !cap) return
  const isStop = goesOn() && !hasMessage(), name = isStop ? 'Stop' : 'Send'
  $('#text').placeholder = works() ? 'Add something while it works' : 'Message kode'
  go.classList.toggle('idle', !isStop && !hasMessage())
  if (go.getAttribute('aria-label') === name) return
  go.classList.toggle('stop', isStop)
  cap.replaceChildren(icon(isStop ? 'stop' : 'send', isStop ? 'ic-xs' : 'ic-sm'))
  go.setAttribute('aria-label', name)
}

function unanswered() {
  if (!open.over) return ''
  open.over = false
  const words = leftWords(open.id), mine = open.answered
  open.answered = false
  return mine ? '' : words
}

function currentMode() {
  return open?.mode || row?.mode || open?.status.mode || 'default'
}

function renderTriggers() {
  if (!open) return
  const mode = currentMode(), btnMode = $('#btn-mode'), btnModel = $('#btn-model')
  if (btnMode && !isChooserOpen()) {
    const isAuto = mode === 'auto'
    const disabled = !modes.some(([m]) => m === mode)
    const key = `${mode}|${disabled}`
    if (btnMode.dataset.key !== key) {
      btnMode.dataset.key = key
      btnMode.dataset.mode = mode
      btnMode.dataset.auto = String(isAuto)
      btnMode.disabled = disabled
      btnMode.replaceChildren(...[isAuto && el('span', { class: 'mode-dot', 'aria-hidden': 'true' }), el('span', { text: modeLabel(mode) }), icon('down', 'ic-xs')].filter(Boolean))
      btnMode.setAttribute('aria-label', `Permission mode: ${modeLabel(mode)}`)
    }
  }
  const nowModel = currentModelName()
  if (btnModel && !isChooserOpen()) {
    if (btnModel.dataset.key !== nowModel) {
      btnModel.dataset.key = nowModel
      btnModel.hidden = !nowModel
      if (nowModel) {
        const short = shortModelName(nowModel)
        btnModel.dataset.model = nowModel
        btnModel.replaceChildren(el('span', { class: 'cut', text: short }), icon('down', 'ic-xs'))
        btnModel.setAttribute('aria-label', `Model: ${short}`)
      }
    }
  }
}

function openAttachSheet(pickPhoto, pickAny) {
  const field = $('#text')
  const shouldRestore = mouse.matches || wasKeyboardOpenFor(field)
  const sel = field ? { s: field.selectionStart, e: field.selectionEnd } : null
  let picking = false
  const restore = () => {
    if (picking || !shouldRestore || !field || !field.isConnected) return
    field.focus({ preventScroll: true })
    if (sel) try { field.setSelectionRange(sel.s, sel.e) } catch {}
  }
  sheet('Add to message', el('div', { class: 'sheet-list' },
    el('button', { type: 'button', class: 'sheet-option', onclick: () => { picking = true; closeSheet(); pickPhoto.click() } },
      el('span', { class: 'sheet-option-text' }, el('span', { text: 'Photo or screenshot' }), el('span', { class: 'sheet-option-desc', text: 'Up to 8 pictures per message' })),
      icon('image', 'ic-sm')),
    el('button', { type: 'button', class: 'sheet-option', onclick: () => { picking = true; closeSheet(); pickAny.click() } },
      el('span', { class: 'sheet-option-text' }, el('span', { text: 'File from this device' }), el('span', { class: 'sheet-option-desc', text: 'Text files up to 100 KB or images' })),
      icon('file', 'ic-sm'))))
  onSheetClose(restore)
}

function dock() {
  const field = $('#text'), q = open.asks
  const asks = q === undefined && open.status.state === 'needs_input' && open.status.waiting !== 'limit'
  if (q) {
    const existing = $('#chat-ask')
    if (existing?.dataset.qid === q.id) return
    if (field && document.activeElement === field && Date.now() - typed < pause) {
      if (open.hinted !== q.id) hint = briefly('kode has a question. It comes up once you stop typing.')
      open.hinted = q.id
      setTimeout(() => { if (open) dock() }, pause)
      return
    }
    const t = open
    const view = question(open.id, q, (why) => {
      if (t.asks === q) t.asks = null
      syncQuestion(t.id, null)
      t.over = true
      t.answered = !why
      if (why) answeredElsewhere(why)
      if (t === open) { dock(); tail(t) }
    })
    view.id = 'chat-ask'
    view.dataset.qid = q.id
    keep()
    typed = 0
    t.answered = false
    const end = atEnd()
    hint?.remove()
    closePopovers(false)
    existing?.remove()
    $('#talk').classList.add('has-ask')
    $('#talk').insertBefore(view, $('#tail'))
    $('#dock').hidden = false
    $('#dock').classList.add('ask-jump')
    $('#dock').replaceChildren(jump(true))
    view.arrived()
    if (end) scrollToEnd()
    $('#new')?.toggleAttribute('hidden', askInView())
    return
  }
  // No active question: remove inline approval and show dock
  $('#chat-ask')?.remove()
  $('#talk').classList.remove('has-ask')
  $('#dock').classList.remove('ask-jump')
  $('#dock').hidden = false

  const only = open.gone ? 'This session is not on the computer any more.' : row?.only || open.status.only || asks && 'It waits for an answer in the terminal.'
  if (only) {
    if ($('.only')?.textContent !== only) $('#dock').replaceChildren(el('div', { class: 'composer-dock-inner' }, el('p', { class: 'only sub', text: only })), jump())
    return
  }
  if (field) {
    const left = unanswered()
    if (left) write([field.value, left].filter(Boolean).join('\n\n'))
    renderTriggers()
    return face()
  }
  const word = unanswered()
  const textEl = el('textarea', { class: 'composer-input', id: 'text', rows: 1, 'aria-label': 'Message to kode', enterkeyhint: 'enter' })
  const pickPhoto = el('input', { type: 'file', id: 'photo', accept: 'image/*', multiple: true, hidden: true })
  const pickAny = el('input', { type: 'file', id: 'file', multiple: true, hidden: true })
  const btnMode = el('button', {
    type: 'button',
    class: 'chooser-trigger',
    id: 'btn-mode',
    'aria-expanded': 'false',
    'aria-haspopup': 'listbox',
    title: 'Permission mode (Shift+Tab)',
    onclick: () => openMode(),
  })
  const btnModel = el('button', {
    type: 'button',
    class: 'chooser-trigger',
    id: 'btn-model',
    'aria-expanded': 'false',
    'aria-haspopup': 'listbox',
    title: 'Choose model (Alt+M)',
    onclick: () => openModel(),
  })
  const sendCap = el('span', { class: 'send-cap', id: 'send-cap' })
  const goBtn = el('button', { class: 'send-btn go', id: 'go' }, sendCap)
  const attachBtn = el('button', { type: 'button', class: 'icon-btn', id: 'attach', 'aria-label': 'Add a photo or a file', onclick: () => openAttachSheet(pickPhoto, pickAny) }, icon('plus'))

  $('#dock').replaceChildren(
    jump(),
    el('div', { class: 'composer-dock-inner' },
      el('p', { class: 'err', role: 'alert', id: 'wrong' }),
      el('p', { class: 'composer-notice', id: 'composer-notice', role: 'status', 'aria-live': 'polite' }),
      ...commandMenu(),
      el('form', { class: 'composer-box field', onsubmit: submit },
        el('div', { class: 'composer-files', id: 'files' }),
        textEl,
        el('p', { class: 'drop-hint', 'aria-hidden': 'true', text: 'Drop pictures to attach' }),
        el('div', { class: 'composer-bar' },
          el('div', { class: 'composer-left' }, attachBtn, pickPhoto, pickAny, btnMode, btnModel),
          goBtn))))

  renderTriggers()
  const draft = localStorage.getItem('draft:' + open.id) || '', sending = localStorage.getItem('sending:' + open.id)
  if (sending && !open.mine.length) open.failed ||= { files: [], ...JSON.parse(sending) }
  textEl.value = [open.mine.some(m => !m.sent && m.say === draft) ? '' : draft, word].filter(Boolean).join('\n\n')
  if (open.failed && textEl.value.startsWith(open.failed.say)) tellUnsent(open.failed)
  const grow = () => {
    face()
    if (CSS.supports('field-sizing', 'content')) return
    const at = box().scrollTop
    textEl.style.height = 'auto'
    textEl.style.height = textEl.scrollHeight + 'px'
    box().scrollTop = at
  }
  textEl.oninput = e => { if (e.isTrusted) typed = Date.now(); keep(); grow(); suggest(open, textEl) }
  const enter = sends(() => submit())
  textEl.onkeydown = e => {
    if (e.shiftKey && e.key === 'Tab' && !e.isComposing) { e.preventDefault(); openMode(); return }
    if (!menuKey(e)) enter(e)
  }
  textEl.onpaste = e => { if (e.clipboardData.files.length) { e.preventDefault(); add(e.clipboardData.files) } }
  pickPhoto.onchange = () => { add(pickPhoto.files); pickPhoto.value = '' }
  pickAny.onchange = () => { add(pickAny.files); pickAny.value = '' }
  files()
  grow()
  if (mouse.matches && !$('#sheet').open) textEl.focus({ preventScroll: true })
}

function openMode() {
  if (!open) return
  openModeChooser({
    currentMode: currentMode(),
    isWorking: goesOn(),
    onPick: mode => setMode(open, mode),
    onSync: () => { if (open) renderTriggers() },
  })
}

function openModel() {
  if (!open) return
  const t = open
  const showPicker = models => {
    if (t !== open) return
    openModelChooser({
      currentModel: currentModelName(),
      models,
      isWorking: goesOn(),
      onPick: model => setModel(t, model),
      onSync: () => { if (open) renderTriggers() },
    })
  }
  if (t.models.length) {
    showPicker(t.models)
    return
  }
  offersOf(t, ({ models }) => {
    t.models = models || []
    showPicker(t.models)
  }, problem => {
    if (t !== open) return
    const cur = currentModelName()
    if (cur) showPicker([cur])
    showNotice(problem?.message || 'Could not load models.')
  })
}

const pause = 1500
let typed = 0
let hint = null

async function setMode(t, mode) {
  const changed = currentMode() !== mode
  t.mode = mode
  if (t === open) renderTriggers()
  if (changed) {
    const msg = mode === 'auto' && t.asks
      ? 'Auto counts from the next step. This question still waits for you.'
      : goesOn() ? `Mode set to ${modeLabel(mode)} · takes effect from the next step.` : `Mode set to ${modeLabel(mode)}.`
    showNotice(msg)
    announce(msg)
  }
  if (t.id.startsWith('saved-')) return
  try {
    await ask('mode', { session: t.id, text: mode })
  } catch (problem) {
    t.mode = null
    if (t === open) { cannot(problem); dock() }
  }
}

async function setModel(t, model) {
  const prev = currentModelName()
  t.model = model
  rememberModel(prev, model)
  if (t === open) renderTriggers()
  if (t.id.startsWith('saved-')) return
  try {
    await ask('model', { session: t.id, text: model })
    if (t === open && prev !== model) {
      const msg = works()
        ? `Switched to ${shortModelName(model)} · used from the next step; reads this chat once (one-time cost).`
        : `Switched to ${shortModelName(model)} · used for your next message; reads this chat once (one-time cost).`
      showNotice(msg)
      announce(msg)
    }
  } catch (problem) {
    if (t === open) cannot(problem)
  }
  t.model = null
  if (t === open) renderTriggers()
}

let stuck = true
new ResizeObserver(() => { if (stuck && !$('#chat-ask')) box().scrollTop = box().scrollHeight }).observe(box())

const jump = (forAsk = false) => {
  const e = el('button', {
    type: 'button',
    class: forAsk ? 'new ask-jump-btn' : 'new',
    id: 'new',
    text: forAsk ? 'kode has a question — Jump to review' : 'New below',
    hidden: forAsk ? askInView() : true,
    onclick: () => {
      if (forAsk) {
        const askEl = $('#chat-ask')
        if (askEl) {
          askEl.scrollIntoView({ block: askEl.scrollHeight > box().clientHeight - 40 ? 'start' : 'end', behavior: calm.matches ? 'auto' : 'smooth' })
          askEl.arrived?.()
        }
        return
      }
      box().scrollTo({ top: box().scrollHeight, behavior: calm.matches ? 'auto' : 'smooth' })
      if (mouse.matches) $('#text')?.focus({ preventScroll: true })
    },
  })
  box().onscroll = () => {
    stuck = atEnd()
    if (open?.asks) e.hidden = askInView()
    else if (stuck) e.hidden = true
    if (box().scrollTop < 300) more()
  }
  return e
}

let broke = ''
const cannot = problem => {
  broke = problem.code === 'lost' ? problem.message : ''
  wrong(problem.message)
}
const wrong = s => { const e = $('#wrong'); if (e && e.textContent !== s) e.textContent = s }

async function add(list, opts) {
  const t = open
  if (!t) return
  try {
    t.files.push(...await attached([...list], t.files, opts))
    wrong('')
  } catch (problem) {
    wrong(problem.message)
  }
  if (t === open) { files(); face() }
}

function files() {
  renderFileChips($('#files'), open.files, i => { open.files.splice(i, 1); files(); face() })
}

let sentAt = 0

function submit(e) {
  e?.preventDefault()
  if (!hasMessage()) {
    if (e?.submitter && goesOn() && Date.now() - sentAt > settle) stop()
    return
  }
  const say = $('#text').value.trim(), all = open.files
  if (say === '/model') {
    write('')
    openModel()
    return
  }
  open.files = []
  sentAt = Date.now()
  wrong('')
  send(say, all)
  write('')
  files()
}

async function stop() {
  const t = open
  try {
    await ask('stop', { session: t.id })
  } catch (problem) {
    if (t === open) cannot(problem)
  }
}

function send(say, all = []) {
  const t = open, bodyText = withFiles(say, all), again = t.failed?.text === bodyText ? t.failed : null
  const m = { text: bodyText, say, files: all, key: again?.key || newKey(), at: again ? again.at : t.entries.length, sent: 0, off: !navigator.onLine && again?.off !== false }
  t.failed = null
  localStorage.setItem('sending:' + t.id, JSON.stringify({ text: bodyText, say, key: m.key, at: m.at, off: m.off }))
  t.mine.push(m)
  t.line = (t.line || Promise.resolve()).then(() => post(t, m))
  tail(t)
  box().scrollTop = box().scrollHeight
}

function tellUnsent(m) {
  const why = cut(), when = !why ? '' : navigator.onLine ? ' when it does' : ' when there is one'
  m.says = m.why || `${m.off ? 'Not sent' : 'This may not have arrived'}${why && ', as ' + why}. It stays here: tap Send${when}${m.off ? '' : ', and it counts once'}.`
  wrong(m.says)
}

async function post(t, m) {
  const images = m.files.filter(f => f.data).map(f => f.data), draft = 'draft:' + t.id
  m.before = t === open ? queued(m.text) : 0
  try {
    const go = agreed => ask('send', { session: t.id, key: m.key, text: m.text, mode: t.mode || '', model: t.model || '', images, agreed }, { time: images.length ? 170000 : 40000, large: images.length > 0 })
    const { session } = await go('').catch(async problem => {
      if (problem.code === 'confirm' && await agree(problem.more)) return go(problem.more.title)
      throw problem
    })
    m.sent = Date.now()
    localStorage.removeItem('sending:' + t.id)
    if (/^[/!]/.test(m.text)) t.mine = t.mine.filter(one => one !== m)
    if (localStorage.getItem(draft) === m.say) localStorage.removeItem(draft)
    if (session && session !== t.id) {
      talkOf(session).mine.push({ ...m, at: 0 })
      if (t === open) location.hash = 'chat/' + encodeURIComponent(session)
    }
  } catch (problem) {
    if (problem.code === 'lost' && !m.off && t === open) await heardAnew()
    if (!t.mine.includes(m)) return localStorage.removeItem('sending:' + t.id)
    t.mine = t.mine.filter(one => one !== m)
    if (t === open && queued(m.text) > m.before) {
      localStorage.removeItem('sending:' + t.id)
      return tail(t)
    }
    t.failed = m
    m.why = problem.code === 'lost' ? '' : problem.message
    t.files = m.files.concat(t.files)
    if (t === open && $('#text')) {
      write([m.say, $('#text').value].filter(Boolean).join('\n\n'))
      files()
      tellUnsent(m)
    } else localStorage.setItem(draft, m.say)
  }
  if (t === open) tail(t)
}

export function openMore() {
  if (!open || !row) return
  const id = open.id, title = row.title
  const does = (path, moreArgs) => async () => {
    try {
      await ask(path, { session: id, ...moreArgs })
      d.close()
    } catch (problem) {
      bad.textContent = problem.message
    }
  }
  const bad = el('p', { class: 'err', role: 'alert' })
  const rename = () => {
    const name = el('input', { class: 'line', value: title, maxlength: 80, enterkeyhint: 'done' })
    const to = sheet('Rename', el('form', { onsubmit: async e => {
      e.preventDefault()
      try {
        await ask('rename', { session: id, text: name.value })
        to.close()
      } catch (problem) {
        bad.textContent = problem.message
      }
    } }, el('label', { class: 'door-field-group' }, el('span', { class: 'door-label', text: 'Name' }), name), bad, el('button', { type: 'submit', class: 'btn btn-primary', text: 'Rename' })))
    name.select()
  }
  const end = async () => {
    await ask('end', { session: id })
    d.close()
    briefly('Ended. A message starts it again.')
  }
  const changes = () => showChanges(id).catch(problem => { bad.textContent = problem.message })
  const saved = id.startsWith('saved-')
  const d = sheet(title,
    row.place && el('p', { class: 'sheet-sub', text: row.place }),
    el('div', { class: 'sheet-list' },
      el('button', { type: 'button', class: 'sheet-option', onclick: rename }, el('span', { text: 'Rename' }), icon('chevron', 'ic-sm')),
      el('button', { type: 'button', class: 'sheet-option', onclick: () => { d.close(); location.hash = 'recap/' + encodeURIComponent(id) } }, el('span', { text: 'Overnight recap' }), icon('chevron', 'ic-sm')),
      el('button', { type: 'button', class: 'sheet-option', onclick: changes }, el('span', { text: 'Show what changed' }), icon('chevron', 'ic-sm')),
      !saved && el('button', { type: 'button', class: 'sheet-option', onclick: does('send', { key: newKey(), text: '/compact' }) }, el('span', { text: 'Compact the conversation' }), icon('chevron', 'ic-sm')),
      goesOn() && el('button', { type: 'button', class: 'sheet-option', onclick: does('stop') }, el('span', { text: 'Stop what it does' }), icon('stop', 'ic-sm')),
      !saved && el('button', {
        type: 'button',
        class: 'sheet-option danger',
        onclick: () => goesOn()
          ? sure('End this session?', 'kode still works on it. It stops at once, and the conversation stays.', 'End it', end)
          : end().catch(problem => { bad.textContent = problem.message }),
      }, el('span', { text: 'End this session' }))),
    bad)
}

export async function showChanges(id) {
  const { summary: sum, files: changedFiles } = await ask('changes?session=' + encodeURIComponent(id))
  sheet('What changed', el('p', { class: 'sheet-sub', text: sum }),
    changedFiles.map(f => el('details', { class: 'file-change', open: changedFiles.length < 4 },
      el('summary', {}, icon('chevron', 'ic-xs'), el('span', { class: 'cut', text: f.says })),
      f.diff && diff(f.diff))))
}

addEventListener('pagehide', keep)
addEventListener('storage', e => {
  const field = $('#text')
  if (!open || !field || e.key !== 'draft:' + open.id || field.value !== (e.oldValue || '')) return
  write(e.newValue || '')
})
addEventListener('keydown', e => {
  if ($('#sheet').open) return
  if (e.altKey && (e.key === 'm' || e.key === 'M') && open && !open.asks && !$('#dock').hidden) {
    e.preventDefault()
    openModel()
    return
  }
  if (e.key === 'Escape' && !composes(e) && open && !open.asks && works() && !hasMessage() && !isChooserOpen()) stop()
})
