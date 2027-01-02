// The models and the commands that a session offers, and the list of commands over the field.
import { composes, el } from './ui.js'
import { ask } from './api.js'

// offersOf fetches them once for a conversation t, or a folder in which one may begin, and calls then
// with them each time it is asked.
export async function offersOf(t, then, onErr) {
  try {
    t.offers ||= ask(t.folder ? 'offers?folder=' + encodeURIComponent(t.folder) : 'offers?session=' + encodeURIComponent(t.id), undefined, { quietly: true })
    then(await t.offers)
  } catch (problem) {
    t.offers = null // the next time, perhaps
    onErr?.(problem)
  }
}

let at = 0, shown = [] // the command under the cursor, and those in the list
let chosen = '' // from the list, which does not open again for it

let field = null // in which was typed last
const near = what => field?.closest('.dock, dialog')?.querySelector(what)
const menu = () => near('.commands')

// commandMenu makes the list, which stands empty until a command is typed, and the line that says what
// comes after one was chosen: a tap on the button of that name.
export const commandMenu = (go = 'Send') => [el('div', { class: 'commands', id: 'menu' + go, role: 'listbox', 'aria-label': 'Commands', hidden: true }), el('p', { class: 'foot next', 'data-go': go, role: 'status' })]

// suggest shows what fits to the beginning of a command in the field of t, and nothing for other text.
export function suggest(t, text) {
  field = text
  const typed = /^\/(\S*)$/.exec(text.value), next = near('.next')
  if (next && text.value.trim() !== chosen) next.textContent = ''
  if (!typed || typed[0] === chosen) return close()
  chosen = ''
  offersOf(t, ({ commands }) => {
    const now = /^\/(\S*)$/.exec(text.value)
    if (field !== text || !menu()) return
    if (!now) return close()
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
  field.removeAttribute('aria-activedescendant')
}

function draw() {
  const e = menu()
  e.hidden = !shown.length
  if (e.hidden) return close()
  e.replaceChildren(...shown.map((c, i) => el('div', { role: 'option', id: e.id + i, 'aria-selected': String(i === at), onpointerdown: event => event.preventDefault(), onclick: () => choose(c) },
    el('b', { class: 'cut', text: '/' + c.name }), c.takes && el('span', { class: 'foot', text: c.takes }), el('span', { class: 'sub does', text: c.does || '' }))))
  field.setAttribute('aria-controls', e.id)
  field.setAttribute('aria-activedescendant', e.id + at)
  e.children[at].scrollIntoView({ block: 'nearest' })
}

// choose puts a command into the field. Nothing is sent by that, and it says so.
function choose(c) {
  const next = near('.next')
  chosen = '/' + c.name
  field.value = chosen + (c.takes ? ' ' : '')
  field.dispatchEvent(new Event('input'))
  field.focus()
  next.textContent = c.takes ? `Add ${c.takes}, then tap ${next.dataset.go}.` : `${next.dataset.go} runs it.`
}

// menuKey does what a key does in the open list, and reports whether it was for the list.
export function menuKey(e) {
  if (e.target !== field || !shown.length || menu()?.hidden || composes(e)) return false
  const typed = field.value.slice(1)
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') at = (at + (e.key === 'ArrowDown' ? 1 : shown.length - 1)) % shown.length
  else if (e.key === 'Tab' && !e.shiftKey || e.key === 'Enter' && !e.shiftKey && shown[at].name !== typed) {
    e.preventDefault()
    choose(shown[at])
    return true
  } else if (e.key === 'Escape') {
    e.stopPropagation()
    e.preventDefault() // it would close the sheet
    close()
    return true
  } else return false
  e.preventDefault()
  draw()
  return true
}
