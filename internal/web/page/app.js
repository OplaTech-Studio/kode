import { $, el, endTip, icon, initSheetGestures, makeAxo, placeTip, setupEdgeSwipe, stopClock, tip, wide } from './ui.js'
import { ask, forget, kept, onSignedOut, onSlow } from './api.js'
import { openDoor } from './door.js'
import { openDevices } from './devices.js'
import { clearList, drawList, openNew } from './list.js'
import { onLost, openMore, show, take, talkOf, told, unheard } from './chat.js'
import { newKey } from './send.js'
import { invite, settled, startWorker } from './notify.js'
import { openTeamCostSheet, showTeam, syncTeamRow, takeBoard, teamOffline } from './team.js'
import { openRecapMore, recapOffline, showRecap, syncRecapRow } from './recap.js'
import { initFileDrop } from './drop.js'
import version from './version.js'
import './keyboard.js'

initSheetGestures()
initFileDrop()
for (const [button, name] of [['fresh', 'plus'], ['devices', 'sliders'], ['back', 'back'], ['backteam', 'back'], ['backrecap', 'back'], ['recap-more', 'more'], ['talkto', 'chat'], ['more', 'more']]) $('#' + button).append(icon(name))

const page = newKey() // tells this page from others of the same device
let retry = 0, events = null, silent = 0, awaited = false, machine = 'this computer', rows = null, open = null, team = null, recapId = null, inside = false
let closed = false // the page was turned off over there, and has said so

// lost says on every pane that nothing is heard of the computer, and why.
function lost(yes) {
  const wasLost = $('#app').classList.contains('is-offline')
  $('#app').classList.toggle('still', yes)
  $('#app').classList.toggle('is-offline', yes)
  stopClock(yes)
  unheard(yes)
  if (wasLost !== yes && rows) drawList(rows, open || recapId, team, machine)
  if (wasLost !== yes && team) teamOffline()
  if (wasLost !== yes && recapId) recapOffline()
  const [what, more] = !navigator.onLine ? ['This device has no network', `What kode does on ${machine} goes on. This page comes back by itself, and what you type here is kept.`] : closed ? [`Turned off on ${machine}`, 'To go on here, turn it on again there: /remote-control in a session of kode, or kode web.']
    : [`${machine} is not answering`, 'It may be asleep. kode tries again by itself, and what you type here is kept.']
  const key = yes ? what + more : ''
  document.querySelectorAll('.lost').forEach(e => {
    if (e.dataset.key === key) return
    e.dataset.key = key
    e.replaceChildren(...yes ? [el('div', { class: 'offline-bar' },
      el('div', { class: 'offline-text' }, el('span', { class: 'offline-title', text: what }), el('span', { class: 'offline-sub', text: more })),
      el('button', { type: 'button', class: 'offline-retry', text: 'Reconnect', onclick: () => { if (!navigator.onLine) look(); listen(2000) } }))] : [])
  })
}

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
  silent = setTimeout(() => { lost(true); listen() }, 18000)
  lost(offline)
  if (offline) look()
}

function expect(patience) {
  if (awaited) return
  awaited = true
  clearTimeout(silent)
  silent = setTimeout(() => lost(true), patience)
}

function listen(patience = 5000) {
  events?.close()
  expect(patience)
  if (!navigator.onLine) look()
  const about = new URLSearchParams({ page, front: document.hidden ? '' : '1' })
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
    expect(3000)
    setTimeout(() => { if (mine === events) listen(3000) }, 1500)
  })
  on('device', d => note(`${d.name} has signed in`))
  on('talk', (t, place) => take(t, t.more ? '' : place))
  on('board', b => takeBoard(b, rows?.find(r => r.id === team)))
  on('list', l => {
    rows = l.sessions
    drawList(rows, open || recapId, team, machine)
    told(here())
    if (team) syncTeamRow(rows.find(r => r.id === team))
    if (recapId) syncRecapRow(rows.find(r => r.id === recapId))
    settled(rows)
    if (!open && !team && !recapId && wide.matches && rows.length && !location.hash) location.replace('#chat/' + encodeURIComponent(rows[0].id))
  })
}

let newer = ''
function renew() {
  const last = JSON.parse(sessionStorage.getItem('renewed') || '{}')
  if (!newer || $('#sheet').open || [...document.querySelectorAll('.ask textarea, .ask input[type="text"]')].some(e => e.value) || last.to === newer && Date.now() - last.at < 60000) return false
  sessionStorage.setItem('renewed', JSON.stringify({ to: newer, at: Date.now() }))
  location.reload()
  return true
}

const here = () => rows ? rows.find(r => r.id === open) || null : undefined

const note = text => tip([el('b', { text }), el('p', { class: 'sub', text: 'If that was not you, sign it out under Devices.' }),
  el('div', {}, el('button', { type: 'button', class: 'link', text: 'Devices', onclick: () => { endTip(); openDevices(leave) } }), el('button', { type: 'button', class: 'link', text: 'OK', onclick: endTip }))])

let wanted = ''
function scanned() {
  const link = /^#([A-Za-z0-9-]{8,9})(?:\/([\w-]+))?$/.exec(location.hash)
  if (!link) return ''
  history.replaceState(null, '', location.pathname)
  if (link[2] && inside) location.replace('#chat/' + encodeURIComponent(link[2]))
  else wanted = link[2] || ''
  return link[1].toUpperCase().replace(/-/g, '')
}

let place = 0

function route() {
  const code = scanned()
  if (!inside) return code && start('', code)
  const came = history.state?.place
  if (came && came !== place && $('#sheet').open) {
    $('#sheet').close()
    return history.go(came < place ? 1 : -1)
  }
  place = came || place + 1
  if (!came) history.replaceState({ place }, '')
  if (renew()) return
  const [view, id] = location.hash.slice(1).split('/')
  const decodeId = raw => { try { return decodeURIComponent(raw) } catch { return null } }
  const now = view === 'chat' && id ? decodeId(id) : null
  const nowTeam = view === 'team' && id ? decodeId(id) : null
  const nowRecap = view === 'recap' && id ? decodeId(id) : null
  $('#app').dataset.view = nowTeam ? 'team' : nowRecap ? 'recap' : now ? 'chat' : 'list'
  $('#list').inert = !wide.matches && !!(now || nowTeam || nowRecap)
  $('#chat').inert = !now
  $('#team').inert = !nowTeam
  $('#recap').inert = !nowRecap
  if (now !== open || nowTeam !== team || nowRecap !== recapId || !events) {
    if ($('#sheet').open) $('#sheet').close()
    if (nowTeam !== team) showTeam(nowTeam, rows?.find(r => r.id === nowTeam))
    if (nowRecap !== recapId) showRecap(nowRecap, rows?.find(r => r.id === nowRecap))
    open = now
    team = nowTeam
    recapId = nowRecap
    show(open)
    if (rows) drawList(rows, open || recapId, team, machine)
    told(here())
    listen()
  }
  placeTip()
}

function enter() {
  inside = true
  if (wanted) history.replaceState(null, '', '#chat/' + encodeURIComponent(wanted))
  wanted = ''
  $('#app').hidden = false
  route()
}

function welcome() {
  const how = invite()
  $('#welcome')?.remove()
  if (how) $('#tip').before(el('div', { class: 'tip', id: 'welcome' }, el('b', { text: 'Hear from kode when it needs you' }), el('p', { class: 'sub', text: how.says }),
    el('div', {}, how.devices && el('button', { type: 'button', class: 'link', text: 'Devices', onclick: () => openDevices(leave) }), el('button', { type: 'button', class: 'link', text: 'Got it', onclick: () => $('#welcome').remove() }))))
}

function leave(why) {
  inside = false
  rows = null
  open = null
  team = null
  recapId = null
  events?.close()
  events = null
  awaited = false
  clearTimeout(silent)
  if ($('#sheet').open) $('#sheet').close()
  show(null)
  showTeam(null)
  showRecap(null)
  clearList()
  if ($('#machine')) $('#machine').textContent = ''
  forget()
  start(why)
}

let starts = 0

async function start(why, code = scanned()) {
  clearTimeout(retry)
  const mine = ++starts
  const slowly = setTimeout(() => {
    if (!$('#app').hidden || $('#door').children.length) return
    $('#door').hidden = false
    $('#door').replaceChildren(el('div', { class: 'door-card in' }, el('div', { class: 'door-head' }, makeAxo('idle', 'axo-perch'), el('p', { class: 'door-sub', role: 'status', text: 'Connecting to your computer' }))))
  }, 700)
  try {
    const door = await ask('door', undefined, { quietly: true, time: 8000 })
    if (mine !== starts) return
    machine = door.machine
    if ($('#machine')) $('#machine').textContent = machine || ''
    if (door.signedIn) {
      $('#door').hidden = true
      return enter()
    }
    openDoor({ machine, code, ended: code && !door.codeOpen, why: typeof why === 'string' && why, then: () => { enter(); welcome() } })
  } catch (problem) {
    if (mine !== starts) return
    retry = setTimeout(() => start('', code), 5000)
    if ($('#door .away')) return
    $('#door').hidden = false
    $('#door').replaceChildren(el('div', { class: 'door-card in away' },
      el('div', { class: 'door-head' }, makeAxo('alert', 'axo-perch'), el('h1', { class: 'door-title', text: navigator.onLine ? 'kode is not answering' : 'No network' }),
        el('p', { class: 'door-sub', text: problem.code === 'lost' && navigator.onLine ? 'The computer may be asleep, or the page is turned off there: /remote-control in a session of kode turns it on, or kode web. It goes on by itself here.' : problem.message })),
      el('button', { type: 'button', class: 'btn btn-primary door-submit', text: 'Try again', onclick: () => start('', code) })))
  } finally {
    clearTimeout(slowly)
  }
}

setupEdgeSwipe([$('#chat'), $('#team'), $('#recap')], () => { location.hash = '' })

onSignedOut(() => leave('This device is signed out.'))
onSlow(() => { if (inside) listen(1500) })
onLost(() => { if (inside) listen() })
$('#devices').onclick = () => openDevices(leave)
$('#fresh').onclick = openNew
$('#more').onclick = openMore
$('#chat-head').onclick = () => { if (!$('#more').hidden) openMore() }
$('#backteam').onclick = () => { location.hash = '' }
$('#team-head').onclick = () => { if (team) location.hash = 'chat/' + encodeURIComponent(team) }
$('#team-cost').onclick = openTeamCostSheet
$('#talkto').onclick = () => { if (team) location.hash = 'chat/' + encodeURIComponent(team) }
$('#backrecap').onclick = () => { location.hash = '' }
$('#recap-head').onclick = () => { if (recapId) location.hash = 'chat/' + encodeURIComponent(recapId) }
$('#recap-more').onclick = () => openRecapMore(() => openDevices(leave))
$('#back').onclick = () => { location.hash = '' }
addEventListener('hashchange', route)
setInterval(() => { if (inside && rows) drawList(rows, open || recapId, team, machine) }, 30000)
wide.addEventListener('change', () => {
  route()
  if (inside && rows) drawList(rows, open || recapId, team, machine)
})
document.addEventListener('keydown', e => {
  if (!inside || $('#sheet').open || !wide.matches || !e.altKey) return
  if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return
  const links = [...document.querySelectorAll('#rows a.row')]
  if (!links.length) return
  e.preventDefault()
  const cur = links.findIndex(a => a.getAttribute('aria-current') === 'true')
  const step = e.key === 'ArrowDown' ? 1 : -1
  const next = links[(cur < 0 ? (step > 0 ? 0 : links.length - 1) : cur + step + links.length) % links.length]
  const href = next?.getAttribute('href')
  if (href) location.hash = href.slice(1)
})
document.addEventListener('visibilitychange', () => {
  if (!inside || renew()) return
  if (document.hidden) ask('front', { page, front: false }, { quietly: true, last: true }).catch(() => {})
  listen()
})
addEventListener('offline', () => { if (inside) look() })
addEventListener('online', () => {
  if (!inside) return
  awaited = offline = false
  lost(false)
  listen()
})
startWorker(session => { location.hash = 'chat/' + encodeURIComponent(session) })
start()
