// Notifications: the worker that shows them, and the switch of this device.
import { el } from './ui.js'
import { ask } from './api.js'

const worker = () => navigator.serviceWorker?.getRegistration()
const home = matchMedia('(display-mode: standalone)').matches || navigator.standalone
const apple = /iPhone|iPad/.test(navigator.userAgent) || navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1

export async function startWorker(opened) {
  if (!navigator.serviceWorker) return
  navigator.serviceWorker.addEventListener('message', e => { if (e.data?.open) opened(e.data.open) })
  await navigator.serviceWorker.register('/worker.js').catch(() => {})
}

export async function settled(rows) {
  const shown = await (await worker())?.getNotifications() || []
  for (const n of shown) {
    const row = rows.find(r => r.id === n.tag)
    if (!row || row.state === 'works' || row.state !== 'asks' && !document.hidden) n.close()
  }
}

function why() {
  if (!isSecureContext) return 'They need HTTPS: open kode over Tailscale, or an address of your own.'
  if (apple && !home) return 'Works once kode is on the Home Screen: Share, then Add to Home Screen.'
  if (!window.PushManager || !navigator.serviceWorker) return 'This browser has none.'
  if (Notification.permission === 'denied') return 'They are blocked for kode in the settings of this browser.'
  return ''
}

export function invite() {
  if (!why()) return Notification.permission === 'granted' ? null : { says: 'Switch its notifications on under Devices & appearance.', devices: true }
  return isSecureContext && apple && !home ? { says: 'Tap Share, then Add to Home Screen, and open kode from there.' } : null
}

const bytes = text => Uint8Array.from(atob(text.replace(/-/g, '+').replace(/_/g, '/')), c => c.charCodeAt(0))
const text = buffer => btoa(String.fromCharCode(...new Uint8Array(buffer))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')

async function turnOn(key) {
  if (await Notification.requestPermission() !== 'granted') throw new Error('The browser does not allow them.')
  const own = await navigator.serviceWorker.ready
  const before = await own.pushManager.getSubscription()
  if (before) await before.unsubscribe()
  const s = await own.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: bytes(key) })
  await ask('notifications', { endpoint: s.endpoint, key: text(s.getKey('p256dh')), secret: text(s.getKey('auth')) })
}

async function turnOff() {
  await ask('notifications', {})
  const s = await (await worker())?.pushManager.getSubscription()
  await s?.unsubscribe()
}

export function notifySwitch(wrong) {
  const no = why()
  const note = el('span', { class: 'sheet-option-desc', text: no || 'When a session has a question, or long work is done.' })
  const box = el('input', { type: 'checkbox', role: 'switch', class: 'switch-input', disabled: true })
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
  return el('label', { class: 'switch-row' },
    el('span', { class: 'sheet-option-text' }, el('span', { text: 'Notifications on this device' }), note),
    box,
    el('span', { class: 'switch-track', 'aria-hidden': 'true' }, el('span', { class: 'switch-thumb' })))
}
