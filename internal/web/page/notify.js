// Notifications: the worker that shows them, and the switch of this device.
import { el } from './ui.js'
import { ask } from './api.js'

const worker = () => navigator.serviceWorker?.getRegistration()
const home = matchMedia('(display-mode: standalone)').matches || navigator.standalone
const apple = /iPhone|iPad/.test(navigator.userAgent) || navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1

// startWorker has the browser keep the page for a time without a network. opened is called
// with the session of a notification that was tapped.
export async function startWorker(opened) {
  if (!navigator.serviceWorker) return // without HTTPS there is none
  navigator.serviceWorker.addEventListener('message', e => { if (e.data?.open) opened(e.data.open) })
  await navigator.serviceWorker.register('/worker.js').catch(() => {})
}

// settled takes the notifications away that nobody needs any more.
export async function settled(rows) {
  const shown = await (await worker())?.getNotifications() || []
  for (const n of shown) {
    const row = rows.find(r => r.id === n.tag)
    if (!row || row.state === 'works' || row.state !== 'asks' && !document.hidden) n.close()
  }
}

// why says why this browser cannot have notifications, or nothing when it can.
function why() {
  if (!isSecureContext) return 'They need HTTPS: open kode over Tailscale, or an address of your own.'
  if (apple && !home) return 'Works once kode is on the Home Screen: Share, then Add to Home Screen.'
  if (!window.PushManager || !navigator.serviceWorker) return 'This browser has none.'
  if (Notification.permission === 'denied') return 'They are blocked for kode in the settings of this browser.'
  return ''
}

// invite says how this browser comes to have them, and nothing where it cannot.
export function invite() {
  if (!why()) return Notification.permission === 'granted' ? null : { says: 'Switch its notifications on under Devices.', devices: true }
  return isSecureContext && apple && !home ? { says: 'Tap Share in Safari, then Add to Home Screen, and open kode from there.' } : null
}

const bytes = text => Uint8Array.from(atob(text.replace(/-/g, '+').replace(/_/g, '/')), c => c.charCodeAt(0))
const text = buffer => btoa(String.fromCharCode(...new Uint8Array(buffer))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')

async function turnOn(key) {
  if (await Notification.requestPermission() !== 'granted') throw new Error('The browser does not allow them.')
  const own = await navigator.serviceWorker.ready
  const before = await own.pushManager.getSubscription()
  if (before) await before.unsubscribe() // it may be bound to the key of another kode
  const s = await own.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: bytes(key) })
  await ask('notifications', { endpoint: s.endpoint, key: text(s.getKey('p256dh')), secret: text(s.getKey('auth')) })
}

async function turnOff() {
  await ask('notifications', {})
  const s = await (await worker())?.pushManager.getSubscription()
  await s?.unsubscribe()
}

// notifySwitch turns the notifications of this device on and off. wrong shows what went wrong.
export function notifySwitch(wrong) {
  const no = why()
  const note = el('span', { class: 'foot', text: no || 'When a session has a question, or long work is done.' })
  const box = el('input', { type: 'checkbox', disabled: true })
  let key
  box.onchange = async () => {
    const on = box.checked
    box.disabled = true
    wrong('')
    try {
      await (on ? turnOn(key) : turnOff())
    } catch (problem) {
      box.checked = !on
      wrong(problem.message || 'The push service of this browser does not answer.')
    }
    box.disabled = false
  }
  if (!no) {
    ask('notifications').then(async said => {
      key = said.key
      box.checked = said.on && Notification.permission === 'granted' && !!await (await worker())?.pushManager.getSubscription()
      box.disabled = false
    }, problem => wrong(problem.message))
  }
  return el('div', { class: 'items' }, el('label', {}, el('span', {}, 'Tell me when kode needs me', note), box))
}
