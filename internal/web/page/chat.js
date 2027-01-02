// One conversation: what is in it, and the field below it.
import { $, agree, asksAgain, axolotl, briefly, calm, clock, copies, el, icon, mouse, named, sends, settle, sheet, sure, until, was } from './ui.js'
import { ask } from './api.js'
import { block, code, diff, markdown } from './blocks.js'
import { answeredElsewhere, answering, byThisPage, leftWords, question } from './ask.js'
import { attached, newKey, withFiles } from './send.js'
import { beside } from './team.js'
import { commandMenu, menuKey, offersOf, suggest } from './commands.js'

const shownAtOnce = 40 // groups; what is older comes when the user scrolls up to it
export const modes = [['default', 'Ask first (default)'], ['acceptEdits', 'Accept edits'], ['plan', 'Plan'], ['auto', 'Auto']]

// known are the conversations that were open since the page began, so that one comes back at once.
const known = new Map()
// mine are the messages from here that the conversation does not show yet, read those that it has
// just begun to show, and failed is the last one that could not be sent.
const empty = id => ({ id, entries: [], status: {}, place: '', files: [], mine: [], read: [], failed: null, from: null, dirty: 0 })
export const talkOf = id => {
  if (!known.has(id)) known.set(id, empty(id))
  return known.get(id)
}

let open = null // the conversation on the screen
let row = null // and its row in the list

// take puts what is new into a conversation. It is the same whether it was heard before or not.
export function take(event, place) {
  const t = talkOf(event.session)
  if (event.cut !== undefined && event.cut < t.entries.length) {
    t.entries.length = event.cut
    t.dirty = Math.min(t.dirty, event.cut)
    for (const m of t.mine) m.at = Math.min(m.at, event.cut)
  }
  for (const s of event.set || []) {
    const blocks = s.from ? (t.entries[s.i]?.blocks || []).slice(0, s.from).concat(s.blocks || []) : s.blocks || []
    t.entries[s.i] = { ...s, blocks }
    t.dirty = Math.min(t.dirty, s.i)
    if (s.kind === 'shown' && s.what.startsWith('/recap allow ') || s.what === 'changes') t.dirty = 0 // what offered it says now that it has run, or is applied
    if (s.kind === 'me' || s.kind === 'shown') arrived(t, { i: s.i, text: s.kind === 'me' ? s.text : s.what }, s.kind === 'me' && event.cut === undefined)
  }
  if (event.status) {
    t.status = event.status
    t.said = null
  }
  if (event.asks) {
    const gone = t.asks && t.asks.id !== event.asks.id && !answering.has(t.asks.id) && t.asks, mine = gone ? byThisPage(gone.id) : null
    if (gone && !mine && t === open) answeredElsewhere()
    if (t.asks && answering.has(t.asks.id)) t.answered = true
    t.asks = event.asks.id ? event.asks : null
    t.over = !t.asks && !mine
    mine?.then(yes => { // nothing that was written is lost, and nothing that has arrived comes back
      if (yes) leftWords(t.id, gone.id)
      else if (t === open) answeredElsewhere()
      t.over = !t.asks && !yes
      if (t === open) dock()
    })
    const runs = t.entries.findIndex(ongoing) // it waits for the answer, or goes on with it
    if (runs >= 0) t.dirty = Math.min(t.dirty, runs)
  }
  if (place) t.place = place
  if (t === open && !event.more) draw()
}

// arrived is called when the conversation shows a message of the user. It may have come from here,
// also when kode had no answer for the page. fresh says that it is a new one, and not one of before
// that is told again.
function arrived(t, s, fresh) {
  t.read = t.read.filter(r => Date.now() - r.at < 3000).concat({ text: s.text, at: Date.now() })
  let i = t.mine.findIndex(m => s.i >= m.at && m.text === s.text)
  // The conversation may have it in other words, such as /name for a skill, and no secret in it.
  if (i < 0 && fresh) i = t.mine.findIndex(m => m.sent && s.i >= m.at && !(t === open && row?.waiting || []).includes(m.text))
  if (i >= 0) t.mine.splice(i, 1)
  if (t.failed && s.i >= t.failed.at && t.failed.text === s.text) notLost(t)
}

// notLost takes a message out of the field that has arrived after all.
function notLost(t) {
  const was = t.failed
  t.failed = null
  localStorage.removeItem('sending:' + t.id)
  t.files = t.files.filter(f => !was.files.includes(f))
  // What was typed after it stays. Nothing may be left that asks to be sent once more. A new text may
  // begin with the same letters, so the message has to stand alone or on lines of its own.
  const rest = text => text === was.say ? '' : was.say && text.startsWith(was.say + '\n') ? text.slice(was.say.length).trim() : text
  const draft = rest(localStorage.getItem('draft:' + t.id) || '')
  if (draft) localStorage.setItem('draft:' + t.id, draft)
  else localStorage.removeItem('draft:' + t.id)
  if (t !== open || !$('#text')) return
  write(rest($('#text').value))
  files()
  wrong('')
}

// groups puts the steps between two texts together. One that was refused stands alone.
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
// tried names a step that did not work: it has done nothing that could be counted.
const tried = { Read: 'read', Edited: 'edit', Wrote: 'write', Deleted: 'delete', Moved: 'move', Ran: 'command', 'You ran': 'command', Searched: 'search', Agent: 'agent', Fetched: 'page', Used: 'skill' }
// doing names a step that still runs, in the words of the terminal.
const doing = { Read: 'Reading', Edited: 'Editing', Wrote: 'Writing', Deleted: 'Deleting', Moved: 'Moving', Ran: 'Running', 'You ran': 'Running', Searched: 'Searching', Listed: 'Listing', Agent: 'Agent at work:', Fetched: 'Fetching', Waited: 'Waiting for', Stopped: 'Stopping', Typed: 'Typing', Planned: 'Planning', Asked: 'Asking you', Used: 'Using' }
// atWork says what such a step does, or did when the page last heard of it.
const atWork = s => away ? onIt(s).replace(/^(?=[A-Z][a-z]+ing\b)./, c => 'Was ' + c.toLowerCase()).replace(/^Agent at/, 'Agent was at') : onIt(s)
// ongoing is a step that is not over: it runs, or kode checks whether it may.
const ongoing = s => s.state === 'runs' || s.state === 'checked'
// wanted names one that waits for the yes of the user.
const wanted = { Read: 'read', Edited: 'edit', Wrote: 'write', Deleted: 'delete', Moved: 'move', Ran: 'run', Fetched: 'open', Typed: 'type into' }
const onIt = s => s.state === 'checked' ? s.what : open.asks?.options && wanted[s.what] ? `Wants to ${wanted[s.what]}` : doing[s.what] || s.what
const bare = s => (s.how || '').replace(/ {2}[+]\d+( -\d+)?$/, '') // without what an edit counts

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
  const files = new Set(['Read', 'Edited', 'Wrote']) // one that is read twice is one file
  // What the lead of a team does has a name that says it all.
  const words = [...by].map(([what, on]) => what === 'Wrote to' ? `wrote to ${[...new Set(on.map(how => how.split(':')[0]))].join(' and ')}` : what && !counted[what] ? what[0].toLowerCase() + what.slice(1) : what ? counted[what](files.has(what) ? new Set(on).size : on.length) : `${on.length} other ${on.length === 1 ? 'step' : 'steps'}`)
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
  const e = el('details', { class: 'steps' }, el('summary', {}, icon('next'), words), items)
  e.update = now => {
    words.textContent = summary(now)
    if (e.open) items.replaceChildren(...now.map(step))
    e.list = now
  }
  e.addEventListener('toggle', () => { if (e.open) items.replaceChildren(...e.list.map(step)) })
  e.update(list)
  return e
}

function text(entry) {
  const inside = el('div', { class: 'it' }), e = el('div', { class: 'said-all' }, inside, copies('Copy the answer', () => markdown(e.made)))
  e.update = now => {
    now.blocks.forEach((b, i) => {
      if (e.made?.[i] === b) return
      const made = b.k === 'code' ? el('div', { class: 'snippet' }, block(b), copies('Copy the code', () => code(b))) : block(b)
      if (inside.children[i]) inside.children[i].replaceWith(made)
      else inside.append(made)
    })
    while (inside.children.length > now.blocks.length) inside.lastElementChild.remove()
    e.made = now.blocks
  }
  e.update(entry)
  return e
}

// me is a message of the user. A text that came as a file stands behind its name, and of a long
// message only the beginning is open.
function me(e) {
  const files = []
  const text = (e.text || '').replace(/(?:^|\n\n)([^\n]{0,200}\.\w{1,10}|[^\s:]{1,200}):\n(`{3,})\n([\s\S]*?)\n\2(?=\n\n|$)/g, (all, name, fence, inside) => {
    files.push(el('details', { class: 'file-change' }, el('summary', {}, icon('next'), el('span', { class: 'cut', text: name })), el('pre', { class: 'box', text: inside })))
    return ''
  })
  const said = el('div', { text }), long = text.length > 1500 || text.split('\n').length > 18
  const all = long && el('button', { class: 'link', text: 'Show all of it', onclick: () => { said.classList.toggle('long'); all.textContent = said.classList.contains('long') ? 'Show all of it' : 'Show less' } })
  if (long) said.className = 'long'
  return el('div', { class: 'me' }, text && said, all, files, e.images && el('span', { class: 'foot', text: e.images === 1 ? '1 picture' : `${e.images} pictures` }))
}

// recapOpens tells the page of /recap from what /recap allow answers, which has what a command has
// printed in it.
const recapOpens = /^(since you wrote "|the whole session, )/

// recap is that page for a small screen: its parts have headings, and where it says what to type for
// something that the page can do there is a button.
function recap(text, entry) {
  // What was to be applied then may have been since, and nobody should do it once more.
  const since = open.entries.slice(open.entries.indexOf(entry) + 1).findLast(e => e.what === 'changes' && e.text.startsWith('its changes '))
  const [head, ...rows] = text.split('\n'), out = [el('p', { class: 'foot', text: upper(head) })]
  const does = (name, act) => out.push(el('button', { class: 'link', text: name, onclick: act }))
  let part = ''
  for (const row of rows) {
    const line = row.trim(), n = /^ {2}(\d+)\. /.exec(row)?.[1], says = line.replace(/^\d+\. /, n ? '' : '$&').replace(/ · \/goal resume [^·]*$/, '')
    if (!line || line.startsWith('/recap allow ')) continue
    if (since && row.startsWith(' ') && part === 'where its changes are') {
      out.push(el('p', { text: upper(since.text) }))
      part = ''
      continue
    }
    if (!part && row.startsWith(' ')) continue
    if (line.startsWith('/recap all ')) does('Show the whole session', () => sendOnce('/recap all'))
    else if (!row.startsWith(' ')) out.push(el('h2', { text: upper(part = line) }))
    else out.push(el('p', { text: part !== 'refused' && /^[a-z]+[ ,]/.test(says) ? upper(says) : says }))
    if (n) out.push(letsRun(n))
    if (/ · \/goal resume [^·]*$/.test(line)) does('Go on with the goal', () => sendOnce('/goal resume'))
    if (row.startsWith(' ') && /^(where )?its changes/.test(part)) does('Show what changed', openChanges)
  }
  return el('div', { class: 'box recap' }, out)
}

const upper = text => text[0].toUpperCase() + text.slice(1)
const openChanges = () => showChanges(open.id).catch(problem => wrong(problem.message))

// letting is what the button of letsRun sends, which nobody has typed.
const letting = /^\/recap allow \d+$/

// letsRun is the button for the refused command with number n, and a word in its place once it has run,
// or cannot any more as it was: kode has said why.
const letsRun = n => {
  const came = open.entries.filter(e => e.kind === 'shown' && e.what === '/recap allow ' + n).map(e => e.text)
  if (came.some(text => text.startsWith('it ran once'))) return el('span', { class: 'foot', text: 'You have let it run.' })
  if (came.some(text => / has changed since: tell kode to do it again| as it was then: tell kode to do it again/.test(text))) return el('span', { class: 'foot', text: 'It cannot run as it was any more.' })
  return el('button', { class: 'link', text: 'Let it run after all', 'aria-label': `Let it run after all, number ${n}`, onclick: () => sendOnce('/recap allow ' + n) })
}

// sendOnce gives a command for a button. A second tap before anything has come of the first brings no
// second one. By /recap allow nothing runs yet, kode asks first. Without the field nothing can be sent.
let once = { say: '', at: 0 }
function sendOnce(say) {
  if (!$('#text') || once.say === say && Date.now() - once.at < 3000 || row?.waiting?.includes(say)) return
  once = { say, at: Date.now() }
  send(say)
}

// deeds say what a no was about, in the words of a yes.
const deeds = { Edited: 'the edit of ', Wrote: 'the new text of ', Deleted: 'deleting ', Moved: 'moving ', Read: 'reading ', Fetched: 'opening ', Typed: 'typing into ' }

function make(kind, entries) {
  const e = entries[0]
  if (kind === 'step') return steps(entries)
  if (kind === 'refused') return el('p', { class: 'said no' }, icon('no'), el('span', {}, e.state === 'declined' ? 'You said no to ' + (deeds[e.what] || '') : 'Not allowed: ', el('code', { text: bare(e) || e.what }), e.text && el('span', { class: 'foot', text: e.text })))
  if (kind === 'text') return text(e)
  if (kind === 'me') return me(e)
  if (kind === 'shown') return el('div', { class: 'shown' }, el('p', { class: 'foot', text: e.what }), e.state === 'markdown' ? el('div', { class: 'it' }, e.blocks.map(block)) : /^\/recap(\s|$)/.test(e.what) && recapOpens.test(e.text) ? recap(e.text, e) : el('pre', { class: 'box', tabindex: 0, text: e.text }))
  if (kind === 'fail') return el('div', { class: 'alert round' }, el('b', { text: 'Stopped' }), el('span', { text: e.text }), el('span', { text: 'Nothing is lost: what was done is saved.' }), el('button', { class: 'link', text: 'Try again', onclick: () => send('Go on.') }))
  if (e.what === 'allow') return el('p', { class: 'after' }, letsRun(/\d+$/.exec(e.text)?.[0]))
  const end = goalEnds.exec(e.text)
  if (e.what === 'changes' && !e.text.startsWith('its changes ')) return el('div', { class: 'noted' }, el('p', { class: 'said' }, el('span', { text: e.text })), el('button', { class: 'quiet', text: 'Show what changed', onclick: openChanges }))
  return end ? goalEnd(e.state, ...end.slice(1)) : el('p', { class: e.state === 'no' ? 'said no' : 'said' }, e.state && icon(e.state), el('span', { text: e.text }))
}

// goalEnds takes the line apart with which a goal ends: how, why, what it took, what /goal resume does,
// and where its changes are, with the command that shows them in a terminal.
const goalEnds = /^goal (reached|stopped|not reached)((?:[,:] [^\n]*?)?) · (\d+ turns?[^\n]*?)(?: · \/goal resume ([^\n]*))?(?:\nits changes are ([^]*?)(?: · \/diff (?:session )?shows [^·]*)?)?$/

// goalEnd is that for somebody who wants to know first whether it is reached. What the page can do is
// a button, and what it took stands small below the rest.
function goalEnd(state, how, why, took, resume, changes) {
  const is = why.startsWith(',') ? how + why : how === 'stopped' ? 'stopped, not reached' : how
  return el('div', { class: 'goal-end' }, el('p', { class: how === 'not reached' ? 'said no' : 'said' }, icon(state || 'stop'), el('b', { text: 'Goal ' + is })),
    why.startsWith(':') && el('p', { text: upper(why.slice(2)) }),
    changes && el('p', { text: upper(changes.replace(/^in ([^\n]*?), not committed: /, 'changed in $1, not committed: ')) }),
    resume?.startsWith('gives it ') && el('p', { class: 'resume', text: 'Going on ' + resume }),
    el('p', { class: 'foot num', text: took }),
    changes && el('button', { class: 'quiet', text: 'Show what changed', onclick: openChanges }),
    resume && el('button', { class: 'quiet resume', text: 'Go on with the goal', onclick: () => sendOnce('/goal resume') }))
}

// mayGoOn leaves the button that goes on with a goal at the last one, as long as none is at work.
function mayGoOn() {
  const all = document.querySelectorAll('#talk .goal-end')
  all.forEach((e, i) => e.querySelectorAll('.resume').forEach(r => { r.hidden = i < all.length - 1 || !!open.status.goal || !!row?.only || !!open.status.only }))
}

const box = () => $('#scroll')
// holdsText is that the user has text of the conversation selected, which must not run away from them.
const holdsText = () => { const s = getSelection(); return !s.isCollapsed && $('#talk').contains(s.anchorNode) }
const atEnd = () => box().scrollHeight - box().scrollTop - box().clientHeight < 80

// draw brings the screen up to the conversation. Only what has changed is made anew.
function draw(first) {
  const t = open, talk = $('#talk'), stay = !first && (!atEnd() || holdsText())
  let all = groups(t.entries)
  // Who reads at the end of a long night has only the end of it on the screen, or the page gets slow.
  if (!all.length) t.from = null
  else if (t.from === null || t.from > all.length || !stay && all.length - t.from > 3 * shownAtOnce) t.from = Math.max(0, all.length - shownAtOnce)
  const earlier = t.from
  all = all.slice(t.from)
  if (first) talk.replaceChildren()
  const drawn = [...talk.children].filter(c => c.at !== undefined), kids = drawn.filter(c => c.at >= (all[0]?.at ?? 0))
  drawn.slice(0, drawn.length - kids.length).forEach(k => k.remove())
  all.forEach((g, i) => {
    const now = t.entries.slice(g.at, g.at + g.n), kid = kids[i]
    if (kid && kid.at === g.at && kid.kind === g.kind) {
      if (g.at + g.n <= t.dirty && kid.n === g.n) return
      if (kid.update) {
        if (g.kind === 'step') kid.update(now)
        else kid.update(now[0])
      } else kid.replaceWith(put(make(g.kind, now), g))
      kid.n = g.n
      return
    }
    const made = put(make(g.kind, now), g)
    if (kid) kid.replaceWith(made)
    else talk.insertBefore(made, $('#tail'))
  })
  kids.slice(all.length).forEach(k => k.remove())
  markAnswers()
  t.dirty = t.entries.length
  dock()
  beside(open.status, open.id)
  $('#earlier')?.remove()
  if (earlier) talk.prepend(el('button', { class: 'link', id: 'earlier', text: 'Show what came before', onclick: more }))
  mayGoOn()
  tail(t)
  face()
  readAloud(t, first)
  if (!stay) box().scrollTop = box().scrollHeight
  $('#new')?.toggleAttribute('hidden', !stay || atEnd())
}

// readAloud gives a screen reader what is new, each thing once and when it is whole: the conversation
// itself changes with every word and every second.
function readAloud(t, first) {
  const all = t.entries.length, whole = Math.max(0, all - (t.status.inTurn ? 1 : 0)), from = t.aloud
  t.aloud = from <= all ? Math.max(from, whole) : whole // a turn begins before its message is there
  if (first || !from || from >= whole) return // what was there as it opened is not new
  const news = [...$('#talk').children].filter(c => c.at >= from && c.at < whole && /^(text|note|shown|fail)$/.test(c.kind)).map(c => c.innerText.trim())
  if (news.length) $('#aloud').textContent = news.join('\n').slice(0, 4000)
}

// markAnswers tells the answers, which can be copied, from what kode writes between two steps.
function markAnswers() {
  const shown = [...$('#talk').children].filter(c => c.at !== undefined)
  shown.forEach((c, i) => c.classList.toggle('answer', c.kind === 'text' && shown[i + 1]?.kind !== 'step' && (!!shown[i + 1] || !open.status.inTurn)))
}

function put(e, g) {
  Object.assign(e, { at: g.at, kind: g.kind, n: g.n })
  return e
}

// more shows what came before, and leaves the view where it is.
function more() {
  const button = $('#earlier')
  if (!button || !open) return
  const before = box().scrollHeight - box().scrollTop, until = open.from
  open.from = Math.max(0, until - shownAtOnce)
  button.after(...groups(open.entries).slice(open.from, until).map(g => put(make(g.kind, open.entries.slice(g.at, g.at + g.n)), g)))
  if (!open.from) button.remove()
  markAnswers()
  box().scrollTop = box().scrollHeight - before
}

// tail is what stands behind the conversation: messages that are not read yet, and that it works.
function tail(t) {
  let e = $('#tail')
  if (!e) {
    e = el('div', { id: 'tail', class: 'tail' })
    $('#talk').append(e)
  }
  t.mine = t.mine.filter(m => !stale(m))
  // The list is a moment behind the conversation, which may show one of them already.
  const seen = t.read.filter(r => Date.now() - r.at < 3000).map(r => r.text)
  const listed = (row?.waiting || []).filter(text => {
    const i = seen.indexOf(text)
    return i < 0 || !seen.splice(i, 1)
  })
  const waiting = listed.map(text => ({ text, sent: true }))
  for (const m of t.mine) {
    const i = listed.indexOf(m.text)
    if (i >= 0) listed.splice(i, 1)
    else waiting.push({ text: m.text, sent: !!m.sent })
  }
  const works = t.status.inTurn && t.status.state !== 'needs_input' || waiting.some(m => m.sent) && !t.status.inTurn
  // A goal goes on between two turns as well, when kode looks whether it is reached or waits.
  const goal = t.status.goal, rests = goal && !works && !t.status.inTurn
  // Its provider refuses: it asks again at once, or the turn has broken off, for the reason that stands
  // in the conversation, and goes on by itself later.
  const later = /^(goes on|looks again) at \d+:\d+/.exec(t.status.summary || '')?.[0], pause = t.status.waiting === 'provider' || !t.status.inTurn && t.status.state === 'working' && later
  const again = t.status.waiting === 'provider' && asksAgain(t.status.summary)
  const beside = !works && !goal && !pause && t.status.state === 'working' // the lead is done, and hears from the others
  const doing = beside ? `${t.status.team ? 'the team' : 'what it has started'} ${away ? 'was' : 'is'} at work` : again ? `${again}. kode ${away ? was('asks again') : 'asks again'} by itself` : pause ? away && later ? was(later) : later || t.status.summary : works ? away ? t.status.state === 'queued' ? 'Waited for its turn' : 'Was working' : t.status.state === 'queued' ? 'Waits for its turn' : 'Working' : rests && (away ? 'Was working' : goal.now)
  // Why a turn ended early or a goal was given up, or what a team waits for, stands in the conversation.
  const said = t.entries.some(e => e.kind === 'note' && e.state === 'no' && e.text.startsWith(t.status.summary))
  const limit = t.status.waiting === 'limit' && !t.status.summary.startsWith('goal ') && !said
  const out = away && cut(), key = JSON.stringify([waiting, works, t.status.state, t.status.waiting, goal, doing, out])
  if (e.key === key) return
  e.key = key
  const end = atEnd() && !holdsText() // a second message that waits stood below the question, out of sight
  e.replaceChildren(...waiting.flatMap(m => [me({ ...m, text: letting.test(m.text) ? 'Let the refused command run after all' : m.text }), el('p', { class: 'foot wait', text: !m.sent ? out ? 'Not there yet, as ' + out : 'Sending' : !t.status.inTurn ? 'Sent' : letting.test(m.text) ? 'kode asks you about it after this turn' : /^\/[\w-]+(\s|$)/.test(m.text) ? 'Read after this turn' : 'Read after this step' })]),
    ...limit ? [el('p', { class: 'said' }, el('span', { text: t.status.summary }))] : [], ...works || goal || pause || beside ? [el('p', { class: 'busy' }, doing && axolotl(), el('span', {},
      doing && doing[0].toUpperCase() + doing.slice(1), works && !pause && el('span', { class: 'num', id: 'clock' }), again && !away && el('span', { id: 'again' }), later && !t.status.inTurn && !away && [' ', el('button', { class: 'link', text: 'Go on now', onclick: () => send('Go on.') })],
      goal && el('span', { class: 'foot cut', text: `Goal, ${goal.turn}: ${goal.goal}` })))] : [])
  tick()
  if (end) box().scrollTop = box().scrollHeight
}

// unheard is called when the computer does not answer any more, and when it does again.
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
    if (runs >= 0) draw()
  }
  tail(open)
  if (open.failed?.says && open.failed.says === $('#wrong')?.textContent) tellUnsent(open.failed)
}

// stale is a message that was sent so long ago that the conversation would have it by now, if it
// ever gets it. Until then it stays: between the list, where it waits, and the conversation there can
// be a while, in which hooks run or the memory is asked.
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

// show opens a conversation, or null for none.
export function show(id) {
  if (open) keep()
  open = id ? talkOf(id) : null
  $('#aloud').textContent = '' // that was said of another one
  if (!open) {
    $('#talk').replaceChildren()
    $('#dock').replaceChildren()
    $('#title').textContent = $('#where').textContent = ''
    $('#beside').hidden = true
    return
  }
  open.from = null
  open.dirty = 0
  $('#dock').replaceChildren()
  draw(true)
}

let missing = 0
let waiters = [] // for the next list

// heardAnew comes back once the page has heard how things stand now, or after a while without that.
let listenAnew = () => {}
export const onLost = f => { listenAnew = f }
const heardAnew = () => new Promise(done => {
  waiters.push(() => setTimeout(done, 300)) // the conversation comes right behind the list
  setTimeout(done, 4000)
  listenAnew()
})

// queued is how often text waits over there to be read.
const queued = text => (row?.waiting || []).filter(one => one === text).length

// told is called with the row of the open conversation each time that the list has changed, with
// null when it is not in the list, and undefined as long as there is none.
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
  if (r === null && !open.entries.length) missing = setTimeout(() => { open.gone = true; dock() }, 3000) // a new one is there by then
  if (row && open.gone) {
    open.gone = false
    dock()
  }
  if (before?.only !== row?.only || before?.mode !== row?.mode) dock()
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

// write puts text into the field.
function write(text) {
  $('#text').value = text
  $('#text').dispatchEvent(new Event('input'))
}

const works = () => open?.status.inTurn
// goesOn is that it works, or will by itself: a goal that waits for its next turn or for its provider, or a team.
const goesOn = () => works() || open?.status.state === 'working'
const hasMessage = () => $('#text')?.value.trim() || open?.files.length

// face is what the round button does now: it stops kode while that works, and sends as soon as
// there is something to send.
function face() {
  const go = $('#go')
  if (!go) return
  const stop = goesOn() && !hasMessage(), name = stop ? 'Stop' : 'Send'
  $('#text').placeholder = works() ? 'Add something while it works' : 'Message kode'
  go.classList.toggle('idle', !stop && !hasMessage())
  if (go.getAttribute('aria-label') === name) return
  go.classList.toggle('stop', stop)
  go.replaceChildren(icon(stop ? 'stop' : 'send'))
  go.setAttribute('aria-label', name)
}

// unanswered is what was typed for a question that somebody else has answered meanwhile, also before
// the page was loaded anew. It is not lost.
function unanswered() {
  if (!open.over) return ''
  open.over = false
  const words = leftWords(open.id), mine = open.answered
  open.answered = false
  return mine ? '' : words
}

// dock is what stands below the conversation: what kode asks, why nothing can be sent, or the
// field for a message.
function dock() {
  const field = $('#text'), q = open.asks
  // A session that an older kode runs does not say what it asks.
  const asks = q === undefined && open.status.state === 'needs_input' && open.status.waiting !== 'limit'
  if (q) {
    if ($('.ask')?.id === 'ask-' + q.id) return
    if (field && document.activeElement === field && Date.now() - typed < pause) { // it would swallow the next words
      if (open.hinted !== q.id) hint = briefly('kode has a question. It comes up once you stop typing.')
      open.hinted = q.id
      setTimeout(() => { if (open) dock() }, pause)
      return
    }
    const t = open, view = question(open.id, q, why => {
      if (t.asks === q) t.asks = null
      t.over = true
      t.answered = !why
      if (why) answeredElsewhere(why)
      if (t === open) { dock(); tail(t) }
    })
    view.id = 'ask-' + q.id
    keep()
    typed = 0
    t.answered = false
    const end = atEnd()
    hint?.remove()
    $('#dock').replaceChildren(jump(), view)
    view.arrived()
    if (end) box().scrollTop = box().scrollHeight
    return
  }
  const only = open.gone ? 'This session is not on the computer any more.' : row?.only || open.status.only || asks && 'It waits for an answer in the terminal.'
  if (only) {
    if ($('.only')?.textContent !== only) $('#dock').replaceChildren(el('p', { class: 'only sub', text: only }), jump())
    return
  }
  const mode = open.mode || row?.mode || open.status.mode || 'default'
  if (field) {
    const left = unanswered()
    if (left) write([field.value, left].filter(Boolean).join('\n\n'))
    if (document.activeElement !== $('#mode') && modes.some(([m]) => m === mode)) $('#mode').value = mode
    drawModels()
    return face()
  }
  const word = unanswered()
  const text = el('textarea', { id: 'text', rows: 1, 'aria-label': 'Message to kode', enterkeyhint: 'enter' })
  const pick = el('input', { type: 'file', id: 'file', multiple: true, hidden: true })
  const choose = el('select', { id: 'mode', 'aria-label': 'Mode' }, modes.map(([value, name]) => el('option', { value, text: name.replace(' (default)', '') })), // as little room as it can have
    !modes.some(([m]) => m === mode) && el('option', { value: mode, text: 'Bypass', disabled: true }))
  const model = el('select', { id: 'model', 'aria-label': 'Model', onchange: () => setModel(open, model.value) })
  $('#dock').replaceChildren(jump(), el('p', { class: 'err', role: 'alert', id: 'wrong' }), ...commandMenu(), el('form', { class: 'field', onsubmit: submit }, el('div', { id: 'files' }), text,
    el('div', {}, el('button', { type: 'button', class: 'icon', id: 'attach', 'aria-label': 'Add a photo or a file', onclick: () => pick.click() }, icon('plus')), pick,
      el('label', { class: 'chip' }, choose, icon('down')), el('label', { class: 'chip', id: 'models' }, model, icon('down')), el('button', { class: 'icon go', id: 'go' }))))
  choose.value = mode
  drawModels()
  choose.onchange = () => setMode(open, choose.value)
  choose.onblur = model.onblur = () => { if (open) dock() } // another device may have chosen something meanwhile
  const draft = localStorage.getItem('draft:' + open.id) || '', sending = localStorage.getItem('sending:' + open.id)
  if (sending && !open.mine.length) open.failed ||= { files: [], ...JSON.parse(sending) }
  text.value = [open.mine.some(m => !m.sent && m.say === draft) ? '' : draft, word].filter(Boolean).join('\n\n')
  if (open.failed && text.value.startsWith(open.failed.say)) tellUnsent(open.failed)
  const grow = () => {
    face()
    if (CSS.supports('field-sizing', 'content')) return
    const at = box().scrollTop // which a field that is low for a moment would change
    text.style.height = 'auto'
    text.style.height = text.scrollHeight + 'px'
    box().scrollTop = at
  }
  text.oninput = e => { if (e.isTrusted) typed = Date.now(); keep(); grow(); suggest(open, text) }
  const enter = sends(() => submit())
  text.onkeydown = e => { if (!menuKey(e)) enter(e) }
  text.onpaste = e => { if (e.clipboardData.files.length) { e.preventDefault(); add(e.clipboardData.files) } }
  pick.onchange = () => { add(pick.files); pick.value = '' }
  files()
  grow()
  if (mouse.matches && !$('#sheet').open) text.focus({ preventScroll: true })
}

const pause = 1500 // milliseconds without a letter, after which the user does not type any more
let typed = 0 // when the last letter came
let hint = null // the tip that a question waits for the end of that

// setMode changes how the session goes on, from now on and not from the next message. It is no
// answer to a question that is open.
async function setMode(t, mode) {
  t.mode = mode
  if (mode === 'auto' && t.asks) briefly('Auto counts from the next step. This question still waits for you.')
  if (t.id.startsWith('saved-')) return // nothing runs that could hear it
  try {
    await ask('mode', { session: t.id, text: mode })
  } catch (problem) {
    t.mode = null
    if (t === open) { cannot(problem); dock() }
  }
}

// drawModels shows the model that the session asks now, and the others that it can have.
function drawModels() {
  const t = open, now = t.model || t.status.model || row?.model || ''
  const fill = names => {
    const e = $('#model')
    if (t !== open || !e || document.activeElement === e) return
    $('#models').hidden = !now
    const all = names.some(n => n.name === now) ? names : [{ name: now }, ...names], key = JSON.stringify(all)
    if (e.key !== key) e.replaceChildren(...all.map(n => el('option', { value: n.name, text: n.name, title: n.does })))
    e.key = key
    e.value = now
  }
  fill([])
  offersOf(t, ({ models }) => fill(models || []))
}

// setModel has another model answer from the next request on, for this session alone.
async function setModel(t, model) {
  t.model = model
  if (t.id.startsWith('saved-')) return // it goes with the next message
  try {
    await ask('model', { session: t.id, text: model })
    if (t === open && t.entries.length > 20) briefly(works() ? 'It answers from the next step, and reads all of this anew.' : 'It reads all of this anew with your next message.')
  } catch (problem) {
    if (t === open) cannot(problem)
  }
  t.model = null
  if (t === open) { $('#model')?.blur(); drawModels() }
}

// The view stays at the end when what is below it gets larger.
let stuck = true
new ResizeObserver(() => { if (stuck) box().scrollTop = box().scrollHeight }).observe(box())

const jump = () => {
  const e = el('button', { class: 'new', id: 'new', text: 'New below', hidden: true, onclick: () => {
    box().scrollTo({ top: box().scrollHeight, behavior: calm.matches ? 'auto' : 'smooth' })
    if (mouse.matches) $('#text')?.focus({ preventScroll: true })
  } })
  box().onscroll = () => {
    stuck = atEnd()
    if (stuck) e.hidden = true
    if (box().scrollTop < 300) more()
  }
  return e
}

let broke = '' // the line over the field when it is about the connection, and ends with that
const cannot = problem => {
  broke = problem.code === 'lost' ? problem.message : ''
  wrong(problem.message)
}
const wrong = text => { const e = $('#wrong'); if (e && e.textContent !== text) e.textContent = text }

async function add(list) {
  const t = open
  try {
    t.files.push(...await attached([...list], t.files))
    wrong('')
  } catch (problem) {
    wrong(problem.message)
  }
  if (t === open) { files(); face() }
}

function files() {
  $('#files')?.replaceChildren(...open.files.map((f, i) => el('span', { class: 'file' }, f.data ? el('img', { src: 'data:image/*;base64,' + f.data, alt: '' }) : null, el('span', { class: 'cut', text: f.name }),
    el('button', { type: 'button', class: 'icon', 'aria-label': 'Take ' + f.name + ' away', onclick: () => { open.files.splice(i, 1); files(); face() } }, icon('no')))))
}

let sentAt = 0 // when the last message left the field

// submit sends what is in the field. Only a tap on the button stops kode, and not one that was
// meant for the message that has just gone.
function submit(e) {
  e?.preventDefault()
  if (!hasMessage()) {
    if (e?.submitter && goesOn() && Date.now() - sentAt > settle) stop()
    return
  }
  const say = $('#text').value.trim(), all = open.files
  if (say === '/model') { // the choice is beside the field
    write('')
    try { $('#model').showPicker() } catch { $('#model').focus() }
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

// send sends a message with what is attached. It comes back into the field when it could not be
// sent, and goes out under the same key then, so that it arrives once in any case.
function send(say, all = []) {
  const t = open, text = withFiles(say, all), again = t.failed?.text === text ? t.failed : null
  const m = { text, say, files: all, key: again?.key || newKey(), at: again ? again.at : t.entries.length, sent: 0, off: !navigator.onLine && again?.off !== false }
  t.failed = null
  localStorage.setItem('sending:' + t.id, JSON.stringify({ text, say, key: m.key, at: m.at, off: m.off })) // for a page that is loaded anew meanwhile
  t.mine.push(m)
  t.line = (t.line || Promise.resolve()).then(() => post(t, m)) // in the order in which they were written
  tail(t)
  box().scrollTop = box().scrollHeight
}

// tellUnsent says what is known of a message that got no answer, and what to do. It does not go out by
// itself later: by then it may not be what the user wants to say any more. But it may have arrived,
// unless it began without a network.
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
    if (/^[/!]/.test(m.text)) t.mine = t.mine.filter(one => one !== m) // a command is no message
    if (localStorage.getItem(draft) === m.say) localStorage.removeItem(draft)
    if (session && session !== t.id) {
      talkOf(session).mine.push({ ...m, at: 0 })
      if (t === open) location.hash = 'chat/' + session
    }
  } catch (problem) {
    // The answer alone may be lost, as when a phone is locked right after the tap: the message would
    // go back into the field, and out of it again.
    if (problem.code === 'lost' && !m.off && t === open) await heardAnew()
    if (!t.mine.includes(m)) return localStorage.removeItem('sending:' + t.id) // it is there, whatever became of the answer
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

// openMore is what else can be done with a session.
export function openMore() {
  const id = open.id, title = row.title
  const does = (path, more) => async () => {
    try {
      await ask(path, { session: id, ...more })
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
    } }, el('label', {}, 'Name', name), bad, el('button', { class: 'main', text: 'Rename' })))
    name.select()
  }
  const end = async () => {
    await ask('end', { session: id })
    d.close()
    briefly('Ended. A message starts it again.')
  }
  const changes = () => showChanges(id).catch(problem => { bad.textContent = problem.message })
  const saved = id.startsWith('saved-')
  const d = sheet(title, el('div', { class: 'items' }, el('button', { text: 'Rename', onclick: rename }), el('button', { text: 'Show what changed', onclick: changes }),
    !saved && el('button', { text: 'Compact the conversation', onclick: does('send', { key: newKey(), text: '/compact' }) }),
    goesOn() && el('button', { text: 'Stop what it does', onclick: does('stop') }),
    !saved && el('button', { class: 'danger', text: 'End this session', onclick: () => goesOn() ? sure('End this session?', 'kode still works on it. It stops at once, and the conversation stays.', 'End it', end)
      : end().catch(problem => { bad.textContent = problem.message }) })), bad)
}

async function showChanges(id) {
  const { summary, files } = await ask('changes?session=' + encodeURIComponent(id))
  sheet('What changed', el('p', { class: 'sub', text: summary }), files.map(f => el('details', { class: 'file-change', open: files.length < 4 }, el('summary', {}, icon('next'), el('span', { class: 'cut', text: f.says })), f.diff && diff(f.diff))))
}

addEventListener('pagehide', keep)
// Another tab of this device has the same draft. What it goes on with, or sends, is not left here as it
// was, unless something else has been typed here.
addEventListener('storage', e => {
  const text = $('#text')
  if (!open || !text || e.key !== 'draft:' + open.id || text.value !== (e.oldValue || '')) return
  write(e.newValue || '')
})
addEventListener('keydown', e => {
  if (e.key === 'Escape' && !e.isComposing && open && !open.asks && works() && !hasMessage() && !$('#sheet').open) stop()
})
