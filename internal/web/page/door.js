import { $, el, makeAxo } from './ui.js'
import { ask, keep } from './api.js'

const letters = /[^A-HJKMNP-Z2-9]/g

function deviceName() {
  const says = navigator.userAgent
  if (/iPhone/.test(says)) return 'iPhone'
  if (/iPad/.test(says) || /Macintosh/.test(says) && navigator.maxTouchPoints > 1) return 'iPad'
  if (/Android/.test(says)) return /Mobile/.test(says) ? 'Android phone' : 'Android tablet'
  return /Macintosh/.test(says) ? 'Mac' : /Windows/.test(says) ? 'Windows PC' : /Linux/.test(says) ? 'Linux computer' : 'Browser'
}

// openDoor shows the Direction B sign-in card and calls then once this device is known.
// code is that of the link that was scanned, "" for none.
export function openDoor({ machine, code, ended, why, then }) {
  let missed = '' // the code that was wrong: the same one once more would cost another try
  const door = $('#door')
  $('#app').hidden = true
  door.hidden = false
  const show = (...content) => {
    door.replaceChildren(...content)
    $('#code, .btn-primary, .btn-quiet', door)?.focus({ preventScroll: true })
  }
  const over = many => show(el('div', { class: 'door-card in' },
    el('div', { class: 'door-head' },
      makeAxo('alert', 'axo-perch'),
      el('h1', { class: 'door-title', text: many ? 'That was the last try' : 'This code has ended' }),
      el('p', { class: 'door-sub' }, many ? 'A code allows five tries. ' : 'A code works once, for five minutes. ', 'Let ', el('code', { text: '/remote-control' }), ' in a session of kode, or ', el('code', { text: 'kode web' }), ', show a new one on your computer.')),
    el('button', { type: 'button', class: 'btn btn-quiet door-submit', text: 'Type a code instead', onclick: () => form('') })))

  function form(scanned) {
    const wrong = el('p', { class: 'err', role: 'alert', id: 'wrong' })
    const typed = scanned ? null : el('input', {
      type: 'text',
      class: 'door-input door-input-code line code',
      id: 'code',
      maxlength: 200,
      autocomplete: 'one-time-code',
      autocapitalize: 'characters',
      autocorrect: 'off',
      spellcheck: 'false',
      placeholder: 'XXXX-XXXX',
      'aria-describedby': 'wrong',
      inputmode: 'text',
    })
    const name = el('input', {
      type: 'text',
      id: 'door-device',
      class: 'door-input line',
      value: deviceName(),
      maxlength: 40,
      autocomplete: 'off',
    })
    const enter = el('button', { type: 'submit', class: 'btn btn-primary door-submit main', text: 'Sign in' })
    const say = text => { wrong.textContent = text }
    const send = async e => {
      e.preventDefault()
      const given = scanned || typed.value.replace(/^.*#/, '').split('/')[0].toUpperCase().replace(letters, '')
      if (given.length !== 8) {
        say('Type the 8 letters and numbers that kode shows on the computer.')
        return typed.focus()
      }
      if (given === missed) return typed.select()
      enter.disabled = true
      say('')
      try {
        const { keep: secret } = await ask('sign-in', { code: given, name: name.value }, { quietly: true })
        keep(secret)
        door.hidden = true
        door.replaceChildren()
        then()
      } catch (problem) {
        if (problem.code === 'ended') return over(!!missed)
        if (problem.code === 'wrong' && scanned) return form('')
        if (problem.code === 'wrong') missed = given
        say(problem.code === 'wrong' ? `That is not the code. ${problem.left} ${problem.left === 1 ? 'try' : 'tries'} left.` : problem.message)
        typed?.select()
      } finally {
        enter.disabled = false
      }
    }
    show(el('form', { class: 'door-card in', onsubmit: send },
      el('div', { class: 'door-head' },
        makeAxo('idle', 'axo-perch'),
        el('h1', { class: 'door-title', text: 'Sign in to kode' }),
        why && el('p', { class: 'door-why', role: 'status', text: why }),
        el('p', { class: 'door-sub', text: `on ${machine}. This device can then read your sessions and answer for you, until you sign it out.` })),
      typed && el('div', { class: 'door-field-group' },
        el('label', { class: 'door-label', for: 'code', text: 'Code from the computer' }),
        typed,
        wrong),
      el('div', { class: 'door-field-group' },
        el('label', { class: 'door-label', for: 'door-device', text: 'Name of this device' }),
        name),
      !typed && wrong,
      enter,
      scanned && el('button', { type: 'button', class: 'btn btn-quiet door-submit', text: 'Type a code instead', onclick: () => form('') })))
  }
  if (ended) over()
  else form(code)
}
