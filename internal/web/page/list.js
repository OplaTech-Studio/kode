// The list of the sessions, and the sheet that begins a new one.
import { $, agree, ago, asksAgain, el, icon, named, sends, sheet, unheardOf, until, was, wide } from './ui.js'
import { ask } from './api.js'
import { newKey } from './send.js'
import { modes } from './chat.js'
import { commandMenu, menuKey, suggest } from './commands.js'
import { teamRow } from './team.js'

// waits is when a session goes on by itself that does nothing until then, and why it waits.
const waits = r => r.state === 'works' && /^((?:goes on|looks again) at \d+:\d+): (.*)/s.exec(r.now)

const today = r => new Date(r.when).toDateString() === new Date().toDateString() || Date.now() - r.when < 6 * 36e5 // or before midnight, in the same night
// unmet is that the goal of a session was stopped. It is not done, though nothing waits for the user.
const unmet = r => r.state === 'done' && r.now.startsWith('goal stopped')

const parts = [
  ['Needs you', r => r.state === 'asks'],
  ['Working', r => r.state === 'works' && !waits(r)],
  ['Goes on later', waits],
  ['Stopped', r => unmet(r) && today(r)],
  ['Today', today],
  ['Earlier', () => true],
]

// known are the rows on the screen. They change in place: a new one under the finger would
// lose the tap.
const known = new Map()

const put = (e, text) => { if (e.textContent !== text) e.textContent = text }

function row(r, open) {
  let e = known.get(r.id)
  if (!e) {
    const [title, when, sign, now, place] = [el('b', { class: 'named' }), el('span', { class: 'foot num' }), el('span', { class: 'spin', 'aria-hidden': 'true' }), el('span'), el('span', { class: 'foot cut' })]
    e = { a: el('a', { class: 'row', href: '#chat/' + r.id }, title, when, el('span', { class: 'now' }, sign, now), place), title, when, sign, now, place }
    known.set(r.id, e)
  }
  named(e.title, r.title)
  put(e.when, ago(r.when))
  const [, later, why] = waits(r) || [] // in one line the reason would be cut
  const again = asksAgain(r.now)
  put(e.now, why || again || r.now.replace(/^goal (.*?) ?[;·] \/goal resume .*$/s, 'Goal $1') || (r.only ? 'Open in a terminal' : ''))
  e.next = again && (() => put(e.place, `${r.place} · ${unheardOf() ? was('asks again') : `asks again by itself ${r.next ? until(r.next) : ''}`.trim()}`))
  if (again) e.next()
  else put(e.place, later ? `${r.place} · ${unheardOf() ? was(later) : later}` : r.place)
  e.sign.hidden = r.state !== 'works' || !!later || unheardOf()
  e.now.className = 'cut ' + ({ asks: 'wants', wrong: 'wrong' }[r.state] || 'sub')
  if (r.id === open) e.a.setAttribute('aria-current', 'true')
  else e.a.removeAttribute('aria-current')
  return e.a
}

setInterval(() => known.forEach(e => e.next?.()), 1000)

const heads = new Map(parts.map(([name]) => [name, el('h2', { class: 'part', text: name })]))
const teams = new Map(), teamsHead = el('h2', { class: 'part', text: 'Active agent teams' })
const none = el('p', { class: 'none', text: 'No sessions yet. Start one here, or with kode on the computer.' })

// A row that moves away under a finger would lose the tap, or give it to another: while one is
// down the list waits, and takes its new order after the tap. What is longer than that is none.
let held = 0, late = null
const release = after => {
  clearTimeout(held)
  held = setTimeout(() => { held = 0; late?.() }, after)
}
$('#rows').addEventListener('pointerdown', () => release(2000))
for (const end of ['pointerup', 'pointercancel']) addEventListener(end, () => { if (held) release(0) })

// drawList shows the teams at work, and then rows in their groups. The group that needs the user
// comes first.
export function drawList(rows, open, team) {
  late = held ? () => drawList(rows, open, team) : null
  if (held) return
  const nav = $('#rows'), left = new Set(rows), out = [], asking = []
  for (const r of rows.filter(r => r.team)) {
    const e = teamRow(r, teams.get(r.id))
    teams.set(r.id, e)
    if (r.id === team || r.byTeam && r.id === open) e.a.setAttribute('aria-current', 'true')
    else e.a.removeAttribute('aria-current')
    if (r.byTeam) { // what the session wants is what the team waits for, and is answered there
      asking.push(e.a)
      left.delete(r)
      continue
    }
    if (!out.length) out.push(teamsHead)
    out.push(e.a)
  }
  for (const id of teams.keys()) if (!rows.some(r => r.id === id && r.team)) teams.delete(id)
  for (const [name, is] of parts) {
    const mine = rows.filter(r => left.has(r) && is(r)), first = asking.splice(0)
    if (!mine.length && !first.length) continue
    mine.forEach(r => left.delete(r))
    put(heads.get(name), unheardOf() ? { Working: 'Was working', 'Goes on later': 'Was to go on later' }[name] || name : name)
    out.push(heads.get(name), ...first, ...mine.map(r => row(r, open)))
  }
  if (!out.length) out.push(none)
  if (out.length !== nav.children.length || out.some((e, i) => nav.children[i] !== e)) {
    const focused = document.activeElement
    nav.replaceChildren(...out)
    if (nav.contains(focused)) focused.focus({ preventScroll: true })
    if (wide.matches) known.get(open)?.a.scrollIntoView({ block: 'nearest' }) // it moves to the top when it is written to
  }
  for (const id of known.keys()) if (!rows.some(r => r.id === id)) known.delete(id)
  const asks = rows.filter(r => r.state === 'asks').length
  document.title = asks ? `(${asks}) kode` : 'kode'
  if (asks) navigator.setAppBadge?.(asks).catch(() => {})
  else navigator.clearAppBadge?.().catch(() => {})
}

// openNew asks what a new session should do and where.
export async function openNew() {
  const want = el('textarea', { class: 'line', rows: 4, id: 'want', onkeydown: e => menuKey(e) || sends(() => start.click())(e) })
  const mode = el('select', { class: 'line', onchange: () => localStorage.setItem('draft:new-mode', mode.value) }, modes.map(([value, text]) => el('option', { value, text })))
  const kept = localStorage.getItem('draft:new-mode') // with the text, or a goal for the night would stop at its first question
  if (modes.some(([value]) => value === kept)) mode.value = kept
  const where = el('p', { class: 'foot' }), copies = new Set()
  const say = () => { where.textContent = copies.has(folder.value) ? 'kode works in a copy of the last commit, without what is not committed yet. Nothing changes in the folder itself until you apply it on the computer.' : 'kode works in the folder itself.' }
  const places = {}, commands = () => folder.value && suggest(places[folder.value] ||= { folder: folder.value }, want)
  const folder = el('select', { class: 'line', onchange: () => { say(); commands() } }), wrong = el('p', { class: 'err', role: 'alert' })
  const start = el('button', { class: 'main', text: 'Start' })
  start.onclick = async () => {
    const text = want.value.trim()
    if (!text) {
      wrong.textContent = 'Say what kode should do.'
      return want.focus()
    }
    start.disabled = true
    wrong.textContent = ''
    // One whose answer was lost may have begun: the same text in the same folder has the same key, also
    // when this sheet was closed meanwhile, or the page loaded anew.
    const last = JSON.parse(localStorage.getItem('starting') || '{}'), key = last.text === text && last.folder === folder.value ? last.key : newKey()
    localStorage.setItem('starting', JSON.stringify({ key, text, folder: folder.value }))
    const go = agreed => ask('start', { folder: folder.value, key, text, mode: mode.value, agreed })
    try {
      const { session } = await go('').catch(async problem => {
        if (problem.code !== 'confirm') throw problem
        if (await agree(problem.more)) return go(problem.more.title)
        openNew() // what was typed is kept
        throw problem
      })
      localStorage.removeItem('draft:new')
      localStorage.removeItem('draft:new-mode')
      localStorage.removeItem('starting')
      if (d.open) d.close()
      location.hash = 'chat/' + session
    } catch (problem) {
      wrong.textContent = problem.code === 'lost' && navigator.onLine ? 'kode did not answer, so this may have begun already. Tap Start again: it begins once.' : problem.message
    }
    start.disabled = false
  }
  want.value = localStorage.getItem('draft:new') || ''
  want.oninput = () => { localStorage.setItem('draft:new', want.value); commands() }
  const d = sheet('New session', el('div', {}, el('label', {}, 'What should kode do?', want), ...commandMenu('Start')), el('label', {}, 'Folder', el('span', { class: 'pick' }, folder, icon('down')), where), el('label', {}, 'Mode', el('span', { class: 'pick' }, mode, icon('down'))), wrong, start)
  want.focus()
  start.disabled = true // until there is a folder to begin in
  let folders
  while (!folders && d.open && want.isConnected) {
    try {
      folders = (await ask('folders')).folders
      wrong.textContent = ''
    } catch (problem) {
      wrong.textContent = problem.message
      if (problem.code !== 'lost') return
      await new Promise(done => setTimeout(done, 2000)) // the rest of the page comes back by itself, too
    }
  }
  if (folders) {
    start.disabled = false
    folder.replaceChildren(...folders.map(f => el('option', { value: f.path, text: folders.filter(o => o.name === f.name).length > 1 ? f.path : f.name })))
    folders.filter(f => f.copy).forEach(f => copies.add(f.path))
    if (folders.length) say()
    commands()
    if (!folders.length) {
      wrong.textContent = 'Start kode in a folder on the computer first, and say something to it. Then sessions can begin there from here.'
      start.disabled = true
    }
  }
}
