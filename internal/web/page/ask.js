// What kode asks, in the place of the message field. All of what it is about can be read here,
// and an answer goes out with the digest of exactly that.
import { briefly, el, sends, settle } from './ui.js'
import { ask } from './api.js'
import { block, diff, changed } from './blocks.js'

// What is written to a question is kept until that is answered: a phone throws a page away that is out
// of sight for a while, and loads it anew.
const place = session => 'words:' + session
const load = (session, id) => {
  const kept = JSON.parse(localStorage.getItem(place(session)) || 'null')
  return kept && (!id || kept.id === id) ? kept : null
}

// leftWords takes what was written to a question of session that is not open any more: to that with id,
// or to any.
export function leftWords(session, id) {
  const kept = load(session, id)
  if (kept || !id) localStorage.removeItem(place(session))
  return kept ? kept.parts.map(p => p.custom).filter(Boolean).join('\n') : ''
}

// answering are the questions that this page has answered, or tries to.
export const answering = new Set()

// unheard are the answers that nothing came back for, by their questions.
const unheard = new Map()

// byThisPage says whether the answer of this page is the one that closed question id, undefined when it
// has given none. kode counts the same answer once, and says so again when it is asked again.
export function byThisPage(id) {
  const given = unheard.get(id)
  return given && ask('answer', given, { quietly: true }).then(() => true, () => false)
}

// question makes the view of q, a question of session. gone is called once it is not open any
// more, with why when that was not the answer of this page.
export function question(session, q, gone) {
  const wrong = el('p', { class: 'err', role: 'alert' }), below = el('p', { class: 'foot', text: 'There is more below.' })
  const title = el('h2', { id: 'ask-q', tabindex: -1, text: q.asks || (q.parts?.length > 1 ? 'kode has some questions' : 'kode has a question') })
  let sending = false
  const send = async answer => {
    if (sending || e.classList.contains('early')) return
    sending = true
    e.setAttribute('aria-busy', 'true')
    wrong.textContent = ''
    answering.add(q.id)
    const given = { session, question: q.id, digest: q.digest, ...answer }
    unheard.delete(q.id)
    try {
      await ask('answer', given)
      localStorage.removeItem(place(session))
      gone()
    } catch (problem) {
      if (problem.code === 'answered') return gone(problem.message)
      answering.delete(q.id)
      if (problem.code === 'lost') unheard.set(q.id, given)
      wrong.textContent = problem.code === 'lost' ? 'kode did not answer, so this may not have arrived. Answer once more: the first one that arrives counts.' : problem.message
    }
    sending = false
    e.removeAttribute('aria-busy')
  }
  const what = q.body && body(q)
  const kept = load(session, q.id)?.parts, keep = parts => localStorage.setItem(place(session), JSON.stringify({ id: q.id, parts }))
  const left = el('p', { class: 'sub' })
  const count = () => {
    const s = Math.max(0, Math.ceil((q.ends - Date.now()) / 1000)), n = s > 60 ? Math.ceil(s / 60) : s
    const when = n ? `in ${n} ${s > 60 ? 'minutes' : n === 1 ? 'second' : 'seconds'}` : 'now'
    left.textContent = 'Without an answer ' + (q.again ? `the second model is asked again ${when}.` : `this is refused ${when}, and kode goes on.`)
  }
  if (q.ends) {
    count()
    const timer = setInterval(() => e.isConnected ? count() : clearInterval(timer), 1000)
  }
  const parts = q.parts ? questions(q, send, kept, keep) : approval(q, send, kept, keep)
  const e = el('div', { class: 'ask early', role: 'group', 'aria-labelledby': 'ask-q' }, q.from && el('p', { class: 'foot from', text: q.from }),
    el('div', { class: 'count' }, title, changed((q.body || []).flatMap(b => b.diff || []))), what, what && below, (q.notes || []).map(n => el('p', { class: 'sub', text: n })), q.ends && left, parts, wrong)
  setTimeout(() => e.classList.remove('early'), settle)
  // Whether there is more to read is known once it is on the page.
  const look = () => {
    if (!what) return
    const end = what.scrollHeight - what.scrollTop - what.clientHeight < 4
    below.hidden = end
    if (end && what.clientHeight) e.querySelectorAll('[data-whole]').forEach(b => { b.disabled = false })
  }
  what?.addEventListener('scroll', look)
  // Where there is little room the text gets smaller, down to a few lines, and the answers stay in sight.
  const text = what || parts.what
  new ResizeObserver(() => {
    if (text) {
      text.style.minHeight = ''
      text.style.minHeight = Math.min(text.scrollHeight, innerHeight < 660 ? 80 : 112) + 'px'
    }
    look()
  }).observe(text || e)
  e.arrived = () => title.focus({ preventScroll: true })
  return e
}

function body(q) {
  const plan = q.body.some(b => b.k !== 'code' && b.k !== 'diff')
  return el('div', { class: 'what' + (plan ? ' plan it' : ''), tabindex: 0, role: 'region', 'aria-label': 'What it is about' },
    q.body.flatMap(b => b.k === 'diff' ? [q.body.length > 1 && el('p', { class: 'foot', text: b.says }), diff(b.diff)] : block(b)))
}

// approval has the same answers as the terminal: the refusal and the first yes side by side, and
// what goes further than this once below them.
function approval(q, send, kept, keep) {
  const no = q.options.at(-1), yes = q.options.slice(0, -1)
  const word = el('textarea', { rows: 2, 'aria-label': 'What to do instead', placeholder: 'What should kode do instead? (optional)', value: kept?.[0].custom, oninput: () => keep([{ custom: word.value.trim() }]), onkeydown: sends(() => refuseWith()) })
  const refuseWith = () => send({ option: no.n, note: word.value.trim() })
  const say = (o, name) => el('button', { class: name, text: o.label.replaceAll('`', ''), 'data-whole': q.whole ? '' : null, disabled: !!q.whole, onclick: () => send({ option: o.n }) })
  const refuse = () => {
    if (!no.note) return send({ option: no.n })
    note.hidden = false
    picks.hidden = true
    opened = Date.now()
    word.focus()
  }
  const refusal = el('button', { class: 'quiet', text: 'No', onclick: refuse })
  const short = yes.length < 3 && yes[0]?.label.length < 26
  const picks = el('div', { class: 'picks' }, short ? el('div', { class: 'two' }, refusal, say(yes[0], 'main')) : yes[0] && say(yes[0], 'main'),
    yes.slice(1).map(o => say(o, short ? 'also' : 'quiet')), !short && refusal)
  let opened = 0 // a second tap in the same place was not meant for what has just come there
  const note = el('div', { class: 'note', hidden: true }, word, el('div', { class: 'two' },
    el('button', { class: 'quiet', text: 'Back', onclick: () => { if (Date.now() - opened < settle) return; note.hidden = true; picks.hidden = false; refusal.focus() } }),
    el('button', { class: 'main', text: 'Send no', onclick: refuseWith })))
  if (kept?.[0].custom) [note.hidden, picks.hidden] = [false, true]
  return [note, picks]
}

// questions are those of the agent, each with its choices and room for other words.
function questions(q, send, kept, keep) {
  const parts = q.parts.map((p, n) => {
    const kind = p.multi ? 'checkbox' : 'radio'
    const choices = (p.options || []).map(o => el('input', { type: kind, name: 'part' + n, value: o.label, checked: !!kept?.[n]?.selected?.includes(o.label), onchange: () => { if (!p.multi) other.value = ''; look() } }))
    const other = el('textarea', { class: 'line', rows: 1, 'aria-label': 'Something else', placeholder: choices.length ? 'Something else' : 'Your answer', value: kept?.[n]?.custom,
      oninput: () => { if (!p.multi && other.value.trim()) choices.forEach(c => { c.checked = false }); look() } })
    const said = () => ({ header: p.header, question: p.question, selected: choices.filter(c => c.checked).map(c => c.value), custom: other.value.trim() })
    return { said, view: el('fieldset', {}, el('legend', { text: p.question }), choices.length > 0 && el('div', { class: 'items' }, choices.map((c, i) =>
      el('label', {}, c, el('span', {}, p.options[i].label, p.options[i].description && el('span', { class: 'foot', text: p.options[i].description }))))), other) }
  })
  const go = el('button', { class: 'main', text: 'Send', disabled: true, onclick: () => send({ answers: parts.map(p => p.said()) }) })
  // What has no answer yet is left to kode.
  const leave = el('button', { class: 'quiet', text: 'You decide', onclick: () => send({ answers: parts.map(p => p.said()).map(a => a.selected.length || a.custom ? a : { ...a, custom: 'You decide.' }) }) })
  const look = () => {
    const all = parts.map(p => p.said())
    go.disabled = !all.every(a => a.selected.length || a.custom)
    if (all.some(a => a.selected.length || a.custom)) keep(all)
  }
  look()
  const what = el('div', { class: 'what parts' }, parts.map(p => p.view))
  return Object.assign([what, el('div', { class: 'two' }, leave, go)], { what })
}

// answeredElsewhere says so for a moment, when a question goes away that was still to be answered.
export const answeredElsewhere = (why = 'This was answered elsewhere.') => briefly(why)
