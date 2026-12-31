// The list of the sessions, and the sheet that begins a new one.
import { $, ago, el, sheet } from './ui.js'
import { ask } from './api.js'
import { newKey } from './send.js'

const parts = [
  ['Needs you', r => r.state === 'asks'],
  ['Working', r => r.state === 'works'],
  ['Today', r => new Date(r.when).toDateString() === new Date().toDateString()],
  ['Earlier', () => true],
]

const now = r => ({
  asks: () => el('span', { class: 'wants cut', text: r.now }),
  works: () => [el('span', { class: 'spin', 'aria-hidden': 'true' }), el('span', { class: 'sub cut', text: r.now })],
  wrong: () => el('span', { class: 'wrong cut', text: r.now }),
  done: () => el('span', { class: 'sub cut', text: r.now || (r.only ? 'Open in a terminal' : '') }),
}[r.state] || (() => null))()

const row = (r, open) => el('a', { class: 'row', href: '#chat/' + r.id, 'aria-current': r.id === open ? 'true' : null },
  el('b', { class: 'cut', text: r.title }), el('span', { class: 'foot num', text: ago(r.when) }), el('span', { class: 'now' }, now(r)), el('span', { class: 'foot cut', text: r.place }))

// drawList shows rows in their groups. The group that needs the user comes first.
export function drawList(rows, open) {
  const nav = $('#rows'), focused = document.activeElement?.closest?.('#rows .row')?.getAttribute('href')
  const left = new Set(rows), out = []
  for (const [name, is] of parts) {
    const mine = rows.filter(r => left.has(r) && is(r))
    if (!mine.length) continue
    mine.forEach(r => left.delete(r))
    out.push(el('h2', { class: 'part', text: name }), ...mine.map(r => row(r, open)))
  }
  nav.replaceChildren(...out.length ? out : [el('p', { class: 'none', text: 'No sessions yet. Start one here, or with kode on the computer.' })])
  if (focused) nav.querySelector(`.row[href="${CSS.escape(focused)}"]`)?.focus({ preventScroll: true })
  const asks = rows.filter(r => r.state === 'asks').length
  document.title = asks ? `(${asks}) kode` : 'kode'
  if (asks) navigator.setAppBadge?.(asks).catch(() => {})
  else navigator.clearAppBadge?.().catch(() => {})
}

// openNew asks what a new session should do and where.
export async function openNew() {
  const want = el('textarea', { class: 'line', rows: 4, id: 'want' })
  const folder = el('select', { class: 'line' }), wrong = el('p', { class: 'err', role: 'alert' })
  const start = el('button', { class: 'main', text: 'Start' })
  const key = newKey()
  start.onclick = async () => {
    const text = want.value.trim()
    if (!text) return want.focus()
    start.disabled = true
    wrong.textContent = ''
    try {
      const { session } = await ask('start', { folder: folder.value, key, text })
      localStorage.removeItem('draft:new')
      d.close()
      location.hash = 'chat/' + session
    } catch (problem) {
      wrong.textContent = problem.message
    }
    start.disabled = false
  }
  want.value = localStorage.getItem('draft:new') || ''
  want.oninput = () => localStorage.setItem('draft:new', want.value)
  const d = sheet('New session', el('label', {}, 'What should kode do?', want), el('label', {}, 'Folder', folder), wrong, start)
  want.focus()
  try {
    const { folders } = await ask('folders')
    folder.replaceChildren(...folders.map(f => el('option', { value: f.path, text: folders.filter(o => o.name === f.name).length > 1 ? f.path : f.name })))
    if (!folders.length) {
      wrong.textContent = 'Open kode once in a folder on the computer. Then sessions can begin there from here.'
      start.disabled = true
    }
  } catch (problem) {
    wrong.textContent = problem.message
  }
}
