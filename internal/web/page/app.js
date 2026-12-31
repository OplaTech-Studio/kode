import { $, axolotl, draw, el, icon, wide } from './ui.js'
import { ask, kept, onSignedOut } from './api.js'
import { openDoor } from './door.js'
import { openDevices } from './devices.js'
import { drawList, openNew } from './list.js'
import { openMore, show, take, talkOf, told } from './chat.js'
import { newKey } from './send.js'
import { settled, startWorker } from './notify.js'

document.querySelectorAll('.axolotl').forEach(e => draw(e))
for (const [button, name] of [['devices', 'device'], ['back', 'back'], ['more', 'more'], ['fresh', 'plus']]) $('#' + button).append(icon(name))
$('#fresh').append('New session')

const page = newKey() // tells this page from others of the same device
let retry = 0, events = null, silent = 0, machine = 'this computer', rows = [], open = null, inside = false

// lost says on both panes that the computer does not answer.
function lost(yes) {
  $('#machine').hidden = yes
  document.querySelectorAll('.lost').forEach(e => e.replaceChildren(...yes ? [el('div', { class: 'alert' }, el('b', { text: `${machine} is not answering` }),
    el('span', { text: 'It may be asleep. kode tries again by itself, and what you type here is kept.' }))] : []))
}

const heard = () => {
  clearTimeout(silent)
  silent = setTimeout(() => { lost(true); listen() }, 45000) // a beat comes every 20 seconds
  lost(false)
}

// listen hears what happens from now on, and first whatever has since the last time.
function listen() {
  events?.close()
  clearTimeout(silent)
  silent = setTimeout(() => lost(true), 5000)
  const about = new URLSearchParams({ page, kept: kept(), front: document.hidden ? '' : '1' })
  if (open) {
    about.set('session', open)
    about.set('after', talkOf(open).place)
  }
  const mine = events = new EventSource('/api/events?' + about)
  mine.onopen = heard
  mine.onerror = async () => {
    if (mine !== events) return
    clearTimeout(silent)
    silent = setTimeout(() => lost(true), 5000)
    // An event stream does not say why it ended: this device may be signed out.
    if (mine.readyState === EventSource.CLOSED) {
      await ask('devices').catch(() => {})
      if (mine === events) setTimeout(() => { if (mine === events) listen() }, 2000)
    }
  }
  const on = (kind, f) => mine.addEventListener(kind, e => {
    if (mine !== events) return
    heard()
    f(JSON.parse(e.data), e.lastEventId)
  })
  on('beat', () => {})
  on('device', d => note(`${d.name} has signed in`))
  on('talk', (t, place) => take(t, t.more ? '' : place))
  on('list', l => {
    rows = l.sessions
    drawList(rows, open)
    told(rows.find(r => r.id === open))
    settled(rows)
    if (!open && wide.matches && rows.length && !location.hash) location.replace('#chat/' + rows[0].id)
  })
}

// note shows a line for a moment.
function note(text) {
  const tip = $('#tip')
  tip.replaceChildren(el('div', { class: 'tip', role: 'status' }, el('b', { text }), el('p', { class: 'sub', text: 'If that was not you, sign it out under Devices.' }),
    el('div', {}, el('button', { class: 'link', text: 'Devices', onclick: () => openDevices(leave) }), el('button', { class: 'link', text: 'OK', onclick: () => tip.replaceChildren() }))))
}

function route() {
  if (!inside) return
  const [view, id] = location.hash.slice(1).split('/')
  const now = view === 'chat' && id ? decodeURIComponent(id) : null
  $('#app').dataset.view = now ? 'chat' : 'list'
  $('#list').inert = !wide.matches && !!now
  $('#chat').inert = !now
  if (now !== open || !events) {
    open = now
    show(open)
    drawList(rows, open)
    told(rows.find(r => r.id === open))
    listen()
  }
}

function enter() {
  inside = true
  $('#app').hidden = false
  $('#machine').replaceChildren(el('span', { class: 'dot' }), `${machine}, connected`)
  route()
}

function leave() {
  inside = false
  events?.close()
  events = null
  clearTimeout(silent)
  if ($('#sheet').open) $('#sheet').close()
  start()
}

async function start() {
  // The code is in the address once, and in no history or log.
  const scanned = /^#[A-Za-z0-9-]{8,9}$/.test(location.hash) ? location.hash.slice(1).toUpperCase().replace(/-/g, '') : ''
  if (scanned) history.replaceState(null, '', location.pathname)
  try {
    const door = await ask('door', undefined, { quietly: true, time: 8000 })
    machine = door.machine
    if (door.signedIn) {
      $('#door').hidden = true
      return enter()
    }
    openDoor({ machine, code: scanned, ended: scanned && !door.codeOpen, then: enter })
  } catch (problem) {
    clearTimeout(retry)
    retry = setTimeout(start, 5000)
    if ($('#door .away')) return // it stands there already
    $('#door').hidden = false
    $('#door').replaceChildren(el('div', { class: 'in away' }, axolotl('error'), el('h1', { text: 'kode is not answering' }),
      el('p', { class: 'sub', text: problem.code === 'lost' ? 'The computer may be asleep, or kode web is not running there. This page goes on by itself once it answers.' : problem.message }),
      el('button', { class: 'main', text: 'Try again', onclick: start })))
  }
}

onSignedOut(leave)
$('#devices').onclick = () => openDevices(leave)
$('#fresh').onclick = openNew
$('#more').onclick = openMore
$('#back').onclick = () => { location.hash = '' }
addEventListener('hashchange', route)
setInterval(() => { if (inside && rows.length) drawList(rows, open) }, 30000) // "now" becomes "1m"
wide.addEventListener('change', route)
// A phone that was asleep has lost the connection and does not say so.
document.addEventListener('visibilitychange', () => {
  if (!inside) return
  if (document.hidden) ask('front', { page, front: false }, { quietly: true, last: true }).catch(() => {})
  listen() // a phone may not come to it any more, so the line above says it too
})
addEventListener('online', () => { if (inside) listen() })
// On a phone the keyboard covers the page: the height follows what is left.
visualViewport?.addEventListener('resize', () => {
  document.documentElement.style.setProperty('--high', visualViewport.height + 'px')
  scrollTo(0, 0)
})
startWorker(session => { location.hash = 'chat/' + session })
start()
