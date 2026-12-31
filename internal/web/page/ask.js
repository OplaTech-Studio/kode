// What kode asks, in the place of the message field. All of what it is about can be read here,
// and an answer goes out with the digest of exactly that.
import { $, el } from './ui.js'
import { ask } from './api.js'
import { block, diff, changed } from './blocks.js'

const settle = 700 // milliseconds in which a tap cannot have been meant for the question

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
    try {
      await ask('answer', { session, question: q.id, digest: q.digest, ...answer })
      gone()
    } catch (problem) {
      if (problem.code === 'answered') return gone(problem.message)
      wrong.textContent = problem.message
    }
    sending = false
    e.removeAttribute('aria-busy')
  }
  const what = q.body && body(q)
  const parts = q.parts ? questions(q, send) : approval(q, send)
  const e = el('div', { class: 'ask early', role: 'group', 'aria-labelledby': 'ask-q' }, q.from && el('p', { class: 'foot from', text: q.from }),
    el('div', { class: 'count' }, title, changed((q.body || []).flatMap(b => b.diff || []))), what, what && below, (q.notes || []).map(n => el('p', { class: 'sub', text: n })), parts, wrong)
  setTimeout(() => e.classList.remove('early'), settle)
  // Whether there is more to read is known once it is on the page.
  const look = () => {
    if (!what) return
    const end = what.scrollHeight - what.scrollTop - what.clientHeight < 4
    below.hidden = end
    if (end && what.clientHeight) e.querySelectorAll('[data-whole]').forEach(b => { b.disabled = false })
  }
  what?.addEventListener('scroll', look)
  new ResizeObserver(look).observe(what || e)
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
function approval(q, send) {
  const no = q.options.at(-1), yes = q.options.slice(0, -1)
  const word = el('textarea', { rows: 2, 'aria-label': 'What to do instead', placeholder: 'What should kode do instead? (optional)' })
  const say = (o, name) => el('button', { class: name, text: o.label.replaceAll('`', ''), 'data-whole': q.whole ? '' : null, disabled: !!q.whole, onclick: () => send({ option: o.n }) })
  const refuse = () => {
    if (!no.note) return send({ option: no.n })
    note.hidden = false
    picks.hidden = true
    word.focus()
  }
  const refusal = el('button', { class: 'quiet', text: 'No', onclick: refuse })
  const short = yes.length < 3 && yes[0]?.label.length < 26
  const picks = el('div', { class: 'picks' }, short ? el('div', { class: 'two' }, refusal, say(yes[0], 'main')) : yes[0] && say(yes[0], 'main'),
    yes.slice(1).map(o => say(o, short ? 'also' : 'quiet')), !short && refusal)
  const note = el('div', { class: 'note', hidden: true }, word, el('div', { class: 'two' },
    el('button', { class: 'quiet', text: 'Back', onclick: () => { note.hidden = true; picks.hidden = false; refusal.focus() } }),
    el('button', { class: 'main', text: 'Send no', onclick: () => send({ option: no.n, note: word.value.trim() }) })))
  return [note, picks]
}

// questions are those of the agent, each with its choices and room for other words.
function questions(q, send) {
  const parts = q.parts.map((p, n) => {
    const kind = p.multi ? 'checkbox' : 'radio'
    const choices = (p.options || []).map(o => el('input', { type: kind, name: 'part' + n, value: o.label, onchange: () => { if (!p.multi) other.value = ''; look() } }))
    const other = el('textarea', { class: 'line', rows: 1, 'aria-label': 'Something else', placeholder: choices.length ? 'Something else' : 'Your answer',
      oninput: () => { if (!p.multi && other.value.trim()) choices.forEach(c => { c.checked = false }); look() } })
    const said = () => ({ header: p.header, question: p.question, selected: choices.filter(c => c.checked).map(c => c.value), custom: other.value.trim() })
    return { said, view: el('fieldset', {}, el('legend', { text: p.question }), choices.length > 0 && el('div', { class: 'items' }, choices.map((c, i) =>
      el('label', {}, c, el('span', {}, p.options[i].label, p.options[i].description && el('span', { class: 'foot', text: p.options[i].description }))))), other) }
  })
  const go = el('button', { class: 'main', text: 'Send', disabled: true, onclick: () => send({ answers: parts.map(p => p.said()) }) })
  const look = () => { go.disabled = !parts.every(p => { const a = p.said(); return a.selected.length || a.custom }) }
  return [el('div', { class: 'what parts' }, parts.map(p => p.view)), go]
}

// answeredElsewhere says so for a moment, when a question goes away that was still to be answered.
export function answeredElsewhere(why = 'This was answered elsewhere.') {
  const tip = $('#tip'), said = el('div', { class: 'tip', role: 'status' }, el('b', { text: why }))
  tip.replaceChildren(said)
  setTimeout(() => said.remove(), 5000)
}
