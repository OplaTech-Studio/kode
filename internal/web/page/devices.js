import { ago, applyTheme, el, getTheme, sheet, sure } from './ui.js'
import { ask } from './api.js'
import { notifySwitch } from './notify.js'

const past = when => when === 'now' ? 'now' : /^\d+m$/.test(when) ? when + ' ago' : /^\d{1,2}:\d{2}/.test(when) ? 'at ' + when : 'on ' + when
const seen = d => {
  const when = ago(d.seen), now = d.this ? 'This device' : when === 'now' ? 'Here now' : 'Last seen ' + past(when)
  return now + ', signed in ' + past(ago(d.created))
}

// openDevices shows appearance, notifications, and signed-in devices.
export async function openDevices(left) {
  const seg = el('div', { class: 'segmented', role: 'group', 'aria-label': 'Appearance' })
  const drawSeg = () => {
    const cur = getTheme()
    seg.replaceChildren(...[['system', 'System'], ['light', 'Light'], ['dark', 'Dark']].map(([val, label]) => el('button', {
      type: 'button',
      class: 'seg-btn',
      'aria-pressed': String(cur === val),
      text: label,
      onclick: () => { applyTheme(val); drawSeg() },
    })))
  }
  drawSeg()

  const list = el('div', { class: 'sheet-list', 'aria-busy': 'true' })
  const wrong = el('p', { class: 'err', role: 'alert' })
  sheet('Devices & appearance',
    el('p', { class: 'sheet-label', text: 'Appearance' }),
    seg,
    el('p', { class: 'sheet-label', text: 'Notifications' }),
    notifySwitch(text => { wrong.textContent = text }),
    el('p', { class: 'sheet-label', text: 'Signed-in devices' }),
    list,
    wrong,
    el('p', { class: 'sheet-sub' }, 'Lost a device? Sign it out here or with ', el('code', { text: 'kode web' }), ' on the computer. From then on it opens nothing here.'))

  const out = d => async e => {
    if (d.this) return sure('Sign out this device?', 'To come back you need a new code from the computer.', 'Sign out', async () => {
      await ask('devices/sign-out', { id: d.id })
      left('This device is signed out.')
    })
    e.target.disabled = true
    try {
      await ask('devices/sign-out', { id: d.id })
    } catch (problem) {
      if (problem.code !== 'gone') wrong.textContent = problem.message
    }
    await fill()
  }

  async function fill() {
    try {
      const { devices } = await ask('devices')
      list.replaceChildren(...devices.map(d => el('div', { class: 'device-row' },
        el('span', { class: 'sheet-option-text' },
          el('span', { text: d.name }),
          el('span', { class: 'sheet-option-desc', text: seen(d) })),
        el('button', { type: 'button', class: 'device-signout', text: 'Sign out', 'aria-label': 'Sign out ' + d.name, onclick: out(d) }))))
      list.removeAttribute('aria-busy')
    } catch (problem) {
      wrong.textContent = problem.message
    }
  }
  await fill()
}
