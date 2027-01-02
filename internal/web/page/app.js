import { $, axolotl, draw, el, endTip, icon, placeTip, stopClock, tip, wide } from './ui.js'
import { ask, kept, onSignedOut, onSlow } from './api.js'
import { openDoor } from './door.js'
import { openDevices } from './devices.js'
import { drawList, openNew } from './list.js'
import { onLost, openMore, show, take, talkOf, told, unheard } from './chat.js'
import { newKey } from './send.js'
import { invite, settled, startWorker } from './notify.js'
import { showTeam, takeBoard } from './team.js'
import version from './version.js'

document.querySelectorAll('.axolotl').forEach(e => draw(e))
for (const [button, name] of [['devices', 'device'], ['back', 'back'], ['backteam', 'back'], ['talkto', 'chat'], ['more', 'more'], ['fresh', 'plus']]) $('#' + button).append(icon(name))
$('#fresh').append('New session')

const page = newKey() // tells this page from others of the same device
let retry = 0, events = null, silent = 0, awaited = false, machine = 'this computer', rows = null, open = null, team = null, inside = false

let closed = false // the page was turned off over there, and has said so

// lost says on every pane that nothing is heard of the computer, and why.
function lost(yes) {
  const news = $('#machine').hidden !== yes
  $('#machine').hidden = yes
  $('#app').classList.toggle('still', yes)
  stopClock(yes)
  unheard(yes)
  if (news && rows) drawList(rows, open, team)
  const [what, more] = !navigator.onLine ? ['This device has no network', `What kode does on ${machine} goes on. This page comes back by itself, and what you type here is kept.`] : closed ? [`Turned off on ${machine}`, 'To go on here, turn it on again there: /remote-control in a session of kode, or kode web.']
    : [`${machine} is not answering`, 'It may be asleep. kode tries again by itself, and what you type here is kept.']
  document.querySelectorAll('.lost').forEach(e => e.textContent !== (yes ? what + more : '') && e.replaceChildren(...yes ? [el('div', { class: 'alert' }, el('b', { text: what }), el('span', { text: more }))] : []))
}

// offline is that the browser has no network and a request has found that true: a page of the computer
// itself goes on without one. It stays so whatever an old connection still says.
let offline = false, looking = false
async function look() {
  if (looking) return
  looking = true
  const none = !navigator.onLine && await ask('door', undefined, { quietly: true, time: 2000 }).then(() => false, () => !navigator.onLine)
  looking = false
  if (!inside || !none && !offline) return
  offline = none
  lost(none)
}

const heard = () => {
  awaited = closed = false
  clearTimeout(silent)
  silent = setTimeout(() => { lost(true); listen() }, 18000) // a beat comes every 8 seconds
  lost(offline)
  if (offline) look()
}

// expect says that the computer does not answer when nothing has come after patience, however
// often the page tries again meanwhile.
function expect(patience) {
  if (awaited) return
  awaited = true
  clearTimeout(silent)
  silent = setTimeout(() => lost(true), patience)
}

// listen hears what happens from now on, and first whatever has since the last time.
function listen(patience = 5000) {
  events?.close()
  expect(patience)
  if (!navigator.onLine) look() // a phone that wakes up is not told that it has lost it
  const about = new URLSearchParams({ page, front: document.hidden ? '' : '1' })
  // This request has no header of its own. Behind a proxy its address may be written down: over HTTPS,
  // which a proxy has, kode does not ask for what the page keeps.
  if (location.protocol === 'http:') about.set('kept', kept())
  if (team) {
    about.set('session', team)
    about.set('board', '1')
  } else if (open) {
    about.set('session', open)
    about.set('after', talkOf(open).place)
  }
  const mine = events = new EventSource('/api/events?' + about)
  mine.onopen = heard
  mine.onerror = async () => {
    if (mine !== events) return
    expect(5000)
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
  on('beat', b => { newer = b.page && b.page !== version ? b.page : '' })
  on('closed', () => {
    closed = true
    mine.close()
    expect(3000) // another session may go on with the page at once
    setTimeout(() => { if (mine === events) listen(3000) }, 1500)
  })
  on('device', d => note(`${d.name} has signed in`))
  on('talk', (t, place) => take(t, t.more ? '' : place))
  on('board', b => takeBoard(b, rows?.find(r => r.id === team)?.place))
  on('list', l => {
    rows = l.sessions
    drawList(rows, open, team)
    told(here())
    settled(rows)
    if (!open && !team && wide.matches && rows.length && !location.hash) location.replace('#chat/' + rows[0].id)
  })
}

// renew loads the page anew when a newer kode has another one: somebody who opens it from their home
// screen has no other way to get it. It is asked for when nobody looks at the page or as they go on to
// another view, and does nothing while an answer is half typed. Drafts are kept.
let newer = '' // the version that kode has, when it is not this one
function renew() {
  const last = JSON.parse(sessionStorage.getItem('renewed') || '{}')
  if (!newer || $('#sheet').open || [...document.querySelectorAll('.ask textarea')].some(e => e.value) || last.to === newer && Date.now() - last.at < 60000) return false
  sessionStorage.setItem('renewed', JSON.stringify({ to: newer, at: Date.now() })) // the worker may still have the old one
  location.reload()
  return true
}

// here is the row of the open session, null when the list does not have it, and undefined as long
// as there is no list.
const here = () => rows ? rows.find(r => r.id === open) || null : undefined

// note says that something has happened, until the user has seen it.
const note = text => tip([el('b', { text }), el('p', { class: 'sub', text: 'If that was not you, sign it out under Devices.' }),
  el('div', {}, el('button', { class: 'link', text: 'Devices', onclick: () => { endTip(); openDevices(leave) } }), el('button', { class: 'link', text: 'OK', onclick: endTip }))])

// scanned takes the code of a link out of the address. It is there once, and in no history or log.
// The link of /remote-control names a session behind it, which opens once the device is in.
let wanted = ''
function scanned() {
  const link = /^#([A-Za-z0-9-]{8,9})(?:\/([\w-]+))?$/.exec(location.hash)
  if (!link) return ''
  history.replaceState(null, '', location.pathname)
  if (link[2] && inside) location.replace('#chat/' + link[2])
  else wanted = link[2] || ''
  return link[1].toUpperCase().replace(/-/g, '')
}

let place = 0 // of the view on the screen among those of the history, which are numbered

function route() {
  const code = scanned()
  if (!inside) return code && start('', code) // a link that was opened where the sign-in stands already
  // Somebody who goes back with a sheet open wants to be rid of the sheet.
  const came = history.state?.place
  if (came && came !== place && $('#sheet').open) {
    $('#sheet').close()
    return history.go(came < place ? 1 : -1)
  }
  place = came || place + 1
  if (!came) history.replaceState({ place }, '')
  if (renew()) return
  const [view, id] = location.hash.slice(1).split('/')
  const now = view === 'chat' && id ? decodeURIComponent(id) : null, nowTeam = view === 'team' && id ? decodeURIComponent(id) : null
  $('#app').dataset.view = nowTeam ? 'team' : now ? 'chat' : 'list'
  $('#list').inert = !wide.matches && !!(now || nowTeam)
  $('#chat').inert = !now
  $('#team').inert = !nowTeam
  if (now !== open || nowTeam !== team || !events) {
    if ($('#sheet').open) $('#sheet').close() // it was about what the user has left
    if (nowTeam !== team) showTeam(nowTeam)
    open = now
    team = nowTeam
    show(open)
    if (rows) drawList(rows, open, team)
    told(here())
    listen()
  }
  placeTip()
}

function enter() {
  inside = true
  if (wanted) history.replaceState(null, '', '#chat/' + wanted)
  wanted = ''
  $('#app').hidden = false
  $('#machine').replaceChildren(el('span', { class: 'dot' }), `${machine}, connected`)
  route()
}

// welcome says to somebody who has just signed in how they hear from kode. It stands in the list until
// they have read it, and never over a conversation: there a question may wait for them.
function welcome() {
  const how = invite()
  $('#welcome')?.remove()
  if (how) $('#tip').before(el('div', { class: 'tip', id: 'welcome' }, el('b', { text: 'Hear from kode when it needs you' }), el('p', { class: 'sub', text: how.says }),
    el('div', {}, how.devices && el('button', { class: 'link', text: 'Devices', onclick: () => openDevices(leave) }), el('button', { class: 'link', text: 'Got it', onclick: () => $('#welcome').remove() }))))
}

function leave(why) {
  inside = false
  rows = null
  events?.close()
  events = null
  awaited = false
  clearTimeout(silent)
  if ($('#sheet').open) $('#sheet').close()
  start(why)
}

let starts = 0 // calls of start, of which the last one alone may draw: what is typed by then would be gone

async function start(why, code = scanned()) {
  clearTimeout(retry)
  const mine = ++starts
  const slowly = setTimeout(() => {
    if (!$('#app').hidden || $('#door').children.length) return
    $('#door').hidden = false
    $('#door').replaceChildren(el('div', { class: 'in' }, axolotl(), el('p', { class: 'sub', role: 'status', text: 'Connecting to your computer' })))
  }, 700)
  try {
    const door = await ask('door', undefined, { quietly: true, time: 8000 })
    if (mine !== starts) return
    machine = door.machine
    if (door.signedIn) {
      $('#door').hidden = true
      return enter()
    }
    openDoor({ machine, code, ended: code && !door.codeOpen, why: typeof why === 'string' && why, then: () => { enter(); welcome() } })
  } catch (problem) {
    if (mine !== starts) return
    retry = setTimeout(() => start('', code), 5000)
    if ($('#door .away')) return // it stands there already
    $('#door').hidden = false
    $('#door').replaceChildren(el('div', { class: 'in away' }, axolotl('error'), el('h1', { text: navigator.onLine ? 'kode is not answering' : 'No network' }),
      el('p', { class: 'sub', text: problem.code === 'lost' && navigator.onLine ? 'The computer may be asleep, or the page is turned off there: /remote-control in a session of kode turns it on, or kode web. It goes on by itself here.' : problem.message }),
      el('button', { class: 'main', text: 'Try again', onclick: () => start('', code) })))
  } finally {
    clearTimeout(slowly)
  }
}

onSignedOut(() => leave('This device is signed out.'))
onSlow(() => { if (inside) listen(1500) })
onLost(() => { if (inside) listen() })
$('#devices').onclick = () => openDevices(leave)
$('#fresh').onclick = openNew
$('#more').onclick = openMore
$('#backteam').onclick = () => { location.hash = '' }
$('#talkto').onclick = () => { if (team) location.hash = 'chat/' + encodeURIComponent(team) }
$('#back').onclick = () => { location.hash = '' }
addEventListener('hashchange', route)
setInterval(() => { if (inside && rows) drawList(rows, open, team) }, 30000) // "now" becomes "1m"
wide.addEventListener('change', route)
// A phone that was asleep has lost the connection and does not say so.
document.addEventListener('visibilitychange', () => {
  if (!inside || renew()) return
  if (document.hidden) ask('front', { page, front: false }, { quietly: true, last: true }).catch(() => {})
  listen() // a phone may not come to it any more, so the line above says it too
})
addEventListener('offline', () => { if (inside) look() })
addEventListener('online', () => {
  if (!inside) return
  awaited = offline = false
  lost(false)
  listen()
})
// On a phone the keyboard covers the page: the height follows what is left.
visualViewport?.addEventListener('resize', () => {
  if (visualViewport.scale > 1.01) return // the user looks closer
  document.documentElement.style.setProperty('--high', visualViewport.height + 'px')
  scrollTo(0, 0)
  // The answer that is being typed may lie below what is left of the question, which gets its new height
  // first.
  const typing = document.activeElement?.closest('.ask textarea')
  if (typing) setTimeout(() => [typing.closest('.note'), typing].forEach(e => e?.scrollIntoView({ block: 'nearest' })), 50)
})
startWorker(session => { location.hash = 'chat/' + session })
start()
