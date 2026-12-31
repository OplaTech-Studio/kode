import { $, draw, el, icon } from './ui.js'
import { ask, onSignedOut } from './api.js'
import { openDoor } from './door.js'
import { openDevices } from './devices.js'

document.querySelectorAll('.axolotl').forEach(e => draw(e))
for (const [button, name] of [['devices', 'device'], ['back', 'back'], ['more', 'more'], ['fresh', 'plus']]) $('#' + button).append(icon(name))
$('#fresh').append('New session')

let events = null, machine = 'this computer'

// lost says on both panes that the computer does not answer.
function lost(yes) {
  $('#machine').hidden = yes
  document.querySelectorAll('.lost').forEach(e => e.replaceChildren(...yes ? [el('div', { class: 'alert' }, el('b', { text: `${machine} is not answering` }),
    el('span', { text: 'It may be asleep. kode tries again by itself, and what you type here is kept.' }))] : []))
}

function listen() {
  events?.close()
  let silent = setTimeout(() => lost(true), 5000)
  events = new EventSource('/api/events')
  events.onopen = () => {
    clearTimeout(silent)
    lost(false)
  }
  events.onerror = async () => {
    clearTimeout(silent)
    silent = setTimeout(() => lost(true), 5000)
    // An event stream does not say why it ended: this device may be signed out.
    if (events.readyState === EventSource.CLOSED) {
      await ask('devices').catch(() => {})
      if (events) setTimeout(listen, 2000)
    }
  }
  events.addEventListener('device', e => note(`${JSON.parse(e.data).name} has signed in`))
}

// note shows a line for a moment.
function note(text) {
  const tip = $('#tip')
  tip.replaceChildren(el('div', { class: 'tip', role: 'status' }, el('b', { text }), el('p', { class: 'sub', text: 'If that was not you, sign it out under Devices.' }),
    el('div', {}, el('button', { class: 'link', text: 'Devices', onclick: () => openDevices(leave) }), el('button', { class: 'link', text: 'OK', onclick: () => tip.replaceChildren() }))))
}

function enter() {
  $('#app').hidden = false
  $('#machine').replaceChildren(el('span', { class: 'dot' }), `${machine}, connected`)
  $('#rows').replaceChildren(el('p', { class: 'none', text: 'No sessions yet.' }))
  listen()
}

function leave() {
  events?.close()
  events = null
  if ($('#sheet').open) $('#sheet').close()
  start()
}

async function start() {
  // The code is in the address once, and in no history or log.
  const scanned = /^#[A-Za-z0-9-]{8,9}$/.test(location.hash) ? location.hash.slice(1).toUpperCase().replace(/-/g, '') : ''
  if (scanned) history.replaceState(null, '', location.pathname)
  try {
    const door = await ask('door', undefined, { quietly: true })
    machine = door.machine
    if (door.signedIn) return enter()
    openDoor({ machine, code: scanned, ended: scanned && !door.codeOpen, then: enter })
  } catch (problem) {
    $('#door').hidden = false
    $('#door').replaceChildren(el('div', { class: 'in' }, el('h1', { text: 'kode is not answering' }), el('p', { class: 'sub', text: problem.message }),
      el('button', { class: 'main', text: 'Try again', onclick: () => { $('#door').hidden = true; start() } })))
  }
}

onSignedOut(leave)
$('#devices').onclick = () => openDevices(leave)
// On a phone the keyboard covers the page: the height follows what is left.
visualViewport?.addEventListener('resize', () => {
  document.documentElement.style.setProperty('--high', visualViewport.height + 'px')
  scrollTo(0, 0)
})
start()
