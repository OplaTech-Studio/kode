import { ago, el, icon, sheet } from './ui.js'
import { ask } from './api.js'
import { notifySwitch } from './notify.js'

const seen = d => {
  if (d.this) return 'This device'
  const when = ago(d.seen)
  return when === 'now' ? 'Here now' : 'Last seen ' + (/m$/.test(when) ? when + ' ago' : when)
}

// openDevices shows who is signed in, and signs them out.
export async function openDevices(left) {
  const list = el('div', { class: 'items', 'aria-busy': 'true' })
  const wrong = el('p', { class: 'err', role: 'alert' })
  sheet('Devices', list, wrong,
    el('p', { class: 'sub' }, 'Lost a device? Sign it out here or with ', el('code', { text: 'kode web' }), ' on the computer. It ends at once.'), notifySwitch(text => { wrong.textContent = text }))
  const out = d => async e => {
    e.target.disabled = true
    try {
      await ask('devices/sign-out', { id: d.id })
      if (d.this) return left()
    } catch (problem) {
      if (problem.code !== 'gone') wrong.textContent = problem.message
    }
    await fill()
  }
  async function fill() {
    try {
      const { devices } = await ask('devices')
      list.replaceChildren(...devices.map(d => el('div', {}, icon('device'), el('span', {}, d.name, el('span', { class: 'foot', text: seen(d) })),
        el('button', { class: 'link danger', text: 'Sign out', 'aria-label': 'Sign out ' + d.name, onclick: out(d) }))))
      list.removeAttribute('aria-busy')
    } catch (problem) {
      wrong.textContent = problem.message
    }
  }
  await fill()
}
