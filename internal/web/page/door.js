import { $, axolotl, el } from './ui.js'
import { ask, keep } from './api.js'

const letters = /[^A-HJKMNP-Z2-9]/g

function deviceName() {
  const says = navigator.userAgent
  if (/iPhone/.test(says)) return 'iPhone'
  if (/iPad/.test(says) || /Macintosh/.test(says) && navigator.maxTouchPoints > 1) return 'iPad'
  if (/Android/.test(says)) return /Mobile/.test(says) ? 'Android phone' : 'Android tablet'
  return /Macintosh/.test(says) ? 'Mac' : /Windows/.test(says) ? 'Windows PC' : /Linux/.test(says) ? 'Linux computer' : 'Browser'
}

// openDoor shows the sign-in and calls then once this device is known. code is that of the
// link that was scanned, "" for none.
export function openDoor({ machine, code, ended, why, then }) {
  let missed = '' // the code that was wrong: the same one once more would cost another try
  const door = $('#door')
  $('#app').hidden = true
  door.hidden = false
  const show = (...content) => {
    door.replaceChildren(...content)
    $('#code, .main, .quiet', door)?.focus({ preventScroll: true }) // and not the name, for which a phone opens its keyboard
  }
  const over = many => show(el('div', { class: 'in' }, axolotl('error'), el('h1', { text: many ? 'That was the last try' : 'This code has ended' }),
    el('p', { class: 'sub' }, many ? 'A code allows five tries. ' : 'A code works once, for five minutes. ', 'Let ', el('code', { text: '/remote-control' }), ' in a session of kode, or ', el('code', { text: 'kode web' }), ', show a new one on your computer.'),
    el('button', { class: 'quiet', text: 'Type a code instead', onclick: () => form('') })))

  function form(scanned) {
    const wrong = el('span', { class: 'err', role: 'alert', id: 'wrong' })
    const typed = scanned ? null : el('input', {
      class: 'line code', id: 'code', maxlength: 200, autocomplete: 'one-time-code', autocapitalize: 'characters', autocorrect: 'off', spellcheck: 'false',
      placeholder: 'XXXX-XXXX', 'aria-describedby': 'wrong', inputmode: 'text',
    })
    const name = el('input', { class: 'line', value: deviceName(), maxlength: 40, autocomplete: 'off' })
    const enter = el('button', { class: 'main', text: 'Sign in' })
    const say = text => { wrong.textContent = text }
    const send = async e => {
      e.preventDefault()
      const given = scanned || typed.value.replace(/^.*#/, '').split('/')[0].toUpperCase().replace(letters, '') // or the link that has it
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
    show(el('form', { class: 'in', onsubmit: send }, axolotl(), el('h1', { text: 'Sign in to kode' }), why && el('p', { class: 'wants', role: 'status', text: why }),
      el('p', { class: 'sub', text: `on ${machine}. This device can then read your sessions and answer for you, until you sign it out.` }),
      typed && el('label', {}, 'Code from the computer', typed, wrong),
      el('label', {}, 'Name of this device', name), !typed && wrong, enter,
      scanned && el('button', { class: 'link', type: 'button', text: 'Type a code instead', onclick: () => form('') })))
  }
  if (ended) over()
  else form(code)
}
