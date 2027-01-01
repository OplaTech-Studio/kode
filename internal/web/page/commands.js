// The models and the commands that a session offers, and the list of commands over the field.
import { $, el } from './ui.js'
import { ask } from './api.js'

// offersOf fetches them once for a conversation t, and calls then with them each time it is asked.
export async function offersOf(t, then) {
  try {
    t.offers ||= ask('offers?session=' + encodeURIComponent(t.id), undefined, { quietly: true })
    then(await t.offers)
  } catch {
    t.offers = null // the next time, perhaps
  }
}

let at = 0, shown = [] // the command under the cursor, and those in the list
let chosen = '' // from the list, which does not open again for it

const field = () => $('#text')
const menu = () => $('#menu')

// commandMenu makes the list, which stands empty until a command is typed, and the line that says what
// comes after one was chosen.
export const commandMenu = () => [el('div', { id: 'menu', role: 'listbox', 'aria-label': 'Commands', hidden: true }), el('p', { class: 'foot', id: 'next', role: 'status' })]

// suggest shows what fits to the beginning of a command in the field, and nothing for other text.
export function suggest(t) {
  const typed = /^\/(\S*)$/.exec(field()?.value || '')
  if ($('#next') && field()?.value.trim() !== chosen) $('#next').textContent = ''
  if (!typed || typed[0] === chosen) return close()
  chosen = ''
  offersOf(t, ({ commands }) => {
    const now = /^\/(\S*)$/.exec(field()?.value || '')
    if (!now || !menu()) return close()
    const word = now[1].toLowerCase(), all = commands || []
    const names = all.filter(c => c.name.toLowerCase().startsWith(word)), others = all.filter(c => !names.includes(c) && word && c.name.toLowerCase().includes(word))
    shown = names.concat(others).slice(0, 60)
    at = 0
    draw()
  })
}

function close() {
  shown = []
  if (!menu()) return
  menu().hidden = true
  field()?.removeAttribute('aria-activedescendant')
}

function draw() {
  const e = menu()
  e.hidden = !shown.length
  if (e.hidden) return close()
  e.replaceChildren(...shown.map((c, i) => el('div', { role: 'option', id: 'command-' + i, 'aria-selected': String(i === at), onpointerdown: event => event.preventDefault(), onclick: () => choose(c) },
    el('b', { class: 'cut', text: '/' + c.name }), c.takes && el('span', { class: 'foot cut', text: c.takes }), el('span', { class: 'sub does', text: c.does || '' }))))
  field().setAttribute('aria-controls', 'menu')
  field().setAttribute('aria-activedescendant', 'command-' + at)
  e.children[at].scrollIntoView({ block: 'nearest' })
}

// choose puts a command into the field. Nothing is sent by that, and it says so.
function choose(c) {
  const text = field()
  chosen = '/' + c.name
  text.value = chosen + (c.takes ? ' ' : '')
  text.dispatchEvent(new Event('input'))
  text.focus()
  $('#next').textContent = c.takes ? `Add ${c.takes}, then tap Send.` : 'Send runs it.'
}

// menuKey does what a key does in the open list, and reports whether it was for the list.
export function menuKey(e) {
  if (!shown.length || menu()?.hidden || e.isComposing) return false
  const typed = field().value.slice(1)
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') at = (at + (e.key === 'ArrowDown' ? 1 : shown.length - 1)) % shown.length
  else if (e.key === 'Tab' && !e.shiftKey || e.key === 'Enter' && !e.shiftKey && shown[at].name !== typed) {
    e.preventDefault()
    choose(shown[at])
    return true
  } else if (e.key === 'Escape') {
    e.stopPropagation()
    close()
    return true
  } else return false
  e.preventDefault()
  draw()
  return true
}
