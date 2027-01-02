import { ago, el, icon, sheet, sure } from './ui.js'
import { ask } from './api.js'
import { notifySwitch } from './notify.js'

const past = when => /m$/.test(when) ? when + ' ago' : when
const seen = d => {
  const when = ago(d.seen), now = d.this ? 'This device' : when === 'now' ? 'Here now' : 'Last seen ' + past(when)
  return now + ', signed in ' + past(ago(d.created))
}

// openDevices shows who is signed in, and signs them out.
export async function openDevices(left) {
  const list = el('div', { class: 'items', 'aria-busy': 'true' })
  const wrong = el('p', { class: 'err', role: 'alert' })
  sheet('Devices', list, wrong,
    el('p', { class: 'sub' }, 'Lost a device? Sign it out here or with ', el('code', { text: 'kode web' }), ' on the computer. From then on it opens nothing here.'), notifySwitch(text => { wrong.textContent = text }))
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
      list.replaceChildren(...devices.map(d => el('div', {}, icon(/iphone|ipad|android|phone|tablet/i.test(d.name) ? 'device' : 'computer'), el('span', {}, d.name, el('span', { class: 'foot', text: seen(d) })),
        el('button', { class: 'link danger', text: 'Sign out', 'aria-label': 'Sign out ' + d.name, onclick: out(d) }))))
      list.removeAttribute('aria-busy')
    } catch (problem) {
      wrong.textContent = problem.message
    }
  }
  await fill()
}
