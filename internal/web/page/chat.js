// One conversation: what is in it, and the field below it.
import { $, axolotl, calm, el, icon, sheet } from './ui.js'
import { ask } from './api.js'
import { block, diff } from './blocks.js'
import { answeredElsewhere, question } from './ask.js'
import { attached, newKey, withFiles } from './send.js'

const shownAtOnce = 40 // groups; what is older comes when the user scrolls up to it
const modes = [['default', 'Ask first'], ['acceptEdits', 'Accept edits'], ['plan', 'Plan'], ['auto', 'Auto']]

// known are the conversations that were open since the page began, so that one comes back at once.
const known = new Map()
const empty = id => ({ id, entries: [], status: {}, place: '', files: [], mine: [], key: newKey(), from: null, dirty: 0 })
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
  }
  for (const s of event.set || []) {
    const blocks = s.from ? (t.entries[s.i]?.blocks || []).slice(0, s.from).concat(s.blocks || []) : s.blocks || []
    t.entries[s.i] = { ...s, blocks }
    t.dirty = Math.min(t.dirty, s.i)
  }
  if (event.status) t.status = event.status
  if (event.asks) {
    if (t === open && t.asks && t.asks.id !== event.asks.id && $('.ask')) answeredElsewhere()
    t.asks = event.asks.id ? event.asks : null
  }
  if (place) t.place = place
  t.mine = t.mine.filter(m => !t.entries.some((e, i) => i >= m.at && e.kind === 'me' && e.text === m.text))
  if (t === open && !event.more) draw()
}

// groups puts the steps between two texts together.
function groups(entries) {
  const out = []
  entries.forEach((e, i) => {
    const last = out.at(-1)
    if (e.kind === 'step' && last?.kind === 'step') last.n++
    else out.push({ kind: e.kind, at: i, n: 1 })
  })
  return out
}

const counted = {
  Read: n => `read ${n} ${n === 1 ? 'file' : 'files'}`, Edited: n => `edited ${n}`, Wrote: n => `wrote ${n}`, Deleted: n => `deleted ${n}`, Moved: n => `moved ${n}`,
  Ran: n => `ran ${n} ${n === 1 ? 'command' : 'commands'}`, 'You ran': n => `you ran ${n} ${n === 1 ? 'command' : 'commands'}`,
  Searched: n => n === 1 ? 'searched' : `searched ${n} times`, Agent: n => `started ${n} ${n === 1 ? 'agent' : 'agents'}`, Planned: () => 'planned', Asked: () => 'asked you', Listed: () => 'listed files', Waited: () => 'waited', Used: n => `used ${n} ${n === 1 ? 'skill' : 'skills'}`, Fetched: n => `fetched ${n} ${n === 1 ? 'page' : 'pages'}`,
}
function summary(steps) {
  const by = new Map()
  for (const s of steps) {
    const what = counted[s.what] ? s.what : ''
    by.set(what, (by.get(what) || []).concat((s.how || '').replace(/ {2}[+]\d+( -\d+)?$/, ''))) // without what an edit counts
  }
  const files = new Set(['Read', 'Edited', 'Wrote']) // one that is read twice is one file
  const words = [...by].map(([what, on]) => what ? counted[what](files.has(what) ? new Set(on).size : on.length) : `${on.length} other ${on.length === 1 ? 'step' : 'steps'}`)
  const bad = steps.filter(s => s.state === 'failed').length
  if (bad) words.push(`${bad} did not work`)
  const line = words.join(', ')
  return line[0].toUpperCase() + line.slice(1)
}

const step = s => el('li', { class: s.state === 'failed' ? 'bad' : null }, s.what, s.state === 'runs' && el('span', { class: 'spin', role: 'img', 'aria-label': 'runs' }), s.state === 'failed' && ', did not work', el('code', { class: 'cut', text: s.how }))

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
  const e = el('div', { class: 'it' })
  e.update = now => {
    now.blocks.forEach((b, i) => {
      if (e.made?.[i] === b) return
      const made = block(b)
      if (e.children[i]) e.children[i].replaceWith(made)
      else e.append(made)
    })
    while (e.children.length > now.blocks.length) e.lastElementChild.remove()
    e.made = now.blocks
  }
  e.update(entry)
  return e
}

const pictures = n => n ? el('span', { class: 'foot', text: n === 1 ? '1 picture' : `${n} pictures` }) : null
const me = e => el('div', { class: 'me' }, e.text, e.images ? el('br') : null, pictures(e.images))

function make(kind, entries) {
  const e = entries[0]
  if (kind === 'step') return steps(entries)
  if (kind === 'text') return text(e)
  if (kind === 'me') return me(e)
  if (kind === 'fail') return el('div', { class: 'alert round' }, el('b', { text: 'Stopped' }), el('span', { text: e.text }), el('span', { text: 'Nothing is lost: what was done is saved.' }), el('button', { class: 'link', text: 'Try again', onclick: () => sendText('Go on.') }))
  return el('p', { class: 'said' }, el('span', { text: e.text }))
}

const box = () => $('#scroll')
const atEnd = () => box().scrollHeight - box().scrollTop - box().clientHeight < 80

// draw brings the screen up to the conversation. Only what has changed is made anew.
function draw(first) {
  const t = open, talk = $('#talk'), stay = !first && !atEnd()
  let all = groups(t.entries)
  if (t.from === null && all.length || t.from > all.length) t.from = Math.max(0, all.length - shownAtOnce)
  const earlier = t.from
  all = all.slice(t.from)
  if (first) talk.replaceChildren()
  const kids = [...talk.children].filter(c => c.at !== undefined)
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
  t.dirty = t.entries.length
  dock()
  $('#earlier')?.remove()
  if (earlier) talk.prepend(el('button', { class: 'link', id: 'earlier', text: 'Show what came before', onclick: more }))
  tail(t)
  face()
  if (!stay) box().scrollTop = box().scrollHeight
  $('#new')?.toggleAttribute('hidden', !stay || atEnd())
}

function put(e, g) {
  Object.assign(e, { at: g.at, kind: g.kind, n: g.n })
  return e
}

// more shows what came before, and leaves the view where it is.
function more() {
  const before = box().scrollHeight - box().scrollTop, button = $('#earlier'), until = open.from
  if (!button) return
  open.from = Math.max(0, until - shownAtOnce)
  button.after(...groups(open.entries).slice(open.from, until).map(g => put(make(g.kind, open.entries.slice(g.at, g.at + g.n)), g)))
  if (!open.from) button.remove()
  box().scrollTop = box().scrollHeight - before
}

// tail is what stands behind the conversation: messages that are not read yet, and that it works.
function tail(t) {
  let e = $('#tail')
  if (!e) {
    e = el('div', { id: 'tail', class: 'tail' })
    $('#talk').append(e)
  }
  const waiting = [...new Set([...(row?.waiting || []), ...t.mine.map(m => m.text)])]
  const works = t.status.inTurn && t.status.state !== 'needs_input' || waiting.length && !t.status.inTurn
  const key = JSON.stringify([waiting, works, t.status.state, t.status.waiting])
  if (e.key === key) return
  e.key = key
  e.replaceChildren(...waiting.flatMap(text => [el('div', { class: 'me', text }), el('p', { class: 'foot wait', text: t.status.inTurn ? 'Read after this step' : 'Sent' })]),
    ...t.status.waiting === 'limit' ? [el('p', { class: 'said' }, el('span', { text: t.status.summary }))] : [], ...works ? [el('p', { class: 'busy' }, axolotl(), el('span', {}, t.status.state === 'queued' ? 'Waits for its turn' : 'Working', el('span', { class: 'num', id: 'clock' })))] : [])
  tick()
}

function tick() {
  const e = $('#clock')
  if (!e || !open) return
  const since = open.status.since
  const s = Math.max(0, Math.floor((Date.now() - since) / 1000))
  e.textContent = since ? `, ${s >= 60 ? Math.floor(s / 60) + 'm ' : ''}${String(s % 60).padStart(s >= 60 ? 2 : 1, '0')}s` : ''
}
setInterval(tick, 1000)

// show opens a conversation, or null for none.
export function show(id) {
  if (open) keep()
  open = id ? talkOf(id) : null
  if (!open) {
    $('#talk').replaceChildren()
    $('#dock').replaceChildren()
    $('#title').textContent = $('#where').textContent = ''
    return
  }
  open.from = null
  open.dirty = 0
  $('#dock').replaceChildren()
  draw(true)
}

// told is called with the row of the open conversation each time that the list has changed.
export function told(r) {
  const before = row
  row = r || null
  $('#title').textContent = r?.title || ''
  $('#where').textContent = r?.place || ''
  $('#more').hidden = !r
  if (!open) return
  if (before?.only !== row?.only || before?.mode !== row?.mode) dock()
  tail(open)
  face()
}

const keep = () => {
  const field = $('#text')
  if (!field || !open) return
  if (field.value) localStorage.setItem('draft:' + open.id, field.value)
  else localStorage.removeItem('draft:' + open.id)
}

const works = () => open?.status.inTurn
const hasMessage = () => $('#text')?.value.trim() || open?.files.length

// face is what the round button does now: it stops kode while that works, and sends as soon as
// there is something to send.
function face() {
  const go = $('#go')
  if (!go) return
  const stop = works() && !hasMessage(), name = stop ? 'Stop' : 'Send'
  $('#text').placeholder = works() ? 'Add something while it works' : 'Message kode'
  if (go.getAttribute('aria-label') === name) return
  go.className = 'icon go' + (stop ? ' stop' : '')
  go.replaceChildren(icon(stop ? 'stop' : 'send'))
  go.setAttribute('aria-label', name)
}

// dock is what stands below the conversation: what kode asks, why nothing can be sent, or the
// field for a message.
function dock() {
  const field = $('#text'), q = open.asks
  // A session that an older kode runs does not say what it asks.
  const asks = q === undefined && open.status.state === 'needs_input' && open.status.waiting !== 'limit'
  if (q) {
    if ($('.ask')?.id === 'ask-' + q.id) return
    const t = open, view = question(open.id, q, why => {
      if (t.asks === q) t.asks = null
      if (why) answeredElsewhere(why)
      if (t === open) { dock(); tail(t) }
    })
    view.id = 'ask-' + q.id
    keep()
    $('#dock').replaceChildren(jump(), view)
    view.arrived()
    return
  }
  const only = row?.only || asks && 'It waits for an answer in the terminal.'
  if (only) {
    if ($('.only')?.textContent !== only) $('#dock').replaceChildren(el('p', { class: 'only sub', text: only }), jump())
    return
  }
  const mode = open.mode || row?.mode || open.status.mode || 'default'
  if (field) {
    if (document.activeElement !== $('#mode') && modes.some(([m]) => m === mode)) $('#mode').value = mode
    return face()
  }
  const text = el('textarea', { id: 'text', rows: 1, 'aria-label': 'Message to kode', enterkeyhint: 'enter' })
  const pick = el('input', { type: 'file', id: 'file', multiple: true, hidden: true })
  const choose = el('select', { id: 'mode', 'aria-label': 'Mode' }, modes.map(([value, name]) => el('option', { value, text: name })),
    !modes.some(([m]) => m === mode) && el('option', { value: mode, text: 'Bypass', disabled: true }))
  $('#dock').replaceChildren(jump(), el('p', { class: 'err', role: 'alert', id: 'wrong' }), el('form', { class: 'field', onsubmit: submit }, el('div', { id: 'files' }), text,
    el('div', {}, el('button', { type: 'button', class: 'icon', id: 'attach', 'aria-label': 'Add a photo or a file', onclick: () => pick.click() }, icon('plus')), pick,
      el('label', { class: 'chip' }, choose, icon('down')), el('button', { class: 'icon go', id: 'go' }))))
  choose.value = mode
  choose.onchange = () => { open.mode = choose.value }
  text.value = localStorage.getItem('draft:' + open.id) || ''
  const grow = () => {
    face()
    if (CSS.supports('field-sizing', 'content')) return
    text.style.height = 'auto'
    text.style.height = text.scrollHeight + 'px'
  }
  text.oninput = () => { keep(); grow() }
  text.onkeydown = e => {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && matchMedia('(pointer: fine)').matches) {
      e.preventDefault()
      $('form', $('#dock')).requestSubmit()
    }
  }
  text.onpaste = e => { if (e.clipboardData.files.length) { e.preventDefault(); add(e.clipboardData.files) } }
  pick.onchange = () => { add(pick.files); pick.value = '' }
  files()
  grow()
}

const jump = () => {
  const e = el('button', { class: 'new', id: 'new', text: 'New below', hidden: true, onclick: () => box().scrollTo({ top: box().scrollHeight, behavior: calm.matches ? 'auto' : 'smooth' }) })
  box().onscroll = () => {
    if (atEnd()) e.hidden = true
    if (box().scrollTop < 300) more()
  }
  return e
}

const wrong = text => { const e = $('#wrong'); if (e) e.textContent = text }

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

async function submit(e) {
  e.preventDefault()
  if (!hasMessage()) {
    if (works()) await stop()
    return
  }
  await sendText($('#text').value.trim())
}

async function stop() {
  try {
    await ask('stop', { session: open.id })
  } catch (problem) {
    wrong(problem.message)
  }
}

// sendText sends a message with what is attached. It stays in the field when it could not be
// sent, and goes out under the same key again, so that it arrives once in any case.
async function sendText(say) {
  const t = open, field = $('#text'), go = $('#go')
  if (t.sending) return
  t.sending = true
  if (go) go.disabled = true
  wrong('')
  const text = withFiles(say, t.files), images = t.files.filter(f => f.data).map(f => f.data)
  if (t.said !== text) t.key = newKey()
  t.said = text
  try {
    const { session } = await ask('send', { session: t.id, key: t.key, text, mode: t.mode || '', images }, { time: images.length ? 170000 : 40000 })
    t.said = undefined
    t.files = []
    t.mine.push({ text, at: Math.max(0, t.entries.length) })
    localStorage.removeItem('draft:' + t.id)
    if (t === open) {
      if (field && field.value.trim() === say) field.value = ''
      field?.dispatchEvent(new Event('input'))
      files()
      tail(t)
      box().scrollTop = box().scrollHeight
      if (session && session !== t.id) location.hash = 'chat/' + session
    }
  } catch (problem) {
    if (t === open) wrong(problem.message)
  }
  t.sending = false
  if (go) go.disabled = false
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
    const name = el('input', { class: 'line', value: title, maxlength: 80 })
    const to = sheet('Rename', el('label', {}, 'Name', name), bad, el('button', { class: 'main', text: 'Rename', onclick: async () => {
      try {
        await ask('rename', { session: id, text: name.value })
        to.close()
      } catch (problem) {
        bad.textContent = problem.message
      }
    } }))
    name.select()
  }
  const changes = async () => {
    try {
      const { summary, files } = await ask('changes?session=' + encodeURIComponent(id))
      sheet('What changed', el('p', { class: 'sub', text: summary }), files.map(f => el('details', { class: 'file-change', open: files.length < 4 }, el('summary', {}, icon('next'), el('span', { class: 'cut', text: f.says })), f.diff && diff(f.diff))))
    } catch (problem) {
      bad.textContent = problem.message
    }
  }
  const saved = id.startsWith('saved-')
  const d = sheet(title, el('div', { class: 'items' }, el('button', { text: 'Rename', onclick: rename }), el('button', { text: 'Show what changed', onclick: changes }),
    !saved && el('button', { text: 'Compact the conversation', onclick: does('send', { key: newKey(), text: '/compact' }) }),
    !saved && el('button', { class: 'danger', text: 'End this session', onclick: does('end') })), bad)
}

addEventListener('pagehide', keep)
