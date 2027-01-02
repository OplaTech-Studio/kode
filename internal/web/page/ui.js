// The small parts that every view uses. Nothing here or elsewhere makes HTML out of text:
// what a model, a file or a person wrote goes into the page as text only.

import axolotls from './axolotls.js'

export const $ = (what, from = document) => from.querySelector(what)
export const calm = matchMedia('(prefers-reduced-motion: reduce)')
export const wide = matchMedia('(min-width: 860px)')
export const mouse = matchMedia('(pointer: fine)') // and so most likely a keyboard

// named puts the name of a session into e. What kode has added to it because another one is called the
// same, such as " · 23:45", stands at the end and is never cut.
export function named(e, name) {
  if (e.textContent === name) return
  const [, rest, own] = /^(.+)( · [^·]{1,9})$/s.exec(name) || [0, name, '']
  e.replaceChildren(el('span', { class: 'cut', text: rest }), ...own ? [el('span', { text: own })] : [])
  e.title = name
}

let stopped = 0 // since when it is known that the computer does not answer, 0 while it does
// clock is the time for what goes on over there, which does not go on counting in that while.
export const clock = () => stopped || Date.now()
// unheardOf is that nobody knows what goes on there now: what the page says of it was so when it last heard.
export const unheardOf = () => stopped > 0
// was tells that of what goes on, or is to go on by itself.
export const was = text => text.replace(/^goes on/, 'was to go on').replace(/^looks again/, 'was to look again').replace(/^asks again/, 'was asking again')
export const stopClock = yes => { stopped = yes ? stopped || Date.now() : 0 }

// until says how long it is to a time over there. It does not count on while nothing is heard from there.
export const until = at => {
  const s = Math.max(0, Math.ceil((at - clock()) / 1000))
  return s > 60 ? `in ${Math.ceil(s / 60)} minutes` : s ? `in ${s} ${s === 1 ? 'second' : 'seconds'}` : 'now'
}

// asksAgain parts what a session says whose provider has refused: why, and that it tries again by itself.
export const asksAgain = said => {
  const [, why] = /^asks again(?: at [\d:]+)?: (.*)/s.exec(said) || []
  return why && why[0].toUpperCase() + why.slice(1)
}

// sends listens for the keys that send what is written: enter where there is a keyboard, and
// with ctrl or cmd everywhere.
export const sends = act => e => {
  if (e.key !== 'Enter' || e.isComposing || !(e.ctrlKey || e.metaKey) && (e.shiftKey || !mouse.matches)) return
  e.preventDefault()
  act()
}

// el makes an element. A prop that begins with "on" is a listener, "class" and "text" are what
// they say, false and null leave an attribute out, and the rest are attributes.
export function el(tag, props = {}, ...children) {
  const e = document.createElement(tag)
  for (const [name, value] of Object.entries(props)) {
    if (value === false || value === null || value === undefined) continue
    if (name.startsWith('on')) e.addEventListener(name.slice(2), value)
    else if (name === 'class') e.className = value
    else if (name === 'text') e.textContent = value
    else if (name === 'value') e.value = value
    else e.setAttribute(name, value === true ? '' : value)
  }
  e.append(...children.flat().filter(c => c !== null && c !== undefined && c !== false))
  return e
}

export const svg = (tag, props = {}, ...children) => {
  const e = document.createElementNS('http://www.w3.org/2000/svg', tag)
  for (const [name, value] of Object.entries(props)) if (value !== null && value !== undefined) e.setAttribute(name, value)
  e.append(...children)
  return e
}

const paths = {
  back: ['M15 5l-7 7 7 7'], plus: ['M12 5v14M5 12h14'], send: ['M12 19V6M6 11l6-6 6 6'], next: ['M9 6l6 6-6 6'], down: ['M6 9l6 6 6-6'],
  yes: ['M5 12.5l4.5 4.5L19 7.5'], no: ['M6 6l12 12M18 6L6 18'], more: ['M5 12h.01M12 12h.01M19 12h.01'], stop: ['M7 7h10v10H7z'],
  chat: ['M5 6.5h14v9H11l-4 3.5v-3.5H5z'],
  computer: ['M5 5h14v10H5z', 'M3 19h18'], copy: ['M9 9h11v11H9z', 'M15 5H4v11'],
  device: ['M9.5 3h5A2.5 2.5 0 0 1 17 5.5v13a2.5 2.5 0 0 1-2.5 2.5h-5A2.5 2.5 0 0 1 7 18.5v-13A2.5 2.5 0 0 1 9.5 3z', 'M11 18h2'],
}
export const icon = name => svg('svg', { class: 'i i-' + name, viewBox: '0 0 24 24', 'aria-hidden': 'true' }, ...paths[name].map(d => svg('path', { d })))

// The axolotls, from the same drawing that the terminal shows. kode itself has the pink one, and
// each agent of a team has one of the looks.
const spot = (rows, ink) => svg('svg', { viewBox: `0 0 ${Math.max(...rows.map(row => row.replace(/\.+$/, '').length))} ${rows.length}`, 'shape-rendering': 'crispEdges', 'aria-hidden': 'true' },
  ...rows.flatMap((row, y) => [...row.matchAll(/([A-Z])\1*/g)].map(run => svg('rect', { x: run.index, y, width: run[0].length + .02, height: 1.02, fill: ink[run[1]] }))))
export function draw(e, look = e.dataset.look) { e.replaceChildren(spot(axolotls.frames[look], axolotls.ink)) }
// pet is the axolotl of an agent. One that types has two pictures, which take turns.
export const pet = (look, pose) => {
  const f = axolotls.frames, rows = f[pose + '_a'] ? [f[pose + '_a'], f[pose + '_b']] : [f[pose] || f.idle]
  return el('span', { class: 'pet' + (rows[1] ? ' moves' : '') }, ...rows.map(r => spot(r, { ...axolotls.ink, ...axolotls.looks[look % axolotls.looks.length] })))
}
export const axolotl = (look = 'idle') => {
  const e = el('span', { class: 'axolotl', 'data-look': look })
  draw(e)
  return e
}
setInterval(() => {
  if (calm.matches || document.hidden) return
  const all = document.querySelectorAll('.axolotl[data-look=idle]')
  all.forEach(e => draw(e, 'blink'))
  setTimeout(() => all.forEach(e => draw(e)), 160)
}, 3800)

// sheet opens a panel over the page and returns it.
export function sheet(title, ...content) {
  const d = $('#sheet')
  if (d.open) d.close()
  d.replaceChildren(el('div', { class: 'sheet' },
    el('header', {}, el('h2', { id: 'sheet-title', text: title }), el('button', { class: 'icon', 'aria-label': 'Close', onclick: () => d.close() }, icon('no'))), ...content))
  d.onclick = e => { if (e.target === d) d.close() }
  d.showModal()
  return d
}

export const settle = 700 // milliseconds in which a tap cannot have been meant for what has just come

// sure asks once more before something that cannot be taken back from here.
export function sure(title, text, yes, act) {
  const wrong = el('p', { class: 'err', role: 'alert' })
  const d = sheet(title, el('p', { class: 'sub', text }), wrong, el('div', { class: 'two' }, el('button', { class: 'quiet', text: 'Cancel', onclick: () => d.close() }),
    el('button', { class: 'quiet danger', text: yes, onclick: async () => {
      try {
        await act()
        d.close()
      } catch (problem) {
        wrong.textContent = problem.message
      }
    } })))
  const now = $('.sheet', d)
  now.classList.add('early')
  setTimeout(() => now.classList.remove('early'), settle)
}

// agree asks what kode asks before it does something, and says whether the answer is yes.
export const agree = ({ title, asks, notes }) => new Promise(done => {
  const d = sheet(title, el('p', {}, el('b', { text: asks })), ...(notes || []).map(text => el('p', { class: 'sub', text })),
    el('div', { class: 'two' }, el('button', { class: 'quiet', text: 'No', onclick: () => d.close() }), el('button', { class: 'quiet', text: 'Yes', onclick: () => { done(true); d.close() } })))
  const now = $('.sheet', d)
  now.classList.add('early')
  setTimeout(() => now.classList.remove('early'), settle)
  const over = () => { // that of the sheet before this one comes late
    if (d.open) return
    d.removeEventListener('close', over)
    done(false)
  }
  d.addEventListener('close', over)
})

let shown = null, ofChat = false // the tip, and whether it is about the open conversation

// tip shows a line where the user looks.
export function tip(content, chat = false) {
  endTip()
  shown = el('div', { class: 'tip', role: 'status' }, ...content)
  ofChat = chat
  placeTip()
  return shown
}

export function endTip() {
  shown?.remove()
  shown = null
}

// placeTip puts the tip into the pane that is seen now.
export function placeTip() {
  if (!shown) return
  const inChat = $('#app').dataset.view === 'chat'
  if (ofChat && !inChat) return endTip()
  $(ofChat || inChat && !wide.matches ? '#tip-chat' : '#tip').append(shown)
}

// briefly is a tip about the open conversation that goes by itself.
export function briefly(text) {
  const mine = tip([el('b', { text })], true)
  setTimeout(() => { if (mine === shown) endTip() }, 5000)
  return mine
}

// copies is a button that puts what text returns on the clipboard. Over plain HTTP, as in a
// network at home, browsers have only the old way for that.
export const copies = (name, text) => {
  const b = el('button', { class: 'icon copy', 'aria-label': name, title: name, onclick: async () => {
    const ok = isSecureContext && navigator.clipboard ? await navigator.clipboard.writeText(text()).then(() => true, () => false) : copyOld(text())
    if (!ok) return briefly('The browser did not let kode copy this. Hold the text to select it.')
    b.replaceChildren(icon('yes'))
    b.setAttribute('aria-label', 'Copied')
    setTimeout(() => { b.replaceChildren(icon('copy')); b.setAttribute('aria-label', name) }, 1500)
  } }, icon('copy'))
  return b
}

function copyOld(text) {
  const from = document.activeElement, field = el('textarea', { class: 'unseen', readonly: true, value: text })
  document.body.append(field)
  field.select()
  field.setSelectionRange(0, text.length)
  const ok = document.execCommand('copy')
  field.remove()
  from?.focus()
  return ok
}

// ago is when something was, in as few words as a row has room for.
export function ago(when, now = Date.now()) {
  const at = new Date(when), minutes = Math.floor((now - at) / 60000)
  if (minutes < 1) return 'now'
  if (minutes < 60) return minutes + 'm'
  const day = new Date(now)
  if (at.toDateString() === day.toDateString()) return at.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false })
  if (now - at < 6 * 864e5) return at.toLocaleDateString([], { weekday: 'short' })
  return at.toLocaleDateString([], { day: 'numeric', month: 'short' })
}
